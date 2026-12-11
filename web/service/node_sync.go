package service

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
)

// NodeClientUpdate is the hub's "apply this account's current plan on the node"
// request: the email it addresses plus the quota/expiry/enable the hub now
// holds for it. The node rewrites the matching account on whichever of its
// inbounds carries that email, so the hub's edit lands on the node the account
// actually lives on, not just on the hub's own row.
type NodeClientUpdate struct {
	Email      string `json:"email"`
	TotalGB    int64  `json:"totalGB"`    // bytes, like model.Client.TotalGB
	ExpiryTime int64  `json:"expiryTime"` // Unix ms; 0 = never
	Enable     bool   `json:"enable"`
}

// stubRemoteUpdateClient stands in for the round trip in tests, so a hub-side
// edit can be verified to reach the node without a live panel. Nil in production.
var (
	stubRemoteUpdateClient func(n *model.Node, req NodeClientUpdate) error
	stubRemoteSetTraffic   func(n *model.Node, email string, up, down int64) error
)

const (
	nodeUpdateClientPath = "/panel/node/updateClient"
	nodeTrafficPath      = "/panel/node/traffic"
)

// NodeTrafficSet is the hub's "copy these counters onto the node" request: the
// email plus the exact up/down byte counts the hub now holds for it.
type NodeTrafficSet struct {
	Email string `json:"email"`
	Up    int64  `json:"up"`
	Down  int64  `json:"down"`
}

// RemoteSetClientTraffic overwrites one account's usage counters on the node so
// they read the SAME number the hub shows. It is the "copy usage from hub to
// node" half of the two-sides-match requirement: the hub's number is the source
// of truth and the node's meter is made to agree with it.
func (s *NodeService) RemoteSetClientTraffic(n *model.Node, email string, up, down int64) error {
	if stubRemoteSetTraffic != nil {
		return stubRemoteSetTraffic(n, email, up, down)
	}
	body := NodeTrafficSet{Email: email, Up: up, Down: down}
	return nodeAPIRoundTrip(n, http.MethodPost, nodeTrafficPath, body, nil)
}

// PropagateTrafficEditToNodes copies the hub's counters for an account onto every
// node that hosts it, one set-call per node. The hub's value is authoritative
// here: this is the operator having just SET the number, and the node is made
// to read the same. Nodes that do not answer are collected and returned, not
// fatal — the hub's own counter is already committed.
func (s *NodeService) PropagateTrafficEditToNodes(email string, up, down int64) []string {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	accounts := s.resolveNodeAccounts(email)
	var failed []string
	done := map[int]bool{}
	for i := range accounts {
		na := &accounts[i]
		if na.NodeId <= 0 || done[na.NodeId] {
			continue
		}
		done[na.NodeId] = true
		node := s.resolveNode(na.NodeId)
		if node == nil {
			continue
		}
		if err := s.RemoteSetClientTraffic(node, email, up, down); err != nil {
			logger.Warning("propagating the traffic edit of", email, "to node", node.Name, ":", err)
			failed = append(failed, node.Name)
		}
	}
	return failed
}

// RemoteUpdateClient pushes the hub's current plan for an account onto the node
// that hosts it: quota, expiry and enabled state are re-applied to the
// matching remote client, which is exactly what "the two sides match" means for
// an edit made on the hub. The node resolves the account by email across all of
// its inbounds because the hub only knows the customer lives somewhere on it.
func (s *NodeService) RemoteUpdateClient(n *model.Node, req NodeClientUpdate) error {
	if stubRemoteUpdateClient != nil {
		return stubRemoteUpdateClient(n, req)
	}
	return nodeAPIRoundTrip(n, http.MethodPost, nodeUpdateClientPath, req, nil)
}

// PropagateAccountEditToNodes pushes the hub's CURRENT plan for an account onto
// every node that hosts it, one update call per node. This is the hub→node half
// of "the two sides match": an edit made on the hub (raising a customer's
// quota, moving the expiry, or enabling/disabling them) is applied to the node
// that actually meters the customer, so the node stops enforcing a plan the hub
// just changed.
//
// nodeAccountsByEmail and nodeById are the two reads a propagation makes. They
// are package vars, not methods on the service, so a test can stand in without
// a live database: the decision under test is routing, not the DB. Both fall
// through to the real, DB-backed implementations when nil.
var (
	nodeAccountsByEmail func(email string) []model.NodeAccount
	nodeById            func(id int) *model.Node
	nodeAccountPlan     func(email string) (model.Account, error)
)

// resolveNodeAccounts returns the nodes that host an account, through the
// swappable hook or the real DB read.
func (s *NodeService) resolveNodeAccounts(email string) []model.NodeAccount {
	if nodeAccountsByEmail != nil {
		return nodeAccountsByEmail(email)
	}
	accounts, _ := s.ListNodeAccountsByEmail(email)
	return accounts
}

// resolveNode returns one node row for a propagation call, through the hook or
// the real DB read.
func (s *NodeService) resolveNode(id int) *model.Node {
	if nodeById != nil {
		return nodeById(id)
	}
	var node model.Node
	if err := database.GetDB().First(&node, id).Error; err != nil {
		return nil
	}
	return &node
}

// resolveAccountPlan reads the hub's current plan for an email, through the
// swappable hook or the real DB read.
func (s *NodeService) resolveAccountPlan(email string) (model.Account, error) {
	if nodeAccountPlan != nil {
		return nodeAccountPlan(email)
	}
	var account model.Account
	db := database.GetDB()
	if db == nil {
		return account, fmt.Errorf("database unavailable")
	}
	err := db.Where("LOWER(TRIM(email)) = ?", accountKey(email)).First(&account).Error
	return account, err
}

// The hub's own account row is the source of truth, not the per-node NodeAccount
// rows: those were written at provision time and an edit since then lives on
// the account row. Nodes that do not answer are collected and returned, not
// fatal — the hub's edit succeeded locally, and the unreachable node's account
// keeps its old plan until the next heartbeat catches up, exactly as the reset
// path treats the same situation.
//
// Returns the node names that could not be reached.
func (s *NodeService) PropagateAccountEditToNodes(email string) []string {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	// The account's current plan, the value to push.
	account, planErr := s.resolveAccountPlan(email)
	if planErr != nil {
		return []string{planErr.Error()}
	}
	accounts := s.resolveNodeAccounts(email)
	var failed []string
	done := map[int]bool{}
	for i := range accounts {
		na := &accounts[i]
		if na.NodeId <= 0 || done[na.NodeId] {
			continue
		}
		done[na.NodeId] = true
		node := s.resolveNode(na.NodeId)
		if node == nil {
			continue
		}
		if err := s.RemoteUpdateClient(node, NodeClientUpdate{
			Email:      email,
			TotalGB:    account.TotalGB,
			ExpiryTime: account.ExpiryTime,
			Enable:     account.Enable,
		}); err != nil {
			logger.Warning("propagating the account edit of", email, "to node", node.Name, ":", err)
			failed = append(failed, node.Name)
		}
	}
	return failed
}

// PropagateAccountDeleteToNodes removes an account from EVERY node that hosts it,
// one remote delete per node. This is the hub→node half of a delete: removing
// the customer on the hub must also stop them being served on the node that
// actually carries the credential, or they keep working with a still-valid
// login the hub no longer knows about — unbilled service.
//
// Nodes that do not answer are collected and returned, not fatal: the hub side
// is already gone, and the unreachable node's copy is retried by the next
// silence sweep rather than holding the delete hostage.
func (s *NodeService) PropagateAccountDeleteToNodes(email string) []string {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	accounts := s.resolveNodeAccounts(email)
	var failed []string
	done := map[int]bool{}
	for i := range accounts {
		na := &accounts[i]
		if na.NodeId <= 0 || done[na.NodeId] {
			continue
		}
		done[na.NodeId] = true
		node := s.resolveNode(na.NodeId)
		if node == nil {
			continue
		}
		if err := s.RemoteDeleteClient(node, na.RemoteInboundId, na.Email); err != nil {
			logger.Warning("propagating the account delete of", email, "to node", node.Name, ":", err)
			failed = append(failed, node.Name)
		}
	}
	return failed
}
