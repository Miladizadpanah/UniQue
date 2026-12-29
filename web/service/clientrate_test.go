package service

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/xray"
)

// The billing delta IS the measurement: a tick that moved 10 KB up over a
// real 10-second interval is a 1000 B/s rate, with no baseline sample and no
// second core read involved. This replaces the old cumulative-sampler model,
// which read reset=false counters before the billing read reset them and so
// compared one tick's bytes against the previous tick's — a number that was
// not a speed at all.
func TestDeltaRateUsesRealInterval(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	start := time.Now()

	tr.ObserveDeltas([]RateDelta{
		{Email: "user", Source: SourceKeyInbound(7), Up: 10000, Down: 20000},
	}, start, 10)

	rate, ok := tr.snapshotAt(start)["user"]
	if !ok {
		t.Fatalf("no rate recorded for an account that moved traffic")
	}
	if rate.UpBps != 1000 || rate.DownBps != 2000 {
		t.Fatalf("rate = %d/%d B/s, want 1000/2000", rate.UpBps, rate.DownBps)
	}
	src, ok := rate.Sources[SourceKeyInbound(7)]
	if !ok || src.DownBps != 2000 {
		t.Fatalf("per-inbound source missing or wrong: %+v", rate.Sources)
	}
}

// A late tick must report a rate, not an inflated burst: the same delta over
// a 20-second gap is half the speed.
func TestDeltaRateDividesByElapsedNotNominalTick(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	now := time.Now()
	tr.ObserveDeltas([]RateDelta{{Email: "u", Source: "unattributed", Up: 20000, Down: 0}}, now, 20)
	if r := tr.snapshotAt(now)["u"]; r.UpBps != 1000 {
		t.Fatalf("rate over a 20s interval = %d B/s, want 1000", r.UpBps)
	}
}

// Two records for one (account, inbound) in a tick sum their BYTES before
// dividing, so two trickle records do not each truncate to a zero rate.
func TestDeltaSamplesSumBytesBeforeDividing(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	now := time.Now()
	tr.ObserveDeltas([]RateDelta{
		{Email: "u", Source: SourceKeyInbound(3), Up: 3, Down: 0},
		{Email: "u", Source: SourceKeyInbound(3), Up: 3, Down: 0},
	}, now, 10)
	// 6 bytes / 10s truncates to 0 B/s either way; use a 1s interval to
	// prove the sum (6 B/s) rather than per-record truncation (3+3=6 here
	// too, but only because both survived; the byte-sum is what is pinned
	// by the next assertion at 2s: (3+3)/2 = 3, per-record would be 1+1=2).
	tr.ObserveDeltas([]RateDelta{
		{Email: "u", Source: SourceKeyInbound(3), Up: 3, Down: 0},
		{Email: "u", Source: SourceKeyInbound(3), Up: 3, Down: 0},
	}, now, 2)
	if r := tr.snapshotAt(now)["u"]; r.UpBps != 3 {
		t.Fatalf("summed rate = %d B/s, want 3 (bytes summed before dividing)", r.UpBps)
	}
}

// Per-source split: an account over two inbounds reports each inbound's rate
// under its own key, and the account total is their sum. This is what lets
// the page light exactly the membership carrying the connection.
func TestDeltaRatesArePerInbound(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	now := time.Now()
	tr.ObserveDeltas([]RateDelta{
		{Email: "u", Source: SourceKeyInbound(11), Up: 0, Down: 5_000_000},
		{Email: "u", Source: SourceKeyInbound(12), Up: 1_000_000, Down: 0},
		{Email: "u", Source: "unattributed", Up: 0, Down: 1_000_000},
	}, now, 10)

	r := tr.snapshotAt(now)["u"]
	if r.DownBps != 600_000 || r.UpBps != 100_000 {
		t.Fatalf("total rate = %d/%d B/s, want 100000/600000", r.UpBps, r.DownBps)
	}
	if got := r.Sources[SourceKeyInbound(11)]; got.DownBps != 500_000 {
		t.Fatalf("inbound 11 down = %d B/s, want 500000", got.DownBps)
	}
	if got := r.Sources[SourceKeyInbound(12)]; got.UpBps != 100_000 {
		t.Fatalf("inbound 12 up = %d B/s, want 100000", got.UpBps)
	}
	if got, ok := r.Sources["unattributed"]; !ok || got.DownBps != 100_000 {
		t.Fatalf("unattributed source = %+v, want 100000 down", got)
	}
}

// A tick with no sample for an account replaces the delta feed wholesale:
// the previous tick's rate must not survive into this one.
func TestDeltaFeedReplacesWholesale(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	start := time.Now()
	tr.ObserveDeltas([]RateDelta{{Email: "u", Source: "unattributed", Up: 1000, Down: 1000}}, start, 10)
	tr.ObserveDeltas([]RateDelta{{Email: "other", Source: "unattributed", Up: 1000, Down: 1000}}, start.Add(10*time.Second), 10)

	snap := tr.snapshotAt(start.Add(10 * time.Second))
	if _, ok := snap["u"]; ok {
		t.Fatalf("an account absent from the latest tick kept its old rate")
	}
	if _, ok := snap["other"]; !ok {
		t.Fatalf("the reported account lost its rate")
	}
}

// Cumulative sources (nodes): each (node, inbound) has its OWN baseline, so
// the same account on two node inbounds yields two correct rates instead of
// one delta computed across two counter universes.
func TestCumulativeRatesArePerNodeInbound(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	start := time.Now()
	srcA := SourceKeyNode(1, 41)
	srcB := SourceKeyNode(2, 41) // same remote id, different node

	tr.ObserveCumulative(srcA, map[string]struct{ Up, Down int64 }{"u": {Up: 0, Down: 1_000_000}}, start)
	tr.ObserveCumulative(srcB, map[string]struct{ Up, Down int64 }{"u": {Up: 0, Down: 5_000_000}}, start)
	tr.ObserveCumulative(srcA, map[string]struct{ Up, Down int64 }{"u": {Up: 10_000, Down: 1_010_000}}, start.Add(10*time.Second))
	tr.ObserveCumulative(srcB, map[string]struct{ Up, Down int64 }{"u": {Up: 0, Down: 5_020_000}}, start.Add(10*time.Second))

	r := tr.snapshotAt(start.Add(10 * time.Second))["u"]
	if got := r.Sources[srcA]; got.DownBps != 1000 || got.UpBps != 1000 {
		t.Fatalf("node inbound A rate = %+v, want 1000/1000", got)
	}
	if got := r.Sources[srcB]; got.DownBps != 2000 {
		t.Fatalf("node inbound B rate = %+v, want 2000 down", got)
	}
	if r.DownBps != 3000 {
		t.Fatalf("summed down rate = %d B/s, want 3000", r.DownBps)
	}
}

// A rewound cumulative counter (node restart) adopts the new baseline and
// reports no rate this pass — never a negative or absurd spike.
func TestCumulativeCounterResetIsANewBaseline(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	start := time.Now()
	src := SourceKeyNode(1, 9)

	tr.ObserveCumulative(src, map[string]struct{ Up, Down int64 }{"u": {Up: 9_000_000, Down: 9_000_000}}, start)
	tr.ObserveCumulative(src, map[string]struct{ Up, Down int64 }{"u": {Up: 10, Down: 20}}, start.Add(10*time.Second))

	if r, ok := tr.snapshotAt(start.Add(10 * time.Second))["u"]; ok && r.Sources[src].DownBps != 0 {
		t.Fatalf("a rewound counter produced a rate: %+v", r.Sources[src])
	}
	tr.ObserveCumulative(src, map[string]struct{ Up, Down int64 }{"u": {Up: 1010, Down: 2020}}, start.Add(20*time.Second))
	if r := tr.snapshotAt(start.Add(20 * time.Second))["u"]; r.Sources[src].UpBps != 100 || r.Sources[src].DownBps != 200 {
		t.Fatalf("rate after the new baseline = %+v, want 100/200", r.Sources[src])
	}
}

// A membership the source stops reporting loses its baseline and its rate.
func TestCumulativeSourceForgetsVanishedAccounts(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	start := time.Now()
	src := SourceKeyNode(1, 9)

	tr.ObserveCumulative(src, map[string]struct{ Up, Down int64 }{"u": {Up: 0, Down: 0}, "v": {Up: 0, Down: 0}}, start)
	tr.ObserveCumulative(src, map[string]struct{ Up, Down int64 }{"u": {Up: 1000, Down: 1000}, "v": {Up: 1000, Down: 1000}}, start.Add(10*time.Second))
	tr.ObserveCumulative(src, map[string]struct{ Up, Down int64 }{"u": {Up: 2000, Down: 2000}}, start.Add(20*time.Second))

	snap := tr.snapshotAt(start.Add(20 * time.Second))
	if _, ok := snap["v"]; ok {
		t.Fatalf("an account the source stopped reporting kept a ghost rate")
	}
	if _, ok := snap["u"]; !ok {
		t.Fatalf("the still-reported account lost its rate")
	}
}

// Staleness: a source unrefreshed past the window (node unreachable, panel
// idle) drops out of the snapshot instead of advertising its last speed
// forever. The delta feed rebuilds every tick; the cumulative feed relies
// on this window.
func TestStaleSourcesExpire(t *testing.T) {
	tr := &clientRateTracker{staleAfter: 30 * time.Second}
	start := time.Now()
	src := SourceKeyNode(1, 9)
	tr.ObserveCumulative(src, map[string]struct{ Up, Down int64 }{"u": {Up: 0, Down: 0}}, start)
	tr.ObserveCumulative(src, map[string]struct{ Up, Down int64 }{"u": {Up: 1000, Down: 1000}}, start.Add(10*time.Second))

	if _, ok := tr.snapshotAt(start.Add(39 * time.Second))["u"]; !ok {
		t.Fatalf("a rate inside the window was dropped")
	}
	if _, ok := tr.snapshotAt(start.Add(41 * time.Second))["u"]; ok {
		t.Fatalf("a rate past the staleness window survived")
	}
}

// The traffic-job entry point: records are summed per (email, inbound) with
// RAW bytes, unattributed records land in their own bucket, and the email
// key is normalised the way the API keys it.
func TestObserveTrafficDeltasFromRecords(t *testing.T) {
	tr := &clientRateTracker{staleAfter: time.Minute}
	old := clientRates
	clientRates = tr
	defer func() { clientRates = old }()

	now := time.Now()
	ObserveTrafficDeltas([]*xray.ClientTraffic{
		{Email: "Mixed@Example.com", InboundId: 5, Up: 0, Down: 2_000_000},
		{Email: "mixed@example.com", InboundId: 0, Up: 1_000_000, Down: 0},
		{Email: "", InboundId: 5, Up: 9, Down: 9},
	}, now, 10)

	r := ClientRates()["mixed@example.com"]
	if r.DownBps != 200_000 || r.UpBps != 100_000 {
		t.Fatalf("rates = %d/%d, want 100000/200000", r.UpBps, r.DownBps)
	}
	if got := r.Sources[SourceKeyInbound(5)]; got.DownBps != 200_000 {
		t.Fatalf("inbound-5 source = %+v", got)
	}
	if got := r.Sources["unattributed"]; got.UpBps != 100_000 {
		t.Fatalf("unattributed source = %+v", got)
	}
}
