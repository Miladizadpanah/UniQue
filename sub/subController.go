package sub

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/web/service"

	"github.com/gin-gonic/gin"
)

// expandSubPagePlaceholders renders the operator's custom sub-page template:
// the panel's placeholders ({USER}, {REMAINING}, {TOTAL}, ...) are expanded
// against the page data and the link list, and the result is wrapped in a
// minimal document so a fragment the operator pasted (no <html>) still renders
// as a full page. The built-in subpage.html's design tokens are inlined so a
// custom page that references var(--bg) and friends still looks like the
// panel.
func expandSubPagePlaceholders(tmpl string, page PageData, subs []string) string {
	remaining := page.Remained
	if remaining == "" {
		remaining = "∞"
	}
	repl := map[string]string{
		"{USER}":       page.SId,
		"{REMAINING}":  remaining,
		"{TOTAL}":      page.Total,
		"{USED}":       page.Used,
		"{UPLOAD}":     page.Upload,
		"{DOWNLOAD}":   page.Download,
		"{EXPIRE}":     fmt.Sprintf("%d", page.Expire),
		"{SUB_URL}":    page.SubUrl,
		"{SUB_JSON}":   page.SubJsonUrl,
		"{SUB_CLASH}":  page.SubClashUrl,
		"{BASE_URL}":   page.Host,
	}
	out := tmpl
	for k, v := range repl {
		out = strings.ReplaceAll(out, k, v)
	}
	// The individual links, one per line, as a preformatted block: the
	// operator's template can drop {{LINKS}} anywhere and get the full list.
	linksBlock := ""
	for _, s := range subs {
		linksBlock += s + "\n"
	}
	out = strings.ReplaceAll(out, "{LINKS}", linksBlock)
	// Subscription balancer mirrors + Happ import link (3.4.0): the
	// operator's mirror sub bases, rendered as extra subscription URLs
	// for the same sub id, and a happ:// import link when enabled.
	balancers, happ := "", ""
	if st, err := (&service.SettingService{}).GetAllSetting(); err == nil {
		if st.SubBalancerEnable && strings.TrimSpace(st.SubBalancerUrls) != "" {
			for _, m := range strings.Split(st.SubBalancerUrls, ",") {
				m = strings.TrimSuffix(strings.TrimSpace(m), "/")
				if m != "" {
					balancers += m + "/" + page.SId + "\n"
				}
			}
		}
		if st.HappLinkEnable && page.SubUrl != "" {
			happ = "happ://add/" + page.SubUrl
		}
	}
	out = strings.ReplaceAll(out, "{SUB_BALANCERS}", balancers)
	out = strings.ReplaceAll(out, "{HAPP_LINK}", happ)
	// A bare fragment (no <html>) is wrapped in the panel's own skeleton so
	// the design tokens and the subpage's asset bootstrapping still load. A
	// full document the operator wrote is served as-is.
	if !strings.Contains(strings.ToLower(out), "<html") {
		out = subPageSkeleton(out, page.BasePath)
	}
	return out
}

// subPageSkeleton wraps a custom fragment in the panel's sub-page shell: the
// design-token CSS and the subscription.js bootstrap, so the fragment's
// var(--*) references and Vue bindings still work. The operator's content is
// the <main> body; everything around it is the panel's.
func subPageSkeleton(body, basePath string) string {
	return `<!doctype html>
<html>
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Subscription</title>
<style>
:root{--bg:#0b0f17;--surface:#121826;--surface-2:#0f1420;--border:#1f2a3d;
--text:#e6edf7;--text-2:#9aa7bd;--text-3:#5f6d84;--accent:#4f8cff;
--accent-weak:rgba(79,140,255,.16);--ok:#2fbf71;--error:#e5484d;
--radius-lg:14px;--radius-md:10px;--radius-sm:7px;--sp-1:4px;--sp-2:8px;
--sp-3:12px;--sp-4:16px;--sp-5:24px;--fs-sm:13px;--fs-md:15px;--shadow-sm:0 1px 2px rgba(0,0,0,.4)}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--text);
font:14px/1.5 system-ui,Segoe UI,Roboto,sans-serif}
.sub-wrap{max-width:560px;margin:0 auto;padding:24px 16px}
.sub-card{background:var(--surface);border:1px solid var(--border);border-radius:var(--radius-lg);
padding:16px;margin-bottom:12px}
.sub-card pre{white-space:pre-wrap;word-break:break-all;font:12px/1.5 ui-monospace,monospace;
color:var(--text-2);margin:0}
.sub-hero{background:linear-gradient(135deg,var(--accent),#7a5cff);color:#fff;
border-radius:var(--radius-lg);padding:20px;margin-bottom:12px}
</style>
</head>
<body>
<div class="sub-wrap">` + body + `</div>
</body>
</html>`
}

// SUBController handles HTTP requests for subscription links and JSON configurations.
type SUBController struct {
	subTitle         string
	subSupportUrl    string
	subProfileUrl    string
	subAnnounce      string
	subEnableRouting bool
	subRoutingRules  string
	subPath          string
	subJsonPath      string
	subClashPath     string
	jsonEnabled      bool
	clashEnabled     bool
	subEncrypt       bool
	updateInterval   string
	// subPageTemplate is the operator's custom subscriber-page HTML ("" = the
	// built-in subpage.html). Served with the panel's placeholders expanded.
	subPageTemplate string

	subService      *SubService
	subJsonService  *SubJsonService
	subClashService *SubClashService
}

// NewSUBController creates a new subscription controller with the given configuration.
func NewSUBController(
	g *gin.RouterGroup,
	subPath string,
	jsonPath string,
	clashPath string,
	jsonEnabled bool,
	clashEnabled bool,
	encrypt bool,
	showInfo bool,
	rModel string,
	update string,
	jsonFragment string,
	jsonNoise string,
	jsonMux string,
	jsonRules string,
	subTitle string,
	subSupportUrl string,
	subProfileUrl string,
	subAnnounce string,
	subEnableRouting bool,
	subRoutingRules string,
	// The operator's custom subscriber-page HTML, or "" for the built-in page.
	// Served per-request (a setting change shows up on the next link open, no
	// restart), with the panel's placeholders expanded.
	subPageTemplate string,
) *SUBController {
	sub := NewSubService(showInfo, rModel)
	a := &SUBController{
		subTitle:         subTitle,
		subSupportUrl:    subSupportUrl,
		subProfileUrl:    subProfileUrl,
		subAnnounce:      subAnnounce,
		subEnableRouting: subEnableRouting,
		subRoutingRules:  subRoutingRules,
		subPath:          subPath,
		subJsonPath:      jsonPath,
		subClashPath:     clashPath,
		jsonEnabled:      jsonEnabled,
		clashEnabled:     clashEnabled,
		subEncrypt:       encrypt,
		updateInterval:   update,
		subPageTemplate:  subPageTemplate,

		subService:      sub,
		subJsonService:  NewSubJsonService(jsonFragment, jsonNoise, jsonMux, jsonRules, sub),
		subClashService: NewSubClashService(sub),
	}
	a.initRouter(g)
	return a
}

// initRouter registers HTTP routes for subscription links and JSON endpoints
// on the provided router group.
func (a *SUBController) initRouter(g *gin.RouterGroup) {
	gLink := g.Group(a.subPath)
	gLink.GET(":subid", a.subs)
	// Client config downloads offered by the subscriber page (OpenVPN .ovpn, wg-c/awg
	// .conf). Under the raw sub path so it inherits the same host, port and base path,
	// and so the subId stays the only credential involved.
	gLink.GET(":subid/configs/:key", a.subConfig)
	if a.jsonEnabled {
		gJson := g.Group(a.subJsonPath)
		gJson.GET(":subid", a.subJsons)
	}
	if a.clashEnabled {
		gClash := g.Group(a.subClashPath)
		gClash.GET(":subid", a.subClashs)
	}
}

// subs handles HTTP requests for subscription links, returning either HTML page or base64-encoded subscription data.
func (a *SUBController) subs(c *gin.Context) {
	subId := c.Param("subid")
	scheme, host, hostWithPort, hostHeader := a.subService.ResolveRequest(c)
	// getSubs rather than GetSubs: it also carries the account's delayed-start
	// deadline, which the folded traffic deliberately reports as 0 (the HTTP header
	// has to). Only the subscriber PAGE needs it.
	res, err := a.subService.getSubs(subId, host, c.GetHeader("X-Hwid"))
	subs, lastOnline, traffic := res.links, res.lastOnline, res.traffic
	// An empty link list is NOT an error: an account whose only inbounds are wg-c/awg
	// has real usage and a real expiry to report, but no single-line raw form (its
	// config comes from the Clash sub). Erroring here would hide the traffic/days page
	// from exactly those accounts. getSubs already errors when the subId matches nothing.
	if err != nil {
		c.String(400, "Error!")
	} else {
		result := ""
		for _, sub := range subs {
			result += sub + "\n"
		}

		// If the request expects HTML (e.g., browser) or explicitly asked (?html=1 or ?view=html), render the info page here
		accept := c.GetHeader("Accept")
		if strings.Contains(strings.ToLower(accept), "text/html") || c.Query("html") == "1" || strings.EqualFold(c.Query("view"), "html") {
			// Build page data in service
			subURL, subJsonURL, subClashURL := a.subService.BuildURLs(scheme, hostWithPort, a.subPath, a.subJsonPath, a.subClashPath, subId)
			if !a.jsonEnabled {
				subJsonURL = ""
			}
			if !a.clashEnabled {
				subClashURL = ""
			}
			// Get base_path from context (set by middleware)
			basePath, exists := c.Get("base_path")
			if !exists {
				basePath = "/"
			}
			// Add subId to base_path for asset URLs
			basePathStr := basePath.(string)
			if basePathStr == "/" {
				basePathStr = "/" + subId + "/"
			} else {
				// Remove trailing slash if exists, add subId, then add trailing slash
				basePathStr = strings.TrimRight(basePathStr, "/") + "/" + subId + "/"
			}
			page := a.subService.BuildPageData(subId, hostHeader, traffic, lastOnline, subs, subURL, subJsonURL, subClashURL, basePathStr)
			// "N days from first use": the deadline is stored as a NEGATIVE number of
			// milliseconds until the account is first used, and the fold above reports
			// that as 0. Turn it into whole days so the page can say the same thing the
			// panel's own client list says instead of "No expiry".
			if res.delayedStartMs < 0 {
				page.ExpireDelayDays = -res.delayedStartMs / (24 * 60 * 60 * 1000)
			}
			// OpenVPN and WireGuard cannot be set up from a link: the page offers their
			// config files as downloads. Rendered only for the browser view, since a
			// subscription client has no use for them.
			page.Configs = a.subService.ConfigLinks(subId, host, scheme, hostWithPort, a.subPath)
			// The operator's custom subscriber page, when set: it is served verbatim
			// with the panel's placeholders expanded, instead of the built-in page.
			// A blank template falls through to the built-in c.HTML render below.
			// The custom HTML is NOT parsed as a Go template: it is the operator's
			// own document, and running it through html/template would turn any
			// unescaped {{...}} in it into a 500. Placeholders are plain strings.
			if strings.TrimSpace(a.subPageTemplate) != "" {
				c.Header("Content-Type", "text/html; charset=utf-8")
				c.String(200, expandSubPagePlaceholders(a.subPageTemplate, page, subs))
				return
			}
			c.HTML(200, "subpage.html", gin.H{
				"title":           "subscription.title",
				"cur_ver":         config.GetVersion(),
				"asset_ver":       config.GetAssetVersion(),
				"base_path":       page.BasePath,
				"sId":             page.SId,
				"download":        page.Download,
				"upload":          page.Upload,
				"total":           page.Total,
				"used":            page.Used,
				"remained":        page.Remained,
				"expire":          page.Expire,
				"expireDelayDays": page.ExpireDelayDays,
				"lastOnline":      page.LastOnline,
				"datepicker":      page.Datepicker,
				"downloadByte":    page.DownloadByte,
				"uploadByte":      page.UploadByte,
				"totalByte":       page.TotalByte,
				"subUrl":          page.SubUrl,
				"subJsonUrl":      page.SubJsonUrl,
				"subClashUrl":     page.SubClashUrl,
				"result":          page.Result,
				"configs":         page.Configs,
				"host":            page.Host,
			})
			return
		}

		// Add headers
		header := fmt.Sprintf("upload=%d; download=%d; total=%d; expire=%d", traffic.Up, traffic.Down, traffic.Total, traffic.ExpiryTime/1000)
		profileUrl := a.subProfileUrl
		if profileUrl == "" {
			profileUrl = fmt.Sprintf("%s://%s%s", scheme, hostWithPort, c.Request.RequestURI)
		}
		a.ApplyCommonHeaders(c, header, a.updateInterval, a.subTitle, a.subSupportUrl, profileUrl, a.subAnnounce, a.subEnableRouting, a.subRoutingRules)

		if a.subEncrypt {
			c.String(200, base64.StdEncoding.EncodeToString([]byte(result)))
		} else {
			c.String(200, result)
		}
	}
}

// subConfig serves one client config file (an OpenVPN .ovpn or a WireGuard/AmneziaWG
// .conf) for the account behind the subId. The key names an inbound and variant; anything
// that does not resolve to a config this subscription owns is a flat 404, so the route
// says nothing about inbounds the caller has no subId for.
func (a *SUBController) subConfig(c *gin.Context) {
	subId := c.Param("subid")
	_, host, _, _ := a.subService.ResolveRequest(c)
	cfg, ok := a.subService.ConfigFile(subId, host, c.Param("key"))
	if !ok {
		c.String(404, "Not found")
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", cfg.Filename))
	c.Data(200, cfg.ContentType+"; charset=utf-8", []byte(cfg.Content))
}

// subJsons handles HTTP requests for JSON subscription configurations.
func (a *SUBController) subJsons(c *gin.Context) {
	subId := c.Param("subid")
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	jsonSub, header, err := a.subJsonService.GetJson(subId, host)
	if err != nil || len(jsonSub) == 0 {
		c.String(400, "Error!")
	} else {
		profileUrl := a.subProfileUrl
		if profileUrl == "" {
			profileUrl = fmt.Sprintf("%s://%s%s", scheme, hostWithPort, c.Request.RequestURI)
		}
		a.ApplyCommonHeaders(c, header, a.updateInterval, a.subTitle, a.subSupportUrl, profileUrl, a.subAnnounce, a.subEnableRouting, a.subRoutingRules)

		c.String(200, jsonSub)
	}
}

func (a *SUBController) subClashs(c *gin.Context) {
	subId := c.Param("subid")
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	clashSub, header, err := a.subClashService.GetClash(subId, host)
	if err != nil || len(clashSub) == 0 {
		c.String(400, "Error!")
	} else {
		profileUrl := a.subProfileUrl
		if profileUrl == "" {
			profileUrl = fmt.Sprintf("%s://%s%s", scheme, hostWithPort, c.Request.RequestURI)
		}
		a.ApplyCommonHeaders(c, header, a.updateInterval, a.subTitle, a.subSupportUrl, profileUrl, a.subAnnounce, a.subEnableRouting, a.subRoutingRules)
		c.Data(200, "application/yaml; charset=utf-8", []byte(clashSub))
	}
}

// ApplyCommonHeaders sets common HTTP headers for subscription responses including user info, update interval, and profile title.
func (a *SUBController) ApplyCommonHeaders(
	c *gin.Context,
	header,
	updateInterval,
	profileTitle string,
	profileSupportUrl string,
	profileUrl string,
	profileAnnounce string,
	profileEnableRouting bool,
	profileRoutingRules string,
) {
	c.Writer.Header().Set("Subscription-Userinfo", header)
	c.Writer.Header().Set("Profile-Update-Interval", updateInterval)

	//Basics
	if profileTitle != "" {
		c.Writer.Header().Set("Profile-Title", "base64:"+base64.StdEncoding.EncodeToString([]byte(profileTitle)))
	}
	if profileSupportUrl != "" {
		c.Writer.Header().Set("Support-Url", profileSupportUrl)
	}
	if profileUrl != "" {
		c.Writer.Header().Set("Profile-Web-Page-Url", profileUrl)
	}
	if profileAnnounce != "" {
		c.Writer.Header().Set("Announce", "base64:"+base64.StdEncoding.EncodeToString([]byte(profileAnnounce)))
	}

	//Advanced (Happ)
	c.Writer.Header().Set("Routing-Enable", strconv.FormatBool(profileEnableRouting))
	if profileRoutingRules != "" {
		c.Writer.Header().Set("Routing", profileRoutingRules)
	}
}
