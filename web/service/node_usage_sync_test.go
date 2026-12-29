package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	xray "github.com/mhsanaei/3x-ui/v2/xray"
)

// resetNodeOnline clears the package-level liveness sets between tests.
func resetNodeOnline(t *testing.T) {
	t.Helper()
	nodeOnlineMu.Lock()
	nodeOnlineLast = map[string]int64{}
	nodeOnlinePairLast = map[string]int64{}
	nodeOnlineMu.Unlock()
}

// The bug: SyncNodeUsageToHub wrote each remote inbound's counters onto the
// one account-wide client_traffics row as it walked the node's inbounds, so an
// account hosted on several inbounds ended the sync with the LAST inbound's
// numbers — 0/0 when the last one was idle. The hub showed a customer's
// usage as zero while the node (and the account's own traffic) moved, and the
// two panels did not match. This fails on the old code, which left the row at
// 0/0 (the last inbound's values).
func TestSyncNodeUsageAggregatesAcrossInbounds(t *testing.T) {
	resetNodeOnline(t)
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	for _, inbound := range []int{6, 7} {
		if err := db.Create(&model.NodeAccount{
			NodeId: node.Id, RemoteInboundId: inbound, Email: "multi@example.com",
			SubId: fmt.Sprintf("s-%d", inbound), CreatedAt: int64(inbound),
		}).Error; err != nil {
			t.Fatalf("create ownership row: %v", err)
		}
	}
	// The row the provision left behind: zeroed, one per email.
	if err := db.Create(&xray.ClientTraffic{InboundId: 0, Email: "multi@example.com"}).Error; err != nil {
		t.Fatalf("create traffic row: %v", err)
	}

	now := time.Now().UnixMilli()
	stubRemoteClients = func(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
		switch inboundId {
		case 6:
			// The busy inbound.
			return []NodeClientInfo{{Email: "multi@example.com", Enable: true, Uplink: 1000, Downlink: 2500, LastOnline: now, TotalGB: 10 << 30}}, nil
		case 7:
			// An idle inbound that also carries the same account: its zeros
			// must not overwrite the busy inbound's counters.
			return []NodeClientInfo{{Email: "multi@example.com", Enable: true, Uplink: 0, Downlink: 0, LastOnline: 0, TotalGB: 10 << 30}}, nil
		}
		return nil, nil
	}
	defer func() { stubRemoteClients = nil }()

	if err := svc.SyncNodeUsageToHub(); err != nil {
		t.Fatalf("sync: %v", err)
	}

	var row xray.ClientTraffic
	if err := db.Where("email = ?", "multi@example.com").First(&row).Error; err != nil {
		t.Fatalf("read hub traffic row: %v", err)
	}
	if row.Up != 1000 || row.Down != 2500 {
		t.Fatalf("account traffic = %d/%d, want 1000/2500 (summed, not the last inbound's 0/0)", row.Up, row.Down)
	}
	if row.LastOnline != now {
		t.Errorf("lastOnline = %d, want the node's own stamp %d (not the sync clock)", row.LastOnline, now)
	}

	// The ownership rows keep the per-inbound split the account card renders.
	var in6, in7 model.NodeAccount
	if err := db.Where("node_id = ? AND remote_inbound_id = 6", node.Id).First(&in6).Error; err != nil {
		t.Fatalf("inbound 6 row: %v", err)
	}
	if err := db.Where("node_id = ? AND remote_inbound_id = 7", node.Id).First(&in7).Error; err != nil {
		t.Fatalf("inbound 7 row: %v", err)
	}
	if in6.Up != 1000 || in6.Down != 2500 {
		t.Errorf("inbound 6 row = %d/%d, want 1000/2500", in6.Up, in6.Down)
	}
	if in7.Up != 0 || in7.Down != 0 {
		t.Errorf("inbound 7 row = %d/%d, want 0/0", in7.Up, in7.Down)
	}

	// The hub's online list and membership expander must include the account
	// through the node's stamp, on the inbound that carried it.
	emails, pairs := nodeOnlineSnapshot()
	online, pairOnline := false, false
	for _, e := range emails {
		if e == "multi@example.com" {
			online = true
		}
	}
	for _, p := range pairs {
		if p == fmt.Sprintf("node:%d:6:multi@example.com", node.Id) {
			pairOnline = true
		}
	}
	if !online {
		t.Errorf("hub online list missing the node-hosted account: %v", emails)
	}
	if !pairOnline {
		t.Errorf("hub online memberships missing node:%d:6:multi@example.com: %v", node.Id, pairs)
	}
}

// A poll must not resurrect an account the node has not seen for longer than
// the online window, and must never treat a zero stamp as "connected".
func TestRecordNodeOnlineIgnoresStaleAndZero(t *testing.T) {
	resetNodeOnline(t)
	recordNodeOnline(3, "old@example.com", 6, time.Now().Add(-10*time.Minute).UnixMilli())
	recordNodeOnline(3, "never@example.com", 6, 0)
	recordNodeOnline(3, "fresh@example.com", 7, time.Now().UnixMilli())

	emails, pairs := nodeOnlineSnapshot()
	for _, e := range emails {
		if e == "old@example.com" || e == "never@example.com" {
			t.Errorf("stale/zero stamp leaked into the online list: %v", emails)
		}
	}
	fresh := false
	for _, e := range emails {
		if e == "fresh@example.com" {
			fresh = true
		}
	}
	if !fresh {
		t.Errorf("fresh stamp missing from the online list: %v", emails)
	}
	pairOK := false
	for _, p := range pairs {
		if p == "node:3:7:fresh@example.com" {
			pairOK = true
		}
	}
	if !pairOK {
		t.Errorf("fresh membership pair missing: %v", pairs)
	}
}
