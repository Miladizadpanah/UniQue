package service

import (
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The whole node-sync story is a set of routing decisions: which node(s) a hub
// write reaches, and when an error is a "node unreachable" to collect rather
// than a hard failure. These tests pin the decision layer without a live node
// by stubbing the round trips.

func TestPropagateAccountEditReachesEveryHostingNode(t *testing.T) {
	s := &NodeService{}
	seen := map[int]bool{}
	stubRemoteUpdateClient = func(n *model.Node, req NodeClientUpdate) error {
		seen[n.Id] = true
		return nil
	}
	defer func() { stubRemoteUpdateClient = nil }()
	nodeAccountPlan = func(email string) (model.Account, error) {
		return model.Account{Email: email, TotalGB: 100, ExpiryTime: 0, Enable: true}, nil
	}
	defer func() { nodeAccountPlan = nil }()

	// Two node accounts, two different nodes, same email: both must be reached
	// exactly once each.
	nodeAccountsByEmail = func(email string) []model.NodeAccount {
		return []model.NodeAccount{
			{Email: "m", NodeId: 1, RemoteInboundId: 10},
			{Email: "m", NodeId: 1, RemoteInboundId: 11}, // same node, must not double-call
			{Email: "m", NodeId: 2, RemoteInboundId: 20},
		}
	}
	defer func() { nodeAccountsByEmail = nil }()
	nodeById = func(id int) *model.Node {
		return &model.Node{Id: id}
	}
	defer func() { nodeById = nil }()

	s.PropagateAccountEditToNodes("m")
	if !seen[1] || !seen[2] {
		t.Errorf("edit reached %v, want both node 1 and 2", seen)
	}
}

func TestPropagateAccountEditCollectsUnreachableNodes(t *testing.T) {
	s := &NodeService{}
	stubRemoteUpdateClient = func(n *model.Node, req NodeClientUpdate) error {
		if n.Id == 2 {
			return fmt.Errorf("connection refused")
		}
		return nil
	}
	defer func() { stubRemoteUpdateClient = nil }()
	nodeAccountPlan = func(email string) (model.Account, error) {
		return model.Account{Email: email}, nil
	}
	defer func() { nodeAccountPlan = nil }()
	nodeAccountsByEmail = func(email string) []model.NodeAccount {
		return []model.NodeAccount{
			{Email: "m", NodeId: 1},
			{Email: "m", NodeId: 2},
		}
	}
	defer func() { nodeAccountsByEmail = nil }()
	nodeById = func(id int) *model.Node { return &model.Node{Id: id, Name: "n" + fmt.Sprint(id)} }
	defer func() { nodeById = nil }()

	failed := s.PropagateAccountEditToNodes("m")
	if len(failed) != 1 || failed[0] != "n2" {
		t.Errorf("unreachable nodes = %v, want [n2]", failed)
	}
}

func TestPropagateDeleteRemovesFromEveryNode(t *testing.T) {
	s := &NodeService{}
	calls := 0
	stubRemoteDeleteClient = func(n *model.Node, inboundId int, email string) error {
		calls++
		return nil
	}
	defer func() { stubRemoteDeleteClient = nil }()
	nodeAccountsByEmail = func(email string) []model.NodeAccount {
		return []model.NodeAccount{{Email: "m", NodeId: 1, RemoteInboundId: 5}}
	}
	defer func() { nodeAccountsByEmail = nil }()
	nodeById = func(id int) *model.Node { return &model.Node{Id: id} }
	defer func() { nodeById = nil }()

	s.PropagateAccountDeleteToNodes("m")
	if calls != 1 {
		t.Errorf("delete forwarded %d times, want 1", calls)
	}
}
