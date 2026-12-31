package controller

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/job"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// TunnelController owns the native tunnel engine's UI surface: the session-gated
// /panel/api/tunnels routes (list / add / update / del / enable / link-test /
// token-gen) and the /panel/tunnels page. The engine's live state (up/down/
// stalled, byte gauges) is the watchdog's job to write onto the rows; this
// controller only mutates the CONFIG and reads the table back.
type TunnelController struct {
	tunnelService service.TunnelService
}

// NewTunnelController wires the routes.
func NewTunnelController(g *gin.RouterGroup) *TunnelController {
	a := &TunnelController{tunnelService: service.TunnelService{}}
	a.initRouter(g)
	return a
}

func (a *TunnelController) initRouter(g *gin.RouterGroup) {
	// The page: the operator's tunnel list + wizard. It carries the Xray
	// settings bit, the same class as node management (fleet-wide config).
	g.GET("/panel/tunnels", requirePerm(model.PermXraySettings), a.page)

	// The management API.
	api := g.Group("/panel/api/tunnels")
	api.Use(requirePerm(model.PermXraySettings))
	api.GET("/list", a.list)
	api.POST("/add", a.save)
	api.POST("/update/:id", a.save)
	api.POST("/del/:id", a.del)
	api.POST("/enable/:id", a.enable)
	api.POST("/linkTest", a.linkTest)
	api.POST("/token/generate", a.generateToken)
	// Tunnel health: one tunnel's recent state transitions (up / stalled /
	// error, with the engine's reason), pruned to the most recent N by the
	// retention job. The operator's "when did this tunnel last stall" view.
	api.GET("/:id/health", a.health)

	// Incoming tunnel requests: the approval inbox for the DESTINATION half.
	// A peer panel asked (through the node API) to open a tunnel to this
	// panel; the operator lists them and approves or denies each one.
	// Approving creates the server-role half here and starts it.
	api.GET("/requests", a.listRequests)
	api.POST("/requests/:id/decide", a.decideRequest)
	// Manual re-ask: the Refresh button retries approvals that never
	// settled (peer down at save time, poll lost on restart). Deduped
	// server-side per row, so hammering Refresh cannot pile up polls.
	api.POST("/reask", a.reask)

	// Setup links: pairing without panel-to-panel HTTP (the BackPack
	// flow). Export renders one tunnel's full spec — token included — as
	// a single paste-anywhere string; import builds this panel's mirror
	// half from a peer's link through the same approval path an HTTP
	// request takes. The approval handshake stays as the automatic
	// convenience; neither half's data plane ever waits on either path.
	api.GET("/:id/setup-link", a.setupLink)
	// Review first, build second: the operator pastes a link, sees what it
	// would create, then confirms. BackPack's "Setup Link → Create This
	// Tunnel" step, with no state change on the first call.
	api.POST("/import-setup-link/preview", a.previewSetupLink)
	api.POST("/import-setup-link", a.importSetupLink)
}

// page renders the tunnel dashboard.
func (a *TunnelController) page(c *gin.Context) {
	html(c, "tunnels.html", "pages.tunnels.title", nil)
}

// list returns the whole table with each row's last engine status.
func (a *TunnelController) list(c *gin.Context) {
	rows, err := a.tunnelService.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

// save creates (on /add) or updates (on /update/:id) one tunnel.
//
// The bind is ShouldBind, not ShouldBindJSON: the browser posts every form
// url-encoded (axios-init.js), and a JSON-only bind read the body "name=..."
// as a JSON literal — the scanner takes the leading 'n' for a null and reports
// "invalid character 'a' in literal null (expecting 'u')", which is what the
// wizard's Save button answered on every click.
func (a *TunnelController) save(c *gin.Context) {
	var t model.TunnelPair
	if err := c.ShouldBind(&t); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// An url-encoded body cannot carry the nested serverAddr object (the form
	// binder does not read the serverAddr[host] bracket keys), so the wizard
	// also sends the peer address as the two flat fields it edits. A JSON
	// caller keeps sending the object; the flat fields only fill in what the
	// object left empty.
	if t.ServerAddr == (model.TunnelAddr{}) {
		if h := strings.TrimSpace(c.PostForm("host")); h != "" {
			p, _ := strconv.Atoi(c.PostForm("port"))
			t.ServerAddr = model.TunnelAddr{Host: h, Port: p}
		}
	}
	// The source/local endpoint is a separate flat field for the same reason:
	// url-encoded forms cannot carry the nested localAddr object. A zero
	// LocalAddr means "legacy/wildcard" and the engine falls back to
	// ServerAddr's host.
	if t.LocalAddr == (model.TunnelAddr{}) {
		if h := strings.TrimSpace(c.PostForm("localHost")); h != "" {
			p, _ := strconv.Atoi(c.PostForm("localPort"))
			t.LocalAddr = model.TunnelAddr{Host: h, Port: p}
		}
	}
	if idText := c.Param("id"); idText != "" {
		id, perr := strconv.Atoi(idText)
		if perr != nil || id <= 0 {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("tunnel id must be a positive integer"))
			return
		}
		t.Id = id
	}
	saved, err := a.tunnelService.Save(&t)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, saved, nil)
}

// del removes one tunnel and stops its engine handle.
func (a *TunnelController) del(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
		return
	}
	if err := a.tunnelService.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.tunnels.deleted"), nil)
}

// enable flips one row's enable flag; the engine follows suit.
func (a *TunnelController) enable(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), perr)
		return
	}
	var body struct {
		Enable bool `json:"enable" form:"enable"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := a.tunnelService.SetEnable(id, body.Enable); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.tunnels.enabled"), nil)
}

// linkTest is the wizard's "which carrier for this route?" probe: one bounded
// dial against the named target, reporting latency, reachability, and the
// recommended transport. It is a READ of the path, not a tunnel mutation.
func (a *TunnelController) linkTest(c *gin.Context) {
	var body struct {
		Host string `json:"host" form:"host"`
		Port int    `json:"port" form:"port"`
	}
	// ShouldBind, not ShouldBindJSON: the wizard posts this url-encoded too
	// (same axios-init.js default as every other form on the panel).
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	res := a.tunnelService.LinkTest(body.Host, body.Port)
	jsonObj(c, res, nil)
}

// generateToken mints a fresh 64-hex-char secret, the same shape a tunnel's
// token field holds. The operator copies it to BOTH ends.
func (a *TunnelController) generateToken(c *gin.Context) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	token := hex.EncodeToString(buf)
	jsonObj(c, gin.H{"token": token}, nil)
}

// listRequests is the approval inbox: every incoming tunnel request the peer
// panels have filed with THIS panel. The Tunnels page renders it above the
// tunnel table; the operator decides each one.
func (a *TunnelController) listRequests(c *gin.Context) {
	rows, err := a.tunnelService.ListTunnelRequests()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

// decideRequest is the operator's call on one incoming tunnel request.
// Approving creates the server-role half here (same token, same transport,
// same forwarded ports, listening on the port the requester dials) and starts
// it, so the tunnel comes up the moment the requester's next dial lands.
func (a *TunnelController) decideRequest(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("tunnel request id must be a positive integer"))
		return
	}
	var body struct {
		Approve bool   `json:"approve" form:"approve"`
		Note    string `json:"note" form:"note"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	req, err := a.tunnelService.DecideTunnelRequest(id, body.Approve, body.Note)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, req, nil)
}

// reask re-runs the approval handshake for every enabled tunnel whose last
// attempt never settled. The polls themselves run in background goroutines
// (deduped per row in the service), so this answers immediately and the
// page reload that follows shows the fresh states as they land.
func (a *TunnelController) reask(c *gin.Context) {
	a.tunnelService.ReaskPendingApprovals(true)
	jsonObj(c, gin.H{"reasked": true}, nil)
}

// health returns one tunnel's recent state transitions, newest first: the
// "when did this tunnel last stall" view the operator opens without the log.
// The limit is in the query (?limit=, default the retention window's cap);
// an empty list is a valid answer (a tunnel that has never transitioned
// since boot has no events to show).
func (a *TunnelController) health(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("tunnel id must be a positive integer"))
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "0"))
	out, err := job.ListTunnelHealthEvents(id, limit)
	jsonObj(c, out, err)
}

// setupLink renders one tunnel as a BackPack-compatible paste-anywhere
// setup link, plus the install/apply lines the wizard shows (its full spec,
// shared token included — the same secret the link carries).
func (a *TunnelController) setupLink(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("tunnel id must be a positive integer"))
		return
	}
	info, err := a.tunnelService.ExportTunnelSetupLinkInfo(id, c.Request.Host)
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, info, nil)
}

// previewSetupLink decodes a pasted link WITHOUT changing anything: the
// operator reviews the settings (token hidden) before confirming.
func (a *TunnelController) previewSetupLink(c *gin.Context) {
	var body struct {
		Link string `json:"link" form:"link"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	info, err := a.tunnelService.SetupLinkPreview(body.Link)
	jsonObj(c, info, err)
}

// importSetupLink builds this panel's mirror half from a peer panel's
// setup link: same token, ports and transport, opposite wire role, started
// at once — no panel-to-panel HTTP, no approval inbox involved.
func (a *TunnelController) importSetupLink(c *gin.Context) {
	var body struct {
		Link string `json:"link" form:"link"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	row, err := a.tunnelService.ImportTunnelSetupLink(body.Link)
	jsonObj(c, row, err)
}
