package sub

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// A node-created account is indexed on the hub with a projection row, and that
// row is what the subscription resolves quota and expiry from. The projection
// used to be written NEUTRAL (totalGB and expiryTime both zero), while the
// traffic row — the one thing actually being billed against — carried the real
// figures. The result was a subscriber reading "0.0B / ∞, no expiry" for an
// account the panel beside it showed as 10.00GB in 30 days, and being cut off
// on that date all the same.
func TestNeutralAccountProjectionKeepsTheRealPlanFromTheTrafficRow(t *testing.T) {
	newSubTestDB(t)
	markAccountsMigrated(t)

	const quota = 10 * gb
	expiry := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	seedTraffic(t, 1, "node@example.com", 1000, 2000, quota, expiry)
	// The neutral projection: nothing in it says anything about the plan.
	seedAccount(t, "node@example.com", 0, 0)

	scope := newSubScope()
	row, ok := scope.traffic("node@example.com", nil)
	if !ok {
		t.Fatal("the account resolved to no figures at all")
	}
	if row.Total != quota {
		t.Errorf("total = %d, want %d — a neutral projection must not read as unlimited", row.Total, quota)
	}
	if row.ExpiryTime != expiry {
		t.Errorf("expiry = %d, want %d — a neutral projection must not read as no expiry", row.ExpiryTime, expiry)
	}
	if row.Up != 1000 || row.Down != 2000 {
		t.Errorf("usage = %d/%d, want 1000/2000", row.Up, row.Down)
	}
}

// The other direction matters just as much: an operator who DELIBERATELY chose
// unlimited (0 / 0 on both the account and its traffic row) must keep reading
// unlimited. The fallback above may not resurrect a quota that was removed.
func TestAnUnlimitedAccountStillReadsUnlimited(t *testing.T) {
	newSubTestDB(t)
	markAccountsMigrated(t)

	seedTraffic(t, 1, "free@example.com", 0, 0, 0, 0)
	seedAccount(t, "free@example.com", 0, 0)

	scope := newSubScope()
	row, ok := scope.traffic("free@example.com", nil)
	if !ok {
		t.Fatal("no figures")
	}
	if row.Total != 0 || row.ExpiryTime != 0 {
		t.Errorf("total = %d, expiry = %d; want 0/0 (unlimited)", row.Total, row.ExpiryTime)
	}
}

// A populated projection still wins: the operator's edit moves the customer's
// plan, and a stale traffic row may not override it.
func TestAPopulatedProjectionBeatsTheTrafficRow(t *testing.T) {
	newSubTestDB(t)
	markAccountsMigrated(t)

	newQuota := 20 * gb
	newExpiry := time.Now().Add(60 * 24 * time.Hour).UnixMilli()
	seedTraffic(t, 1, "raised@example.com", 0, 0, 10*gb, time.Now().Add(30*24*time.Hour).UnixMilli())
	seedAccount(t, "raised@example.com", newQuota, newExpiry)

	scope := newSubScope()
	row, ok := scope.traffic("raised@example.com", nil)
	if !ok {
		t.Fatal("no figures")
	}
	if row.Total != newQuota {
		t.Errorf("total = %d, want %d", row.Total, newQuota)
	}
	if row.ExpiryTime != newExpiry {
		t.Errorf("expiry = %d, want %d", row.ExpiryTime, newExpiry)
	}
}

// The remark a customer reads is composed from the inbound, the email and a
// per-protocol extra, in the operator's chosen order. An operator who renamed
// an inbound to "Germany" and picked Email+Other (leaving the inbound out of the
// model) was reading "#Email" for a name that said nothing about the location,
// so the Other slot carries the inbound's name when nothing else fills it.
func TestGenRemarkPutsTheInboundNameInTheOtherSlot(t *testing.T) {
	newSubTestDB(t)
	inbound := seedSubInbound(t, model.VLESS, 8443, "Germany",
		subClient("user@example.com", "sub-one"))

	// Email + Other, the shape the operator picked.
	s := NewSubService(false, "-eo")
	if got := s.genRemark(inbound, "user@example.com", ""); got != "user@example.com-Germany" {
		t.Errorf("remark = %q, want user@example.com-Germany", got)
	}

	// The per-protocol extra still wins the slot: it is more specific than the
	// inbound's name.
	if got := s.genRemark(inbound, "user@example.com", "external-1"); got != "user@example.com-external-1" {
		t.Errorf("remark = %q, want user@example.com-external-1", got)
	}

	// A model that already names the inbound does not name it twice.
	withInbound := NewSubService(false, "-ieo")
	if got := withInbound.genRemark(inbound, "user@example.com", ""); got != "Germany-user@example.com" {
		t.Errorf("remark = %q, want Germany-user@example.com", got)
	}
	withInboundAndOther := NewSubService(false, "-ieo")
	if got := withInboundAndOther.genRemark(inbound, "user@example.com", "external-1"); got != "Germany-user@example.com-external-1" {
		t.Errorf("remark = %q, want Germany-user@example.com-external-1", got)
	}
}

// A node-hosted membership is composed from the SNAPSHOT of the node's inbound,
// so it reads the remark the inbound carried at provisioning time. The Other
// slot still carries the name the operator gave it.
func TestFederationNodeRemarkCarriesTheInboundName(t *testing.T) {
	newSubTestDB(t)
	inbound := seedSubInbound(t, model.VLESS, 8444, "Germany",
		subClient("node@example.com", "sub-node"))
	seedTraffic(t, inbound.Id, "node@example.com", 0, 0, 10*gb, time.Now().Add(30*24*time.Hour).UnixMilli())

	// forResponse is how the router serves a subscriber, so it is how the scope's
	// name registry (and therefore the deduplication contract) is available.
	s := NewSubService(false, "-eo").forResponse()
	if got := s.genRemark(inbound, "node@example.com", ""); got != "node@example.com-Germany" {
		t.Errorf("remark = %q, want node@example.com-Germany", got)
	}
}
