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
	// Plan carries the fields beyond the three above so an edit re-projected on
	// the node leaves it byte-identical to the hub's row: the node's own
	// clients page and subscription used to keep the plan the account had when
	// it was first provisioned there, and a quota raise on the hub read as a
	// stale number on the destination.
	Plan NodeClientPlan `json:"plan"`
	// RenameOldEmail is non-empty when the hub's edit was a rename: the node's
	// clients are still addressed by the old email, and the rewrite must move
	// the entry rather than silently find nothing. Empty on a plain edit.
	RenameOldEmail string `json:"renameOldEmail"`
}

// NodeClientPlan is the plan + credential a hub pushes for one account, carried
// by both the create path (NodeClientCreate) and the edit path
// (NodeClientUpdate), so the two sides build the same account.
//
// The credential fields are OPTIONAL: a node whose operator provisioned an
// account through the node's own page minted a credential the hub never held,
// and overwriting it would disconnect the customer's existing link on every
// edit. A value set here is used on CREATE (the first write of this account on
// this inbound) and re-applied on the edit path only when it actually changed.
type NodeClientPlan struct {
	// SubId is the account's subscription key. The node's own subscription is
	// looked up by it; without it a node-provisioned client is invisible to the
	// destination panel's sub endpoint even though it works when dialed.
	SubId string `json:"subId"`
	// Comment, LimitIp, Reset and TgId are the display and enforcement fields
	// the hub's Clients page shows for the account.
	Comment string `json:"comment"`
	LimitIp int    `json:"limitIp"`
	Reset   int    `json:"reset"`
	TgId    int64  `json:"tgId"`
	// The three nullable limit overrides. A nil pointer means "inherit the
	// inbound", which is what an absent key decodes to; 0 is a real value
	// (unlimited), so the distinction is the feature.
	SpeedLimitDown    *int `json:"speedLimitDown"`
	SpeedLimitUp      *int `json:"speedLimitUp"`
	UserLimitOverride *int `json:"userLimitOverride"`
	// DataQuotaBytes is the mtproto per-client byte cap (bytes; 0 = inherit).
	DataQuotaBytes int64 `json:"dataQuotaBytes"`
	// Credential fields, written per protocol the way applyAccountCredential does.
	// Each is empty when the node should mint its own (the pre-change behaviour),
	// so old hubs talk to new nodes and new hubs to old nodes without a break.
	UUID        string `json:"uuid"`
	VpnUsername string `json:"vpnUsername"`
	Password    string `json:"password"`
	Auth        string `json:"auth"`
	Security    string `json:"security"`
	// NaiveUser is naive's Basic-auth username override. Naive falls back to
	// the email when none is set, but when the hub's row carries one the node
	// must carry the same username so the two sides hold the same account.
	NaiveUser string `json:"naiveUser"`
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

// accountPlan builds the NodeClientPlan the hub pushes with a create or an edit,
// from the account's own row: the fields that keep the destination's copy of the
// account byte-identical to the hub's row.
//
// Every field is optional on the wire: a blank value means "the node keeps or
// mints its own", which is what an old hub (pre-2.8.6) sends, and what a
// node-provisioned account's credential must look like when the hub has no
// opinion about it. The credential is the account's OWN, not the node's, which
// is exactly the "the two sides must match" requirement: a uuid minted on the
// hub is the same link the customer imports from the node, and a VPN login the
// hub chose reaches the node's RADIUS untouched.
func accountPlan(account model.Account) NodeClientPlan {
	plan := NodeClientPlan{
		SubId:             account.SubID,
		Comment:           account.Comment,
		LimitIp:           account.LimitIP,
		Reset:             account.Reset,
		TgId:              account.TgID,
		SpeedLimitDown:    account.SpeedLimitDown,
		SpeedLimitUp:      account.SpeedLimitUp,
		UserLimitOverride: account.UserLimitOverride,
		NaiveUser:         account.NaiveUser,
	}
	// The mtproto per-client byte cap is not an account row column; it lives in
	// the settings entry, and the hub cannot read another node's entry here. It
	// stays zero (inherit the inbound), which is what a node-minted entry had.
	// Credential fields. A plan that pushed blanks would WIPE a credential the
	// node minted, so they travel only when the hub's row actually holds one:
	// that is the case for every account the hub created, and NOT for a
	// node-created account whose credential lives only on the node.
	if account.UUID != "" || account.VpnUsername != "" || account.Password != "" ||
		account.Auth != "" || account.Security != "" {
		plan.UUID = account.UUID
		plan.VpnUsername = account.VpnUsername
		plan.Password = account.Password
		plan.Auth = account.Auth
		plan.Security = account.Security
	}
	return plan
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

// PlanForEmail returns the NodeClientPlan the hub pushes for one account:
// the account's own row (credential, subId, limits), with any blank fields
// filled in from a caller-supplied subId. NodeService methods use it so the
// account the hub owns travels with every provision/edit; controller handlers
// call it when they build the request themselves (see nodeAddClient).
// A blank plan is returned when the account has no row — the node then mints
// its own credential, which is the pre-change behaviour for node-only clients.
func (s *NodeService) PlanForEmail(email string) (NodeClientPlan, error) {
	acc, err := s.resolveAccountPlan(email)
	if err != nil {
		return NodeClientPlan{}, err
	}
	return accountPlan(acc), nil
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
	return s.PropagateAccountEditToNodesFrom(email, "")
}

// PropagateAccountEditToNodesFrom is PropagateAccountEditToNodes with the
// account's PREVIOUS email, used to move a renamed account on the node: the
// node's client entry is still addressed by the old email, and an edit that
// only names the new one finds nothing and silently re-applies nothing. An
// empty renameOldEmail is a plain edit, and it is the ordinary call.
func (s *NodeService) PropagateAccountEditToNodesFrom(email, renameOldEmail string) []string {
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
	if renameOldEmail != "" && renameOldEmail != email {
		// A rename's ownership rows still say the OLD email: the hub moved the
		// account's key but has not rewritten the remote panel's entry yet, and
		// the rows are what name every node that hosts it. Ask for both and
		// keep the union, or a rename would propagate to a node whose row had
		// already been rewritten by an earlier edit but not this one's.
		for _, old := range s.resolveNodeAccounts(renameOldEmail) {
			accounts = append(accounts, old)
		}
	}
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
		// The name the node's entry carries: the OLD one, until this very call
		// moves it. A plain edit (no rename) addresses the current email.
		remoteName := email
		if renameOldEmail != "" && renameOldEmail != email {
			remoteName = renameOldEmail
		}
		if err := s.RemoteUpdateClient(node, NodeClientUpdate{
			Email:          remoteName,
			TotalGB:        account.TotalGB,
			ExpiryTime:     account.ExpiryTime,
			Enable:         account.Enable,
			Plan:           accountPlan(account),
			RenameOldEmail: renameOldEmail,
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
