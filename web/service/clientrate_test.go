package service

import (
	"testing"
	"time"
)

// TestRateSurvivesAResettingBillingRead is the regression for "the rate column
// is always zero".
//
// The billing read queries the core WITH reset, so it zeroes every counter it
// returns. The sampler used to run AFTER that read, which meant it observed a
// freshly zeroed value every tick: the previous sample was 0 and the current one
// was one interval of traffic, so the delta — and the rate — was wrong or zero
// while the usage table visibly climbed. Observing BEFORE the reset (what this
// test models) keeps the cumulative value intact.
func TestRateSurvivesAResettingBillingRead(t *testing.T) {
	tr := &clientRateTracker{}
	start := time.Now()

	// Tick 1: cumulative 1000/2000 bytes at t0.
	tr.Observe(map[string]struct{ Up, Down int64 }{"user": {Up: 1000, Down: 2000}}, start)
	// Tick 2: ten seconds later the account has moved 10 KB up and 20 KB down.
	tr.Observe(map[string]struct{ Up, Down int64 }{"user": {Up: 11000, Down: 22000}}, start.Add(10*time.Second))

	rate, ok := tr.Snapshot()["user"]
	if !ok {
		t.Fatalf("no rate recorded for an account that moved traffic")
	}
	// 10000 bytes / 10s = 1000 B/s; 20000 / 10s = 2000 B/s.
	if rate.UpBps != 1000 || rate.DownBps != 2000 {
		t.Fatalf("rate = %d/%d B/s, want 1000/2000", rate.UpBps, rate.DownBps)
	}
}

// TestFallbackOnlyFillsMissingAccounts pins the two-source contract: the panel's
// own counters may ADD an account the core never reported, but must never
// overwrite an account the core is already tracking with a fresher value.
func TestFallbackOnlyFillsMissingAccounts(t *testing.T) {
	tr := &clientRateTracker{}
	start := time.Now()

	// The core reports "core-user".
	tr.Observe(map[string]struct{ Up, Down int64 }{"core-user": {Up: 100, Down: 100}}, start)
	tr.Observe(map[string]struct{ Up, Down int64 }{"core-user": {Up: 1100, Down: 2100}}, start.Add(10*time.Second))

	// The fallback source reports a stale value for that same account plus a
	// brand-new node-hosted one.
	tr.observeFillsMissing(map[string]struct{ Up, Down int64 }{
		"core-user": {Up: 5, Down: 5},
		"node-user": {Up: 500, Down: 700},
	}, start.Add(10*time.Second))

	rate := tr.Snapshot()["core-user"]
	if rate.UpBps != 100 || rate.DownBps != 200 {
		t.Errorf("the fallback overwrote the fresher core sample: got %d/%d B/s", rate.UpBps, rate.DownBps)
	}
	// The node account is now TRACKED (it has a baseline), so the next sample
	// from either source produces a rate for it.
	tr.Observe(map[string]struct{ Up, Down int64 }{"node-user": {Up: 1500, Down: 2700}}, start.Add(20*time.Second))
	if r, ok := tr.Snapshot()["node-user"]; !ok || r.DownBps == 0 {
		t.Errorf("a node-hosted account got no rate: %+v", r)
	}
}

// TestCounterResetIsANewBaselineNotANegativeRate keeps a core restart from
// producing an absurd negative-then-huge spike in the UI.
func TestCounterResetIsANewBaselineNotANegativeRate(t *testing.T) {
	tr := &clientRateTracker{}
	start := time.Now()

	tr.Observe(map[string]struct{ Up, Down int64 }{"u": {Up: 9_000_000, Down: 9_000_000}}, start)
	// The core restarted: counters are back to small numbers.
	tr.Observe(map[string]struct{ Up, Down int64 }{"u": {Up: 10, Down: 20}}, start.Add(10*time.Second))

	if r, ok := tr.Snapshot()["u"]; ok {
		t.Fatalf("a rewound counter produced a rate: %+v", r)
	}
	// The rewound sample became the new baseline, so normal movement resumes.
	tr.Observe(map[string]struct{ Up, Down int64 }{"u": {Up: 1010, Down: 2020}}, start.Add(20*time.Second))
	if r := tr.Snapshot()["u"]; r.UpBps != 100 || r.DownBps != 200 {
		t.Fatalf("rate after the new baseline = %d/%d B/s, want 100/200", r.UpBps, r.DownBps)
	}
}
