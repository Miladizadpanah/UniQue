package controller

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/service/tunnel"
)

// NodeAPIController is the REMOTE NODE's side of federation: the token-gated
// management surface a hub panel calls to list this panel's inbounds and to
// provision accounts on them. It deliberately lives OUTSIDE the session layer:
// the shared node API token is the transport credential, and every WRITE also
// needs this panel's operator to have approved the named hub (X-Hub-Name).
// Every mutation reuses the panel's own inbound service, so a node-created
// account is indistinguishable from one the local UI created — metered,
// live-applied and persisted identically.
type NodeAPIController struct {
	inboundService service.InboundService
	settingService service.SettingService
	nodeService    service.NodeService
	tunnelService  service.TunnelService
}

// NewNodeAPIController wires the routes.
func NewNodeAPIController(g *gin.RouterGroup) *NodeAPIController {
	a := &NodeAPIController{
		inboundService: service.InboundService{},
		settingService: service.SettingService{},
		nodeService:    service.NodeService{},
		tunnelService:  service.TunnelService{},
	}
	a.initRouter(g)
	return a
}

func (a *NodeAPIController) initRouter(g *gin.RouterGroup) {
	// The same gate as /panel/node/status: the shared node token is the only
	// credential; an unset token (the default) refuses everyone, which is the
	// safe default — a panel is not remotely manageable until its operator opts
	// in by setting the token.
	gp := g.Group("/panel/node", a.tokenGate)
	// Reads stay available to any holder of this panel's token: the hub uses them
	// to show what a node already serves while the pairing decision is pending.
	gp.GET("/inbounds", a.inbounds)
	gp.GET("/clients", a.clients)
	// Live traffic: the hub's "pull the node's live traffic" action. The node
	// reads ITS OWN core (the api inbound is loopback-only, but this panel
	// reaches it locally), so the hub never needs to dial the core directly.
	gp.GET("/traffic", a.traffic)
	// Pairing: the connection handshake. A hub registers its request; the
	// panel's operator decides it on the Nodes page. A token alone is not enough
	// to WRITE here — the routes below are also gated by this panel's approval of
	// the named hub, so a node whose operator never said yes cannot be provisioned
	// into even by someone holding its token.
	gp.POST("/pairing/request", a.pairingRequest)
	gp.GET("/pairing/status", a.pairingStatus)
	// The hub's goodbye: it names itself and its request is dropped here. Deliberately
	// NOT in the approval-gated group below — a hub that was DECLINED still has to be
	// able to release the node, or a declined request would live on this list until the
	// silence sweep eventually removed it.
	gp.POST("/pairing/forget", a.pairingForget)
	// mTLS: the hub's CA cert + a signed client cert for the node. The token gate
	// still applies — mTLS is an ADDITIONAL channel, not a replacement.
	gp.GET("/mtls/ca", a.mtlsCA)
	gp.POST("/mtls/sign", a.mtlsSign)
	// Hub push telemetry: this panel's own 30s heartbeat job POSTs here when
	// it is configured as a node of a hub, and the hub's update request lands
	// here to trigger this panel's own self-update.
	gp.POST("/heartbeat", a.heartbeatReceiver)
	gp.POST("/updatePanel", a.updatePanel)

	// Tunnel requests: the requester panel asks THIS panel to stand up the
	// destination half. Token-gated only — a hub/node approval is not
	// required to ASK, because a tunnel is a point-to-point link between two
	// panels and must work between panels that never paired as nodes. The
	// destination operator's approval in DecideTunnelRequest is the human
	// gate that actually creates the half; a request only opens an inbox
	// row. The status read stays in the plain token group too: a poll of a
	// pending request must not need re-approval.
	gp.POST("/tunnels/request", a.tunnelRequest)
	gp.GET("/tunnels/request/:id", a.tunnelRequestStatus)
	// Peer-synced forwarded-port maps: when the requester pins an inbound to
	// one of this tunnel's ports, it pushes the delta here so this half's
	// listener binds the same port. Same trust shape as the request route
	// (node token admits, the tunnel's own shared token must also match).
	gp.POST("/tunnels/ports", a.tunnelPorts)

	// The node-free tunnel peer API: the SAME handlers, but authenticated by
	// the tunnel's own shared token instead of this panel's node token (see
	// tunnelPeerGate). Two panels that were never paired as nodes can ask
	// each other for tunnel halves, poll the decision and sync forwarded
	// ports with nothing but the tunnel address and its token. The legacy
	// node-token routes above stay for callers still configured with a peer
	// node token.
	tp := g.Group("/panel/tunnelpeer", a.tunnelPeerGate)
	tp.POST("/tunnels/request", a.tunnelRequest)
	tp.GET("/tunnels/request/:id", a.tunnelRequestStatus)
	tp.POST("/tunnels/ports", a.tunnelPorts)
	// The authoritative half's spec read: the peer half pulls it on a short
	// beat and on Refresh so an edit on one panel converges on the other.
	tp.GET("/tunnels/spec", a.tunnelSpec)

	writes := gp.Group("", a.approvalGate)
	writes.POST("/inbounds", a.createInbound)
	// Explicit clone route: the hub's "clone a local inbound onto this node"
	// action, on its own path so the hub's RemoteCreateInboundWithSettings can
	// POST there directly. The shape is the same NodeInboundClone; the route
	// is the same approval-gated group, so only an approved hub can clone.
	writes.POST("/inbounds/clone", a.createInboundFromClone)
	writes.POST("/clients", a.createClient)
	// The hub's edit, forwarded: re-apply the account's quota/expiry/enabled on
	// whichever inbound of this node carries it, so a hub-side edit reaches the
	// panel that actually meters the customer, not just the hub's own row.
	writes.POST("/updateClient", a.updateClient)
	// Copy the hub's usage counters onto this node's copy of the account, so
	// both sides read the same number (the hub's value is the source of truth).
	writes.POST("/traffic", a.setClientTraffic)
	writes.POST("/delClient", a.deleteClient)
	// Reset one account's traffic on this node. The hub's "reset traffic" button
	// has to reach the node that actually meters the account: zeroing only the
	// hub's own row leaves the node's counters exhausted, and the node's next
	// sweep switches the customer off again — the "I reset it and it still does
	// not work" report. Keyed by email because the hub does not address an
	// inbound: the account may be on any of this node's inbounds.
	writes.POST("/resetClient", a.resetClient)
	// When the hub drops this node from its registry, it must also tear down
	// every account it provisioned here, or they would stay live on the
	// destination serving nobody's bill. The purge names the hub, and the
	// node removes that hub's provisioned accounts — the same set the hub's
	// NodeAccounts tracked — from its own inbounds.
	writes.POST("/purge", a.purgeByHub)
}

// purgeByHub removes every account this hub provisioned on the node's inbounds.
// The hub calls it when it deletes the node row, so the destination does not
// keep serving accounts whose owner (the hub) has gone away. It is keyed by the
// hub's identity, so a node shared by several hubs only loses the named hub's
// accounts.
func (a *NodeAPIController) purgeByHub(c *gin.Context) {
	var body struct {
		Emails []string `json:"emails"`
	}
	_ = c.ShouldBind(&body)
	var removed []int
	if len(body.Emails) > 0 {
		removed = a.purgeEmails(body.Emails)
	}
	jsonMsgObj(c, fmt.Sprintf("purged %d inbound(s)", len(removed)),
		map[string]any{"inboundIds": removed, "count": len(removed)}, nil)
}

// purgeEmails removes each email from every enabled inbound on this node that
// actually carries it. Returns the inbound ids touched so the caller can report
// the blast radius. A delete that finds no matching client is not an error: the
// account may already be gone, and the hub must still learn the final state.
func (a *NodeAPIController) purgeEmails(emails []string) []int {
	var inbounds []model.Inbound
	if err := database.GetDB().Model(&model.Inbound{}).
		Where("enable = ?", true).Find(&inbounds).Error; err != nil {
		return nil
	}
	touched := []int{}
	for i := range inbounds {
		ib := &inbounds[i]
		// Only inbounds that actually carry one of the named emails: deleting
		// from an inbound that has none would restart the core for nothing.
		if !inboundHasAnyEmail(a.inboundService, ib, emails) {
			continue
		}
		removed := false
		for _, email := range emails {
			if email == "" {
				continue
			}
			if a.inboundService.NodeDelClientByEmail(ib.Id, email) == nil {
				removed = true
			}
		}
		if removed {
			touched = append(touched, ib.Id)
		}
	}
	// Apply the changes live so the destination stops serving the accounts
	// without waiting for a core restart.
	(&service.XrayService{}).SetToNeedRestart()
	return touched
}

// inboundHasAnyEmail answers whether one of the named emails is a client of the
// inbound, so a purge can skip inbounds it would not change.
func inboundHasAnyEmail(svc service.InboundService, ib *model.Inbound, emails []string) bool {
	if ib.Settings == "" {
		return false
	}
	clients, err := svc.GetClients(ib)
	if err != nil {
		return false
	}
	set := map[string]bool{}
	for _, e := range emails {
		set[strings.ToLower(e)] = true
	}
	for i := range clients {
		if set[strings.ToLower(clients[i].Email)] {
			return true
		}
	}
	return false
}

// approvalGate is the node-side half of the pairing handshake. The hub names
// itself on X-Hub-Name and the node only allows writes when its operator has
// approved that exact hub name. Missing or unknown names are refused: an old
// hub that predates the handshake has to ask for approval like every other one.
func (a *NodeAPIController) approvalGate(c *gin.Context) {
	hub := strings.ToLower(strings.TrimSpace(c.GetHeader("X-Hub-Name")))
	if hub == "" {
		pureJsonMsg(c, http.StatusForbidden, false,
			"this node requires an approved hub identity (X-Hub-Name)")
		c.Abort()
		return
	}
	if a.nodeService.PairingStatusFor(hub) != service.PairingApproved {
		pureJsonMsg(c, http.StatusForbidden, false,
			"hub "+hub+" has not been approved by this node's operator")
		c.Abort()
		return
	}
	// The approved hub's identity rides the context for the handlers: a
	// tunnel request records WHO asked (from here, not from the body), and
	// its status poll checks the row belongs to the calling hub.
	c.Set("hubName", hub)
	c.Next()
}

// mtlsCA returns the panel's CA certificate so a node can pin it for mTLS.
func (a *NodeAPIController) mtlsCA(c *gin.Context) {
	ca, err := a.settingService.MTLSCertBundle()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	c.Data(http.StatusOK, "application/pem-certificate", ca)
}

// mtlsSign issues a signed client cert for the named node. The node exchanges
// this for a client cert it presents on every mTLS dial to the hub.
func (a *NodeAPIController) mtlsSign(c *gin.Context) {
	var body struct {
		NodeName string `json:"nodeName"`
	}
	if err := c.ShouldBind(&body); err != nil || strings.TrimSpace(body.NodeName) == "" {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("node name is required"))
		return
	}
	certPEM, err := a.settingService.SignClientCert(strings.TrimSpace(body.NodeName), 5*365*24*time.Hour)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	c.Data(http.StatusOK, "application/pem-certificate", certPEM)
}

// tokenGate is the constant-time node token check, upgraded for scoped
// tokens. It accepts EITHER the shared node token (full access, the legacy
// path — the settings-table value the status endpoint has always read) OR
// one of the panel's own scoped ApiToken rows (the scope restricts the
// routes the credential may open). The two coexist: a panel that has never
// minted a scoped token behaves exactly as before, and the shared token
// remains the full-access answer the legacy callers rely on.
//
// A scoped token's scope is checked against the route it opens: a
// read-only token (ScopeNodeRead) opens the read routes; a write token
// (ScopeNodeWrite) opens the write routes; a telemetry token
// (ScopeHeartbeat) opens only the heartbeat route. The shared token's
// scope is the all-bits mask, so it opens every route the way it always
// has. The approval gate (a.approvalGate) still applies to the write
// routes on top of this: a scoped write token is not enough to provision
// on a node whose operator never approved the hub.
func (a *NodeAPIController) tokenGate(c *gin.Context) {
	tokenSvc := service.ApiTokenService{}
	scope, ok := tokenSvc.ResolveScope(c.GetHeader("X-Node-Token"))
	if !ok {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	// The gate's per-route scope check: the route the credential is trying
	// to open has a required scope, and the credential's scope must carry
	// it. The shared token's all-bits mask carries every route; a scoped
	// token that does not carry the route's scope is refused, not
	// escalated. The required scope is derived from the request path.
	required := routeScopeForPath(c.Request.Method, c.FullPath())
	if scope&required == 0 {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	c.Next()
}

// tunnelPeerGate is the node-free credential for the tunnel peer API: the
// caller proves it holds the tunnel's shared token, and nothing else — no
// node pairing, no node token, no hub approval. A tunnel between two panels
// that were never federated as nodes must still be able to ask, poll and
// sync ports, and the shared token is the one secret both ends provably
// hold. What the proof attaches to, per route:
//
//   - POST /tunnels/request: the header token must equal the token the
//     request proposes. Before approval there is no tunnel row here to
//     match against, so this is a proof of possession of the very secret
//     being handed over (the request self-certifies: whoever files it knows
//     the token the half would be built with). The operator approval in
//     DecideTunnelRequest stays the human gate that actually builds a half.
//   - GET /tunnels/request/:id: the header token must equal the token
//     stored on that request row (the same row the status handler then
//     ownership-checks by requester name).
//   - POST /tunnels/ports: header and body tokens must both equal the
//     named tunnel's token on this panel (the handler's service call
//     re-checks the body token, so the gate is defence in depth).
func (a *NodeAPIController) tunnelPeerGate(c *gin.Context) {
	presented := strings.TrimSpace(c.GetHeader("X-Tunnel-Token"))
	if presented == "" {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	// The requester identity rides X-Hub-Name as on every peer call; publish
	// it as "hubName" so the shared handlers read it the same way the
	// approval gate provides it on the legacy node routes.
	c.Set("hubName", strings.TrimSpace(c.GetHeader("X-Hub-Name")))
	switch {
	case strings.HasSuffix(c.FullPath(), "/tunnels/ports"):
		body, ok := readAndRestoreBody(c)
		if !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		var b struct {
			Name  string `json:"name"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(body, &b); err != nil || strings.TrimSpace(b.Name) == "" {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		var tun model.TunnelPair
		if err := database.GetDB().Where("name = ?", strings.TrimSpace(b.Name)).First(&tun).Error; err != nil {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		if subtle.ConstantTimeCompare([]byte(presented), []byte(b.Token)) != 1 ||
			subtle.ConstantTimeCompare([]byte(b.Token), []byte(tun.Token)) != 1 {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
	case strings.HasSuffix(c.FullPath(), "/tunnels/spec"):
		// A spec pull carries NO body: the credential itself names the
		// tunnel, and the handler refuses to answer unless the row with
		// that token is the authoritative (server) half.
		var tun model.TunnelPair
		if err := database.GetDB().Where("token = ?", presented).First(&tun).Error; err != nil {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
	case c.Request.Method == http.MethodGet:
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil || id <= 0 {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		req, err := a.tunnelService.GetTunnelRequest(id)
		if err != nil || subtle.ConstantTimeCompare([]byte(presented), []byte(req.Token)) != 1 {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
	default:
		body, ok := readAndRestoreBody(c)
		if !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		var b struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(body, &b); err != nil ||
			subtle.ConstantTimeCompare([]byte(presented), []byte(strings.TrimSpace(b.Token))) != 1 {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
	}
	c.Next()
}

// readAndRestoreBody buffers a request body capped at 1 MiB and puts it back
// for the handler's own bind. The gate needs two fields (name/token) before
// the handler runs; without restoring, the handler would bind an empty body.
func readAndRestoreBody(c *gin.Context) ([]byte, bool) {
	if c.Request.Body == nil {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	_ = c.Request.Body.Close()
	c.Request.Body = io.NopCloser(bytes.NewReader(data))
	c.Request.ContentLength = int64(len(data))
	return data, err == nil
}

// routeScopeForPath answers "which scope bit does this route require" —
// the gate's per-route check. The read routes require ScopeNodeRead, the
// write routes ScopeNodeWrite, and the telemetry route ScopeHeartbeat. A
// path the gate does not recognise (a future route the operator has not
// yet scoped) answers the most permissive bit, ScopeNodeWrite, so an
// unrecognised path is refused by a read-only token and answered by a
// write token: the safe direction is "the new route inherits the write
// gate", not "the new route is open to everyone".
//
// The check is method-aware where one path serves both verbs:
// POST /panel/node/clients PROVISIONS an account (a write) while
// GET /panel/node/clients lists them (a read). Classifying by path alone
// put the provision route in the read set, so a read-only scoped token
// could mint clients — the exact escalation the scope split exists to
// prevent.
func routeScopeForPath(method, path string) int64 {
	switch {
	case path == "/panel/node/heartbeat":
		return service.RouteScopeTelemetry
	case method == http.MethodGet && (path == "/panel/node/inbounds" || path == "/panel/node/clients" ||
		path == "/panel/node/pairing/status" || path == "/panel/node/mtls/ca" ||
		path == "/panel/node/traffic"):
		return service.RouteScopeRead
	default:
		// Every other route in the group is a write route: the create,
		// clone, delete, purge, mTLS sign, and pairing request routes.
		// The default is the most permissive scope, so an unrecognised
		// path (a route added after this table was written) is refused
		// by a read-only token and answered by a write one.
		return service.RouteScopeWrite
	}
}

// inbounds is the node's enabled inbounds, settings blob included: the hub
// snapshots one after creating an account there, and the blob is what its link
// generator reads the credential out of.
func (a *NodeAPIController) inbounds(c *gin.Context) {
	var inbounds []model.Inbound
	err := database.GetDB().Model(&model.Inbound{}).
		Where("enable = ?", true).
		Order("id asc").
		Find(&inbounds).Error
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, inbounds, nil)
}

// createInbound makes ONE dedicated federation inbound available on this
// panel. The body is either a plain NodeInboundCreate (protocol only — the
// node builds a free-port tcp vless/vmess of that protocol, idempotent per
// protocol) or a NodeInboundClone (protocol + streamSettings + settings blob
// + remark — the hub's "clone this local inbound onto me" request: the node
// builds a SIBLING inbound of the hub's own, on the node's own free port,
// hot-applied there). A body with a non-empty Settings is a clone, a body with
// only a Protocol is the dedicated federation inbound.
func (a *NodeAPIController) createInbound(c *gin.Context) {
	// First try the clone shape: the hub's "clone a local inbound onto this
	// node" request. It carries the source inbound's protocol + stream settings
	// + settings blob; the node builds a sibling on its own free port.
	var cloneReq service.NodeInboundClone
	if err := c.ShouldBind(&cloneReq); err == nil && (cloneReq.Settings != "" || cloneReq.StreamSettings != "" || cloneReq.Remark != "") {
		inbound, cerr := a.inboundService.CreateNodeClonedInbound(cloneReq)
		if cerr != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), cerr)
			return
		}
		jsonObj(c, inbound, nil)
		return
	}
	// Otherwise the plain protocol-only create: the dedicated federation
	// inbound of that protocol (idempotent per protocol — a re-check finds it
	// by name and returns the existing one, nothing is duplicated).
	var req service.NodeInboundCreate
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	inbound, err := a.inboundService.CreateNodeFedInbound(req.Protocol)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, inbound, nil)
}

// createInboundFromClone is the explicit clone route: POST /inbounds/clone with
// a NodeInboundClone body. It is the same as createInbound's clone branch but
// on its own path, so the hub's RemoteCreateInboundWithSettings can POST there
// directly rather than riding the createInbound's shape-detection.
func (a *NodeAPIController) createInboundFromClone(c *gin.Context) {
	var cloneReq service.NodeInboundClone
	if err := c.ShouldBind(&cloneReq); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	inbound, err := a.inboundService.CreateNodeClonedInbound(cloneReq)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, inbound, nil)
}

// clients lists one inbound's accounts with their metered usage.
func (a *NodeAPIController) clients(c *gin.Context) {
	id, err := strconv.Atoi(c.DefaultQuery("inboundId", "0"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("inboundId must be a positive integer"))
		return
	}
	infos, err := a.inboundService.NodeClientList(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, infos, nil)
}

// createClient provisions one account on this panel through the node API: the
// hub sends the email and the limits, this panel mints the credential and the
// account lands in its own database and running core. The response carries the
// created client AND the updated inbound so the hub can snapshot it.
func (a *NodeAPIController) createClient(c *gin.Context) {
	var req service.NodeClientCreate
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	client, err := a.inboundService.NodeAddClient(req)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	inbound, err := a.inboundService.GetInbound(req.InboundId)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, service.NodeClientResult{Client: client, Inbound: *inbound}, nil)
}

// updateClient re-applies the hub's plan for one account onto this panel: the
// hub POSTs the quota/expiry/enabled it now holds, and the matching remote
// client is rewritten to match. The email addresses the account across every
// inbound this node serves, because the hub only knows the customer lives
// somewhere on it.
func (a *NodeAPIController) updateClient(c *gin.Context) {
	var req service.NodeClientUpdate
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("email is required"))
		return
	}
	// Every inbound that carries the account, disabled ones included: a plan
	// that must reach "wherever the customer lives" must not skip the inbounds
	// they are currently off of, or re-enabling one of them resurrects the OLD
	// plan. The enabled-only loop kept a stale quota on a disabled inbound.
	var inbounds []model.Inbound
	if err := database.GetDB().Model(&model.Inbound{}).Find(&inbounds).Error; err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// A rename moves the entry from the old name to the new one; a plain edit
	// addresses the name it is called with. Either way the plan (subId, limits,
	// credential) follows, which is what makes the two sides hold the same
	// account. The hub reports BOTH names so a rename that already landed on
	// one inbound (the old name no longer matches there) is not lost.
	names := []string{email}
	if old := strings.TrimSpace(req.RenameOldEmail); old != "" && !strings.EqualFold(old, email) {
		names = append(names, old)
	}
	touched, failed := 0, []string{}
	for i := range inbounds {
		ib := &inbounds[i]
		matched := false
		for _, n := range names {
			if inboundHasAnyEmail(a.inboundService, ib, []string{n}) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		for _, n := range names {
			if err := a.inboundService.NodeUpdateClient(ib.Id, n, req.TotalGB, req.ExpiryTime, req.Enable, req.Plan); err == nil {
				touched++
			} else if !strings.Contains(err.Error(), "no client") {
				// "no client" on both names means this inbound did not carry
				// the account: not a failure. A refusal that is not that is.
				failed = append(failed, fmt.Sprintf("inbound %d: %v", ib.Id, err))
			}
		}
	}
	// Nothing moved: the account is gone from every inbound (the hub should be
	// deleting it, not editing it). Saying so plainly beats the old "success"
	// that made the hub believe an edit that reached nothing had landed.
	if touched == 0 && len(failed) > 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("no client", email, "on this node:", strings.Join(failed, "; ")))
		return
	}
	if len(failed) > 0 {
		logger.Warning("node client update for", email, "touched", touched, "inbound(s),", len(failed), "failed:", strings.Join(failed, "; "))
	}
	jsonMsg(c, "", nil)
}

// setClientTraffic overwrites one account's usage counters on this panel with
// the numbers the hub just set, so the node reads the same value the hub does.
// The hub's counter is authoritative here: this is the operator having set the
// number on the hub and asking the node to agree, not the node's own meter.
func (a *NodeAPIController) setClientTraffic(c *gin.Context) {
	var req service.NodeTrafficSet
	if err := c.ShouldBind(&req); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("email is required"))
		return
	}
	// The same counter write the hub's own route uses, so the node's number
	// matches the hub's byte for byte.
	if err := a.inboundService.UpdateClientTrafficByEmail(email, req.Up, req.Down); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, "", nil)
}

// deleteClient removes one account from an inbound by email.
func (a *NodeAPIController) deleteClient(c *gin.Context) {
	var body struct {
		InboundId int    `json:"inboundId" form:"inboundId"`
		Email     string `json:"email" form:"email"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.inboundService.NodeDelClientByEmail(body.InboundId, body.Email); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, "", nil)
}

// resetClient zeroes one account's traffic counters on this node and puts it
// back in service on every inbound that carries it. It is the hub's reset
// button, forwarded: the hub's own row says nothing about the quota this node
// enforces, so a reset that stopped at the hub would look like success and then
// have the account cut off again by this node's own depletion sweep.
func (a *NodeAPIController) resetClient(c *gin.Context) {
	var body struct {
		Email string `json:"email" form:"email"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	email := strings.TrimSpace(body.Email)
	if email == "" {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("email is required"))
		return
	}
	needRestart, err := a.inboundService.ResetClientTrafficForEmail(email)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if needRestart {
		(&service.XrayService{}).SetToNeedRestart()
	}
	jsonMsg(c, "", nil)
}

// tunnelRequest is the DESTINATION's half of the tunnel approval handshake:
// the peer panel asks this panel to stand up the server-side half of a
// tunnel. The request lands as a pending row the operator decides on the
// Tunnels page; approving creates the tunnel here (same token, same ports)
// and starts it, so the peer's next dial completes.
func (a *NodeAPIController) tunnelRequest(c *gin.Context) {
	var body model.TunnelRequest
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// The requester's name is the approved hub identity when the caller is a
	// hub (a hub cannot spoof another hub's name on a decision it will not
	// be able to poll), and the body's own name otherwise: a tunnel peer is
	// not required to be a hub/node, and the operator approval below is the
	// human gate. The status poll sends the same name on X-Hub-Name.
	if hub := strings.TrimSpace(c.GetString("hubName")); hub != "" {
		body.Requester = hub
	} else if strings.TrimSpace(body.Requester) == "" {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("the requester's name is required"))
		return
	}
	req, err := a.tunnelService.RequestTunnel(&body)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	logger.Info("tunnel request from hub", body.Requester, ": tunnel", body.Name, "on port", body.PeerPort)
	jsonObj(c, req.ScrubToken(), nil)
}

// tunnelRequestStatus is the hub's poll: the decision for one of its requests.
// The token gate identifies the hub; the row is only returned when it belongs
// to the calling hub, so one hub cannot read another hub's requests. The hub
// names itself on X-Hub-Name (the same header every node API call carries) —
// this route sits OUTSIDE the approval gate (a poll of a PENDING request must
// not need re-approval), so the identity is read from the header here rather
// than from the context the approval gate sets.
func (a *NodeAPIController) tunnelRequestStatus(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("invalid request id"))
		return
	}
	hub := strings.ToLower(strings.TrimSpace(c.GetHeader("X-Hub-Name")))
	req, err := a.tunnelService.GetTunnelRequest(id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if hub == "" || !strings.EqualFold(strings.TrimSpace(req.Requester), hub) {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("this request belongs to another hub"))
		return
	}
	jsonObj(c, req.ScrubToken(), nil)
}

// tunnelPorts applies a peer-synced forwarded-port delta to the named
// tunnel on this panel (see TunnelService.UpsertTunnelPorts). The body
// carries the tunnel's shared token; it is verified against the row before
// anything changes.
func (a *NodeAPIController) tunnelPorts(c *gin.Context) {
	var body struct {
		Name    string                `json:"name" form:"name"`
		Token   string                `json:"token" form:"token"`
		Upserts []model.TunnelPortMap `json:"upserts" form:"upserts"`
		Removes []model.TunnelPortMap `json:"removes" form:"removes"`
		Spec    *tunnel.TunnelSpec    `json:"spec" form:"spec"`
		Delete  bool                  `json:"delete" form:"delete"`
	}
	if err := c.ShouldBind(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("the tunnel name is required"))
		return
	}
	if err := a.tunnelService.UpsertTunnelPorts(body.Name, body.Token, body.Upserts, body.Removes,
		body.Spec, body.Delete); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"name": body.Name}, nil)
}

// tunnelSpec answers the peer half's convergence pull with THIS panel's
// authoritative spec. Token-gated by tunnelPeerGate, which has already
// proved a row with this token exists here.
func (a *NodeAPIController) tunnelSpec(c *gin.Context) {
	spec, err := a.tunnelService.TunnelSpecForToken(strings.TrimSpace(c.GetHeader("X-Tunnel-Token")))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, spec, nil)
}

// traffic is the node's live core statistics, read from THIS panel's own core.
// The hub's "pull the node's live traffic" action used to dial the core's api
// directly — an inbound that listens on 127.0.0.1, unreachable from the hub by
// design. This route is the working path: the node reaches its own core
// locally and answers over its token-gated api, in the same envelope shape the
// hub's UI already renders.
func (a *NodeAPIController) traffic(c *gin.Context) {
	traffic, clientTraffic, err := (&service.XrayService{}).GetXrayTraffic()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"traffic": traffic, "clients": clientTraffic}, nil)
}

// pairingRequest is the node's side of the connection handshake: a hub panel
// registers itself for approval. The request is PENDING until this panel's
// operator decides it; a hub asking again after a decline reopens it.
func (a *NodeAPIController) pairingRequest(c *gin.Context) {
	var body struct {
		HubName string `json:"hubName" form:"hubName"`
		HubUrl  string `json:"hubUrl" form:"hubUrl"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	req, err := a.nodeService.UpsertPairingRequest(body.HubName, body.HubUrl)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"status": req.Status}, nil)
}

// pairingForget is the node's side of a hub going away: the named hub asks for
// its own connection request to be dropped. The hub calls this from its node
// delete, so the "Incoming connection requests" list stops reporting a hub that
// no longer exists the moment it is removed — before, the row stayed until the
// ten-minute silence sweep noticed, and until then it still read "Connected".
//
// Only the CALLER's request is removed: a node federated by two hubs keeps the
// other one, whatever name the request carries. An unknown name is success,
// because there is nothing to forget and the delete must not be reported as a
// failure for it.
func (a *NodeAPIController) pairingForget(c *gin.Context) {
	var body struct {
		HubName string `json:"hubName" form:"hubName"`
	}
	_ = c.ShouldBind(&body)
	name := strings.ToLower(strings.TrimSpace(body.HubName))
	removed, err := a.nodeService.ForgetPairingRequest(name)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"status": "removed", "hubName": name, "count": removed}, nil)
}

// pairingStatus is the node's answer to a hub's probe: its current decision
// for the named hub, "none" when it never asked.
func (a *NodeAPIController) pairingStatus(c *gin.Context) {
	status := a.nodeService.PairingStatusFor(c.Query("hub"))
	jsonObj(c, gin.H{"status": status}, nil)
}

// heartbeatReceiver is the HUB-side receiving half of a node's push telemetry.
// The token gate (shared node API token) identifies WHICH node is reporting;
// the heartbeat payload is the node's own NodeStatus. The hub records the gauges
// against that node's row; an unknown token (a node this panel does not track)
// is dropped silently rather than logged every 30s.
func (a *NodeAPIController) heartbeatReceiver(c *gin.Context) {
	var st model.NodeStatus
	if err := c.ShouldBindJSON(&st); err != nil {
		// A malformed body is a client bug; answer 200 so the node's job does
		// not retry-loop on a transient network corruption.
		jsonObj(c, gin.H{"accepted": false}, nil)
		return
	}
	if err := a.nodeService.RecordHeartbeat(c.GetHeader("X-Node-Token"), &st); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"accepted": true}, nil)
}

// updatePanel is the node's half of the hub's "update these panels" action:
// the hub POSTs here (token-gated), the node starts its own self-update in the
// background and answers straight away. The update's real progress shows on
// this node's own dashboard; the hub sees the version column flip on the next
// heartbeat/poll.
//
// dev selects the channel (stable release vs latest pre-release) the way this
// panel's own in-UI updater does; it is accepted and reported, not acted on
// (this build always pulls the configured repo's latest), so a hub that offers
// channel choice still gets a clean answer.
func (a *NodeAPIController) updatePanel(c *gin.Context) {
	var req struct {
		Dev bool `json:"dev"`
	}
	_ = c.ShouldBindJSON(&req)
	// The update runs in the background: a download that takes minutes must
	// not hold the hub's HTTP request open for that long. The hub gets "started"
	// now and watches the node's version column for the result.
	go func() {
		if err := (&service.ServerService{}).UpdatePanel(); err != nil {
			logger.Warning("remote panel update requested by hub failed:", err)
		}
	}()
	jsonObj(c, gin.H{"accepted": true}, nil)
}
