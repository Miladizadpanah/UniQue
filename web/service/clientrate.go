package service

import (
	"sync"
	"time"
)

// ClientRate is one account's live throughput, in bytes per second, derived
// from the difference between two samples of the core's counters.
//
// Why a derived rate at all: the core only ever exposes CUMULATIVE byte
// counters per user. "Is this customer moving traffic right now, and how
// fast" — the question the Clients page's rate column asks — cannot be read
// off a total. It has to come from the delta between two reads.
type ClientRate struct {
	// UpBps / DownBps are bytes per second over the sampling interval,
	// already divided by the real elapsed time so a late tick reports a rate
	// rather than an inflated burst.
	UpBps   int64 `json:"upBps"`
	DownBps int64 `json:"downBps"`
	// SampledAt is when the second sample was taken (UnixMilli), so the UI can
	// dim a stale value instead of presenting an old rate as current.
	SampledAt int64 `json:"sampledAt"`
}

// clientRateTracker keeps the previous sample per account and turns each new
// sample into a rate. It is process-local on purpose: rates describe "right
// now" and have no meaning across a restart.
//
// The zero value is ready to use. concurrent callers are expected — the
// traffic job writes while an HTTP request reads.
type clientRateTracker struct {
	mu   sync.RWMutex
	prev map[string]rateSample
	rate map[string]ClientRate
}

type rateSample struct {
	up, down int64
	at       time.Time
}

var clientRates = &clientRateTracker{}

// Observe feeds one cumulative sample per account into the tracker and
// recomputes the rate for every account that has a previous sample.
//
// Counters that went BACKWARDS are treated as "unknown", not as a huge
// negative delta: a counter reset (the core restarted, an operator zeroed the
// account) would otherwise produce an absurd negative-then-positive spike.
// The sample is simply adopted as the new baseline.
func (t *clientRateTracker) Observe(samples map[string]struct{ Up, Down int64 }, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.prev == nil {
		t.prev = make(map[string]rateSample, len(samples))
		t.rate = make(map[string]ClientRate, len(samples))
	}
	// Rates are rebuilt from the live sample set every pass so an account that
	// stopped appearing (deleted, or the core stopped reporting it) does not
	// keep advertising a rate forever.
	next := make(map[string]ClientRate, len(samples))
	for email, cur := range samples {
		old, ok := t.prev[email]
		if ok {
			elapsed := at.Sub(old.at).Seconds()
			if elapsed > 0.05 {
				if cur.Up >= old.up && cur.Down >= old.down {
					next[email] = ClientRate{
						UpBps:     int64(float64(cur.Up-old.up) / elapsed),
						DownBps:   int64(float64(cur.Down-old.down) / elapsed),
						SampledAt: at.UnixMilli(),
					}
				}
			}
		}
		t.prev[email] = rateSample{up: cur.Up, down: cur.Down, at: at}
	}
	t.rate = next
}

// ObserveNodeAccounts feeds the counters of accounts hosted on a NODE into the
// same tracker the local core feeds.
//
// Why this exists: the local sampler reads this panel's core only. An account
// provisioned onto a node never appears in that core, so its rate stayed empty
// (the page showed a permanent zero) no matter how much traffic it moved. The
// hub already fetches every node-hosted account's cumulative uplink/downlink on
// the 5s node poll for usage sync — those are exactly the two samples a rate
// needs, so they are fed here instead of dialing the node a second time.
//
// Counters are cumulative per account on the node, so the same
// delta-over-elapsed rule applies; a node restart that rewinds a counter is
// adopted as a new baseline rather than reported as a negative rate.
func (t *clientRateTracker) ObserveNodeAccounts(samples map[string]struct{ Up, Down int64 }, at time.Time) {
	if len(samples) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.prev == nil {
		t.prev = make(map[string]rateSample, len(samples))
		t.rate = make(map[string]ClientRate, len(samples))
	}
	for email, cur := range samples {
		old, ok := t.prev[email]
		if ok {
			elapsed := at.Sub(old.at).Seconds()
			if elapsed > 0.05 && cur.Up >= old.up && cur.Down >= old.down {
				t.rate[email] = ClientRate{
					UpBps:     int64(float64(cur.Up-old.up) / elapsed),
					DownBps:   int64(float64(cur.Down-old.down) / elapsed),
					SampledAt: at.UnixMilli(),
				}
			}
		}
		t.prev[email] = rateSample{up: cur.Up, down: cur.Down, at: at}
	}
}

// ObserveFallbackRates is the public entry for a SECOND sample source: accounts
// the primary source (the core) has no observation for yet.
//
// The core is authoritative while it reports an account, so this only ever ADDS
// observations; it never overwrites a fresher one. That keeps two sources —
// the core's live stats and the panel's own counters — from fighting over the
// same account while still covering the accounts only one of them can see
// (a node-hosted account, or one the core has not emitted stats for yet).
func ObserveFallbackRates(samples map[string]struct{ Up, Down int64 }, at time.Time) {
	clientRates.observeFillsMissing(samples, at)
}

// observeFillsMissing feeds a SECOND sample source into accounts the core has
// nothing for yet.
//
// The core is the primary source, but it answers for accounts the core is
// actively metering; an account served only over a node, or one whose stats the
// core has not emitted yet, is absent from that answer entirely. Writing those
// accounts from a second source (the panel's own cumulative counters) fills the
// gap without disturbing the accounts the core already covers — a fallback must
// only ever ADD observations, never overwrite a fresher one.
func (t *clientRateTracker) observeFillsMissing(samples map[string]struct{ Up, Down int64 }, at time.Time) {
	if len(samples) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.prev == nil {
		t.prev = make(map[string]rateSample, len(samples))
		t.rate = make(map[string]ClientRate, len(samples))
	}
	for email, cur := range samples {
		if _, tracked := t.prev[email]; tracked {
			continue // the primary source owns this account
		}
		t.prev[email] = rateSample{up: cur.Up, down: cur.Down, at: at}
	}
}

// Snapshot returns a copy of the current rates, safe to hand to a handler.
func (t *clientRateTracker) Snapshot() map[string]ClientRate {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]ClientRate, len(t.rate))
	for k, v := range t.rate {
		out[k] = v
	}
	return out
}

// ClientRates is the read side for the API: every account's current rate,
// keyed by the account key (lowercased, trimmed email).
func ClientRates() map[string]ClientRate {
	return clientRates.Snapshot()
}
