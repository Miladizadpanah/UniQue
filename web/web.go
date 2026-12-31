// Package web provides the main web server implementation for the vpn-ui panel,
// including HTTP/HTTPS serving, routing, templates, and background job scheduling.
package web

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"embed"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/controller"
	"github.com/mhsanaei/3x-ui/v2/web/job"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
	"github.com/mhsanaei/3x-ui/v2/web/middleware"
	"github.com/mhsanaei/3x-ui/v2/web/network"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/service/tunnel"
	"github.com/mhsanaei/3x-ui/v2/web/websocket"

	"github.com/gin-contrib/gzip"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"
)

//go:embed assets
var assetsFS embed.FS

//go:embed html/*
var htmlFS embed.FS

//go:embed translation/*
var i18nFS embed.FS

var startTime = time.Now()

type wrapAssetsFS struct {
	embed.FS
}

func (f *wrapAssetsFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open("assets/" + name)
	if err != nil {
		return nil, err
	}
	return &wrapAssetsFile{
		File: file,
	}, nil
}

type wrapAssetsFile struct {
	fs.File
}

func (f *wrapAssetsFile) Stat() (fs.FileInfo, error) {
	info, err := f.File.Stat()
	if err != nil {
		return nil, err
	}
	return &wrapAssetsFileInfo{
		FileInfo: info,
	}, nil
}

type wrapAssetsFileInfo struct {
	fs.FileInfo
}

func (f *wrapAssetsFileInfo) ModTime() time.Time {
	return startTime
}

// EmbeddedHTML returns the embedded HTML templates filesystem for reuse by other servers.
func EmbeddedHTML() embed.FS {
	return htmlFS
}

// EmbeddedAssets returns the embedded assets filesystem for reuse by other servers.
func EmbeddedAssets() embed.FS {
	return assetsFS
}

// Server represents the main web server for the vpn-ui panel with controllers, services, and scheduled jobs.
type Server struct {
	httpServer *http.Server
	listener   net.Listener

	index   *controller.IndexController
	panel   *controller.XUIController
	api     *controller.APIController
	node    *controller.NodeController
	nodeAPI *controller.NodeAPIController
	tunnel  *controller.TunnelController
	ws      *controller.WebSocketController

	xrayService        service.XrayService
	settingService     service.SettingService
	radiusService      service.RadiusService
	l2tpService        service.L2tpService
	pptpService        service.PptpService
	openvpnService     service.OpenVpnService
	ocservService      service.OcservService
	sstpService        service.SstpService
	ikev2Service       service.Ikev2Service
	wgcService         service.WgcService
	awgService         service.AwgService
	greService         service.GreService
	mtprotoService     service.MtprotoService
	sshService         service.SshService
	sshOutboundService service.SshOutboundService
	vpnOutboundService service.VpnOutboundService
	tgbotService       service.Tgbot
	customGeoService   *service.CustomGeoService

	wsHub *websocket.Hub

	cron     *cron.Cron
	schedule *guardedJobs

	ctx    context.Context
	cancel context.CancelFunc
}

// guardedCron wraps a scheduler so every job it runs is protected from its own
// panic. robfig/cron executes each job on a bare goroutine: no recover, and a
// panic there is fatal to the process. Since this panel's own children — Xray
// and every VPN daemon — are MANAGEED by that process, a panic in any job takes
// the whole service down: the panel, the core, and every inbound on the box.
//
// The live hub proved it: a metrics tick that handed a negative delta to a
// prometheus counter panicked with "counter cannot decrease in value", and the
// panel stopped. The panic is now contained per job instead, so the job dies
// and the panel lives.
type guardedJobs struct {
	*cron.Cron
}

// guardedCron returns the wrapper. The concrete scheduler is attached by
// Server.Start once it has been built, because the pane's location setting is
// needed to construct it.
func guardedCron() *guardedJobs {
	return &guardedJobs{}
}

// AddJob schedules a job that survives its own panic.
func (g *guardedJobs) AddJob(spec string, cmd cron.Job) (cron.EntryID, error) {
	if g.Cron == nil {
		return 0, fmt.Errorf("scheduler not started")
	}
	return g.Cron.AddJob(spec, cron.FuncJob(guard("job", func() { cmd.Run() })))
}

// AddFunc schedules a function that survives its own panic.
func (g *guardedJobs) AddFunc(spec string, fn func()) (cron.EntryID, error) {
	if g.Cron == nil {
		return 0, fmt.Errorf("scheduler not started")
	}
	return g.Cron.AddFunc(spec, guard("job", fn))
}

// guard turns a job body into one that logs and drops its own panic instead of
// taking the process down with it.
func guard(name string, fn func()) func() {
	return func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Errorf("PANIC in %s (recovered, the panel keeps running): %v\n%s", name, r, debug.Stack())
			}
		}()
		fn()
	}
}

// NewServer creates a new web server instance with a cancellable context.
func NewServer() *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		ctx:    ctx,
		cancel: cancel,
	}
}

// getHtmlFiles walks the local `web/html` directory and returns a list of
// template file paths. Used only in debug/development mode.
func (s *Server) getHtmlFiles() ([]string, error) {
	files := make([]string, 0)
	dir, _ := os.Getwd()
	err := fs.WalkDir(os.DirFS(dir), "web/html", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// getHtmlTemplate parses embedded HTML templates from the bundled `htmlFS`
// using the provided template function map and returns the resulting
// template set for production usage.
func (s *Server) getHtmlTemplate(funcMap template.FuncMap) (*template.Template, error) {
	t := template.New("").Funcs(funcMap)
	err := fs.WalkDir(htmlFS, "html", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			newT, err := t.ParseFS(htmlFS, path+"/*.html")
			if err != nil {
				// ignore
				return nil
			}
			t = newT
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// initRouter initializes Gin, registers middleware, templates, static
// assets, controllers and returns the configured engine.
func (s *Server) initRouter() (*gin.Engine, error) {
	if config.IsDebug() {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.DefaultWriter = io.Discard
		gin.DefaultErrorWriter = io.Discard
		gin.SetMode(gin.ReleaseMode)
	}

	engine := gin.Default()

	webDomain, err := s.settingService.GetWebDomain()
	if err != nil {
		return nil, err
	}

	if webDomain != "" {
		engine.Use(middleware.DomainValidatorMiddleware(webDomain))
	}

	secret, err := s.settingService.GetSecret()
	if err != nil {
		return nil, err
	}

	basePath, err := s.settingService.GetBasePath()
	if err != nil {
		return nil, err
	}
	engine.Use(gzip.Gzip(gzip.DefaultCompression))
	assetsBasePath := basePath + "assets/"

	store := cookie.NewStore(secret)
	// Configure default session cookie options, including expiration (MaxAge)
	sessionOptions := sessions.Options{
		Path:     basePath,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
	if sessionMaxAge, err := s.settingService.GetSessionMaxAge(); err == nil && sessionMaxAge > 0 {
		sessionOptions.MaxAge = sessionMaxAge * 60 // minutes -> seconds
	}
	store.Options(sessionOptions)
	engine.Use(sessions.Sessions("vpn-ui", store))
	engine.Use(func(c *gin.Context) {
		c.Set("base_path", basePath)
	})
	// A year is only safe because the URL carries a token derived from the asset
	// bytes (see assetFingerprint): a changed file means a changed URL, so nothing
	// cached under the old one is ever wanted again.
	//
	// Debug mode is the exception. There the assets are read from the working tree
	// on every request so an edit shows up without a restart, but the token is
	// fixed at start and cannot follow those edits, so a long max-age would freeze
	// the browser on whatever it loaded first. That is the shape of bug this whole
	// mechanism exists to prevent, so debug does not cache at all.
	assetCacheControl := "max-age=31536000"
	if config.IsDebug() {
		assetCacheControl = "no-store"
	}
	engine.Use(func(c *gin.Context) {
		uri := c.Request.RequestURI
		if strings.HasPrefix(uri, assetsBasePath) {
			c.Header("Cache-Control", assetCacheControl)
		}
	})

	// init i18n
	err = locale.InitLocalizer(i18nFS, &s.settingService)
	if err != nil {
		return nil, err
	}

	// Apply locale middleware for i18n
	i18nWebFunc := func(key string, params ...string) string {
		return locale.I18n(locale.Web, key, params...)
	}
	// Register template functions before loading templates
	funcMap := template.FuncMap{
		"i18n": i18nWebFunc,
	}
	engine.SetFuncMap(funcMap)
	engine.Use(locale.LocalizerMiddleware())

	// Publish the token the templates stamp on every asset URL. Done before the
	// templates are registered so the first page served already carries it.
	config.SetAssetVersion(assetFingerprint())

	// set static files and template
	if config.IsDebug() {
		// for development
		files, err := s.getHtmlFiles()
		if err != nil {
			return nil, err
		}
		// Use the registered func map with the loaded templates
		engine.LoadHTMLFiles(files...)
		engine.StaticFS(basePath+"assets", http.FS(os.DirFS("web/assets")))
	} else {
		// for production
		template, err := s.getHtmlTemplate(funcMap)
		if err != nil {
			return nil, err
		}
		engine.SetHTMLTemplate(template)
		engine.StaticFS(basePath+"assets", http.FS(&wrapAssetsFS{FS: assetsFS}))
	}

	// Apply the redirect middleware (`/xui` to `/panel`)
	engine.Use(middleware.RedirectMiddleware(basePath))

	g := engine.Group(basePath)

	s.index = controller.NewIndexController(g)
	s.panel = controller.NewXUIController(g)
	s.api = controller.NewAPIController(g, s.customGeoService)
	s.node = controller.NewNodeController(g)
	// The service worker lives at the panel's own <basePath>/sw.js, which is
	// the narrowest scope a browser allows for a worker whose script URL is
	// under the base path. Registering it from /assets/sw.js with a scope of
	// <basePath>/ is rejected with a SecurityError, so the worker would never
	// run and the PWA cache would silently never fill.
	g.GET("/sw.js", func(c *gin.Context) {
		f, err := assetsFS.Open("assets/sw.js")
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		defer f.Close()
		c.Data(http.StatusOK, "application/javascript; charset=utf-8", func() []byte {
			b, _ := io.ReadAll(f)
			return b
		}())
	})

	// The native tunnel engine's UI: the wizard page + the /panel/api/tunnels
	// routes. Mounted on the same basePath group as the rest of the panel.
	s.tunnel = controller.NewTunnelController(g)
	// Node-side federation API: the public token-gated surface a hub calls to
	// list inbounds and provision accounts on THIS panel (off by default).
	s.nodeAPI = controller.NewNodeAPIController(g)

	// Prometheus exporter: /panel/metrics is public (no auth) so a local
	// Prometheus scrape or a Grafana dashboard can pick up live fleet stats.
	// Behind the same basePath group as everything else, token-less, read-only.
	engine.GET(basePath+"/metrics", service.GetPrometheus().Handler)

	// Initialize WebSocket hub
	s.wsHub = websocket.NewHub()
	go s.wsHub.Run()

	// Initialize WebSocket controller
	s.ws = controller.NewWebSocketController(s.wsHub)
	// Register WebSocket route with basePath (g already has basePath prefix)
	g.GET("/ws", s.ws.HandleWebSocket)

	// Chrome DevTools endpoint for debugging web apps
	engine.GET("/.well-known/appspecific/com.chrome.devtools.json", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{})
	})

	// Add a catch-all route to handle undefined paths and return 404
	engine.NoRoute(func(c *gin.Context) {
		c.AbortWithStatus(http.StatusNotFound)
	})

	return engine, nil
}

// startTask schedules background jobs (Xray checks, traffic jobs, cron
// jobs) which the panel relies on for periodic maintenance and monitoring.
func (s *Server) startTask() {
	// Every job below runs on one of cron's own goroutines. A panic in ANY of
	// them is not a failed job, it is the end of the process: robfig/cron runs
	// each job on a plain goroutine with no recover, so the panic unwinds the
	// runtime, systemd sees the panel exit, and Xray — a CHILD of the panel —
	// dies with it. The live hub did exactly this every few hours on a metrics
	// tick that panicked over "counter cannot decrease in value", dropping the
	// panel, the core and every inbound on the box for a handful of seconds.
	//
	// So the scheduler itself is the safety: a job that panics is logged and
	// dropped, and the panel keeps running. One broken job must never be the
	// price of a working one. The scheduler is attached in Start(), once the
	// location setting is known, so the jobs below are all scheduled on it.
	//
	// Before ANY Init* below touches the host: work out what on this box was already
	// here and what vpn-ui put here, and write it down. The Init* calls create netdevs
	// and rewrite shared config files, and the reconcilers that follow delete whatever
	// they believe is theirs, so the ownership record has to exist first. See
	// service/ownership.go.
	service.OwnSynthesize()

	// Generate or load RADIUS shared secret and start embedded RADIUS server
	radiusSecret := s.getOrCreateRadiusSecret()
	if radiusSecret != "" {
		if err := s.radiusService.Start(radiusSecret); err != nil {
			logger.Warning("RADIUS: failed to start:", err)
		}
		// Pass the RADIUS service (by pointer, so all three share the one instance
		// whose mutex/session map the running RADIUS servers use) and secret to the
		// L2TP/PPTP/OpenVPN services.
		s.l2tpService.SetRadius(&s.radiusService, radiusSecret)
		s.pptpService.SetRadius(&s.radiusService, radiusSecret)
		s.openvpnService.SetRadius(&s.radiusService, radiusSecret)
		s.ocservService.SetRadius(&s.radiusService, radiusSecret)
		s.sstpService.SetRadius(&s.radiusService, radiusSecret)
		s.ikev2Service.SetRadius(&s.radiusService, radiusSecret)
	}

	// Initialize L2TP/PPTP/OpenVPN/OpenConnect/SSTP services before Xray so TPROXY/NAT rules are in place
	s.l2tpService.InitL2tp()
	s.pptpService.InitPptp()
	s.openvpnService.InitOpenVpn()
	s.ocservService.InitOcserv()
	s.sstpService.InitSstp()
	s.ikev2Service.InitIkev2()
	s.wgcService.InitWgc()
	s.awgService.InitAwg()
	s.greService.InitGre()
	s.mtprotoService.InitMtproto()
	s.sshService.InitSsh()
	// BEFORE anything dials, which is why it is here and not beside InitVpnOutbound
	// below. A carrier is a device plus a routing table, and whatever rides on it sends
	// its first packet the moment it starts: the SSH manager dials as soon as its
	// listener binds, and a WireGuard client hands its handshake to the kernel the
	// instant its peer is configured. A carrier made afterwards would arrive after the
	// packet it was meant to carry had already left in the clear.
	service.InitVpnOutCarriers()
	s.sshOutboundService.InitSshOutbound()
	// Before RestartXray below, like every Init above it: the synthesized freedom
	// outbound binds to the netdev the client tunnel brings up, so the tunnel has to
	// exist by the time the core reads the config.
	s.vpnOutboundService.InitVpnOutbound()

	s.customGeoService.EnsureOnStartup()
	// Same crash-safety idea as the orphan reap below: a panel that died between an
	// upload and its confirmation left a whole binary staged next to itself, and the
	// token that made it installable died with the process.
	service.CleanStagedPanelUpload()
	// Reap an orphaned Xray from a previous instance BEFORE starting ours — a panel
	// self-update re-execs in place (same PID), leaving the old Xray alive and holding
	// its ports; without this the fresh Xray fails to bind and loops in the error
	// state. Mirrors the daemon reap the Init* calls above already do via procmgr.
	s.xrayService.ReapOrphanXray()
	err := s.xrayService.RestartXray(true)
	if err != nil {
		logger.Warning("start xray failed:", err)
	}
	// Check whether xray is running every second
	s.schedule.AddJob("@every 1s", job.NewCheckXrayRunningJob())

	// Apply a requested Xray restart once the change that asked for it has settled.
	// Ticks every second because the wait is user-visible: mtproto/ssh clients cannot
	// use the proxy until their account reaches Xray's socks inbound, which only a
	// restart applies. IsRestartDueAndSetFalse holds the actual debounce, so a burst of
	// edits is still one restart.
	s.schedule.AddFunc("@every 1s", func() {
		if s.xrayService.IsRestartDueAndSetFalse() {
			err := s.xrayService.RestartXray(false)
			if err != nil {
				logger.Error("restart xray failed:", err)
			}
		}
	})

	// Republish the speed limit sidecar when the CONFIG changed, as opposed to when
	// traffic flowed. The traffic job publishes it too, but only on a tick that carried
	// bytes (it early-returns otherwise), so on an idle box a limit set in the panel
	// reached the core only once somebody happened to generate traffic: measured as the
	// core still enforcing the old IP limit minutes after the panel reported success.
	//
	// Deliberately NOT folded into the restart cron above, and it must never grow into
	// it: a rate change touches nothing in the xray.Config graph, and restarting would
	// drop every live connection on the box, which is the whole reason the limits travel
	// in a sidecar. One second because the wait is user-visible (an operator watching the
	// UI), and it is affordable only because the writer is gated on a dirty flag armed
	// from the inbounds table itself, so an idle second costs one atomic load.
	service.RegisterSpeedLimitInvalidation()
	s.schedule.AddFunc("@every 1s", service.WriteSpeedLimitsIfDirty)

	// Ensure Xray keeps its per-VPN dokodemo ports bound (rebinds after a rare
	// silent bind failure on restart, so L2TP/PPTP/OpenVPN internet self-heals)
	s.schedule.AddJob("@every 20s", job.NewCheckVpnDokodemoJob())

	go func() {
		time.Sleep(time.Second * 5)
		// Statistics every 10 seconds, start the delay for 5 seconds for the first time, and staggered with the time to restart xray
		s.schedule.AddJob("@every 10s", job.NewXrayTrafficJob(&s.radiusService))
	}()

	// Clean stale RADIUS sessions every 60 seconds
	s.schedule.AddFunc("@every 60s", func() {
		s.radiusService.CleanStaleSessions()
	})

	// Multi-node: poll the registered remote panels and refresh their health
	// snapshots. A no-op when no node is registered, so single-node installs
	// pay nothing for it.
	// 5s, not 60s: this tick is the hub's whole view of its nodes — liveness,
	// usage, account reconcile AND the inbound mirror all ride it. At 60s an
	// inbound created (or deleted) on a node took a minute to appear (or
	// disappear) on the source, which read as "the two sides are not in sync".
	// The tick only dials nodes that are enabled, paired and hold a token, so a
	// panel with no nodes still pays nothing.
	s.schedule.AddJob("@every 5s", job.NewCheckNodesJob())

	// Native tunnel engine: bring up every ENABLED tunnel this panel owns,
	// then run the watchdog that marks a wedged link "stalled". Both are no-ops
	// when no tunnel row exists, so single-node installs pay nothing for them.
	if err := tunnel.DefaultManager().StartAll(); err != nil {
		logger.Warning("tunnel engine start:", err)
	}
	// Pairing is the wizard's setup link (BackPack's flow): there is no
	// approval handshake to re-ask at boot, and no peer panel to detect.
	// The watchdog only heals the engine of tunnels already configured;
	// the gauges job carries the real ping and traffic to the dashboard.
	s.schedule.AddJob("@every 30s", job.NewTunnelWatchdogJob())
	s.schedule.AddJob("@every 5s", job.NewTunnelGaugesJob())

	// Node heartbeat: the PUSH side of the same telemetry. This panel, when
	// configured as a node of a hub, reports its gauges every 30s instead of
	// waiting for the hub's 60s poll; and on the hub side, a node that stops
	// pushing goes stale-offline even while its poll endpoint still answers.
	// Both halves are no-ops without configuration, so single-node installs pay
	// nothing for them either.
	s.schedule.AddJob("@every 30s", job.NewNodeHeartbeatJob())
	// Incoming connection requests: drop the requests whose hub no longer
	// exists (unmatched by the node registry and silent past the retention
	// window), so the Nodes page's incoming table cannot keep listing hubs
	// that were removed from the fleet. A live hub polls every 60s and stamps
	// the row, so an active approval is never touched.
	s.schedule.AddJob("@every 30s", job.NewNodePairingCleanupJob())
	s.schedule.AddFunc("@every 30s", func() {
		var ns service.NodeService
		// Three missed 30s beats (90s) is the "the node is down" call: the poll
		// already covers the non-pushing case, this tightens the pushing case.
		ns.MarkNodeOfflineAfterStaleHeartbeat(90 * time.Second)
	})
	// CPU/RAM/Net history: record this panel's OWN gauge sample against its
	// node row (when one exists), so the "this panel" row on the dashboard has
	// a chart even on a single-node install where no other panel watches it.
	// The 60s node poll also prunes the retention window on its cadence: a
	// 30s beat kept for 24h is 288 rows/node, and the pruner drops the stale
	// tail so the table stays bounded. Both are no-ops without configuration.
	s.schedule.AddFunc("@every 30s", func() {
		service.RecordLocalMetrics()
	})
	s.schedule.AddFunc("@every 60s", func() {
		service.PruneNodeMetrics()
		// Prune stale user-session rows on the same tick: a session cookie
		// that has expired leaves a log row that will never be read again,
		// and one cheap DELETE keeps the shadow log bounded without a
		// dedicated job.
		service.PruneStaleSessions()
		// Prune the webhook outbox's stale tail on the same tick: a chatty
		// event type (a high-traffic panel firing user.traffic.limit_reached
		// every 60s) fills the delivery log fast, and one cheap DELETE
		// keeps it bounded without a dedicated job.
		service.PruneWebhookDeliveries()
	})

	// Tunnel health events: prune the per-tunnel transition log to its
	// retention window on the watchdog's own 30s cadence. A tunnel that has
	// never transitioned has no events, and a tunnel that has is bounded to
	// the most recent N, so the table stays small no matter how long the
	// panel runs. No-op without configuration: a panel with no tunnels pays
	// nothing for it.
	s.schedule.AddFunc("@every 30s", func() {
		job.PruneTunnelHealthEvents()
	})

	// Prometheus exporter: refresh the hub's own gauges on the same cadence.
	// Reads live counters from the database (total traffic + cores up) and
	// pushes them to the /panel/metrics endpoint. Cheap, read-only.
	s.schedule.AddFunc("@every 60s", func() {
		refreshPrometheusPanelGauges()
	})

	// check client ips from log file every 10 sec
	s.schedule.AddJob("@every 10s", job.NewCheckClientIpJob())

	// check client ips from log file every day
	s.schedule.AddJob("@daily", job.NewClearLogsJob())

	// Inbound traffic reset jobs
	// Run every hour
	s.schedule.AddJob("@hourly", job.NewPeriodicTrafficResetJob("hourly"))
	// Run once a day, midnight
	s.schedule.AddJob("@daily", job.NewPeriodicTrafficResetJob("daily"))
	// Run once a week, midnight between Sat/Sun
	s.schedule.AddJob("@weekly", job.NewPeriodicTrafficResetJob("weekly"))
	// Run once a month, midnight, first of month
	s.schedule.AddJob("@monthly", job.NewPeriodicTrafficResetJob("monthly"))

	// Day-specific monthly inbound resets and per-account automatic resets.
	// Hourly cadence with an in-service "already reset today" stamp, so a
	// panel that was off at midnight still fires on the right calendar day.
	s.schedule.AddJob("@hourly", job.NewTrafficResetDayJob())
	s.schedule.AddJob("@hourly", job.NewClientTrafficResetJob())

	// Renew the managed TLS certificate when it comes due. This is the only renewal
	// scheduler on the box: acme.sh's own cron is deliberately not installed, because
	// two of them racing for port 80 fail validation and failed validations are the
	// metered kind. See job.SSLRenewSchedule for why six hours and not a day.
	//
	// Registered here rather than below the Telegram block on purpose: that block
	// RETURNS early on a bad tgbot runtime (see the AddJob error path), and a renewal
	// that silently stops happening because somebody mistyped a cron string in a
	// completely unrelated setting is exactly the kind of failure nobody notices
	// until TLS is already dead.
	sslRenewJob := job.NewCheckSSLRenewJob()
	s.schedule.AddJob(job.SSLRenewSchedule, sslRenewJob)

	go func() {
		// cron's first "@every" tick is one whole interval away, so without this a box
		// that reboots more often than the interval would never renew at all. Bound to
		// the server context rather than a bare sleep: a SIGHUP restart builds a whole
		// new Server (main.go:340), and this must not fire into the next one.
		select {
		case <-time.After(job.SSLRenewStartupDelay):
			sslRenewJob.Run()
		case <-s.ctx.Done():
		}
	}()

	// Refresh the built-in geo data files. Registered unconditionally and gated
	// INSIDE the job rather than here, so flipping the switch in the overview's
	// Geofiles dialog takes effect on the next tick instead of on the next panel
	// restart. Placed above the Telegram block for the same reason the SSL job is:
	// that block returns early on a bad tgbot cron string.
	geofileJob := job.NewUpdateGeofileJob()
	s.schedule.AddJob(job.GeofileUpdateSchedule, geofileJob)

	go func() {
		// Same reasoning as the SSL startup run above: cron's first "@every" tick is a
		// whole interval away, and the context binding keeps a SIGHUP restart from
		// firing this into the next Server.
		select {
		case <-time.After(job.GeofileUpdateStartupDelay):
			geofileJob.Run()
		case <-s.ctx.Done():
		}
	}()

	// LDAP sync scheduling
	if ldapEnabled, _ := s.settingService.GetLdapEnable(); ldapEnabled {
		runtime, err := s.settingService.GetLdapSyncCron()
		if err != nil || runtime == "" {
			runtime = "@every 1m"
		}
		j := job.NewLdapSyncJob()
		// job has zero-value services with method receivers that read settings on demand
		s.schedule.AddJob(runtime, j)
	}

	// Make a traffic condition every day, 8:30
	var entry cron.EntryID
	isTgbotenabled, err := s.settingService.GetTgbotEnabled()
	if (err == nil) && (isTgbotenabled) {
		runtime, err := s.settingService.GetTgbotRuntime()
		if err != nil {
			logger.Warningf("Add NewStatsNotifyJob: failed to load runtime: %v; using default @daily", err)
			runtime = "@daily"
		} else if strings.TrimSpace(runtime) == "" {
			logger.Warning("Add NewStatsNotifyJob runtime is empty, using default @daily")
			runtime = "@daily"
		}
		logger.Infof("Tg notify enabled,run at %s", runtime)
		_, err = s.schedule.AddJob(runtime, job.NewStatsNotifyJob())
		if err != nil {
			logger.Warningf("Add NewStatsNotifyJob: failed to schedule runtime %q: %v", runtime, err)
			return
		}

		// check for Telegram bot callback query hash storage reset
		s.schedule.AddJob("@every 2m", job.NewCheckHashStorageJob())

		// Check CPU load and alarm to TgBot if threshold passes
		cpuThreshold, err := s.settingService.GetTgCpu()
		if (err == nil) && (cpuThreshold > 0) {
			s.schedule.AddJob("@every 10s", job.NewCheckCpuJob())
		}
	} else {
		s.cron.Remove(entry)
	}
}

// refreshPrometheusPanelGauges pushes the panel's live counters to the /metrics
// exporter: total traffic, cores up. Called every 60s by the cron.
func refreshPrometheusPanelGauges() {
	var agg struct {
		Up   int64
		Down int64
	}
	database.GetDB().Model(&model.Inbound{}).
		Select("SUM(up) AS up, SUM(down) AS down").
		Scan(&agg)

	svc := &service.CoreService{}
	states := svc.GetCoresStatus()
	running := 0
	for _, st := range states {
		if st.State == "running" {
			running++
		}
	}
	service.GetPrometheus().UpdatePanelGauges(int64(running), agg.Up, agg.Down)
}

// Start initializes and starts the web server with configured settings, routes, and background jobs.
func (s *Server) Start() (err error) {
	// This is an anonymous function, no function name
	defer func() {
		if err != nil {
			s.Stop()
		}
	}()

	loc, err := s.settingService.GetTimeLocation()
	if err != nil {
		return err
	}
	s.cron = cron.New(cron.WithLocation(loc), cron.WithSeconds())
	s.cron.Start()
	// The guarded scheduler wraps that same instance, so every Add* below runs
	// its body under guard() and a panic in one job cannot end the process.
	s.schedule = guardedCron()
	s.schedule.Cron = s.cron

	s.customGeoService = service.NewCustomGeoService()

	engine, err := s.initRouter()
	if err != nil {
		return err
	}

	certFile, err := s.settingService.GetCertFile()
	if err != nil {
		return err
	}
	keyFile, err := s.settingService.GetKeyFile()
	if err != nil {
		return err
	}
	listen, err := s.settingService.GetListen()
	if err != nil {
		return err
	}
	port, err := s.settingService.GetPort()
	if err != nil {
		return err
	}
	listenAddr := net.JoinHostPort(listen, strconv.Itoa(port))
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	scheme := "http"
	if certFile != "" || keyFile != "" {
		certReloader, err := network.NewCertReloader(certFile, keyFile)
		if err == nil {
			c := &tls.Config{
				// Looked up per handshake so a renewal is picked up in place.
				// Restarting to reload would kill every VPN daemon the panel
				// parents, and short-lived certificates renew every few days.
				GetCertificate: certReloader.GetCertificate,
			}
			listener = network.NewAutoHttpsListener(listener)
			listener = tls.NewListener(listener, c)
			scheme = "https"
			logger.Info("Web server running HTTPS on", listener.Addr())
		} else {
			logger.Error("Error loading certificates:", err)
			logger.Info("Web server running HTTP on", listener.Addr())
		}
	} else {
		logger.Info("Web server running HTTP on", listener.Addr())
	}
	s.listener = listener

	// Always print the access URL to stdout so the operator sees the port on
	// launch (the logger.Info above may go to syslog/file and be invisible on a
	// bare run). Empty/wildcard listen means all interfaces.
	basePath, _ := s.settingService.GetBasePath()
	hostDisp := listen
	if hostDisp == "" || hostDisp == "0.0.0.0" || hostDisp == "::" {
		hostDisp = "0.0.0.0"
	}
	fmt.Printf("\nvpn-ui panel listening on %s://%s:%d%s\n\n", scheme, hostDisp, port, basePath)

	s.httpServer = &http.Server{
		Handler: engine,
	}

	go func() {
		s.httpServer.Serve(listener)
	}()

	s.startTask()

	isTgbotenabled, err := s.settingService.GetTgbotEnabled()
	if (err == nil) && (isTgbotenabled) {
		tgBot := s.tgbotService.NewTgbot()
		tgBot.Start(i18nFS)
	}

	return nil
}

// Stop gracefully shuts down the web server, stops Xray, RADIUS, cron jobs, and Telegram bot.
func (s *Server) Stop() error {
	s.cancel()
	// Terminate the supervised VPN daemons (openvpn/xl2tpd/pptpd) so they die
	// with the panel rather than orphaning.
	service.GetProcManager().StopAll()
	// SSH is an in-binary listener, not a supervised child, so StopAll does not cover it.
	s.sshService.StopServices()
	s.sshOutboundService.StopAll()
	// Client tunnels are kernel netdevs (and, for some protocols, their own client
	// daemons), so they outlive the panel unless they are taken down explicitly.
	s.vpnOutboundService.StopAll()
	s.radiusService.Stop()
	s.xrayService.StopXray()
	if s.cron != nil {
		s.cron.Stop()
	}
	if s.tgbotService.IsRunning() {
		s.tgbotService.Stop()
	}
	// Gracefully stop WebSocket hub
	if s.wsHub != nil {
		s.wsHub.Stop()
	}
	var err1 error
	var err2 error
	if s.httpServer != nil {
		err1 = s.httpServer.Shutdown(s.ctx)
	}
	if s.listener != nil {
		err2 = s.listener.Close()
	}
	return common.Combine(err1, err2)
}

// GetCtx returns the server's context for cancellation and deadline management.
func (s *Server) GetCtx() context.Context {
	return s.ctx
}

// GetCron returns the server's cron scheduler instance.
func (s *Server) GetCron() *cron.Cron {
	return s.cron
}

// GetWSHub returns the WebSocket hub instance.
func (s *Server) GetWSHub() any {
	return s.wsHub
}

// getOrCreateRadiusSecret retrieves or generates the RADIUS shared secret from settings.
func (s *Server) getOrCreateRadiusSecret() string {
	secret, err := s.settingService.GetRadiusSecret()
	if err == nil && secret != "" {
		return secret
	}
	// Generate a random 32-byte hex secret
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		logger.Warning("RADIUS: failed to generate secret:", err)
		return "default-radius-secret"
	}
	secret = fmt.Sprintf("%x", b)
	if err := s.settingService.SetRadiusSecret(secret); err != nil {
		logger.Warning("RADIUS: failed to save secret:", err)
	}
	return secret
}

func (s *Server) RestartXray() error {
	return s.xrayService.RestartXray(true)
}
