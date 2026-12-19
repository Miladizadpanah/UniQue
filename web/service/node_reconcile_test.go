package service

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The hub's ownership rows must tell the truth about where the node serves an
// account. The node here reports: still on inbound 6 (untouched), moved to
// inbound 7 (repointed), gone entirely (row dropped). Before the reconcile,
// the hub's node-accounts page kept advertising "deleted there, still listed
// here" forever.
func TestReconcileNodeAccountsWithRemote(t *testing.T) {
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	rows := []*model.NodeAccount{
		{NodeId: node.Id, RemoteInboundId: 6, Email: "ok@example.com", SubId: "s1"},
		{NodeId: node.Id, RemoteInboundId: 6, Email: "moved@example.com", SubId: "s2"},
		{NodeId: node.Id, RemoteInboundId: 6, Email: "gone@example.com", SubId: "s3"},
		// A provisioning stack: three rows for one membership, left by
		// provisions that landed on different inbounds over time. The oldest
		// carries the subscription id the customer already holds.
		{NodeId: node.Id, RemoteInboundId: 15, Email: "stacked@example.com", SubId: "s-old", CreatedAt: 1000, InboundSnapshot: `{"id":15}`},
		{NodeId: node.Id, RemoteInboundId: 15, Email: "stacked@example.com", SubId: "s-mid", CreatedAt: 2000, InboundSnapshot: `{"id":15}`},
		{NodeId: node.Id, RemoteInboundId: 15, Email: "stacked@example.com", SubId: "s-new", CreatedAt: 3000, InboundSnapshot: `{"id":15}`},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create ownership row %q: %v", row.Email, err)
		}
	}

	// The node's live answer: inbound 6 serves ok, inbound 7 serves moved and
	// the stacked account (now converged onto one inbound), and
	// gone@example.com is on neither.
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return []model.Inbound{
			{Id: 6, Remark: "fed", Protocol: "vmess", Port: 10006, Enable: true,
				Settings: `{"clients": [{"email": "ok@example.com", "id": "u1"}]}`},
			{Id: 7, Remark: "fed2", Protocol: "vmess", Port: 10007, Enable: true,
				Settings: `{"clients": [
					{"email": "moved@example.com", "id": "u2"},
					{"email": "stacked@example.com", "id": "u3", "security": "auto"}
				]}`},
		}, nil
	}
	defer func() { stubRemoteInbounds = nil }()

	svc.ReconcileNodeAccountsWithRemote()

	var kept []model.NodeAccount
	if err := db.Find(&kept).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(kept) != 3 {
		t.Fatalf("ownership rows = %d, want 3 (gone dropped, the stack collapsed to one)", len(kept))
	}
	byEmail := map[string]model.NodeAccount{}
	for _, r := range kept {
		byEmail[r.Email] = r
	}
	if r, ok := byEmail["ok@example.com"]; !ok || r.RemoteInboundId != 6 {
		t.Errorf("ok@example.com = %+v, want untouched on inbound 6", r)
	}
	if r, ok := byEmail["moved@example.com"]; !ok || r.RemoteInboundId != 7 {
		t.Errorf("moved@example.com = %+v, want repointed to inbound 7", r)
	}
	if _, ok := byEmail["gone@example.com"]; ok {
		t.Error("gone@example.com's ownership row survived a node that no longer serves it")
	}
	// The stack collapsed to the OLDEST row, and its snapshot now carries the
	// node's LIVE inbound (id 7), so the generated link serves the credential
	// the node actually holds.
	stacked, ok := byEmail["stacked@example.com"]
	if !ok {
		t.Fatal("stacked@example.com lost every ownership row")
	}
	if stacked.SubId != "s-old" {
		t.Errorf("the surviving row kept subId %q, want the customer's s-old", stacked.SubId)
	}
	if stacked.RemoteInboundId != 7 {
		t.Errorf("the surviving row points at inbound %d, want 7", stacked.RemoteInboundId)
	}
	var snap model.Inbound
	if err := json.Unmarshal([]byte(stacked.InboundSnapshot), &snap); err != nil {
		t.Fatalf("the refreshed snapshot does not parse: %v", err)
	}
	if snap.Id != 7 {
		t.Errorf("the refreshed snapshot is inbound %d, want the live inbound 7", snap.Id)
	}
}

// An unreachable node keeps its rows this tick: a poll failure must never
// delete an ownership row, or the next poll could not pull its usage and the
// account would fall off the hub entirely.
func TestReconcileKeepsRowsWhenTheNodeIsUnreachable(t *testing.T) {
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}
	row := &model.NodeAccount{NodeId: node.Id, RemoteInboundId: 6, Email: "kept@example.com", SubId: "s1"}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("create ownership row: %v", err)
	}

	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return nil, errors.New("node unreachable")
	}
	defer func() { stubRemoteInbounds = nil }()

	svc.ReconcileNodeAccountsWithRemote()

	var still model.NodeAccount
	if err := db.Where("email = ?", "kept@example.com").First(&still).Error; err != nil {
		t.Fatalf("the ownership row was dropped while the node was unreachable: %v", err)
	}
}
