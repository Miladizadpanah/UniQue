package controller

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// TunnelController owns the Tunnels page. Since 3.3.6 that page is the
// Zefira BackPack model, exactly: a tunnel is a RECORD (name, transport,
// iran_ip ⇄ kharej_ip, tunnel port, forwarded ports in "iran:kharej"
// form, UDP flag, preset, traffic cap, restart schedule, backup hosts)
// plus a minted token, a downloadable BackPack setup guide, a reveal /
// regenerate token pair of actions and a "Check now" probe of the Iran
// side. The tunnel itself is run by the external BackPack binary on both
// servers; the retired native engine's routes are gone from this surface.
type TunnelController struct {
	backpackService service.BackpackService
}

// NewTunnelController wires the routes.
func NewTunnelController(g *gin.RouterGroup) *TunnelController {
	a := &TunnelController{backpackService: service.BackpackService{}}
	a.initRouter(g)
	return a
}

func (a *TunnelController) initRouter(g *gin.RouterGroup) {
	g.GET("/panel/tunnels", requirePerm(model.PermXraySettings), a.page)

	api := g.Group("/panel/api/tunnels")
	api.Use(requirePerm(model.PermXraySettings))
	api.GET("/list", a.list)
	api.POST("/add", a.save)
	api.POST("/update/:id", a.save)
	api.POST("/del/:id", a.del)
	api.POST("/:id/check", a.check)
	api.POST("/:id/reveal-token", a.revealToken)
	api.POST("/:id/regen-token", a.regenToken)
	api.GET("/:id/guide", a.guide)
}

// page renders the BackPack tunnel dashboard.
func (a *TunnelController) page(c *gin.Context) {
	html(c, "tunnels.html", "pages.tunnels.title", nil)
}

// list returns every BackPack tunnel, newest first, tokens scrubbed.
func (a *TunnelController) list(c *gin.Context) {
	rows, err := a.backpackService.List()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

// bpBind binds one tunnel from the browser's url-encoded form (or JSON).
//
// Zefira's field names ride along as aliases (iran_ip / tunnel_port /
// forwarded_ports / ...) so a caller speaking that panel's API shape
// lands in the same row.
func bpBind(c *gin.Context) (*model.BackpackTunnel, error) {
	var t model.BackpackTunnel
	if err := c.ShouldBind(&t); err != nil {
		return nil, err
	}
	alias := func(dst *string, keys ...string) {
		if *dst != "" {
			return
		}
		for _, k := range keys {
			if v := c.PostForm(k); v != "" {
				*dst = v
				return
			}
		}
	}
	alias(&t.IranIp, "iran_ip", "iran")
	alias(&t.KharejIp, "kharej_ip", "kharej")
	alias(&t.ForwardedPorts, "forwarded_ports")
	alias(&t.BackupHosts, "backup_hosts")
	if t.TunnelPort == 0 {
		if v, err := strconv.Atoi(c.PostForm("tunnel_port")); err == nil {
			t.TunnelPort = v
		}
	}
	if !t.UdpForward {
		if v := c.PostForm("udp_forward"); v == "true" || v == "1" {
			t.UdpForward = true
		}
	}
	if t.TrafficLimitGb == 0 {
		if v, err := strconv.Atoi(c.PostForm("traffic_limit_gb")); err == nil {
			t.TrafficLimitGb = v
		}
	}
	if t.RestartHours == 0 {
		if v, err := strconv.Atoi(c.PostForm("restart_hours")); err == nil {
			t.RestartHours = v
		}
	}
	return &t, nil
}

// save creates (on /add) or updates (on /update/:id) one tunnel. On
// create the answer carries the token exactly once (tokenOnce), the way
// Zefira hands it to the operator at creation time.
func (a *TunnelController) save(c *gin.Context) {
	t, err := bpBind(c)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	if idText := c.Param("id"); idText != "" {
		id, perr := strconv.Atoi(idText)
		if perr != nil || id <= 0 {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("tunnel id must be a positive integer"))
			return
		}
		saved, uerr := a.backpackService.Update(&model.BackpackTunnel{
			Id: id, Name: t.Name, Transport: t.Transport, IranIp: t.IranIp,
			KharejIp: t.KharejIp, TunnelPort: t.TunnelPort,
			ForwardedPorts: t.ForwardedPorts, UdpForward: t.UdpForward,
			Preset: t.Preset, TrafficLimitGb: t.TrafficLimitGb,
			RestartHours: t.RestartHours, BackupHosts: t.BackupHosts,
		})
		if uerr != nil {
			bpErr(c, uerr)
			return
		}
		jsonObj(c, saved, nil)
		return
	}
	saved, tokenOnce, cerr := a.backpackService.Create(t)
	if cerr != nil {
		bpErr(c, cerr)
		return
	}
	saved.Token = ""
	jsonObj(c, gin.H{"tunnel": saved, "tokenOnce": tokenOnce}, nil)
}

// bpErr maps service errors onto the panel's message shape, keeping
// Zefira's distinctions (duplicate name reads as its own message).
func bpErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrBackpackExists):
		jsonMsg(c, "A tunnel with this name already exists", err)
	case errors.Is(err, service.ErrBackpackNotFound):
		jsonMsg(c, "Tunnel not found", err)
	default:
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
	}
}

func bpId(c *gin.Context) (int, bool) {
	id, perr := strconv.Atoi(c.Param("id"))
	if perr != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), common.NewError("tunnel id must be a positive integer"))
		return 0, false
	}
	return id, true
}

// del removes one tunnel.
func (a *TunnelController) del(c *gin.Context) {
	id, ok := bpId(c)
	if !ok {
		return
	}
	if err := a.backpackService.Delete(id); err != nil {
		bpErr(c, err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.tunnels.deleted"), nil)
}

// check probes the Iran side now and stamps the row.
func (a *TunnelController) check(c *gin.Context) {
	id, ok := bpId(c)
	if !ok {
		return
	}
	res, err := a.backpackService.Check(id)
	if err != nil {
		bpErr(c, err)
		return
	}
	jsonObj(c, res, nil)
}

// revealToken returns the stored token (copy-token action).
func (a *TunnelController) revealToken(c *gin.Context) {
	id, ok := bpId(c)
	if !ok {
		return
	}
	token, err := a.backpackService.RevealToken(id)
	if err != nil {
		bpErr(c, err)
		return
	}
	jsonObj(c, gin.H{"token": token}, nil)
}

// regenToken mints a fresh token; the old one dies immediately.
func (a *TunnelController) regenToken(c *gin.Context) {
	id, ok := bpId(c)
	if !ok {
		return
	}
	token, err := a.backpackService.RegenToken(id)
	if err != nil {
		bpErr(c, err)
		return
	}
	jsonObj(c, gin.H{"token": token}, nil)
}

var bpGuideNameRe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// guide downloads the BackPack setup guide as a plain-text attachment,
// exactly Zefira's filename shape: backpack-setup-<name>.txt.
func (a *TunnelController) guide(c *gin.Context) {
	id, ok := bpId(c)
	if !ok {
		return
	}
	text, name, err := a.backpackService.Guide(id)
	if err != nil {
		bpErr(c, err)
		return
	}
	safe := bpGuideNameRe.ReplaceAllString(name, "")
	if safe == "" {
		safe = "tunnel"
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"backpack-setup-%s.txt\"", safe))
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(text))
}
