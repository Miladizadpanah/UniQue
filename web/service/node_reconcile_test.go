package service

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The hub's ownership rows must tell the truth about the node WITHOUT ever
// merging memberships. One (node, inbound, email) is one INDEPENDENT account
// with its own credential — an operator connecting one account through THREE
// of the node's inbounds gets THREE rows, and the reconcile must leave every
// one of them alone. The first version of this reconcile repointed each row of
// an email to the FIRST inbound naming it and collapsed the rest, which
// silently deleted two of the three memberships on the next poll tick — the
// operator's report: "I connect three inbounds through my hub; a minute later
// two are gone and only one remains, and it should be permanent."
//
// What the reconcile MAY do: drop a row whose email the node serves NOWHERE
// (the delete reached the node outside this row's knowledge), and refresh a
// surviving row's snapshot from the node's live inbound (the node-side sweep
// keeps the newest copy of an account, and a provision-time snapshot can
// predate its credential).
func TestReconcileNodeAccountsWithRemote(t *testing.T) {
	svc := newFederationDB(t)
	db := database.GetDB()

	node := &model.Node{Name: "NL", BaseUrl: "https://node.example.com:2053/subs/", Token: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	rows := []*model.NodeAccount{
		// The three-inbound setup: one account, three memberships, three
		// credentials. NONE of these may be repointed or collapsed.
		{NodeId: node.Id, RemoteInboundId: 6, Email: "multi@example.com", SubId: "s-6", CreatedAt: 1000, InboundSnapshot: `{"id":6,"port":10006}`},
		{NodeId: node.Id, RemoteInboundId: 7, Email: "multi@example.com", SubId: "s-7", CreatedAt: 2000, InboundSnapshot: `{"id":7,"port":10007}`},
		{NodeId: node.Id, RemoteInboundId: 8, Email: "multi@example.com", SubId: "s-8", CreatedAt: 3000, InboundSnapshot: `{"id":8,"port":10008}`},
		// Served and untouched.
		{NodeId: node.Id, RemoteInboundId: 6, Email: "ok@example.com", SubId: "s1", InboundSnapshot: `{"id":6,"port":10006}`},
		// The node no longer serves this email anywhere: dropped.
		{NodeId: node.Id, RemoteInboundId: 6, Email: "gone@example.com", SubId: "s3", InboundSnapshot: `{"id":6,"port":10006}`},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create ownership row %q: %v", row.Email, err)
		}
	}

	// The node's live answer: three inbounds carry multi@example.com (each its
	// own membership), inbound 6 carries ok@example.com, and
	// gone@example.com is on neither.
	stubRemoteInbounds = func(n *model.Node) ([]model.Inbound, error) {
		return []model.Inbound{
			{Id: 6, Remark: "fed", Protocol: "vmess", Port: 10006, Enable: true,
				Settings: `{"clients": [
					{"email": "multi@example.com", "id": "u6"},
					{"email": "ok@example.com", "id": "u1"}
				]}`},
			{Id: 7, Remark: "fed2", Protocol: "vmess", Port: 10007, Enable: true,
				Settings: `{"clients": [{"email": "multi@example.com", "id": "u7"}]}`},
			{Id: 8, Remark: "fed3", Protocol: "vmess", Port: 10008, Enable: true,
				Settings: `{"clients": [{"email": "multi@example.com", "id": "u8"}]}`},
		}, nil
	}
	defer func() { stubRemoteInbounds = nil }()

	svc.ReconcileNodeAccountsWithRemote()

	var kept []model.NodeAccount
	if err := db.Find(&kept).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(kept) != 4 {
		t.Fatalf("ownership rows = %d, want 4 (only gone@example.com's row dropped)", len(kept))
	}
	byKey := map[string]model.NodeAccount{}
	for _, r := range kept {
		byKey[r.Email+"@"+itoaForTest(r.RemoteInboundId)] = r
	}
	// Every membership survived with its OWN inbound and subId.
	for _, tc := range []struct {
		email     string
		inboundId int
		subId     string
	}{
		{"multi@example.com", 6, "s-6"},
		{"multi@example.com", 7, "s-7"},
		{"multi@example.com", 8, "s-8"},
	} {
		r, ok := byKey[tc.email+"@"+itoaForTest(tc.inboundId)]
		if !ok {
			t.Errorf("%s on inbound %d was dropped or repointed — a legitimate membership must survive", tc.email, tc.inboundId)
			continue
		}
		if r.SubId != tc.subId {
			t.Errorf("%s on inbound %d: subId = %q, want %q", tc.email, tc.inboundId, r.SubId, tc.subId)
		}
		// The snapshot was refreshed from the LIVE inbound, so the link keeps
		// carrying the credential the node actually serves.
		var snap model.Inbound
		if err := json.Unmarshal([]byte(r.InboundSnapshot), &snap); err != nil {
			t.Errorf("%s on inbound %d: snapshot does not parse: %v", tc.email, tc.inboundId, err)
			continue
		}
		if snap.Id != tc.inboundId || snap.Port != tc.inboundId+10000 {
			t.Errorf("%s on inbound %d: snapshot = inbound %d port %d, want the live row", tc.email, tc.inboundId, snap.Id, snap.Port)
		}
	}
	if _, ok := byKey["gone@example.com@6"]; ok {
		t.Error("gone@example.com's ownership row survived a node that no longer serves it")
	}
}

func itoaForTest(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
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
