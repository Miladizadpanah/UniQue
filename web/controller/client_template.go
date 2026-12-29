package controller

import (
	"errors"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"

	"github.com/gin-gonic/gin"
)

var errTemplateNoTargets = errors.New("no target inbounds: pick some, or set defaults on the template")

// clientTemplateService owns client templates (see web/service/client_template.go).
var clientTemplateService service.ClientTemplateService

// ClientTemplatesController serves the Client templates surface: CRUD over
// the named presets, plus the three ways a preset becomes clients — mint
// one, mint a numbered batch, or apply onto an existing client.
//
// Permission shape: templates are panel configuration, so their CRUD sits
// behind PermEditInbound (the same bit the client groups use). Minting is
// PermCreateClient, applying onto an existing client is PermEditClient —
// the same bits the ordinary add/update client routes carry, since the
// writes underneath are the same writes. Every inbound a mint targets is
// ownership-checked before the service runs (the target is a body field,
// so no route guard can see it).
type ClientTemplatesController struct {
	BaseController
}

func NewClientTemplatesController(g *gin.RouterGroup) *ClientTemplatesController {
	a := &ClientTemplatesController{}
	a.initRouter(g)
	return a
}

func (a *ClientTemplatesController) initRouter(g *gin.RouterGroup) {
	g.GET("/list", a.list)
	g.POST("/add", requirePerm(model.PermEditInbound), a.add)
	g.POST("/update", requirePerm(model.PermEditInbound), a.update)
	g.POST("/del/:id", requirePerm(model.PermEditInbound), a.del)
	g.POST("/createClient", requirePerm(model.PermCreateClient), a.createClient)
	g.POST("/bulkCreate", requirePerm(model.PermCreateClient), a.bulkCreate)
	g.POST("/apply", requirePerm(model.PermEditClient), a.apply)
}

// list returns every template. Scoping (who may see which) is the group
// gate's job (PermAccessInbounds, applied where the group is mounted);
// templates hold no per-admin data — a preset is a preset.
func (a *ClientTemplatesController) list(c *gin.Context) {
	rows, err := clientTemplateService.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

func (a *ClientTemplatesController) add(c *gin.Context) {
	var tpl model.ClientTemplate
	if err := c.ShouldBind(&tpl); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	tpl.Id = 0
	if err := clientTemplateService.Create(&tpl); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	a.listUpdated(c)
}

func (a *ClientTemplatesController) update(c *gin.Context) {
	var tpl model.ClientTemplate
	if err := c.ShouldBind(&tpl); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := clientTemplateService.Update(&tpl); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	a.listUpdated(c)
}

func (a *ClientTemplatesController) del(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if err := clientTemplateService.Delete(id); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	a.listUpdated(c)
}

// listUpdated answers a write with the whole list, the clients-groups
// convention: the page re-renders the template panel as one unit.
func (a *ClientTemplatesController) listUpdated(c *gin.Context) {
	rows, err := clientTemplateService.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

// parseTemplateInboundIds reads the create bodies' target list: a
// comma-separated string ("3,7,12"), empty meaning "the template's
// defaults". The panel posts form-urlencoded, which has no faithful
// array encoding, so the list travels as one field everywhere (the
// inbound-groups convention).
func parseTemplateInboundIds(raw string) ([]int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var ids []int
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, err
		}
		ids = append(ids, n)
	}
	return ids, nil
}

// targetsFor resolves the inbound set a create body names (or the
// template's defaults) and asserts the caller owns every one of them.
func (a *ClientTemplatesController) targetsFor(c *gin.Context, tplId int, posted []int) ([]int, bool) {
	tpl, err := clientTemplateService.Get(tplId)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return nil, false
	}
	targets := posted
	if len(targets) == 0 {
		targets = clientTemplateService.TemplateInboundIds(tpl)
	}
	if len(targets) == 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errTemplateNoTargets)
		return nil, false
	}
	if !(&InboundController{}).callerOwnsInbounds(c, targets) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), errNotOwned)
		return nil, false
	}
	return targets, true
}

func (a *ClientTemplatesController) createClient(c *gin.Context) {
	var body struct {
		TemplateId int    `form:"templateId" json:"templateId"`
		Email      string `form:"email" json:"email"`
		InboundIds string `form:"inboundIds" json:"inboundIds"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	posted, err := parseTemplateInboundIds(body.InboundIds)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	targets, ok := a.targetsFor(c, body.TemplateId, posted)
	if !ok {
		return
	}
	res, err := clientTemplateService.CreateClientFromTemplate(body.TemplateId, body.Email, targets)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, res, nil)
}

func (a *ClientTemplatesController) bulkCreate(c *gin.Context) {
	var body struct {
		TemplateId  int    `form:"templateId" json:"templateId"`
		Count       int    `form:"count" json:"count"`
		StartNumber int    `form:"startNumber" json:"startNumber"`
		InboundIds  string `form:"inboundIds" json:"inboundIds"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	posted, err := parseTemplateInboundIds(body.InboundIds)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	targets, ok := a.targetsFor(c, body.TemplateId, posted)
	if !ok {
		return
	}
	res, err := clientTemplateService.BulkCreateFromTemplate(body.TemplateId, body.Count, body.StartNumber, targets)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, res, nil)
}

func (a *ClientTemplatesController) apply(c *gin.Context) {
	var body struct {
		TemplateId int    `form:"templateId" json:"templateId"`
		Email      string `form:"email" json:"email"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	// The account's inbounds are the write's real targets; the caller
	// must own all of them or the apply refuses whole (a partial apply
	// would silently re-plan only the caller's half of a shared client).
	ids, err := clientTemplateService.InboundIdsForEmail(body.Email)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if !(&InboundController{}).callerOwnsInbounds(c, ids) {
		jsonMsg(c, I18nWeb(c, "pages.inbounds.notFound"), errNotOwned)
		return
	}
	updated, err := clientTemplateService.ApplyToClient(body.TemplateId, body.Email)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, map[string]any{"email": body.Email, "updated": updated}, nil)
}

// keep session imported for parity with sibling controllers' user reads.
var _ = session.GetLoginUser
