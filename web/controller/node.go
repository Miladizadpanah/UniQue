package controller

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
)

// NodeController owns the multi-node surface: the token-gated public status
// endpoint a remote panel exposes, and the session-gated /panel/api/nodes routes
// the hub uses to register and refresh its node registry. The hub READS remote
// nodes by default; the federation routes (test / inbounds / clients) act on a
// remote panel through its own token-gated API, and the NodeAccount routes
// manage the hub's virtual accounts hosted on those nodes.
type NodeController struct {
	nodeService    service.NodeService
	settingService service.SettingService
	// inboundService is used only to parse credentials out of node-inbound
	// snapshots when building links the customer can import.
	inboundService service.InboundService
}

// NodeAccountLinker computes the importable link for one hub-owned, node-hosted
// account. It is INJECTED at boot (main.go) because the link generators live
// in the subscription package, which this package cannot import: sub imports
// web, web wires this controller — an import cycle. Nil means "link
// unavailable" and the node-accounts routes answer without a link rather than
// failing the request.
var NodeAccountLinker func(na *model.NodeAccount) string

// nodeStatusPathPublic is the status route relative to the base-path group; the
// full URL is basePath + this. Kept local so the hub-side and node-side agree on
// the wire path from one place.
const nodeStatusPathPublic = "/panel/node/status"

// NewNodeController wires the routes. The status route is public (token-gated,
// not session-gated) so the hub can poll a remote panel with its shared token;
// the management routes are the normal authenticated API.
func NewNodeController(g *gin.RouterGroup) *NodeController {
	a := &NodeController{}
	a.initRouter(g)
	return a
}

func (a *NodeController) initRouter(g *gin.RouterGroup) {
	// Public, token-gated. Lives outside the session middleware so the hub can
	// call it without a panel login; the token is the only credential.
	g.GET("/panel/node/status", a.nodeStatus)

	// Deleting a client also removes the accounts this hub provisioned for it on
	// remote nodes. That is client management, not fleet configuration, so it
	// carries the client-delete permission and the same ownership check as the
	// local delete routes instead of the Xray-settings bit the Nodes API uses.
	g.POST("/panel/api/nodes/nodeMemberships/del/:email",
		requirePerm(model.PermDeleteClient), requireClientAccess(), a.delNodeMembershipsByEmail)

	// The hub's management API. Node management is core-configuration-class work,
	// so it takes the Xray settings bit, matching other fleet-wide settings.
	nodes := g.Group("/panel/api/nodes")
	nodes.Use(requirePerm(model.PermXraySettings))
	nodes.GET("/list", a.list)
	nodes.GET("/summary", a.summary)
	nodes.GET("/token", a.getToken)
	nodes.POST("/token", a.setToken)
	nodes.POST("/add", a.save)
	nodes.POST("/update/:id", a.save)
	nodes.POST("/del/:id", a.del)
	nodes.POST("/refresh", a.refresh)
	// Write path: act on a remote node's own xray core through its API socket.
	// These are the operations the dashboard's "manage this node" panel offers:
	// hot-add / hot-remove an account and pull live traffic. All are bounded and
	// best-effort; a node without an API configured returns the read-only error.
	nodes.POST("/:id/hotAdd", a.hotAdd)
	nodes.POST("/:id/hotRemove", a.hotRemove)
	nodes.POST("/:id/pullTraffic", a.pullTraffic)
	// Federation: act on a remote node's PANEL through its token-gated API, so
	// the hub can verify the connection, list the node's inbounds, and provision
	// accounts on them (which the hub then tracks as NodeAccounts and serves in
	// its own subscriptions, pointing the customer's app at the node).
	nodes.POST("/:id/test", a.test)
	nodes.GET("/:id/inbounds", a.nodeInbounds)
	nodes.POST("/:id/inbounds/sync", a.syncNodeInbounds)
	nodes.POST("/:id/ensureInbounds", a.ensureInbounds)
	nodes.POST("/:id/addClient", a.nodeAddClient)
	nodes.POST("/:id/delClient", a.nodeDelClient)
	// Turn ONE node-hosted account on or off on the node itself.
	//
	// The Clients page shows a switch on every membership row, including the
	// node ones, so the operator expects it to act where the customer actually
	// connects. Updating only the hub's NodeAccount row left the node still
	// enforcing the old state, and the next 5s sweep overwrote the hub row from
	// the node — the switch looked broken. This route pushes the change to the
	// node first, then records it.
	nodes.POST("/:id/clientEnable", a.nodeClientEnable)
	// Liveness and membership picture for ONE node: which of its accounts are
	// connected now, the inbound each rides, and the counters. The operator's
	// "who is connected where" answer, and the Clients page reads the same rows
	// so the two panels cannot disagree.
	nodes.GET("/:id/snapshot", a.nodeSnapshot)
	// The hub's virtual accounts (NodeAccounts), each with the importable link
	// the customer gets.
	nodes.GET("/nodeAccounts", a.listNodeAccounts)
	nodes.POST("/nodeAccounts/del/:id", a.delNodeAccount)
	// Pairing: the hub's half of the handshake (ask this node's operator to
	// approve), and THIS panel's incoming requests for its own operator to
	// decide.
	nodes.POST("/:id/requestPairing", a.requestPairing)
	nodes.GET("/pairings", a.listPairings)
	nodes.POST("/pairings/decide/:id", a.decidePairing)
	nodes.POST("/pairings/del/:id", a.delPairing)
	// Mint a fresh random token for THIS panel's node API, replacing the old one.
	nodes.POST("/token/generate", a.generateToken)
	// Scoped API tokens: the operator's granular node-API credentials, one
	// row per minted token with its own scope bitmask and optional expiry.
	// The shared node token above remains the full-access credential; these
	// are the "hand a hub a read-only token" and the "a token that may also
	// provision" versions, each with the routes its scope opens.
	nodes.GET("/scopedTokens", a.listScopedTokens)
	nodes.POST("/scopedTokens", a.createScopedToken)
	nodes.POST("/scopedTokens/rotate/:id", a.rotateScopedToken)
	nodes.POST("/scopedTokens/del/:id", a.delScopedToken)
	// Push telemetry: a node's 30s heartbeat job POSTs here (token-gated on the
	// node side, no session on the hub side — the hub RECEIVES the beat). This
	// route is mounted OUTSIDE the session group by NewNodeAPIController so the
	// hub-side receiver and the node-side push agree on one wire path.
	//
	// Hub-initiated panel update on remote nodes. The hub asks each named node to
	// run its own self-update through its token-gated API; the nodes answer
	// straight away and the version column flips on their next beat/poll.
	nodes.POST("/updatePanels", a.updatePanels)
	// CPU/RAM/network HISTORY of one node: the last N hours of gauge samples
	// the hub recorded from its beats and polls. The picker is in hours; 0
	// (or omitted) asks for the retention window.
	nodes.GET("/:id/metrics", a.nodeMetrics)
	// Prune stale gauge samples. The retention window keeps the table bounded;
	// the 60s node poll already walks the table, so this is a cheap extra tick.
	nodes.POST("/metrics/prune", a.pruneNodeMetrics)

	// Client-facing node endpoints: the client-creation / client-edit / bulk
	// forms attach accounts to node inbounds through these. They are gated on
	// PermCreateClient, which resellers hold (see database/model/permission.go
	// resellerPerms), so a reseller can provision an account on a node just as
	// an admin provisions one on a local inbound — instead of only on this
	// panel's own inbounds.
	clientNodes := g.Group("/panel/api/nodes")
	clientNodes.Use(requirePerm(model.PermCreateClient))
	clientNodes.GET("/nodeOptions", a.nodeOptions)
	clientNodes.GET("/nodeMemberships", a.listNodeMemberships)
	clientNodes.POST("/nodeMemberships", a.syncNodeMemberships)
}

// nodeStatus is the remote node's side: report this panel's own snapshot, gated
// by the shared node token. An unset token (the default) refuses everyone, which
// is the safe default: a panel is not pollable until its operator opts in.
func (a *NodeController) nodeStatus(c *gin.Context) {
	configured := a.settingService.GetNodeApiToken()
	if configured == "" {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	sent := c.GetHeader("X-Node-Token")
	// Constant-time compare so a missing/guessed token does not time out faster
	// than a right one and leak whether the endpoint is live.
	if subtle.ConstantTimeCompare([]byte(configured), []byte(sent)) != 1 {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	jsonObj(c, a.localStatusWithBaseUrl(c), nil)
}

// localStatusWithBaseUrl is LocalStatus plus the panel's own public base URL,
// so a hub that only holds this panel's token can discover the URL to store on
// its row. The hub's Save reads it off the first poll and uses it as the
// BaseUrl; a blank here means "unspecified" and the hub keeps what it had.
func (a *NodeController) localStatusWithBaseUrl(c *gin.Context) *model.NodeStatus {
	st := a.nodeService.LocalStatus()
	if st != nil {
		st.BaseUrl = a.baseUrl(c)
	}
	return st
}

// nodeSnapshot returns one node's liveness and membership picture: the
// accounts it hosts, the inbound each rides, whether each is connected now
// (from the node's own stamp, never the poll clock), and the account-wide
// counters the hub holds per email. This is the operator's "who is connected
// where" answer for that node, read from the same rows the Clients page uses.
func (a *NodeController) nodeSnapshot(c *gin.Context) {
	nodeId, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || nodeId <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("node id must be a positive integer"))
		return
	}
	var svc service.NodeService
	snap, err := svc.Snapshot(nodeId)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, snap, nil)
}

func (a *NodeController) list(c *gin.Context) {
	nodes, err := a.nodeService.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, nodes, nil)
}

// summary is the dashboard header: this panel's live counts folded with every
// enabled remote's last snapshot.
func (a *NodeController) summary(c *gin.Context) {
	jsonObj(c, a.nodeService.ComputeSummary(), nil)
}

// save creates (on /add) or updates (on /update/:id) one node. The token field
// is the remote panel's node status token; it is stored as-is and only ever sent
// OUT to that remote node on the poll.
//
// A blank Base URL with a token present is the "auto-discovered" case: the hub
// asks the node for its own public address (the node's /panel/node/status
// reports it) and stores that, so the operator only has to type the node's
// name and token. A typed Base URL is trusted as-is: it may point at a domain
// front the panel does not itself serve.
func (a *NodeController) save(c *gin.Context) {
	var node model.Node
	if err := c.ShouldBind(&node); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if c.Param("id") != "" {
		id, perr := strconv.Atoi(c.Param("id"))
		if perr != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
			return
		}
		node.Id = id
	}
	// Auto-discover the Base URL when the operator only gave a token: the node's
	// own status endpoint answers with the address the hub reached it on. Best
	// effort — a node that is briefly unreachable still saves, and the next
	// poll fills the URL in.
	if strings.TrimSpace(node.BaseUrl) == "" && strings.TrimSpace(node.Token) != "" {
		if discovered, derr := a.nodeService.DiscoverNodeBaseUrl(&node); derr == nil && discovered != "" {
			node.BaseUrl = discovered
		}
	}
	isNew := node.Id == 0
	saved, err := a.nodeService.Save(&node)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// Adding a node with a token sends the pairing request straight away, so the
	// destination operator's incoming-requests list fills without a second click.
	// It is best-effort: an old or briefly unreachable node must not fail the
	// save, and the Nodes page still offers the explicit Request action. A node
	// that is already approved (a re-add under the same hub name) is provisioned
	// immediately, which is what keeps the add flow turnkey.
	if isNew && saved.Token != "" {
		status, perr := a.nodeService.RemotePairingRequest(saved, service.NodeHubIdentity(), a.baseUrl(c))
		if perr != nil {
			logger.Warning("pairing request for new node", saved.Name, ":", perr)
		} else if status == service.PairingApproved {
			if uerr := database.GetDB().Model(&model.Node{}).Where("id = ?", saved.Id).
				Update("pairing_approved", true).Error; uerr != nil {
				logger.Warning("recording pairing approval for node", saved.Name, ":", uerr)
			}
			if fresh, gerr := a.nodeService.Get(saved.Id); gerr == nil {
				saved = fresh
			}
			if _, ferr := a.nodeService.EnsureFedInbounds(saved); ferr != nil {
				logger.Warning("provisioning federation inbounds on", saved.Name, ":", ferr)
			}
		}
	}
	jsonObj(c, saved, nil)
}

// del removes one node from the registry.
func (a *NodeController) del(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
		return
	}
	// Gather this node's hub-provisioned emails BEFORE deleting the row, so the
	// destination node can be told to drop exactly those accounts. Best effort:
	// a purge that fails (node offline, not paired) must not block the local
	// delete — the operator is still allowed to retire a node, and the
	// destination's own operator can clean up its strays separately.
	node, gerr := a.nodeService.Get(id)
	var purgeErr error
	if gerr == nil && node != nil && node.BaseUrl != "" {
		accounts, _ := a.nodeService.ListNodeAccounts(id, "")
		emails := make([]string, 0, len(accounts))
		for i := range accounts {
			if accounts[i].Email != "" {
				emails = append(emails, accounts[i].Email)
			}
		}
		if len(emails) > 0 {
			purgeErr = a.nodeService.RemotePurgeByHub(node, emails)
			if purgeErr != nil {
				logger.Warning("node delete: remote purge of", node.Name, "failed:", purgeErr)
			}
		}
	}
	if err := a.nodeService.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.inbounds.toasts.inboundDeleteSuccess"), nil)
}

// refresh polls every enabled node now and returns the registry with fresh
// snapshots.
func (a *NodeController) refresh(c *gin.Context) {
	if err := a.nodeService.PollAll(); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	nodes, _ := a.nodeService.List()
	jsonObj(c, nodes, nil)
}

// nodeByID loads one registered node for the write-path handlers.
//
// A node id is always a real row id, so zero and negatives are rejected before
// the lookup: the Nodes page shows a synthetic "This panel" card with id 0,
// and a stray request for it used to sail through the parse and come back as
// "node 0 not found" — three different wordings for the same mistake, one per
// handler. The rejection is uniform now.
func (a *NodeController) nodeByID(c *gin.Context) (*model.Node, bool) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("node id must be a positive integer"))
		return nil, false
	}
	nodes, err := a.nodeService.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return nil, false
	}
	for i := range nodes {
		if nodes[i].Id == id {
			return &nodes[i], true
		}
	}
	jsonMsg(c, I18nWeb(c, "somethingWentWrong"), fmt.Errorf("node %d not found", id))
	return nil, false
}

// hotAdd adds one account to a remote node's inbound, live, via the node's xray
// core API. Body: {inboundTag, protocol, user:{email, id, ...}}.
func (a *NodeController) hotAdd(c *gin.Context) {
	node, ok := a.nodeByID(c)
	if !ok {
		return
	}
	var body struct {
		InboundTag string         `json:"inboundTag" form:"inboundTag"`
		Protocol   string         `json:"protocol" form:"protocol"`
		User       map[string]any `json:"user" form:"user"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.nodeService.HotAddClient(node, body.InboundTag, body.Protocol, body.User); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.hotAddOk"), nil)
}

// hotRemove removes one account (by email) from a remote node's inbound, live.
// Body: {inboundTag, email}.
func (a *NodeController) hotRemove(c *gin.Context) {
	node, ok := a.nodeByID(c)
	if !ok {
		return
	}
	var body struct {
		InboundTag string `json:"inboundTag" form:"inboundTag"`
		Email      string `json:"email" form:"email"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.nodeService.HotRemoveClient(node, body.InboundTag, body.Email); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.hotRemoveOk"), nil)
}

// pullTraffic returns the remote node's live core statistics so the dashboard can
// show real-time traffic without waiting for the poll cadence.
func (a *NodeController) pullTraffic(c *gin.Context) {
	node, ok := a.nodeByID(c)
	if !ok {
		return
	}
	traffic, clientTraffic, err := a.nodeService.PullTraffic(node)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"traffic": traffic, "clients": clientTraffic}, nil)
}

// getToken returns this panel's own node status token and the panel's public base
// URL (scheme://host + base path), the value the hub pastes into the remote
// node's BaseUrl field. The hub appends the fixed status path when polling.
func (a *NodeController) getToken(c *gin.Context) {
	jsonObj(c, gin.H{
		"token":   a.settingService.GetNodeApiToken(),
		"baseUrl": a.baseUrl(c),
	}, nil)
}

// setToken sets (or clears, when empty) this panel's node status token. An empty
// value disables the status endpoint (safe-closed).
func (a *NodeController) setToken(c *gin.Context) {
	var body struct {
		Token string `json:"token" form:"token"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.settingService.SetNodeApiToken(body.Token); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"baseUrl": a.baseUrl(c)}, nil)
}

// baseUrl is the absolute base of this panel as the requesting client reached it
// (scheme://host + base path). The status path is a fixed suffix the hub adds.
func (a *NodeController) baseUrl(c *gin.Context) string {
	r := c.Request
	scheme := "http"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	} else if r.TLS != nil {
		scheme = "https"
	}
	basePath, _ := a.settingService.GetBasePath()
	return scheme + "://" + r.Host + basePath
}

// ---------------------------------------------------------------------------
// Federation: the hub acting on a remote node's panel through the node's
// token-gated API — verify the connection, browse its inbounds, provision
// accounts on them, and track those accounts as NodeAccounts that ride this
// panel's subscriptions.
// ---------------------------------------------------------------------------

// test is the save-&-verify round trip for a node row: one poll plus one
// inbounds fetch, so a token or url typo fails loudly here instead of leaving
// a node that silently never comes online.
func (a *NodeController) test(c *gin.Context) {
	node, ok := a.nodeByID(c)
	if !ok {
		return
	}
	inboundCount, err := a.nodeService.TestNode(node)
	// Re-read the row so the response carries the FRESH snapshot the poll just
	// wrote (online flag, version, latency), not the pre-poll copy.
	if fresh, rerr := a.nodeService.Get(node.Id); rerr == nil {
		node = fresh
	}
	jsonObj(c, gin.H{
		"online":       node.Online,
		"version":      node.Version,
		"latencyMs":    node.LatencyMs,
		"inboundCount": inboundCount,
	}, err)
}

// requireApproved is the hub-side half of the pairing handshake: the
// federation write paths only run on a node whose operator APPROVED this
// panel's connection request. Status polling stays open — approval governs
// writing to the node, not watching it.
func (a *NodeController) requireApproved(c *gin.Context) (*model.Node, bool) {
	node, ok := a.nodeByID(c)
	if !ok {
		return nil, false
	}
	if !node.PairingApproved {
		jsonMsg(c, I18nWeb(c, "pages.nodes.pairingNotApproved"),
			common.NewError("node", node.Name, "has not approved this panel's connection request yet"))
		return nil, false
	}
	return node, true
}

// nodeInbounds lists the node's enabled inbounds, settings blob included: the
// hub's UI shows them and snapshots one when it creates an account on it.
func (a *NodeController) nodeInbounds(c *gin.Context) {
	node, ok := a.requireApproved(c)
	if !ok {
		return
	}
	inbounds, err := a.nodeService.RemoteInbounds(node)
	jsonObj(c, inbounds, err)
}

// syncNodeInbounds forces one node's inbound list into the hub's mirror now,
// instead of waiting for the next 60s tick. The mirror is a projection: this
// reads the node and updates node_inbounds, it never writes to the node, so a
// failed sync leaves the previous mirror intact and the operator can retry.
func (a *NodeController) syncNodeInbounds(c *gin.Context) {
	nodeID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	synced, err := a.nodeService.SyncNodeInboundsManual(nodeID)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"synced": synced}, nil)
}

// ensureInbounds guarantees the node's dedicated federation inbound — ONE plain
// tcp vmess — exists on the NODE and is enabled, creating it there through its
// token-gated API (free port, tcp, no TLS, hot-applied) when absent. It returns
// the full inbound list so the UI's provision form can dial it immediately.
// Reading stays first: an existing inbound is used, never duplicated, and no
// VLESS/TLS sibling is created here.
func (a *NodeController) ensureInbounds(c *gin.Context) {
	node, ok := a.requireApproved(c)
	if !ok {
		return
	}
	inbounds, err := a.nodeService.EnsureFedInbounds(node)
	jsonObj(c, inbounds, err)
}

// nodeAddClient provisions one account on a node inbound through the node's
// own panel API and records it here as a NodeAccount: the hub keeps the
// ownership row and the inbound snapshot, and from there the account rides the
// hub's subscriptions, pointing the customer's app at the node.
func (a *NodeController) nodeAddClient(c *gin.Context) {
	node, ok := a.requireApproved(c)
	if !ok {
		return
	}
	var body struct {
		service.NodeClientCreate
		SubId string `json:"subId" form:"subId"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// The plan the hub owns for this account: the credential, limits and
	// subscription key the account row already holds. A caller that already
	// sent a plan keeps it; otherwise the hub's row travels with the
	// provision so the customer's link and quota keep working on the node.
	// The form's subId wins when present so the NodeAccount row and the plan
	// pushed to the node never disagree.
	plan, perr := (&service.NodeService{}).PlanForEmail(body.Email)
	if perr == nil {
		if body.SubId != "" {
			plan.SubId = body.SubId
		}
	} else {
		plan = service.NodeClientPlan{SubId: body.SubId}
	}
	body.NodeClientCreate.Plan = plan
	res, err := a.nodeService.RemoteCreateClient(node, body.NodeClientCreate)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	snapshot, err := json.Marshal(res.Inbound)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	na := &model.NodeAccount{
		NodeId:          node.Id,
		RemoteInboundId: body.InboundId,
		Email:           res.Client.Email,
		ClientId:        res.Client.ID,
		SubId:           body.SubId,
		// The plan this provision put on the node, so the hub's account
		// projection reports the customer's real quota and expiry instead of
		// "∞, never expires" (see NodeService.hubAccountForNode).
		TotalGB:         body.TotalGb,
		ExpiryTime:      body.NodeClientCreate.NodeExpiry(),
		InboundSnapshot: string(snapshot),
	}
	saved, err := a.nodeService.SaveNodeAccount(na)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// The importable link the customer gets is built by the subscription layer
	// (injected at boot; it owns every protocol's link generator). When the
	// linker is unavailable (it is not, on a normal boot) the account is still
	// recorded and the link stays empty.
	link := ""
	if NodeAccountLinker != nil {
		link = NodeAccountLinker(saved)
	}
	jsonObj(c, gin.H{"client": res.Client, "nodeAccount": saved, "link": link}, nil)
}

// nodeDelClient removes one account from a node inbound.
//
// The remote delete runs FIRST, and the hub only forgets its ownership row
// once that succeeded. The handler used to forget the row even when the node
// was unreachable and answered "deleted" anyway: the account stayed live on
// the node with a still-valid credential, while the hub had dropped it from
// the subscription and could no longer delete, reset or purge it. That is
// unbilled service and a permanently orphaned credential, so the failure is
// now reported and the row is KEPT for a later retry.
func (a *NodeController) nodeDelClient(c *gin.Context) {
	node, ok := a.nodeByID(c)
	if !ok {
		return
	}
	var body struct {
		InboundId int    `json:"inboundId" form:"inboundId"`
		Email     string `json:"email" form:"email"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.nodeService.RemoteDeleteClient(node, body.InboundId, body.Email); err != nil {
		logger.Warning("remote client delete on node", node.Name, ":", err)
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"),
			fmt.Errorf("could not remove the account from node %s; it is still active there", node.Name))
		return
	}
	if err := a.nodeService.DelNodeAccountByRef(node.Id, body.InboundId, body.Email); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.nodeClientDelOk"), nil)
}

// nodeClientEnable turns one node-hosted account on or off where the customer
// actually connects.
//
// Order matters: the node is written FIRST and the hub's NodeAccount row only
// after it accepted. The 5s usage sweep copies the node's counters, last-online
// and enable state back onto the hub row, so a hub-only write would be undone
// within five seconds and the operator would see the switch spring back — the
// exact symptom this route exists to remove. A failed remote write therefore
// fails the request and leaves both sides on the old, consistent state.
func (a *NodeController) nodeClientEnable(c *gin.Context) {
	node, ok := a.requireApproved(c)
	if !ok {
		return
	}
	var body struct {
		InboundId int    `json:"inboundId" form:"inboundId"`
		Email     string `json:"email" form:"email"`
		Enable    bool   `json:"enable" form:"enable"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if strings.TrimSpace(body.Email) == "" {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"),
			common.NewError("node", node.Name, "the account's email is required"))
		return
	}
	// The plan the hub owns travels with the flip so the node applies this one
	// field without losing the customer's quota, expiry or subscription key.
	plan, perr := a.nodeService.PlanForEmail(body.Email)
	if perr != nil {
		plan = service.NodeClientPlan{}
	}
	req := service.NodeClientUpdate{
		Email:  body.Email,
		Enable: body.Enable,
		Plan:   plan,
	}
	if err := a.nodeService.RemoteUpdateClient(node, req); err != nil {
		logger.Warning("remote client enable on node", node.Name, ":", err)
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"),
			fmt.Errorf("could not change the account on node %s; it is unchanged there", node.Name))
		return
	}
	if err := a.nodeService.SetNodeAccountEnable(node.Id, body.InboundId, body.Email, body.Enable); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.clients.enableSaved"), nil)
}

// listNodeAccounts returns the hub's virtual accounts (optionally scoped to a
// node and/or subscription), each with its importable link when the linker is
// available. The link is computed by the subscription layer (injected at
// boot): the controller package cannot import it without an import cycle.
func (a *NodeController) listNodeAccounts(c *gin.Context) {
	nodeId, _ := strconv.Atoi(c.DefaultQuery("nodeId", "0"))
	subId := c.Query("subId")
	accounts, err := a.nodeService.ListNodeAccounts(nodeId, subId)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	type accountWithLink struct {
		model.NodeAccount
		Link string `json:"link"`
		// The username/password VPNs have no importable config, so the Nodes
		// page needs the fields a customer types into their client. Same shape
		// the Clients page's node-membership list gets from the read model.
		Server       string `json:"server,omitempty"`
		Username     string `json:"username,omitempty"`
		Password     string `json:"password,omitempty"`
		PSK          string `json:"psk,omitempty"`
		HideUserPass bool   `json:"hideUserPass,omitempty"`
		Linkable     bool   `json:"linkable"`
	}
	out := make([]accountWithLink, 0, len(accounts))
	for i := range accounts {
		conn := service.DescribeNodeAccount(&accounts[i])
		row := accountWithLink{
			NodeAccount:  accounts[i],
			Server:       conn.Server,
			Username:     conn.Username,
			Password:     conn.Password,
			PSK:          conn.PSK,
			HideUserPass: conn.HideUserPass,
			Linkable:     conn.Linkable,
		}
		if conn.Linkable && NodeAccountLinker != nil {
			row.Link = NodeAccountLinker(&accounts[i])
		}
		out = append(out, row)
	}
	jsonObj(c, out, nil)
}

// delNodeAccount drops one ownership record (the local side only; the
// /delClient route is the one that also removes the remote account).
func (a *NodeController) delNodeAccount(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
		return
	}
	if err := a.nodeService.DelNodeAccount(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.nodeAccountDelOk"), nil)
}

// generateToken mints a fresh random token for this panel's node API,
// replacing whatever is stored. Hubs still holding the old token lose access
// until they re-paste the new one: rotation is an explicit, operator-chosen
// break, not an accident.
func (a *NodeController) generateToken(c *gin.Context) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	token := hex.EncodeToString(buf)
	if err := a.settingService.SetNodeApiToken(token); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"token": token, "baseUrl": a.baseUrl(c)}, nil)
}

// ---------------------------------------------------------------------------
// Pairing, hub side
// listScopedTokens returns every scoped API token this panel's operator has
// minted, newest first. The secrets are included: the operator who minted
// them can copy them to a hub, and the table stores them in the clear.
// An empty list is the "no scoped tokens yet" case, not an error.
func (a *NodeController) listScopedTokens(c *gin.Context) {
	var svc service.ApiTokenService
	out, err := svc.List()
	jsonObj(c, out, err)
}

// createScopedToken mints one scoped API token under the operator's chosen
// scope and optional expiry. The secret is minted HERE, not taken from the
// caller: the operator names the token and its scope, and the panel decides
// the credential. The minted secret is returned ONCE in the answer; the
// table stores it and the UI shows it for copy, so a lost secret is a
// re-mint, not a recovery.
func (a *NodeController) createScopedToken(c *gin.Context) {
	var body struct {
		Name      string `json:"name" form:"name"`
		Scope     int64  `json:"scope" form:"scope"`
		ExpiresAt int64  `json:"expiresAt" form:"expiresAt"`
		Remark    string `json:"remark" form:"remark"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	var svc service.ApiTokenService
	row, err := svc.CreateToken(body.Name, body.Scope, body.ExpiresAt, body.Remark)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, row, nil)
}

// rotateScopedToken re-mints one token's secret: the operator's "rotate this
// hub's credential" action. The old secret stops working the moment the row
// is saved, so a hub still holding it is refused on its next request until
// the operator hands it the new one.
func (a *NodeController) rotateScopedToken(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
		return
	}
	var svc service.ApiTokenService
	row, err := svc.Rotate(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, row, nil)
}

// delScopedToken removes one token by id: the operator's "revoke this hub's
// credential" action. A hub still holding the deleted secret is refused on
// its next request, and the shared node token (if set) is the fallback the
// operator has always had.
func (a *NodeController) delScopedToken(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
		return
	}
	var svc service.ApiTokenService
	if err := svc.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.tokenDeleted"), nil)
}

// ---------------------------------------------------------------------------
// Pairing, hub side: ask the node's operator to approve this panel, and the
// operator's view of the requests THIS panel has received.
// ---------------------------------------------------------------------------

// requestPairing is the hub's ask: register this panel with the node for
// approval and report the state straight away when a decision already exists.
// A just-returned approval lands on the row now; the poll keeps it current
// from there (and flips it off if the node operator ever declines it).
func (a *NodeController) requestPairing(c *gin.Context) {
	node, ok := a.nodeByID(c)
	if !ok {
		return
	}
	status, err := a.nodeService.RemotePairingRequest(node, service.NodeHubIdentity(), a.baseUrl(c))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if status == service.PairingApproved {
		// The snapshot fields are owned by the poller (Save's update map
		// excludes them), so the approval flag gets its own single-column
		// write rather than a full save.
		if uerr := database.GetDB().Model(&model.Node{}).Where("id = ?", node.Id).Update("pairing_approved", true).Error; uerr != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), uerr)
			return
		}
		// The approval is the unlock: make the dedicated pair present on the node
		// right now instead of waiting for the next poll. Reading comes first
		// inside EnsureFedInbounds, so existing inbounds are reused, not duplicated.
		node.PairingApproved = true
		if _, ferr := a.nodeService.EnsureFedInbounds(node); ferr != nil {
			logger.Warning("pairing approved but federation inbounds on", node.Name, "are not ready:", ferr)
		}
	}
	jsonObj(c, gin.H{"status": status}, nil)
}

// listPairings is this panel's incoming connection requests: what the operator
// still has to decide. Newest first, as stored.
func (a *NodeController) listPairings(c *gin.Context) {
	reqs, err := a.nodeService.ListPairings()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, reqs, nil)
}

// decidePairing is the node operator's call: approve (the two panels become a
// federation — the dedicated VMess inbound is made present HERE, created when
// absent, so the hub can provision the moment it hears back) or decline.
func (a *NodeController) decidePairing(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
		return
	}
	var body struct {
		Approve bool `json:"approve" form:"approve"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.nodeService.DecidePairing(id, body.Approve); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if body.Approve {
		// One plain empty VMess inbound, not a VLESS/TLS sibling. That is what
		// "a node gets a VMess inbound" means: the hub provisions accounts into
		// the bare vmess, and no TLS material has to be agreed between the two
		// panels for the pairing to be usable.
		if _, ferr := a.inboundService.CreateNodeFedInbound(string(model.VMESS)); ferr != nil {
			logger.Warning("pairing approval: fed vmess inbound not ready:", ferr)
		}
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.pairingDecided"), nil)
}

// delPairing is the node-side disconnect: the operator removes the
// incoming request, and the hub's next status probe answers "none", so
// the federation is severed from this side too (the hub's own Delete on
// its node card severs it from the other).
func (a *NodeController) delPairing(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
		return
	}
	if err := a.nodeService.DeletePairing(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.pairingDeleted"), nil)
}

// updatePanels is the hub's bulk "update these nodes" action: each named node's
// own panel kicks off its self-update in the background (the node answers
// straight away), and the hub reports which accepted and which refused. The
// result the dashboard shows is "3 of 5 started"; the version columns flip on
// the nodes' next heartbeats.
func (a *NodeController) updatePanels(c *gin.Context) {
	var body struct {
		Ids []int `json:"ids" form:"ids"`
		Dev bool  `json:"dev" form:"dev"`
	}
	// ShouldBind, not ShouldBindJSON: the Nodes page posts this url-encoded
	// (ids arrives as repeated keys), so a JSON-only bind read "ids=1&..." as
	// a JSON literal and the whole button answered a parse error.
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	results := a.nodeService.UpdateNodePanels(body.Ids, body.Dev)
	jsonObj(c, results, nil)
}

// nodeMetrics returns one node's CPU/RAM/network gauge samples in the last
// `hours` hours (0 = the retention window), oldest first. An empty list is a
// valid answer: a node that has not pushed or been polled since the window
// opened has no samples to show, and the chart renders empty rather than
// erroring.
func (a *NodeController) nodeMetrics(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("node id must be a positive integer"))
		return
	}
	hours, _ := strconv.Atoi(c.DefaultQuery("hours", "0"))
	out, err := service.ListNodeMetricsHistory(id, hours)
	jsonObj(c, out, err)
}

// pruneNodeMetrics drops every gauge sample older than the retention window,
// across every node. The 60s node poll already walks the table; this route is
// the explicit operator trigger when they want to prune NOW rather than wait
// for the next tick.
func (a *NodeController) pruneNodeMetrics(c *gin.Context) {
	var body struct{}
	_ = c.ShouldBindJSON(&body)
	pruned := service.PruneNodeMetrics()
	jsonObj(c, gin.H{"pruned": pruned}, nil)
}

// ---------------------------------------------------------------------------
// Node groups for the client's membership form.
// ---------------------------------------------------------------------------

// nodeOptions is the remote groups: per approved node, the inbounds it serves
// right now. The client form draws one "Node: <name>" block out of each.
func (a *NodeController) nodeOptions(c *gin.Context) {
	jsonObj(c, a.nodeService.NodeInboundOptions(), nil)
}

// callerMayTouchNodeMembershipClient decides whether the caller may read or
// rewrite the node memberships of the client named by email.
//
// Super admins pass by role. An ordinary admin passes as well: the local client
// write that precedes a membership sync is already gated by that admin's inbound
// grants, so it cannot be used to escape their client scope. A reseller is
// different: their assigned inbound is shared with the house and with other
// resellers, so a grant says nothing about which client they created. Their
// ResellerClient ledger row is the authority, and the check fails closed when it
// cannot be read.
func (a *NodeController) callerMayTouchNodeMembershipClient(c *gin.Context, email string) bool {
	user := session.GetLoginUser(c)
	if user == nil {
		return false
	}
	if user.IsSuperAdmin {
		return true
	}
	if !user.IsReseller {
		return true
	}
	email = strings.TrimSpace(email)
	if email == "" {
		return false
	}
	owns, err := resellerService.OwnsClientEmail(email, user.Id)
	return err == nil && owns
}

// listNodeMemberships is one client's current node-hosted memberships, as the
// form's "nodeId:remoteInboundId" keys — what the checkboxes pre-check.
func (a *NodeController) listNodeMemberships(c *gin.Context) {
	email := strings.TrimSpace(c.Query("email"))
	if !a.callerMayTouchNodeMembershipClient(c, email) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), errNotOwned)
		return
	}
	if email == "" {
		jsonObj(c, []string{}, nil)
		return
	}
	accounts, err := a.nodeService.ListNodeAccountsByEmail(email)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	refs := make([]string, 0, len(accounts))
	for i := range accounts {
		refs = append(refs, service.NodeRefKey(accounts[i].NodeId, accounts[i].RemoteInboundId))
	}
	jsonObj(c, refs, nil)
}

// nodeMembershipSyncBody is the wire shape of one client's node sync.
//
// Refs is the JSON shape (an array of objects). RefsJSON carries the SAME list
// as JSON TEXT, and it is the one the browser uses: the panel posts every form
// with `application/x-www-form-urlencoded` (see axios-init.js), and that
// encoding cannot express an array of STRUCTS — the refs arrive as repeated
// `refs[nodeId]` / `refs[remoteInboundId]` keys, which Gin's form binder drops.
// Refs was therefore always empty, so the handler "succeeded" without creating
// anything on the node (and could silently remove existing memberships).
type nodeMembershipSyncBody struct {
	Email      string                      `json:"email" form:"email"`
	SubId      string                      `json:"subId" form:"subId"`
	TotalGb    int64                       `json:"totalGb" form:"totalGb"`
	ExpiryTime int64                       `json:"expiryTime" form:"expiryTime"`
	Enable     *bool                       `json:"enable" form:"enable"`
	Refs       []service.NodeMembershipRef `json:"refs" form:"refs"`
	RefsJSON   string                      `json:"refsJson" form:"refsJson"`
}

// membershipRefs resolves the wanted set from whichever carrier the client
// used. `refsJson` is the current browser's carrier and wins when present; the
// JSON `refs` array keeps a JSON API client working unchanged, and an empty
// `[]` there is a real answer ("no node memberships"). Malformed text is an
// error, never a silent empty list: a dropped list is what made this endpoint
// look like it worked.
//
// The legacy form encoding is parsed last. A tab opened before the upgrade still
// posts `refs[nodeId]=..&refs[remoteInboundId]=..`, which this binder drops —
// without this fallback that stale tab's save would be read as "remove every
// node membership" and would delete accounts the customer is using.
func (b *nodeMembershipSyncBody) membershipRefs(form url.Values) ([]service.NodeMembershipRef, error) {
	if strings.TrimSpace(b.RefsJSON) != "" {
		var refs []service.NodeMembershipRef
		if err := json.Unmarshal([]byte(b.RefsJSON), &refs); err != nil {
			return nil, common.NewError("the node membership list is not valid JSON: ", err)
		}
		return refs, nil
	}
	if b.Refs != nil {
		return b.Refs, nil
	}
	return legacyMembershipRefs(form), nil
}

// legacyMembershipRefs reads the pre-refsJson form encoding: two parallel
// repeated keys, zipped by position. A pair that does not parse is skipped
// rather than guessed at, and a length mismatch means the payload was truncated
// — the caller then sees the refs it can trust.
func legacyMembershipRefs(form url.Values) []service.NodeMembershipRef {
	nodeIds := form["refs[nodeId]"]
	inboundIds := form["refs[remoteInboundId]"]
	if len(nodeIds) == 0 || len(nodeIds) != len(inboundIds) {
		return nil
	}
	refs := make([]service.NodeMembershipRef, 0, len(nodeIds))
	for i := range nodeIds {
		nodeId, err1 := strconv.Atoi(strings.TrimSpace(nodeIds[i]))
		inboundId, err2 := strconv.Atoi(strings.TrimSpace(inboundIds[i]))
		if err1 != nil || err2 != nil {
			continue
		}
		refs = append(refs, service.NodeMembershipRef{NodeId: nodeId, RemoteInboundId: inboundId})
	}
	return refs
}

// syncNodeMemberships makes the client's node-hosted accounts match the form's
// ticks: adds create them on their node, removals drop them there and here.
// Runs after the local save, so a client can live on node inbounds only.
func (a *NodeController) syncNodeMemberships(c *gin.Context) {
	var body nodeMembershipSyncBody
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	body.Email = strings.TrimSpace(body.Email)
	if !a.callerMayTouchNodeMembershipClient(c, body.Email) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), errNotOwned)
		return
	}
	refs, err := body.membershipRefs(c.Request.PostForm)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	enable := true
	if body.Enable != nil {
		enable = *body.Enable
	}
	if err := a.nodeService.SyncNodeMemberships(body.Email, body.SubId, body.TotalGb, body.ExpiryTime, enable, refs); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.nodes.nodeMembershipsOk"), nil)
}

// delNodeMembershipsByEmail removes every remote account this hub owns for one
// client, the cleanup half of deleting the client. Rows whose node could not be
// reached are reported back and kept, so the operator can retry rather than
// orphan an account on a node they no longer track.
func (a *NodeController) delNodeMembershipsByEmail(c *gin.Context) {
	email := strings.TrimSpace(c.Param("email"))
	if email == "" {
		jsonObj(c, gin.H{"failed": []string{}}, nil)
		return
	}
	failed := a.nodeService.DeleteNodeMembershipsForEmail(email)
	if failed == nil {
		failed = []string{}
	}
	jsonObj(c, gin.H{"failed": failed}, nil)
}
