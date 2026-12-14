package service

import (
	"fmt"
	"testing"
	"time"
)

func TestNodeWarningThrottleLogsOnceThenSummarizesHourly(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	throttle := newNodeWarningThrottle(time.Hour, func() time.Time { return now })

	allowed, count := throttle.next("node:1", "non-json-response", "node answered with a non-JSON response")
	if !allowed || count != 1 {
		t.Fatalf("first failure: allowed=%v count=%d, want true/1", allowed, count)
	}

	allowed, count = throttle.next("node:1", "non-json-response", "node answered with a non-JSON response")
	if allowed || count != 2 {
		t.Fatalf("repeat failure: allowed=%v count=%d, want false/2", allowed, count)
	}

	now = now.Add(time.Hour)
	allowed, count = throttle.next("node:1", "non-json-response", "node answered with a non-JSON response")
	if !allowed || count != 3 {
		t.Fatalf("hourly summary: allowed=%v count=%d, want true/3", allowed, count)
	}
}

func TestNodeWarningThrottleLogsAgainWhenTheMessageChanges(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	throttle := newNodeWarningThrottle(time.Hour, func() time.Time { return now })

	if allowed, _ := throttle.next("node:1", "remote-error", "first failure"); !allowed {
		t.Fatal("the first failure was not logged")
	}
	if allowed, _ := throttle.next("node:1", "remote-error", "first failure"); allowed {
		t.Fatal("the repeated failure was logged without waiting for the summary interval")
	}

	allowed, count := throttle.next("node:1", "remote-error", "different failure")
	if !allowed || count != 1 {
		t.Fatalf("changed message: allowed=%v count=%d, want true/1", allowed, count)
	}
}

func TestNodeWarningThrottleSeparatesNodesAndReasons(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	throttle := newNodeWarningThrottle(time.Hour, func() time.Time { return now })

	if allowed, _ := throttle.next("node:1", "non-json-response", "failure"); !allowed {
		t.Fatal("the first node's first failure was not logged")
	}
	if allowed, _ := throttle.next("node:2", "non-json-response", "failure"); !allowed {
		t.Fatal("a different node shared the first node's throttle state")
	}
	if allowed, _ := throttle.next("node:1", "timeout", "failure"); !allowed {
		t.Fatal("a different reason shared the first reason's throttle state")
	}
}

func TestNodeWarningThrottleDoesNotReopenForAChangingResponseSnippet(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	throttle := newNodeWarningThrottle(time.Hour, func() time.Time { return now })
	first := newNodeResponseError([]byte("proxy page one"), "")
	second := newNodeResponseError([]byte("proxy page two"), "")

	reason := nodeRemoteWarningReason(first)
	if reason != nodeReasonNonJSONResponse {
		t.Fatalf("reason = %q, want %q", reason, nodeReasonNonJSONResponse)
	}
	if allowed, _ := throttle.next("node:1", reason, nodeRemoteWarningMessage(first)); !allowed {
		t.Fatal("the first response failure was not logged")
	}
	if allowed, _ := throttle.next("node:1", reason, nodeRemoteWarningMessage(second)); allowed {
		t.Fatal("a changing response snippet reopened the warning")
	}
}

func TestNodeRemoteWarningReasonSurvivesHeartbeatContext(t *testing.T) {
	responseErr := newNodeResponseError([]byte("proxy page"), "")
	err := fmt.Errorf("hub heartbeat push: %w", responseErr)

	if reason := nodeRemoteWarningReason(err); reason != nodeReasonNonJSONResponse {
		t.Fatalf("reason = %q, want %q", reason, nodeReasonNonJSONResponse)
	}
	if message := nodeRemoteWarningMessage(err); message != errNodeNonJSONResponse.Error() {
		t.Fatalf("message = %q, want the stable non-JSON response message", message)
	}
}
