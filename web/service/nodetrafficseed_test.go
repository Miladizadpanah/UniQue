package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// v2.9.3: provisioning an EXISTING, already-metered account onto a node must
// carry its consumption with it — never reset it, never halve it, never
// invent a split. The old seed wrote Up=Used/2, Down=Used/2 over whatever
// row existed, so a customer who had consumed 12 GB (say 2 up / 10 down)
// re-provisioned onto a node arrived as 6/6 there, and the hub's next usage
// pull folded the invented split back into the canonical row.

func TestUsedSplitPrefersMeasuredSplit(t *testing.T) {
	up, down := NodeClientCreate{UsedBytes: 12_000, UsedUp: 2_000, UsedDown: 10_000}.UsedSplit()
	if up != 2_000 || down != 10_000 {
		t.Fatalf("split = %d/%d, want the measured 2000/10000", up, down)
	}
	// A download-only account legitimately has UsedUp == 0: that is still a
	// split, not an absence of one.
	up, down = NodeClientCreate{UsedBytes: 10_000, UsedDown: 10_000}.UsedSplit()
	if up != 0 || down != 10_000 {
		t.Fatalf("download-only split = %d/%d, want 0/10000", up, down)
	}
}

func TestUsedSplitFallsBackToLegacyHalving(t *testing.T) {
	up, down := NodeClientCreate{UsedBytes: 12_000}.UsedSplit()
	if up != 6_000 || down != 6_000 {
		t.Fatalf("legacy seed = %d/%d, want halved 6000/6000 (pre-split hub)", up, down)
	}
	up, down = NodeClientCreate{}.UsedSplit()
	if up != 0 || down != 0 {
		t.Fatalf("empty seed = %d/%d, want 0/0", up, down)
	}
}

// The headline case: a 12 GB customer lands on a node whose row (if any)
// already stands higher in one direction. Each counter may only rise.
func TestSeedRaisesOnly(t *testing.T) {
	newAccountsDB(t)
	db := database.GetDB()
	const email = "heavy@example.com"
	seed := xray.ClientTraffic{Email: email, Up: 2_000, Down: 10_000, Enable: true}

	// Fresh destination: the seed creates the membership's row verbatim.
	seedNodeClientTraffic(db, email, seed, 42)
	var ct xray.ClientTraffic
	db.Where("LOWER(TRIM(email)) = ? AND inbound_id = ?", email, 42).First(&ct)
	if ct.Up != 2_000 || ct.Down != 10_000 || ct.AllTime != 12_000 || ct.InboundId != 42 {
		t.Fatalf("fresh seed = %+v, want up=2000 down=10000 allTime=12000 inbound=42", ct)
	}

	// Node time passed and its own counter is now 11 GB down: re-seeding
	// the hub's older 10 GB must not lower it.
	ct.Down = 11_000
	db.Save(&ct)
	seedNodeClientTraffic(db, email, seed, 42)
	db.Where("LOWER(TRIM(email)) = ? AND inbound_id = ?", email, 42).First(&ct)
	if ct.Down != 11_000 {
		t.Fatalf("re-seed lowered down to %d, want 11000 standing", ct.Down)
	}
	if ct.AllTime != 13_000 {
		t.Fatalf("allTime = %d after raise-only seed, want up+down = 13000", ct.AllTime)
	}

	// A re-provision with BIGGER hub counters raises each side to the hub's
	// reading, without granting the customer free quota in an unmeasured
	// direction: up 2000->5000 (hub), down stays at the node's 11000.
	seedNodeClientTraffic(db, email, xray.ClientTraffic{Email: email, Up: 5_000, Down: 9_000, Enable: true}, 42)
	db.Where("LOWER(TRIM(email)) = ? AND inbound_id = ?", email, 42).First(&ct)
	if ct.Up != 5_000 || ct.Down != 11_000 {
		t.Fatalf("second seed = up %d down %d, want 5000/11000", ct.Up, ct.Down)
	}
}

// client_traffics holds ONE row per email (email is unique panel-wide;
// InboundId is merely the account's home inbound). A seed arriving for a
// SECOND membership must therefore raise that same account row — never
// create a sibling (the unique index would refuse) and never lower either
// counter. This replaces the earlier per-inbound-row premise, which the
// schema cannot represent.
func TestSeedAppliesToTheSingleAccountRow(t *testing.T) {
	newAccountsDB(t)
	db := database.GetDB()
	const email = "twice@example.com"
	if err := db.Create(&xray.ClientTraffic{Email: email, InboundId: 7, Up: 100, Down: 100, AllTime: 200, Enable: true}).Error; err != nil {
		t.Fatalf("create home row: %v", err)
	}

	// A seed for membership 8 (download-heavy): down rises to the hub's
	// reading, up keeps the node's larger figure, still one row.
	seedNodeClientTraffic(db, email, xray.ClientTraffic{Email: email, Up: 0, Down: 50_000, Enable: true}, 8)

	var rows []xray.ClientTraffic
	db.Where("LOWER(TRIM(email)) = ?", email).Find(&rows)
	if len(rows) != 1 {
		t.Fatalf("seed left %d rows for one account, want exactly 1", len(rows))
	}
	ct := rows[0]
	if ct.Up != 100 || ct.Down != 50_000 {
		t.Fatalf("account row after cross-membership seed = up %d down %d, want 100/50000 (raise-only per direction)", ct.Up, ct.Down)
	}
	if ct.InboundId != 7 {
		t.Fatalf("home inbound changed to %d by another membership's seed, want 7", ct.InboundId)
	}
}
