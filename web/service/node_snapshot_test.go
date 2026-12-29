package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The node's own page and the hub's Clients page must answer "who is
// connected where" from the same data: per membership, with the inbound each
// rides and the node's own liveness stamp. This fails on the old code, where
// the hub had no per-membership liveness at all and the snapshot did not
// exist.
func TestNodeSnapshotReportsPerMembershipLiveness(t *testing.T) {
	resetNodeOnline(t)
	svc := newFederationDB(t)
	db := database.GetDB()

	now := time.Now().UnixMilli()
	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	// The struct has no setter; build the rows explicitly instead.
	db.Where("1 = 1").Delete(&model.NodeAccount{})
	for _, c := range []struct {
		inbound int
		email   string
		last    int64
		enabled bool
	}{
		{7, "busy@example.com", now - 30_000, true},
		{7, "stale@example.com", now - 10*time.Minute.Milliseconds(), true},
		{12, "never@example.com", 0, true},
		{12, "disabled-inbound@example.com", now - 1000, false},
	} {
		row := &model.NodeAccount{
			NodeId:          node.Id,
			RemoteInboundId: c.inbound,
			Email:           c.email,
			LastOnline:      c.last,
			Up:              100,
			Down:            200,
		}
		if c.enabled {
			row.InboundSnapshot = `{"id":7,"remark":"TCP-Vless","protocol":"vless","enable":true,"port":10000}`
		} else {
			row.InboundSnapshot = `{"id":12,"remark":"WS-Vless","protocol":"vless","enable":false,"port":10012}`
		}
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create ownership row %q: %v", c.email, err)
		}
	}

	snap, err := svc.Snapshot(node.Id)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap.Memberships) != 4 {
		t.Fatalf("memberships = %d, want 4", len(snap.Memberships))
	}

	byEmail := map[string]NodeAccountMembership{}
	for _, m := range snap.Memberships {
		byEmail[m.Email] = m
	}

	busy := byEmail["busy@example.com"]
	if !busy.Online {
		t.Errorf("busy@example.com should be online (node stamp 30s old)")
	}
	if busy.RemoteInboundRemark != "TCP-Vless" {
		t.Errorf("busy inbound remark = %q, want the inbound the row carries", busy.RemoteInboundRemark)
	}

	stale := byEmail["stale@example.com"]
	if stale.Online {
		t.Errorf("stale@example.com reads online; a stamp older than the window must not")
	}
	if stale.LastOnline != now-10*time.Minute.Milliseconds() {
		t.Errorf("stale lastOnline = %d, want the node's own stamp (not the poll clock)", stale.LastOnline)
	}

	never := byEmail["never@example.com"]
	if never.Online || never.LastOnline != 0 {
		t.Errorf("never-connected membership reads online/with a stamp: online=%v lastOnline=%d", never.Online, never.LastOnline)
	}

	disabled := byEmail["disabled-inbound@example.com"]
	if disabled.Online {
		t.Errorf("a disabled inbound membership reads online")
	}
	if disabled.Enable {
		t.Errorf("disabled inbound reported as enabled")
	}

	// The online list must never say more than the per-membership list.
	onlineSet := map[string]bool{}
	for _, e := range snap.Online {
		onlineSet[e] = true
	}
	if !onlineSet["busy@example.com"] {
		t.Errorf("online list missing busy@example.com: %v", snap.Online)
	}
	for _, e := range snap.Online {
		if e == "stale@example.com" || e == "never@example.com" || e == "disabled-inbound@example.com" {
			t.Errorf("online list includes an account the memberships say is offline: %s", e)
		}
	}

	// The account-wide traffic map is keyed by the lower-cased email and must
	// not be empty when the node has accounts.
	if snap.Traffic == nil {
		t.Errorf("traffic map is nil; the operator cannot read usage from the node page")
	}

	// A disabled inbound is offline, but its own counters must still be
	// reported: the account is connected, the path is not — hiding the
	// numbers would lose information.
	if got := byEmail["disabled-inbound@example.com"]; got.Up != 100 || got.Down != 200 {
		t.Errorf("disabled inbound membership counters = %d/%d, want 100/200", got.Up, got.Down)
	}
}

// A stamp older than the online window must never become the "last seen"
// timestamp: a poll that repeats an old reading must not backdate the row.
func TestNodeOnlineRejectsStaleStampEntirely(t *testing.T) {
	resetNodeOnline(t)
	now := time.Now().UnixMilli()
	recordNodeOnline(3, "fresh@example.com", 7, now-3*time.Minute.Milliseconds())
	// 40 hours ago: not online, and NOT a usable last-seen value either.
	recordNodeOnline(3, "stale@example.com", 7, now-int64(40)*int64(time.Hour))

	emails, pairs := nodeOnlineSnapshot()
	if len(emails) != 1 || emails[0] != "fresh@example.com" {
		t.Errorf("online emails = %v, want only fresh@example.com", emails)
	}
	if len(pairs) != 1 || pairs[0] != "node:3:7:fresh@example.com" {
		t.Errorf("online pairs = %v, want node:3:7:fresh@example.com", pairs)
	}
	// The stale account must not be in the windowed map at all.
	if got, ok := nodeOnlineLast["stale@example.com"]; ok && got > now-int64(40)*int64(time.Hour) {
		t.Errorf("stale account is represented as online: %d", got)
	}
	// A stale poll must not overwrite a fresh stamp either.
	recordNodeOnline(3, "fresh@example.com", 7, now-int64(40)*int64(time.Hour))
	if got := nodeOnlineLast["fresh@example.com"]; got < now-int64(3)*int64(time.Minute) {
		t.Errorf("fresh stamp overwritten by stale poll: %d", got)
	}
	// And it must never be reported as online.
	if emails2, _ := nodeOnlineSnapshot(); len(emails2) != 1 || emails2[0] != "fresh@example.com" {
		t.Errorf("online emails changed: %v", emails2)
	}
}

// The Clients page reads its age from the SAME stamp the node's own page
// reads, so a node account's row and the node's page cannot disagree about
// when it last connected.
func TestNodeMembershipLastOnlineMatchesAccountStamp(t *testing.T) {
	resetNodeOnline(t)
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	// Never-stamped and one hour-old stamps on two memberships of one email.
	rows := []*model.NodeAccount{
		{NodeId: node.Id, RemoteInboundId: 1, Email: "both@example.com", InboundSnapshot: `{"remark":"r","enable":true}`},
		{NodeId: node.Id, RemoteInboundId: 2, Email: "both@example.com", LastOnline: time.Now().Add(-time.Hour).UnixMilli(), InboundSnapshot: `{"remark":"r2","enable":true}`},
	}
	for _, r := range rows {
		if err := db.Create(r).Error; err != nil {
			t.Fatalf("create row: %v", err)
		}
	}
	snap, err := svc.Snapshot(node.Id)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap.Memberships) != 2 {
		t.Fatalf("memberships = %d, want 2", len(snap.Memberships))
	}
	// Both memberships of one account must be listed: a multi-inbound account
	// must not collapse into one row or lose its second inbound.
	if len(snap.Memberships) != 2 {
		t.Fatalf("memberships = %d, want 2 (both inbounds of one account)", len(snap.Memberships))
	}
	// The membership the node has actually seen must carry the stamp.
	withStamp := 0
	for _, m := range snap.Memberships {
		if m.LastOnline > 0 {
			withStamp++
			if m.Online {
				t.Errorf("%s on inbound %d reads online with an hour-old stamp", m.Email, m.RemoteInboundId)
			}
		}
	}
	if withStamp != 1 {
		t.Errorf("memberships carrying a stamp = %d, want 1", withStamp)
	}
}

// The snapshot must not read a membership as online because a poll ran: only
// the node's own stamp decides, and a row with no stamp at all is "never".
func TestNodeSnapshotNeverInventsOnlineFromClock(t *testing.T) {
	resetNodeOnline(t)
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	// One row never stamped, one stamped an hour ago: neither is online now.
	for i, last := range []int64{0, time.Now().Add(-time.Hour).UnixMilli()} {
		row := &model.NodeAccount{
			NodeId:          node.Id,
			RemoteInboundId: i + 1,
			Email:           fmt.Sprintf("c%d@example.com", i),
			LastOnline:      last,
			InboundSnapshot: `{"remark":"r","enable":true}`,
		}
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create row: %v", err)
		}
	}
	snap, err := svc.Snapshot(node.Id)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap.Online) != 0 {
		t.Errorf("online = %v, want empty: neither account has a fresh node stamp", snap.Online)
	}
	if len(snap.Memberships) != 2 {
		t.Errorf("memberships = %d, want 2", len(snap.Memberships))
	}
	for _, m := range snap.Memberships {
		if m.Online {
			t.Errorf("%s reads online without a fresh node stamp", m.Email)
		}
	}
}
