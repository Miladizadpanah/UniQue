package service

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func jsonMarshalForTest(v any) ([]byte, error) { return json.Marshal(v) }

func jsonUnmarshalForTest(b []byte, v any) error { return json.Unmarshal(b, v) }

// A client whose NODE INBOUND was deleted could never be deleted from the hub:
// the node answered "inbound not found", the service counted that as a failed
// delete, kept the ownership row and reported the node — forever. The operator
// saw "Some inbounds still hold this client: NL, NL, NL" on a panel where no
// such account existed on any inbound.
func TestDeleteNodeMembershipsDropsRowsForInboundsTheNodeNoLongerHas(t *testing.T) {
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok"}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	// Two ownership rows: one for an inbound the node still has, one for an
	// inbound it does not. The node API is stubbed below.
	live := &model.NodeAccount{NodeId: node.Id, RemoteInboundId: 6, Email: "stuck@example.com", SubId: "s1"}
	gone := &model.NodeAccount{NodeId: node.Id, RemoteInboundId: 20, Email: "stuck@example.com", SubId: "s1"}
	for _, row := range []*model.NodeAccount{live, gone} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create node account %d: %v", row.RemoteInboundId, err)
		}
	}

	// The node's answer: the account is on inbound 6 (deleted happily) and
	// inbound 20 no longer exists at all.
	stubRemoteDeleteClient = func(n *model.Node, inboundId int, email string) error {
		if inboundId == 20 {
			return errors.New("inbound not found: 20")
		}
		return nil
	}
	defer func() { stubRemoteDeleteClient = nil }()

	failed := svc.DeleteNodeMembershipsForEmail("stuck@example.com")
	if len(failed) != 0 {
		t.Fatalf("failed = %v, want none: a row for an inbound the node does not have is not a failure", failed)
	}

	var rows []model.NodeAccount
	if err := db.Find(&rows).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("ownership rows left: %+v, want both dropped", rows)
	}
}

// The other half of the contract: a delete that genuinely FAILED — the node is
// unreachable, or it refused — still keeps the row so the account can be retried
// rather than orphaned on the node.
func TestDeleteNodeMembershipsKeepsRowsWhenTheDeleteGenuinelyFails(t *testing.T) {
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok"}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	row := &model.NodeAccount{NodeId: node.Id, RemoteInboundId: 6, Email: "kept@example.com", SubId: "s1"}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("create node account: %v", err)
	}

	stubRemoteDeleteClient = func(n *model.Node, inboundId int, email string) error {
		return errors.New("node unreachable")
	}
	defer func() { stubRemoteDeleteClient = nil }()

	failed := svc.DeleteNodeMembershipsForEmail("kept@example.com")
	if len(failed) != 1 || failed[0] != "NL" {
		t.Fatalf("failed = %v, want [NL]", failed)
	}
	var kept model.NodeAccount
	if err := db.Where("email = ?", "kept@example.com").First(&kept).Error; err != nil {
		t.Fatalf("the ownership row was dropped on a transient failure; the account would be orphaned: %v", err)
	}
}

// The node now reports its own xray API port, and the hub learns it during the
// poll it already makes — so the write path stops answering "node has no xray
// api configured (read-only)" on a node that is perfectly writable.
func TestNodeStatusCarriesTheApiPortTheHubNeeds(t *testing.T) {
	st := &model.NodeStatus{XrayState: "running", XrayApiPort: 62790}
	blob, err := jsonMarshalForTest(st)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back model.NodeStatus
	if err := jsonUnmarshalForTest(blob, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.XrayApiPort != 62790 {
		t.Errorf("xrayApiPort = %d, want 62790: without it the hub cannot dial the node's write path", back.XrayApiPort)
	}
	if !nodeHasRemoteApi(&model.Node{XrayApiPort: back.XrayApiPort}) {
		t.Error("a node that reports an API port still reads as read-only")
	}
}
