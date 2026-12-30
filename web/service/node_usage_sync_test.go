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

// The v3.2 bug, end to end: adding a node membership must never pull the hub's
// account-wide counters DOWN. The destination's counters for a freshly linked
// client start near zero, and the old absolute-set upsert wrote exactly that
// over the hub row — a customer who had burned gigabytes on the hub read as
// reset to zero the moment a node was ticked for them. The sweep is now
// monotonic per direction. The same pass must also leave UNLINKED clients on
// the fetched inbound alone: their hub rows were being overwritten with the
// destination's numbers ("some others reset") by a sync that only fetched
// their inbound because a different account was linked on it.
func TestSyncNodeUsageNeverLowersHubCountersAndSkipsUnlinkedClients(t *testing.T) {
	resetNodeOnline(t)
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	// Only keep@example.com is linked from the hub to inbound 6.
	if err := db.Create(&model.NodeAccount{
		NodeId: node.Id, RemoteInboundId: 6, Email: "keep@example.com", SubId: "s-keep",
	}).Error; err != nil {
		t.Fatalf("create ownership row: %v", err)
	}
	// The hub's lifetime counters, earned before the node was ever linked.
	if err := db.Create(&xray.ClientTraffic{InboundId: 0, Email: "keep@example.com", Up: 5000, Down: 7000, AllTime: 12000, Enable: true}).Error; err != nil {
		t.Fatalf("create hub traffic row: %v", err)
	}
	// A second customer on the same node inbound who is NOT linked from the
	// hub (no ownership row): the sweep fetches them in the inbound's client
	// list, and must not touch their hub row.
	if err := db.Create(&xray.ClientTraffic{InboundId: 0, Email: "other@example.com", Up: 9000, Down: 9000, AllTime: 18000, Enable: true}).Error; err != nil {
		t.Fatalf("create other hub traffic row: %v", err)
	}

	stubRemoteClients = func(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
		return []NodeClientInfo{
			{Email: "keep@example.com", Enable: true, Uplink: 100, Downlink: 200},
			{Email: "other@example.com", Enable: true, Uplink: 0, Downlink: 0},
		}, nil
	}
	defer func() { stubRemoteClients = nil }()

	if err := svc.SyncNodeUsageToHub(); err != nil {
		t.Fatalf("sync: %v", err)
	}

	var keep xray.ClientTraffic
	if err := db.Where("email = ?", "keep@example.com").First(&keep).Error; err != nil {
		t.Fatalf("read keep row: %v", err)
	}
	if keep.Up != 5000 || keep.Down != 7000 {
		t.Fatalf("hub counters after node sync = %d/%d, want 5000/7000 (a node sweep may raise, never lower)", keep.Up, keep.Down)
	}
	if keep.AllTime != 12000 {
		t.Fatalf("all_time = %d, want 12000 (lifetime record preserved)", keep.AllTime)
	}

	var other xray.ClientTraffic
	if err := db.Where("email = ?", "other@example.com").First(&other).Error; err != nil {
		t.Fatalf("read other row: %v", err)
	}
	if other.Up != 9000 || other.Down != 9000 {
		t.Fatalf("unlinked client's hub counters = %d/%d, want untouched 9000/9000", other.Up, other.Down)
	}
}

// The monotonic floor must not imprison an explicit operator reset: inside
// the reset window the node's post-reset counters are the truth and the hub
// converges to them.
func TestSyncNodeUsageHonoursAnExplicitResetWindow(t *testing.T) {
	resetNodeOnline(t)
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := db.Create(&model.NodeAccount{
		NodeId: node.Id, RemoteInboundId: 6, Email: "resetme@example.com", SubId: "s-reset",
	}).Error; err != nil {
		t.Fatalf("create ownership row: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: 0, Email: "resetme@example.com", Up: 5000, Down: 7000, Enable: true}).Error; err != nil {
		t.Fatalf("create hub traffic row: %v", err)
	}

	stubRemoteClients = func(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
		// The destination after its reset landed: counters restarted.
		return []NodeClientInfo{{Email: "resetme@example.com", Enable: true, Uplink: 100, Downlink: 200}}, nil
	}
	defer func() { stubRemoteClients = nil }()

	markNodeTrafficReset("resetme@example.com")
	if err := svc.SyncNodeUsageToHub(); err != nil {
		t.Fatalf("sync: %v", err)
	}

	var row xray.ClientTraffic
	if err := db.Where("email = ?", "resetme@example.com").First(&row).Error; err != nil {
		t.Fatalf("read hub traffic row: %v", err)
	}
	if row.Up != 100 || row.Down != 200 {
		t.Fatalf("hub counters inside the reset window = %d/%d, want the node's post-reset 100/200", row.Up, row.Down)
	}
}

// The mirror image of the pull: usage the hub measured on its OWN inbounds
// never reaches the node's counters by itself, so the destination showed
// "0 B" for a customer the hub showed hundreds of MB. The push must raise
// each diverged membership to the hub's totals (with the membership's own
// limits untouched), stay silent once converged, and stay out of an
// explicit-reset window instead of resurrecting the pre-reset counters.
func TestPushHubUsageToNodesMirrorsHubCounters(t *testing.T) {
	resetNodeOnline(t)
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true, PairingApproved: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := db.Create(&model.NodeAccount{
		NodeId: node.Id, RemoteInboundId: 60, Email: "mirrorpush@example.com", SubId: "s1",
		ClientId: "cred", TotalGB: 2048, ExpiryTime: 1700000000000, Up: 100, Down: 200,
	}).Error; err != nil {
		t.Fatalf("create ownership row: %v", err)
	}
	// What the hub measured across ALL of the customer's memberships.
	if err := db.Create(&xray.ClientTraffic{
		Email: "mirrorpush@example.com", Up: 500, Down: 600, AllTime: 1100, Enable: true,
	}).Error; err != nil {
		t.Fatalf("create hub traffic row: %v", err)
	}

	var calls []NodeClientCreate
	stubRemoteCreateClient = func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
		calls = append(calls, req)
		return &NodeClientResult{Client: model.Client{ID: "cred", Email: req.Email}, Inbound: model.Inbound{Id: req.InboundId}}, nil
	}
	defer func() { stubRemoteCreateClient = nil }()
	// The push verifies the destination actually raised its counters (an
	// older destination accepts the POST and ignores the seed); stub the
	// re-read to the mirrored figures so the test stays off the network.
	stubRemoteClients = func(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
		return []NodeClientInfo{{Email: "mirrorpush@example.com", Uplink: 500, Downlink: 600}}, nil
	}
	defer func() { stubRemoteClients = nil }()

	if err := svc.PushHubUsageToNodes(); err != nil {
		t.Fatalf("push: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("push calls = %d, want exactly 1 for the diverged membership", len(calls))
	}
	got := calls[0]
	if got.InboundId != 60 || got.Email != "mirrorpush@example.com" {
		t.Fatalf("push addressed inbound %d email %q, want 60/mirrorpush@example.com", got.InboundId, got.Email)
	}
	if got.UsedUp != 500 || got.UsedDown != 600 || got.UsedBytes != 1100 {
		t.Fatalf("push seed = up %d down %d bytes %d, want the hub's 500/600/1100", got.UsedUp, got.UsedDown, got.UsedBytes)
	}
	if !got.UpdateOnly {
		t.Error("push is not UpdateOnly: a membership the node no longer holds must refuse, not be re-minted by a background poll")
	}
	if got.TotalGb != 2048 || got.ExpiryTime != 1700000000000 || got.Enable != nil {
		t.Fatalf("push limits = total %d expiry %d enable %v, want the membership's own 2048/1700000000000/nil (raise counters only)", got.TotalGb, got.ExpiryTime, got.Enable)
	}

	// Converged: the ownership row now stands at the hub's figures (the pull
	// wrote them there), so the next poll pushes nothing.
	if err := db.Model(&model.NodeAccount{}).Where("email = ?", "mirrorpush@example.com").
		Updates(map[string]any{"up": 500, "down": 600}).Error; err != nil {
		t.Fatalf("converge ownership row: %v", err)
	}
	calls = nil
	if err := svc.PushHubUsageToNodes(); err != nil {
		t.Fatalf("push converged: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("push calls after convergence = %d, want 0", len(calls))
	}

	// Reset window: the hub and the node were just zeroed by an explicit
	// reset and are converging from below; the push must not resurrect the
	// pre-reset hub figures onto the node.
	if err := db.Model(&model.NodeAccount{}).Where("email = ?", "mirrorpush@example.com").
		Updates(map[string]any{"up": 100, "down": 200}).Error; err != nil {
		t.Fatalf("rewind ownership row: %v", err)
	}
	markNodeTrafficReset("mirrorpush@example.com")
	calls = nil
	if err := svc.PushHubUsageToNodes(); err != nil {
		t.Fatalf("push in reset window: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("push calls inside the reset window = %d, want 0", len(calls))
	}
}
