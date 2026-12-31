package controller

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// FeaturesController owns the 3.4.0 feature wave's UI surface (Zefira +
// new-3x-ui parity): the audit log viewer, client templates, Telegram
// shop plans, the AI assistant chat, the in-panel API reference, the MCP
// endpoint info, and test sends for the Discord/email channels. The
// settings themselves (providers, webhooks, SMTP, branding...) live in
// the normal Settings page; this page is where their data is managed.
type FeaturesController struct {
	auditSvc    service.AuditService
	templateSvc service.ClientTemplateService
	shopSvc     service.ShopPlanService
	settingSvc  service.SettingService
}

// NewFeaturesController wires the routes.
func NewFeaturesController(g *gin.RouterGroup) *FeaturesController {
	a := &FeaturesController{}
	a.initRouter(g)
	return a
}

func (a *FeaturesController) initRouter(g *gin.RouterGroup) {
	g.GET("/panel/features", requirePerm(model.PermXraySettings), a.page)
	// TetraPay gateway webhook (key-gated, no session).
	g.POST("/shop/tetrapay/callback", a.TetraPayCallback)

	api := g.Group("/panel/api/features")
	api.Use(requirePerm(model.PermXraySettings))
	// Audit log
	api.GET("/audit", a.auditList)
	// Client templates
	api.GET("/templates", a.templateList)
	api.POST("/templates/add", a.templateSave)
	api.POST("/templates/update/:id", a.templateSave)
	api.POST("/templates/del/:id", a.templateDel)
	// Telegram shop plans
	api.GET("/shop/plans", a.shopList)
	api.POST("/shop/plans/add", a.shopSave)
	api.POST("/shop/plans/update/:id", a.shopSave)
	api.POST("/shop/plans/del/:id", a.shopDel)
	// AI assistant
	api.POST("/ai/chat", a.aiChat)
	// Notification channel tests
	api.POST("/notify/test-discord", a.testDiscord)
	api.POST("/notify/test-email", a.testEmail)
	// API reference data (the docs tab renders this)
	api.GET("/api-docs", a.apiDocs)
}


// TetraPayCallback settles a shop order from the gateway's webhook.
// It is not session-gated (the gateway has no panel login); the shared
// API key in the Authorization header is the credential, and delivery
// is idempotent, so a replayed "paid" is a no-op.
func (a *FeaturesController) TetraPayCallback(c *gin.Context) {
	settings, err := a.settingSvc.GetAllSetting()
	if err != nil || settings.TetraPayApiKey == "" ||
		c.GetHeader("Authorization") != "Bearer "+settings.TetraPayApiKey {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	var body struct {
		InvoiceId string `json:"invoiceId"`
		Id        string `json:"id"`
		Status    string `json:"status"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": "bad request"})
		return
	}
	invoice := body.InvoiceId
	if invoice == "" {
		invoice = body.Id
	}
	if body.Status != "" && body.Status != "paid" {
		c.JSON(200, gin.H{"ok": true, "ignored": body.Status})
		return
	}
	email, err := service.TetraPayMarkPaid(invoice)
	if err != nil {
		c.JSON(404, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true, "email": email})
}

func (a *FeaturesController) page(c *gin.Context) {
	html(c, "features.html", "pages.features.title", nil)
}

// ---- audit ------------------------------------------------------------

func (a *FeaturesController) auditList(c *gin.Context) {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "200"))
	rows, err := a.auditSvc.List(limit, c.Query("admin"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

// ---- client templates ---------------------------------------------------

func (a *FeaturesController) templateList(c *gin.Context) {
	rows, err := a.templateSvc.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

func (a *FeaturesController) templateSave(c *gin.Context) {
	var t model.ClientTemplate
	if err := c.ShouldBind(&t); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if idText := c.Param("id"); idText != "" {
		id, perr := strconv.Atoi(idText)
		if perr != nil || id <= 0 {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("template id must be a positive integer"))
			return
		}
		t.Id = id
	}
	saved, err := a.templateSvc.Save(&t)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, saved, nil)
}

func (a *FeaturesController) templateDel(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("template id must be a positive integer"))
		return
	}
	if err := a.templateSvc.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.features.deleted"), nil)
}

// ---- shop plans ---------------------------------------------------------

func (a *FeaturesController) shopList(c *gin.Context) {
	rows, err := a.shopSvc.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

func (a *FeaturesController) shopSave(c *gin.Context) {
	var p model.ShopPlan
	if err := c.ShouldBind(&p); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if idText := c.Param("id"); idText != "" {
		id, perr := strconv.Atoi(idText)
		if perr != nil || id <= 0 {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("plan id must be a positive integer"))
			return
		}
		p.Id = id
	}
	saved, err := a.shopSvc.Save(&p)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, saved, nil)
}

func (a *FeaturesController) shopDel(c *gin.Context) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("plan id must be a positive integer"))
		return
	}
	if err := a.shopSvc.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.features.deleted"), nil)
}

// ---- feature settings -----------------------------------------------------

func (a *FeaturesController) featureSettingsGet(c *gin.Context) {
	out, err := a.settingSvc.FeatureSettings()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, out, nil)
}

func (a *FeaturesController) featureSettingsSave(c *gin.Context) {
	values := map[string]string{}
	// The browser posts url-encoded keys (one per setting).
	if err := c.Request.ParseForm(); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	for key := range c.Request.PostForm {
		values[key] = c.PostForm(key)
	}
	if len(values) == 0 {
		// JSON callers send the map directly.
		if err := c.ShouldBindJSON(&values); err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
			return
		}
	}
	if err := a.settingSvc.SaveFeatureSettings(values); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.features.saved"), nil)
}

// ---- AI -----------------------------------------------------------------

func (a *FeaturesController) aiChat(c *gin.Context) {
	var body struct {
		Messages []service.AiMessage `json:"messages" form:"messages"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	reply, err := service.AiChat(body.Messages)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, gin.H{"reply": reply}, nil)
}

// ---- notification tests ---------------------------------------------------

func (a *FeaturesController) testDiscord(c *gin.Context) {
	settings, err := a.settingSvc.GetAllSetting()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if settings.DiscordWebhookUrl == "" {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("Discord webhook URL is not set"))
		return
	}
	if err := service.SendDiscord(settings.DiscordWebhookUrl, "[UniQue] Discord notifications are connected."); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.features.testSent"), nil)
}

func (a *FeaturesController) testEmail(c *gin.Context) {
	event := service.NewWebhookEvent("test.email", "panel", map[string]any{"message": "Email notifications are connected."})
	service.FanOutNotifyChannels(event)
	jsonMsg(c, I18nWeb(c, "pages.features.testSent"), nil)
}

// ---- API reference --------------------------------------------------------

// apiDocs is the data behind the in-panel API reference tab (new-3x-ui
// parity): the panel's own REST surface, grouped, with the auth model.
func (a *FeaturesController) apiDocs(c *gin.Context) {
	jsonObj(c, gin.H{
		"auth": "Session cookie for the panel UI, or a scoped API token (Settings -> API tokens) as a Bearer token for automation. The MCP endpoint at /mcp accepts the same scoped tokens.",
		"groups": []gin.H{
			{"name": "Inbounds", "routes": []string{"GET /panel/api/inbounds/list", "POST /panel/api/inbounds/add", "POST /panel/api/inbounds/update/:id", "POST /panel/api/inbounds/del/:id"}},
			{"name": "Clients", "routes": []string{"GET /panel/api/clients/list", "POST /panel/api/clients/add", "POST /panel/api/clients/update/:id", "POST /panel/api/clients/del/:id"}},
			{"name": "BackPack tunnels", "routes": []string{"GET /panel/api/tunnels/list", "POST /panel/api/tunnels/add", "POST /panel/api/tunnels/:id/check", "GET /panel/api/tunnels/:id/guide"}},
			{"name": "Nodes", "routes": []string{"GET /panel/api/nodes/list", "POST /panel/api/nodes/add"}},
			{"name": "Features (3.4.0)", "routes": []string{"GET /panel/api/features/audit", "GET /panel/api/features/templates", "POST /panel/api/features/templates/add", "GET /panel/api/features/shop/plans", "POST /panel/api/features/ai/chat"}},
			{"name": "MCP", "routes": []string{"POST /mcp (JSON-RPC 2.0: tools/list, tools/call)"}},
		},
	}, nil)
}
