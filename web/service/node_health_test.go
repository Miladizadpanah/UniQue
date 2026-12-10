package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The poll health counters MUST survive from one poll to the next.
//
// They used to be a local variable inside Poll, so the counter was incremented
// from zero on every call and never reached the threshold of 3. The
// consequence was that a node which stopped answering stayed "online" forever:
// no offline webhook, no last_error, and a dashboard that showed a dead panel
// as healthy. Only the push-side stale-heartbeat detector could correct it,
// and that one skips nodes that have never pushed at all.
func TestNodeHealthCounterSurvivesAcrossPolls(t *testing.T) {
	// The counter is per node id and starts at zero.
	forgetNodeHealth(4242)
	h := nodeHealthFor(4242)
	if h.ConsecutiveFailures != 0 {
		t.Fatalf("a fresh node starts with %d failures, want 0", h.ConsecutiveFailures)
	}

	// Three failures in a row accumulate.
	for i := 1; i <= 3; i++ {
		nodeHealthMu.Lock()
		h.ConsecutiveFailures++
		nodeHealthMu.Unlock()
	}
	if got := nodeHealthFor(4242).ConsecutiveFailures; got != 3 {
		t.Fatalf("after 3 failures the counter is %d, want 3: it does not survive across polls", got)
	}

	// A success resets it.
	nodeHealthMu.Lock()
	h.ConsecutiveFailures = 0
	nodeHealthMu.Unlock()
	if got := nodeHealthFor(4242).ConsecutiveFailures; got != 0 {
		t.Fatalf("after a success the counter is %d, want 0", got)
	}
}

// Two nodes must not share a counter: one dead node must not drag another
// one offline.
func TestNodeHealthCountersArePerNode(t *testing.T) {
	forgetNodeHealth(1)
	forgetNodeHealth(2)

	// Grab the pointer first: nodeHealthFor takes the mutex itself, so calling
	// it while holding the lock would deadlock (the test then hung until the
	// package timeout).
	first := nodeHealthFor(1)
	nodeHealthMu.Lock()
	first.ConsecutiveFailures = 5
	nodeHealthMu.Unlock()

	if got := nodeHealthFor(2).ConsecutiveFailures; got != 0 {
		t.Fatalf("node 2 inherited node 1's failure count: %d", got)
	}
	if got := nodeHealthFor(1).ConsecutiveFailures; got != 5 {
		t.Fatalf("node 1 lost its failure count: %d", got)
	}
}

// Deleting a node must drop its counters: a node re-created with the same id
// must not inherit the old one's failure history (which could take it offline
// immediately, before it had even been polled).
func TestForgettingNodeHealthDropsTheCounter(t *testing.T) {
	forgetNodeHealth(7)
	h := nodeHealthFor(7)
	nodeHealthMu.Lock()
	h.ConsecutiveFailures = 4
	nodeHealthMu.Unlock()

	forgetNodeHealth(7)

	if got := nodeHealthFor(7).ConsecutiveFailures; got != 0 {
		t.Fatalf("after forgetting, the counter is %d, want 0", got)
	}
}

// The offline webhook must carry the NEW state. It used to send the row's
// value from BEFORE the poll, so the "node.offline" event announced
// "online": true.
func TestStatusWebhookReportsTheNewState(t *testing.T) {
	// The row still says online — that is the value it had BEFORE the poll
	// that found the node down.
	n := &model.Node{Id: 1, Name: "n", Online: true}

	offline := nodeStatusWebhookPayload(n, "node.offline")
	if got, _ := offline["online"].(bool); got {
		t.Fatal("the offline event reports the node as online")
	}

	online := nodeStatusWebhookPayload(n, "node.online")
	if got, _ := online["online"].(bool); !got {
		t.Fatal("the online event reports the node as offline")
	}
}
