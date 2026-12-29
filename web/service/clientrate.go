package service

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/xray"
)

// Live per-account throughput, PER SOURCE INBOUND.
//
// Why this module looks the way it does (v2.9.3 rewrite): the previous tracker
// kept ONE previous cumulative sample per account and fed it from three
// different sources. That is three bugs wearing one coat:
//
//   - The local core sampler read CUMULATIVE counters (reset=false) BEFORE the
//     billing read — but the billing read resets those counters every tick, so
//     the next sample was always a single tick's bytes measured against the
//     previous tick's single-tick bytes. The "rate" it produced was the
//     difference of two tick totals, not a speed, and it read 0 most ticks.
//   - A node-hosted account's cumulative counters were fed into the SAME
//     previous-sample slot as the local core's, so a hub account served both
//     locally and on a node had its delta computed across two unrelated
//     counter universes.
//   - Nothing ever expired: a node account's last rate stayed on screen
//     forever after the node stopped reporting it.
//
// The model now mirrors how the bytes are actually measured:
//
//   - LOCAL traffic is measured as a DELTA by the billing read itself (the
//     reset read returns exactly the bytes moved since the last tick). The
//     rate is that delta divided by the REAL elapsed time between ticks —
//     no second core read, no baseline to poison.
//   - NODE traffic is measured by the hub's usage sync, which only ever sees
//     cumulative counters, so it keeps the previous-sample delta rule — but
//     keyed per (node, remote inbound), so two memberships of one account
//     never share a baseline.
//   - Every source carries the key of the inbound the bytes came through
//     ("inbound:<id>", "unattributed", "node:<nodeId>:<remoteInboundId>"),
//     which is what lets the Clients page light the ONE membership that is
//     actually carrying the connection instead of the whole account.
//   - A source's rate expires (clientRateStaleAfter) when ticks stop
//     refreshing it, so a disconnected customer reads as stopped instead of
//     parked at their last speed forever.

// SourceRate is one source inbound's live throughput for one account, in
// bytes per second. SampledAt is when the tick that produced it ran
// (UnixMilli), so the reader can drop values that are no longer current.
type SourceRate struct {
	UpBps     int64 `json:"upBps"`
	DownBps   int64 `json:"downBps"`
	SampledAt int64 `json:"sampledAt"`
}

// ClientRate is one account's live throughput: the sum over its sources, plus
// the per-source split the per-membership lamps and gauges read.
type ClientRate struct {
	UpBps     int64                 `json:"upBps"`
	DownBps   int64                 `json:"downBps"`
	SampledAt int64                 `json:"sampledAt"`
	Sources   map[string]SourceRate `json:"sources,omitempty"`
}

// SourceKeyInbound names the source a LOCAL tick's bytes came through. An
// unattributed record (the core's per-user stat names no inbound) is its own
// honest bucket: the UI may only claim it for a membership when exactly one
// membership could have produced it.
func SourceKeyInbound(inboundId int) string {
	if inboundId > 0 {
		return "inbound:" + strconv.Itoa(inboundId)
	}
	return "unattributed"
}

// SourceKeyNode names one (node, remote inbound) membership's source on the
// hub. Remote inbound ids collide across nodes and with local ids, so the
// node id is part of the key.
func SourceKeyNode(nodeId, remoteInboundId int) string {
	return "node:" + strconv.Itoa(nodeId) + ":" + strconv.Itoa(remoteInboundId)
}

// clientRateStaleAfter is how long a source's rate may go unrefreshed before
// Snapshot drops it. The local tick is 10s and the node sync is 5s, so three
// missed ticks of grace both directions.
const clientRateStaleAfter = 30 * time.Second

// RateDelta is one tick's measured bytes for one (account, source), fed by
// the billing read on this panel.
type RateDelta struct {
	Email  string
	Source string
	Up     int64
	Down   int64
}

type rateSample struct {
	up, down int64
	at       time.Time
}

// clientRateTracker holds the live rates. Two independent feeds:
//
//   - deltas: rebuilt wholesale on every local billing tick (an account the
//     tick did not carry has no local rate, full stop).
//   - cum: cumulative-fed sources (nodes), each with its own previous sample
//     per (source, account); entries expire in Snapshot when unrefreshed.
//
// The zero value is ready to use; concurrent callers are expected (the
// traffic job writes while HTTP reads).
type clientRateTracker struct {
	mu         sync.RWMutex
	staleAfter time.Duration
	deltas     map[string]map[string]SourceRate
	prev       map[string]rateSample
	cum        map[string]map[string]SourceRate
}

var clientRates = &clientRateTracker{staleAfter: clientRateStaleAfter}

func (t *clientRateTracker) stale() time.Duration {
	if t.staleAfter > 0 {
		return t.staleAfter
	}
	return clientRateStaleAfter
}

// ObserveDeltas replaces the local (billing-fed) rates with this tick's
// measurement: each sample's rate is its bytes divided by the REAL seconds
// since the previous tick. A non-positive interval produces no rates —
// dividing by a guessed interval is how the old column got its fiction.
func (t *clientRateTracker) ObserveDeltas(samples []RateDelta, at time.Time, intervalSeconds float64) {
	if intervalSeconds <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Sum BYTES first, divide once: truncating per record would shave every
	// small record to zero, which is how a trickle connection read as stopped.
	type acc struct{ up, down int64 }
	sums := make(map[string]map[string]*acc, len(samples))
	for _, s := range samples {
		email := accountKey(s.Email)
		if email == "" || s.Source == "" {
			continue
		}
		bySource := sums[email]
		if bySource == nil {
			bySource = make(map[string]*acc)
			sums[email] = bySource
		}
		a := bySource[s.Source]
		if a == nil {
			a = &acc{}
			bySource[s.Source] = a
		}
		if s.Up > 0 {
			a.up += s.Up
		}
		if s.Down > 0 {
			a.down += s.Down
		}
	}
	next := make(map[string]map[string]SourceRate, len(sums))
	for email, bySource := range sums {
		rates := make(map[string]SourceRate, len(bySource))
		for source, a := range bySource {
			rates[source] = SourceRate{
				UpBps:     int64(float64(a.up) / intervalSeconds),
				DownBps:   int64(float64(a.down) / intervalSeconds),
				SampledAt: at.UnixMilli(),
			}
		}
		next[email] = rates
	}
	t.deltas = next
}

// ObserveCumulative feeds one cumulative source (a node inbound's counters
// as the hub's usage sync reads them). The delta against THIS source's own
// previous sample, over the real elapsed time, is the rate. A counter that
// went backwards (the node restarted, the account was reset there) adopts
// the new sample as its baseline and reports no rate this pass — never a
// negative or absurd spike.
func (t *clientRateTracker) ObserveCumulative(source string, samples map[string]struct{ Up, Down int64 }, at time.Time) {
	if source == "" || len(samples) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.prev == nil {
		t.prev = make(map[string]rateSample)
	}
	if t.cum == nil {
		t.cum = make(map[string]map[string]SourceRate)
	}
	prefix := source + "\x00"
	seen := make(map[string]struct{}, len(samples))
	for email, cur := range samples {
		key := accountKey(email)
		if key == "" {
			continue
		}
		seen[key] = struct{}{}
		full := prefix + key
		if old, ok := t.prev[full]; ok {
			elapsed := at.Sub(old.at).Seconds()
			if elapsed > 0.05 && cur.Up >= old.up && cur.Down >= old.down {
				bySource := t.cum[key]
				if bySource == nil {
					bySource = make(map[string]SourceRate)
					t.cum[key] = bySource
				}
				bySource[source] = SourceRate{
					UpBps:     int64(float64(cur.Up-old.up) / elapsed),
					DownBps:   int64(float64(cur.Down-old.down) / elapsed),
					SampledAt: at.UnixMilli(),
				}
			} else if elapsed > 0.05 {
				// Counter rewound: drop the stale rate, keep the baseline.
				if bySource := t.cum[key]; bySource != nil {
					delete(bySource, source)
				}
			}
		}
		t.prev[full] = rateSample{up: cur.Up, down: cur.Down, at: at}
	}
	// Accounts this source no longer reports lose their baseline and rate:
	// a membership deleted on the node must not keep a ghost speed alive.
	for full := range t.prev {
		if !strings.HasPrefix(full, prefix) {
			continue
		}
		key := strings.TrimPrefix(full, prefix)
		if _, ok := seen[key]; !ok {
			delete(t.prev, full)
			if bySource := t.cum[key]; bySource != nil {
				delete(bySource, source)
			}
		}
	}
}

// Snapshot merges both feeds per account, sums the sources, and drops any
// source not refreshed within the staleness window. SampledAt on the result
// is the newest source it still holds.
func (t *clientRateTracker) Snapshot() map[string]ClientRate {
	return t.snapshotAt(time.Now())
}

func (t *clientRateTracker) snapshotAt(at time.Time) map[string]ClientRate {
	t.mu.RLock()
	defer t.mu.RUnlock()
	cutoff := at.Add(-t.stale()).UnixMilli()
	out := make(map[string]ClientRate)
	add := func(email string, source string, r SourceRate, fresh bool) {
		if !fresh || r.SampledAt < cutoff {
			return
		}
		cr, ok := out[email]
		if !ok {
			cr = ClientRate{Sources: make(map[string]SourceRate)}
		}
		cr.UpBps += r.UpBps
		cr.DownBps += r.DownBps
		if r.SampledAt > cr.SampledAt {
			cr.SampledAt = r.SampledAt
		}
		cr.Sources[source] = r
		out[email] = cr
	}
	for email, bySource := range t.deltas {
		for source, r := range bySource {
			add(email, source, r, true)
		}
	}
	for email, bySource := range t.cum {
		for source, r := range bySource {
			// A delta-fed source and a cumulative one never share a key
			// (inbound:/unattributed vs node:), so no source is counted
			// twice; the fresh flag only guards the merge order.
			existing, dup := out[email]
			if dup {
				if _, clash := existing.Sources[source]; clash {
					continue
				}
			}
			add(email, source, r, true)
		}
	}
	return out
}

// ObserveTrafficDeltas folds one local billing tick's records into the
// tracker: raw measured bytes per (account, source inbound), divided by the
// real interval since the previous tick. Callers pass the records AFTER
// attribution has stamped their source inbound, and the RAW bytes (the
// billing multiplier is a pricing weight, not wire traffic — a multiplier
// of zero must not make a connected customer read as stopped).
func ObserveTrafficDeltas(records []*xray.ClientTraffic, at time.Time, intervalSeconds float64) {
	if len(records) == 0 || intervalSeconds <= 0 {
		return
	}
	samples := make([]RateDelta, 0, len(records))
	for _, r := range records {
		if r == nil || r.Email == "" {
			continue
		}
		samples = append(samples, RateDelta{
			Email:  r.Email,
			Source: SourceKeyInbound(r.InboundId),
			Up:     r.Up,
			Down:   r.Down,
		})
	}
	clientRates.ObserveDeltas(samples, at, intervalSeconds)
}

// ObserveNodeCumulative is the node sync's feed, one call per (node, remote
// inbound) source.
func ObserveNodeCumulative(source string, samples map[string]struct{ Up, Down int64 }, at time.Time) {
	clientRates.ObserveCumulative(source, samples, at)
}

// ClientRates is the read side for the API: every account's current rate,
// keyed by the normalised account key, with the per-source split attached.
func ClientRates() map[string]ClientRate {
	return clientRates.Snapshot()
}
