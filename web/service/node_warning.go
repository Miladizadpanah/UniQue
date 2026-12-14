package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
)

// nodeWarningRepeatInterval is how often a persistent remote failure may emit
// its summary line. The first failure is informative; repeats inside this
// window are silent; the next one is a count, not the raw decoder noise.
const nodeWarningRepeatInterval = time.Hour

type nodeWarningKey struct {
	scope  string
	reason string
}

type nodeWarningRecord struct {
	message    string
	count      int
	lastLogged time.Time
}

// nodeWarningThrottle de-duplicates recurring federation failures. Its state
// is per scope (normally one node) and per reason, so a timeout does not hide
// a later non-JSON response and one bad node does not silence another.
type nodeWarningThrottle struct {
	mu       sync.Mutex
	interval time.Duration
	now      func() time.Time
	records  map[nodeWarningKey]nodeWarningRecord
}

func newNodeWarningThrottle(interval time.Duration, now func() time.Time) *nodeWarningThrottle {
	if now == nil {
		now = time.Now
	}
	return &nodeWarningThrottle{
		interval: interval,
		now:      now,
		records:  make(map[nodeWarningKey]nodeWarningRecord),
	}
}

// next records one occurrence and says whether it should be logged. A new
// scope/reason or a changed message is logged immediately. An unchanged
// message is logged only after the repeat interval, when count is the number
// of occurrences summarized by that line.
func (t *nodeWarningThrottle) next(scope, reason, message string) (bool, int) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()
	key := nodeWarningKey{scope: scope, reason: reason}
	record, ok := t.records[key]
	if !ok || record.message != message {
		t.records[key] = nodeWarningRecord{
			message:    message,
			count:      1,
			lastLogged: now,
		}
		return true, 1
	}

	record.count++
	if now.Sub(record.lastLogged) < t.interval {
		t.records[key] = record
		return false, record.count
	}
	record.lastLogged = now
	t.records[key] = record
	return true, record.count
}

func (t *nodeWarningThrottle) forgetScope(scope string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.records {
		if key.scope == scope {
			delete(t.records, key)
		}
	}
}

var nodeFederationWarnings = newNodeWarningThrottle(nodeWarningRepeatInterval, time.Now)

// nodeWarningScope identifies one remote node. The id is stable even when the
// operator renames the node; a node without an id (rare, mostly in tests) is
// identified by its name instead.
func nodeWarningScope(n *model.Node) string {
	if n == nil {
		return ""
	}
	if n.Id > 0 {
		return fmt.Sprintf("node:%d", n.Id)
	}
	name := strings.TrimSpace(n.Name)
	if name == "" {
		return ""
	}
	return "node:" + name
}

// nodeRemoteWarningReason groups failures by the condition an operator can
// act on. Response snippets deliberately do not participate: a proxy page can
// vary its text on every poll and must not reopen the warning every minute.
func nodeRemoteWarningReason(err error) string {
	if err == nil {
		return ""
	}

	var responseErr *nodeResponseError
	if errors.As(err, &responseErr) {
		return responseErr.reason
	}

	var statusErr *nodeHTTPStatusError
	if errors.As(err, &statusErr) {
		return fmt.Sprintf("http-status-%d", statusErr.Status)
	}

	var apiErr *NodeApiError
	if errors.As(err, &apiErr) {
		if apiErr.Status >= http.StatusBadRequest {
			return fmt.Sprintf("http-status-%d", apiErr.Status)
		}
		return "node-refused"
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "transport-error"
	}
	return "remote-error"
}

// nodeRemoteWarningMessage is the stable part of a failure used to detect a
// changed condition. For a malformed response it is deliberately independent
// of the body snippet, so a changing proxy error page does not become a new
// warning on every poll.
func nodeRemoteWarningMessage(err error) string {
	if err == nil {
		return ""
	}
	var responseErr *nodeResponseError
	if errors.As(err, &responseErr) {
		return errNodeNonJSONResponse.Error()
	}
	return err.Error()
}

// logNodeRemoteWarning logs a recurring node failure once, then at most one
// summary per hour for the same node and reason. The returned error is still
// handled by the caller; this helper only controls the repeated warning.
func logNodeRemoteWarning(n *model.Node, operation string, err error) {
	if n == nil || err == nil {
		return
	}
	scope := nodeWarningScope(n)
	if scope == "" {
		return
	}
	logFederationRemoteWarning(scope, n.Name, operation, err)
}

// logFederationRemoteWarning is the endpoint-neutral form used by the
// node-to-hub heartbeat push, where the remote is a hub rather than a node.
func logFederationRemoteWarning(scope, label, operation string, err error) {
	if scope == "" || err == nil {
		return
	}
	reason := nodeRemoteWarningReason(err)
	message := nodeRemoteWarningMessage(err)
	allowed, count := nodeFederationWarnings.next(scope, reason, message)
	if !allowed {
		return
	}

	if count == 1 {
		if operation == "" {
			logger.Warning(label, "failed:", err)
		} else {
			logger.Warning(label, operation, "failed:", err)
		}
		return
	}
	if operation == "" {
		logger.Warning(label, "failure repeated", count, "times:", reason)
	} else {
		logger.Warning(label, operation, "failure repeated", count, "times:", reason)
	}
}

func forgetNodeWarnings(n *model.Node) {
	scope := nodeWarningScope(n)
	if scope == "" {
		return
	}
	nodeFederationWarnings.forgetScope(scope)
}
