package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// vanishedInboundSnapshot is what the hub's ownership row remembers about the
// node inbound it was written against: the port, protocol and tag, as the node
// last reported them.
func vanishedInboundSnapshot(id, port int, protocol model.Protocol) string {
	blob, err := json.Marshal(&model.Inbound{
		Id:       id,
		Port:     port,
		Protocol: protocol,
		Tag:      fmt.Sprintf("inbound-%d", port),
		Enable:   true,
	})
	if err != nil {
		return "{}"
	}
	return string(blob)
}

// syncNodeService is one paired node and one ownership row naming a remote
// inbound, with the node's answer to a create about that inbound stubbed.
func syncNodeService(t *testing.T, remoteInboundId, port int, protocol model.Protocol, email string) (*NodeService, *model.Node) {
	t.Helper()
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{
		Name:            "NL",
		BaseUrl:         "https://node.example.com:2053/subs/",
		Token:           "tok",
		PairingApproved: true,
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	row := &model.NodeAccount{
		NodeId:          node.Id,
		RemoteInboundId: remoteInboundId,
		Email:           email,
		SubId:           "s1",
		ClientId:        "old-cred",
		InboundSnapshot: vanishedInboundSnapshot(remoteInboundId, port, protocol),
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("create node account: %v", err)
	}
	t.Cleanup(func() {
		stubRemoteCreateClient = nil
		stubRemoteInbounds = nil
		stubRemoteClients = nil
	})
	return svc, node
}

// The bug this file exists for: editing a client whose node inbound had been
// deleted on the node failed with "node NL: ... (inbound not found: 45)" on
// EVERY save, forever — the local account was already written and the error was
// about an inbound that no longer exists. A row naming an inbound the node does
// not have describes an account that cannot be on it, so the row is dropped and
// the save finishes.
func TestSyncNodeMembershipsDropsRowForInboundTheNodeNoLongerHas(t *testing.T) {
	svc, node := syncNodeService(t, 45, 55947, model.Trojan, "stuck@example.com")

	stubRemoteCreateClient = func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
		if req.InboundId == 45 {
			// The wording the node API hands back, wrapped the way the hub
			// shows it: the round trip returns the node's own message.
			return nil, errors.New("Something went wrong (inbound not found: 45))")
		}
		return &NodeClientResult{
			Client:  model.Client{ID: "new-cred", Email: req.Email},
			Inbound: model.Inbound{Id: req.InboundId},
		}, nil
	}
	// The node has other inbounds, but nothing on port 55947 any more.
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return []model.Inbound{
			{Id: 46, Port: 50937, Protocol: model.Trojan, Tag: "inbound-50937", Enable: true},
		}, nil
	}

	err := svc.SyncNodeMemberships("stuck@example.com", "s1", 0, 0, true,
		[]NodeMembershipRef{{NodeId: node.Id, RemoteInboundId: 45}})
	if err != nil {
		t.Fatalf("SyncNodeMemberships = %v, want nil: the stale row is repaired and the save finishes", err)
	}

	var rows []model.NodeAccount
	if err := database.GetDB().Find(&rows).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("ownership rows left: %+v, want the row for the vanished inbound dropped", rows)
	}
}

// The other half: the inbound is still served on the same port under a new id,
// which is what a node whose database was rebuilt or re-paired looks like (its
// rows are numbered from 1 again, so every stored id is stale at once). The
// customer keeps the service and the hub does not forget a live account.
func TestSyncNodeMembershipsRemapsRowToTheReCreatedInbound(t *testing.T) {
	svc, node := syncNodeService(t, 45, 55947, model.Trojan, "kept@example.com")

	var provisioned []int
	stubRemoteCreateClient = func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
		if req.InboundId == 45 {
			return nil, errors.New("inbound not found: 45")
		}
		provisioned = append(provisioned, req.InboundId)
		return &NodeClientResult{
			Client:  model.Client{ID: "new-cred", Email: req.Email},
			Inbound: model.Inbound{Id: req.InboundId},
		}, nil
	}
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return []model.Inbound{
			{Id: 60, Port: 55947, Protocol: model.Trojan, Tag: "inbound-55947", Enable: true},
		}, nil
	}
	// The re-created inbound is empty: the adopt-first check finds nobody, so
	// the repair restores the account by provisioning (its historical job).
	stubRemoteClients = func(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
		return nil, nil
	}

	err := svc.SyncNodeMemberships("kept@example.com", "s1", 1024, 0, true,
		[]NodeMembershipRef{{NodeId: node.Id, RemoteInboundId: 45}})
	if err != nil {
		t.Fatalf("SyncNodeMemberships = %v, want nil", err)
	}
	if len(provisioned) != 1 || provisioned[0] != 60 {
		t.Fatalf("provisioned on %v, want [60]: the account must land on the re-created inbound", provisioned)
	}

	var row model.NodeAccount
	if err := database.GetDB().Where("email = ?", "kept@example.com").First(&row).Error; err != nil {
		t.Fatalf("the ownership row was dropped instead of remapped: %v", err)
	}
	if row.RemoteInboundId != 60 {
		t.Errorf("remote_inbound_id = %d, want 60", row.RemoteInboundId)
	}
	if row.ClientId != "new-cred" {
		t.Errorf("client_id = %q, want the re-provisioned credential", row.ClientId)
	}
	if row.TotalGB != 1024 {
		t.Errorf("total_gb = %d, want the plan this sync carried", row.TotalGB)
	}
}

// A failure that is NOT about a missing inbound still fails the save and keeps
// the row: dropping it would orphan an account that is fine on the node.
func TestSyncNodeMembershipsStillFailsWhenTheNodeMerelyRefuses(t *testing.T) {
	svc, node := syncNodeService(t, 45, 55947, model.Trojan, "refused@example.com")

	stubRemoteCreateClient = func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
		return nil, errors.New("node unreachable")
	}
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return []model.Inbound{
			{Id: 46, Port: 50937, Protocol: model.Trojan, Tag: "inbound-50937", Enable: true},
		}, nil
	}

	err := svc.SyncNodeMemberships("refused@example.com", "s1", 0, 0, true,
		[]NodeMembershipRef{{NodeId: node.Id, RemoteInboundId: 45}})
	if err == nil {
		t.Fatal("SyncNodeMemberships = nil, want the node's failure reported")
	}

	var row model.NodeAccount
	if err := database.GetDB().Where("email = ?", "refused@example.com").First(&row).Error; err != nil {
		t.Fatalf("the ownership row was dropped on a transient failure; the account would be orphaned: %v", err)
	}
	if row.RemoteInboundId != 45 {
		t.Errorf("remote_inbound_id = %d, want 45", row.RemoteInboundId)
	}
}

// A node whose inbound list cannot be read is not a vanished inbound either:
// the sync fails loudly and the row is kept for a retry, because an
// unreachable node may well still be serving the account.
func TestSyncNodeMembershipsKeepsTheRowWhenTheNodeInboundListCannotBeRead(t *testing.T) {
	svc, node := syncNodeService(t, 45, 55947, model.Trojan, "unreadable@example.com")

	stubRemoteCreateClient = func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
		return nil, errors.New("inbound not found: 45")
	}
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return nil, errors.New("dial tcp: connection refused")
	}

	err := svc.SyncNodeMemberships("unreadable@example.com", "s1", 0, 0, true,
		[]NodeMembershipRef{{NodeId: node.Id, RemoteInboundId: 45}})
	if err == nil {
		t.Fatal("SyncNodeMemberships = nil, want a loud failure for an unreadable node")
	}

	var row model.NodeAccount
	if err := database.GetDB().Where("email = ?", "unreadable@example.com").First(&row).Error; err != nil {
		t.Fatalf("the ownership row was dropped while the node was unreachable: %v", err)
	}
}

// ---------------------------------------------------------------------------
// First-attachment membership linking: ticking a node inbound adopts the
// client the destination ALREADY has there, and provisions one (with the
// hub's plan and measured-usage seed) when it has none. Provisioning is the
// explicit tick's own act, never a side effect of an ordinary edit — an
// existing membership stays UpdateOnly (see the repair tests above).
// ---------------------------------------------------------------------------

func nodeOnlyService(t *testing.T) (*NodeService, *model.Node) {
	t.Helper()
	svc := newFederationDB(t)
	db := database.GetDB()
	node := &model.Node{
		Name:            "NL",
		BaseUrl:         "https://node.example.com:2053/subs/",
		Token:           "tok",
		PairingApproved: true,
	}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	t.Cleanup(func() {
		stubRemoteCreateClient = nil
		stubRemoteInbounds = nil
		stubRemoteClients = nil
	})
	return svc, node
}

func TestSyncNodeMembershipsAdoptsExistingClientAndRaisesUsage(t *testing.T) {
	svc, node := nodeOnlyService(t)

	// The customer already burned 100/200 on the hub. Adopting the
	// destination's client must raise its counters to that figure — the
	// adopted client otherwise sits at 0 on the destination while the hub
	// shows the real consumption.
	if err := database.GetDB().Create(&xray.ClientTraffic{
		Email: "linked@example.com", Up: 100, Down: 200, AllTime: 300, Enable: true,
	}).Error; err != nil {
		t.Fatalf("seed hub traffic row: %v", err)
	}

	var gotReq *NodeClientCreate
	createCalls := 0
	stubRemoteCreateClient = func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
		createCalls++
		cp := req
		gotReq = &cp
		return &NodeClientResult{Client: model.Client{ID: "minted", Email: req.Email}, Inbound: model.Inbound{Id: req.InboundId}}, nil
	}
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return []model.Inbound{{Id: 60, Port: 8443, Protocol: model.VLESS, Tag: "inbound-8443", Enable: true}}, nil
	}
	// The client already lives on the destination inbound, with the
	// destination's own credential and plan.
	stubRemoteClients = func(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
		return []NodeClientInfo{{Email: "linked@example.com", ID: "dest-cred", Enable: true, TotalGB: 2048, ExpiryTime: 1700000000000}}, nil
	}

	err := svc.SyncNodeMemberships("linked@example.com", "s1", 1024, 0, true,
		[]NodeMembershipRef{{NodeId: node.Id, RemoteInboundId: 60}})
	if err != nil {
		t.Fatalf("SyncNodeMemberships = %v, want nil (adopt the existing client)", err)
	}
	// Exactly one node write: the raise-only seed re-send. It must be an
	// UpdateOnly carrying the DESTINATION's own limits (2048 / its expiry),
	// so adopting cannot re-plan the account it links — only its counters move.
	if createCalls != 1 || gotReq == nil {
		t.Fatalf("RemoteCreateClient calls = %d, want exactly 1 seed raise", createCalls)
	}
	if !gotReq.UpdateOnly {
		t.Error("seed raise is not UpdateOnly: adopting must never mint on the destination")
	}
	if gotReq.UsedUp != 100 || gotReq.UsedDown != 200 || gotReq.UsedBytes != 300 {
		t.Errorf("seed = up %d down %d bytes %d, want the hub's 100/200/300", gotReq.UsedUp, gotReq.UsedDown, gotReq.UsedBytes)
	}
	if gotReq.TotalGb != 2048 || gotReq.ExpiryTime != 1700000000000 {
		t.Errorf("raise limits = total %d expiry %d, want the destination client's own 2048/1700000000000", gotReq.TotalGb, gotReq.ExpiryTime)
	}

	var row model.NodeAccount
	if err := database.GetDB().Where("email = ?", "linked@example.com").First(&row).Error; err != nil {
		t.Fatalf("no ownership row adopted: %v", err)
	}
	if row.RemoteInboundId != 60 || row.ClientId != "dest-cred" {
		t.Fatalf("adopted row = inbound %d cred %q, want 60/dest-cred (the destination's own client)", row.RemoteInboundId, row.ClientId)
	}
}

func TestSyncNodeMembershipsProvisionsClientAbsentOnNode(t *testing.T) {
	svc, node := nodeOnlyService(t)

	// The customer has already burned traffic on the hub. The provision must
	// carry it as the seed, or the destination's counters restart at zero
	// and the customer's quota silently refills.
	if err := database.GetDB().Create(&xray.ClientTraffic{
		Email: "absent@example.com", Up: 100, Down: 200, AllTime: 300, Enable: true,
	}).Error; err != nil {
		t.Fatalf("seed traffic row: %v", err)
	}

	var gotReq *NodeClientCreate
	stubRemoteCreateClient = func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
		cp := req
		gotReq = &cp
		return &NodeClientResult{
			Client:  model.Client{ID: "hub-cred", Email: req.Email, TotalGB: req.TotalGb},
			Inbound: model.Inbound{Id: req.InboundId, Port: 8443, Protocol: model.VLESS, Tag: "inbound-8443", Enable: true},
		}, nil
	}
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return []model.Inbound{{Id: 60, Port: 8443, Protocol: model.VLESS, Tag: "inbound-8443", Enable: true}}, nil
	}
	stubRemoteClients = func(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
		return nil, nil // the destination has no such client yet
	}

	err := svc.SyncNodeMemberships("absent@example.com", "s1", 1024, 0, true,
		[]NodeMembershipRef{{NodeId: node.Id, RemoteInboundId: 60}})
	if err != nil {
		t.Fatalf("SyncNodeMemberships = %v, want nil (provision the absent client on the explicit tick)", err)
	}
	if gotReq == nil {
		t.Fatal("RemoteCreateClient was not called: ticking the inbound must provision the client when the destination has none")
	}
	if gotReq.UpdateOnly {
		t.Error("provision request is UpdateOnly: that flag belongs to existing memberships and makes the destination refuse")
	}
	if gotReq.UsedUp != 100 || gotReq.UsedDown != 200 || gotReq.UsedBytes != 300 {
		t.Errorf("seed = up %d down %d bytes %d, want 100/200/300 (the hub's measured usage)", gotReq.UsedUp, gotReq.UsedDown, gotReq.UsedBytes)
	}
	if gotReq.Plan.SubId != "s1" {
		t.Errorf("plan subId = %q, want s1 (the hub's plan rides along so both sides hold the same account)", gotReq.Plan.SubId)
	}

	var row model.NodeAccount
	if err := database.GetDB().Where("email = ?", "absent@example.com").First(&row).Error; err != nil {
		t.Fatalf("no ownership row provisioned: %v", err)
	}
	if row.RemoteInboundId != 60 || row.ClientId != "hub-cred" || row.TotalGB != 1024 {
		t.Fatalf("provisioned row = inbound %d cred %q total %d, want 60/hub-cred/1024", row.RemoteInboundId, row.ClientId, row.TotalGB)
	}
}

func TestSyncNodeMembershipsUnmintableProtocolNamesTheManualFix(t *testing.T) {
	svc, node := nodeOnlyService(t)

	stubRemoteCreateClient = func(n *model.Node, req NodeClientCreate) (*NodeClientResult, error) {
		return nil, errors.New("protocol wireguard cannot be provisioned over the node api (no mintable credential)")
	}
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return []model.Inbound{{Id: 61, Port: 51820, Protocol: model.WireGuard, Tag: "inbound-51820", Enable: true}}, nil
	}
	stubRemoteClients = func(n *model.Node, inboundId int) ([]NodeClientInfo, error) {
		return nil, nil // the destination has no such client
	}

	err := svc.SyncNodeMemberships("manual@example.com", "s1", 1024, 0, true,
		[]NodeMembershipRef{{NodeId: node.Id, RemoteInboundId: 61}})
	if err == nil {
		t.Fatal("SyncNodeMemberships = nil, want a refusal for a protocol the node api cannot mint")
	}
	if !strings.Contains(err.Error(), "has no client") || !strings.Contains(err.Error(), "create the client on the node panel first") {
		t.Fatalf("error = %v, want it to name the missing client and the manual fix", err)
	}

	var rows []model.NodeAccount
	database.GetDB().Find(&rows)
	if len(rows) != 0 {
		t.Fatalf("ownership rows left: %+v, want none linked", rows)
	}
}

func TestNodeClientAbsentRecognisesUpdateOnlyRefusal(t *testing.T) {
	absent := errors.New("client x@example.com is not in the inbound's stored settings")
	if !nodeClientAbsent(absent) {
		t.Fatal("nodeClientAbsent = false for the UpdateOnly refusal wording")
	}
	if nodeClientAbsent(errors.New("inbound not found: 45")) {
		t.Fatal("a missing INBOUND must not read as a missing client (the repair path owns that case)")
	}
	if !nodeInboundMissing(absent) {
		t.Fatal("nodeInboundMissing must still recognise the absent-client wording for delete paths")
	}
}
