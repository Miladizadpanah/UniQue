package service

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/service/tunnel"
)

// ---------------------------------------------------------------------------
// TunnelService: the panel-side CRUD + link-test for the native tunnel engine.
// The ENGINE itself (listener/dialer, pumps, watchdog) lives in
// web/service/tunnel; this service is the thin layer the controller calls.
// ---------------------------------------------------------------------------

// TunnelService owns the tunnel table and the link-test dialer. The tunnel
// engine's Manager is a package global (one per process); this service is a
// zero-value struct, so every entry point is method-receiver sugar over it.
type TunnelService struct{}

// ErrTunnelName is a blank operator label.
var ErrTunnelName = errors.New("tunnel name is required")

// ErrTunnelAddr is a missing listen/dial target.
var ErrTunnelAddr = errors.New("tunnel address (host:port) is required")

// LinkResult is the link-test's answer: one probe against a named target,
// measuring what the operator will actually feel on the path — and which
// carrier is likely to survive it.
type LinkResult struct {
	// Reachable is the dial itself succeeding (TCP connect).
	Reachable bool `json:"reachable"`
	// LatencyMs is the round trip of the control handshake, or the dial
	// time when the target only answers to a raw connect.
	LatencyMs int `json:"latencyMs"`
	// Error carries a concrete "why not" when Reachable is false, so the UI
	// can show "connection refused on port 443" instead of "unreachable".
	Error string `json:"error"`
	// Recommended is the carrier this measured path points at: a clean,
	// fast path wants plain TCP; a lossy or filtered one wants the
	// encrypted/WSS variant. The recommendation is a heuristic on the
	// measured latency + reachability, not a promise — the operator can
	// override it in the wizard.
	Recommended model.TunnelTransport `json:"recommended"`
}

// List returns every tunnel row, newest first, the way the dashboard's table
// reads it. The row carries the engine's last status (up/down/stalled/error)
// and its live gauges — that is the "is this tunnel healthy" view.
func (s *TunnelService) List() ([]model.TunnelPair, error) {
	var rows []model.TunnelPair
	err := database.GetDB().Order("id asc").Find(&rows).Error
	return rows, err
}

// Get loads one row by id (the handlers 404 the miss).
func (s *TunnelService) Get(id int) (*model.TunnelPair, error) {
	var t model.TunnelPair
	if err := database.GetDB().First(&t, id).Error; err != nil {
		return nil, err
	}
	return &t, nil
}

// Save creates (id 0) or updates one tunnel. The token is generated when the
// operator leaves it blank on a NEW row: one click, one secret, both ends
// copy it. An update keeps the stored token unless the operator typed a new
// one — rotating a live tunnel's token is what breaks it, so the default is
// "do not touch it".
func (s *TunnelService) Save(t *model.TunnelPair) (*model.TunnelPair, error) {
	return s.saveInternal(t, true)
}

// saveInternal is Save with control over engine start. Peer-triggered
// callers (DecideTunnelRequest) pass startNow=false: the row is persisted
// synchronously, but the engine start runs in the background, so a peer
// approval HTTP call can never wait on (or be wedged by) engine readiness
// — bind conflicts, TLS files, a slow listener. The engine goroutine
// reports its own failure on the row (status/last_error) when it lands.
func (s *TunnelService) saveInternal(t *model.TunnelPair, startNow bool) (*model.TunnelPair, error) {
	if strings.TrimSpace(t.Name) == "" {
		return nil, ErrTunnelName
	}
	t.Name = strings.TrimSpace(t.Name)
	// Direction is the operator's choice; Role is derived from it. A caller
	// that filled only Role (an older form, a script, an imported row) gets
	// Direction recovered instead of silently flipping the tunnel.
	t.Normalize()
	// On edit, the old row's forwarded ports are ignored by the bind check:
	// the engine for this same id is still running while the form validates,
	// so a port this very tunnel already serves looks "in use". The update
	// path stops that engine before restarting, so the port is free by the
	// time the new config binds it. Other hosts' listeners are still rejected.
	ignorePorts := map[int]struct{}{}
	if t.Id > 0 {
		var old model.TunnelPair
		if err := database.GetDB().First(&old, t.Id); err == nil {
			if oldMaps, err := old.ForwardedPortsJSON(); err == nil {
				for _, m := range oldMaps {
					ignorePorts[m.Local] = struct{}{}
				}
			}
			// The old control port is free again once this same row's engine is
			// stopped before the restart. If the edit keeps the same control
			// port, it is not ignored: forwarding that same number on top of
			// the listener would be a real conflict, not a stale one.
			if t.ServerAddr.Port != old.ServerAddr.Port && old.ServerAddr.Port > 0 {
				ignorePorts[old.ServerAddr.Port] = struct{}{}
			}
			if t.LocalAddr.Port != old.LocalAddr.Port && old.LocalAddr.Port > 0 {
				ignorePorts[old.LocalAddr.Port] = struct{}{}
			}
		}
	}
	if err := s.validate(t, ignorePorts); err != nil {
		return nil, err
	}
	db := database.GetDB()
	if t.Id == 0 {
		if strings.TrimSpace(t.Token) == "" {
			t.Token = tunnel.GenerateToken()
		}
		t.CreatedAt = time.Now().UnixMilli()
		t.UpdatedAt = t.CreatedAt
		if t.Transport == "" {
			t.Transport = model.TunnelTransportTCP
		}
		// New rows are enabled by default; without this the UI showed a
		// freshly saved tunnel as "disabled" until the operator pressed
		// Enable a second time.
		t.Enable = true
		if err := db.Create(t).Error; err != nil {
			return nil, err
		}
		// Start the saved row immediately (unless the caller asked to
		// defer the start to a background goroutine). Creating a row
		// without starting it left the dashboard saying "down" even
		// though the operator had just completed the wizard.
		if startNow {
			if err := startOne(t); err != nil {
				// The row already exists, so a failed start must not make the
				// UI lose it: record the reason and return the row as saved.
				// The dashboard then shows the concrete error on the row.
				t.Status = model.TunnelError
				t.LastError = err.Error()
				db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).Updates(map[string]any{
					"status":     t.Status,
					"last_error": t.LastError,
				})
				logger.Warning("tunnel", t.Name, "saved but could not start:", err)
			}
		}
		// Push the forwarded-port spec toward the peer half too (retried
		// in the background): if its half already exists — this side was
		// deleted and re-created, say — its listeners converge without
		// waiting for a fresh approval round.
		if maps, merr := t.ForwardedPortsJSON(); merr == nil && len(maps) > 0 {
			go s.pushTunnelPortDeltaAsync(t, maps, nil)
		}
		// A new authoritative half announces its spec as soon as its
		// control channel exists; the peer's own 5s pull is the backstop.
		if t.Role == model.TunnelRoleServer {
			go s.publishAfterSave(t)
		}
		// BackPack's flow has no approval handshake: the wizard's setup link
		// is the ONLY thing that builds the other half, and the operator
		// confirms it there. Saving a row never files a request at a peer
		// panel and never auto-detects one, so pairing cannot fail on a
		// panel port, TLS or node registration. The HTTP approval endpoints
		// remain readable for older peers, but nothing here calls them.
	} else {
		// Load the stored row first. An edit must preserve the enable flag
		// (the UI does not send it) and must not rotate the token unless the
		// operator explicitly typed a new one.
		var existing model.TunnelPair
		if err := db.First(&existing, t.Id).Error; err == nil {
			t.Enable = existing.Enable
			if strings.TrimSpace(t.Token) == "" {
				t.Token = existing.Token
			}
			// The peer panel address is auto-detected, not form input: an
			// edit that omits it must keep the discovered/requester URL
			// instead of clearing it back to "unknown peer".
			if strings.TrimSpace(t.PeerApiUrl) == "" {
				t.PeerApiUrl = existing.PeerApiUrl
			}
			if strings.TrimSpace(t.PeerApiToken) == "" {
				t.PeerApiToken = existing.PeerApiToken
			}
		}
		t.UpdatedAt = time.Now().UnixMilli()
		// The column names are the GORM snake_case of the struct fields, NOT
		// short aliases: the DB schema (AutoMigrate) names them
		// forwarded_ports / tls_fingerprint /
		// proxy_proto_v2. The create path (db.Create) reads the struct
		// fields directly so it was always right; this Updates map must
		// match the actual column names or SQLite answers "no such column".
		if err := db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).Updates(map[string]any{
			"name":                t.Name,
			"remark":              t.Remark,
			"role":                t.Role,
			"direction":           t.Direction,
			"transport":           t.Transport,
			"server_addr":         t.ServerAddr,
			"local_addr":          t.LocalAddr,
			"forwarded_ports":     t.ForwardedPorts,
			"token":               t.Token,
			"peer_api_url":        t.PeerApiUrl,
			"peer_api_token":      t.PeerApiToken,
			"tls_fingerprint":     t.TLSFingerprint,
			"tuning":              t.Tuning,
			"proxy_proto_v2":      t.ProxyProtoV2,
			"enable":              t.Enable,
			"updated_at":          t.UpdatedAt,
		}).Error; err != nil {
			return nil, err
		}
		database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", t.Id).First(t)
		// An edited row must apply the new transport/address/token without
		// requiring a second Enable press. Restart it after the update so
		// the dashboard reflects what the operator just saved.
		tunnel.DefaultManager().StopOne(t.Id)
		if t.Enable {
			if err := startOne(t); err != nil {
				t.Status = model.TunnelError
				t.LastError = err.Error()
				db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).Updates(map[string]any{
					"status":     t.Status,
					"last_error": t.LastError,
				})
				logger.Warning("tunnel", t.Name, "updated but could not restart:", err)
			}
		}
		// Forwarded-port changes apply on the peer half immediately
		// (control channel first, peer HTTP fallback, retried in the
		// background): editing this tunnel's ports must never wait for
		// a re-approval round-trip to reach the destination.
		{
			oldMaps, _ := existing.ForwardedPortsJSON()
			newMaps, _ := t.ForwardedPortsJSON()
			if up, rm := tunnelPortDelta(oldMaps, newMaps); len(up) > 0 || len(rm) > 0 {
				go s.pushTunnelPortDeltaAsync(t, up, rm)
			}
		}
		// The authoritative half publishes the WHOLE spec (transport,
		// preset, port, port map, enable) after an edit, so a change that
		// is not a port delta — a different carrier, a different preset —
		// still reaches the peer. BackPack's "after a change on Iran,
		// re-apply the link" rule, done automatically.
		if t.Role == model.TunnelRoleServer {
			spec := tunnel.SpecFromRow(t)
			_ = tunnel.DefaultManager().SendTunnelDelta(t.Id, tunnel.PortDelta{Spec: &spec})
			go s.pushPeerDelta(t, tunnel.PortDelta{Spec: &spec})
			convergeMu.Lock()
			lastPushedRev[t.Id] = spec.Rev
			convergeMu.Unlock()
		}
	}
	return t, nil
}

// publishAfterSave is a small wrapper so a create also announces its spec
// once the engine is up (the control channel may need a few seconds).
func (s *TunnelService) publishAfterSave(t *model.TunnelPair) {
	if t == nil || t.Role != model.TunnelRoleServer {
		return
	}
	spec := tunnel.SpecFromRow(t)
	for i := 0; i < 10; i++ {
		if tunnel.DefaultManager().SendTunnelDelta(t.Id, tunnel.PortDelta{Spec: &spec}) {
			convergeMu.Lock()
			lastPushedRev[t.Id] = spec.Rev
			convergeMu.Unlock()
			return
		}
		time.Sleep(2 * time.Second)
	}
}

// Delete removes one row AND tears down the whole pair.
//
// StopOne waits for every listener/pool to close, so the forwarded ports are
// free BEFORE this returns — a create right after a delete can no longer hit
// "port 8444 is already in use" on a tunnel that no longer exists. Inbound
// rows that pointed at this tunnel lose their dangling route, and the peer
// panel is told to tear down its half too (control channel, then HTTP), so
// the two sides never disagree about a tunnel the operator removed.
func (s *TunnelService) Delete(id int) error {
	t, err := s.deleteLocal(id)
	if err != nil {
		return err
	}
	// Tell the peer to tear down its half too, so the two panels never
	// disagree about a tunnel the operator removed.
	go s.pushPeerDelta(t, tunnel.PortDelta{Delete: true})
	return nil
}

// deleteLocal is the teardown itself. Peer notification is the CALLER's job,
// so a delete triggered BY the peer cannot bounce straight back and start
// an endless delete/delete exchange between the two panels.
func (s *TunnelService) deleteLocal(id int) (*model.TunnelPair, error) {
	var t model.TunnelPair
	if err := database.GetDB().First(&t, id).Error; err != nil {
		return nil, err
	}
	if t.Role == model.TunnelRoleServer {
		// Publish the delete over the authenticated control channel while
		// it still exists (the server half owns the listeners).
		_ = tunnel.DefaultManager().SendTunnelDelta(id, tunnel.PortDelta{Delete: true})
	}
	tunnel.DefaultManager().StopOne(id)
	if err := database.GetDB().Delete(&model.TunnelPair{}, "id = ?", id).Error; err != nil {
		return nil, err
	}
	// No inbound may keep pointing at a tunnel that is gone: the next save
	// of such an inbound would re-create the port map and re-bind the port.
	_ = database.GetDB().Model(&model.Inbound{}).Where("tunnel_route_id = ?", id).
		Updates(map[string]any{"tunnel_route_id": 0, "tunnel_route_port": 0}).Error
	convergeMu.Lock()
	delete(lastPushedRev, id)
	delete(lastSpecPull, id)
	delete(lastPeerProbe, id)
	delete(cachedPeerBase, id)
	delete(missedSpec, id)
	convergeMu.Unlock()
	return &t, nil
}

// SetEnable flips one row's enable flag and starts or stops the engine
// accordingly. A disable is a StopOne; an enable is a StartOne.
func (s *TunnelService) SetEnable(id int, enable bool) error {
	t, err := s.Get(id)
	if err != nil {
		return err
	}
	t.Enable = enable
	if err := database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", id).
		Updates(map[string]any{"enable": enable, "updated_at": time.Now().UnixMilli()}).Error; err != nil {
		return err
	}
	if enable {
		if err := startOne(t); err != nil {
			return err
		}
	}
	// No approval round-trip: publish the new enable state so the peer half
	// follows (BackPack's "Iran is authoritative" rule). A disabled tunnel
	// has no control channel to publish on, so the HTTP push covers it.
	if t.Role == model.TunnelRoleServer {
		spec := tunnel.SpecFromRow(t)
		if enable {
			go s.publishAfterSave(t)
		}
		go s.pushPeerDelta(t, tunnel.PortDelta{Spec: &spec})
	}
	if !enable {
		tunnel.DefaultManager().StopOne(id)
	}
	return nil
}

// validate is the pre-save check: a usable address, a valid transport, and a
// token that is either absent (new, will be minted) or a clean 64-hex.
func (s *TunnelService) validate(t *model.TunnelPair, ignorePorts map[int]struct{}) error {
	if t.ServerAddr.Port <= 0 || t.ServerAddr.Port > 65535 {
		return fmt.Errorf("%w: port must be 1-65535, got %d", ErrTunnelAddr, t.ServerAddr.Port)
	}
	// The token the operator typed must already be a valid secret: a malformed
	// one used to survive the save and only fail at engine start, which the
	// wizard showed as a row error after the fact instead of a form error.
	if tok := strings.TrimSpace(t.Token); tok != "" && !isValidTunnelToken(tok) {
		return fmt.Errorf("the shared token must be 64 hex characters (got %d)", len(tok))
	}
	switch t.Transport {
	case model.TunnelTransportTCP, model.TunnelTransportTCPTLS,
		model.TunnelTransportStealth, model.TunnelTransportTCPMux,
		model.TunnelTransportWS, model.TunnelTransportWSS,
		model.TunnelTransportWSMux, model.TunnelTransportWSSMux,
		model.TunnelTransportKCP, model.TunnelTransportQUIC,
		model.TunnelTransportBHTCP, model.TunnelTransportBHWS, model.TunnelTransportBHWSS,
		model.TunnelTransportBHTCPMux, model.TunnelTransportBHWSMux, model.TunnelTransportBHWSSMux:
	case model.TunnelTransportUDP:
		return fmt.Errorf("udp is a forwarded-port mode, not a standalone tunnel transport; use tcp, tcp-tls, stealth, tcpmux, ws, wss, wsmux, wssmux, kcp, quic, or a bh-* backhaul transport")
	default:
		return fmt.Errorf("unknown transport %q", t.Transport)
	}
	// The TLS carriers need a certificate on the server role. The panel's
	// managed SSL store supplies it; a blank fingerprint + a server role on
	// -tls is the operator's "which cert?" question, answered here as a
	// validation error rather than a silent self-signed at runtime.
	if t.Role == model.TunnelRoleServer &&
		(t.Transport == model.TunnelTransportTCPTLS || t.Transport == model.TunnelTransportWSS || t.Transport == model.TunnelTransportWSSMux ||
			t.Transport == model.TunnelTransportBHWSS || t.Transport == model.TunnelTransportBHWSSMux) {
		// The TLS server needs a usable certificate pair. The panel's
		// active web certificate is the same pair its HTTPS listener uses.
		if err := tunnel.ValidateTLSFiles(tunnel.ResolveTLSFiles()); err != nil {
			return fmt.Errorf("TLS tunnel server needs a usable certificate: %w", err)
		}
	}
	// Forwarded ports are checked BEFORE the tunnel is stored or started.
	//
	// The listening half of a pair binds every forwarded port on THIS host, so
	// a port the panel already serves on (the web UI, the core's inbound
	// listeners, sshd) cannot also be a tunnel port — bind fails, the listener
	// never comes up, and the operator sees only "listener did not become ready
	// within 3s" while the tunnel row sits at down with 0 B. Refusing the port
	// list at save time turns that silence into a sentence naming the port.
	//
	// A client half does not bind these ports, so it is exempt: its map
	// describes what the PEER exposes, and those ports live on the other host.
	if t.Role == model.TunnelRoleServer {
		if err := validateForwardedPorts(t, ignorePorts); err != nil {
			return err
		}
	}
	return nil
}

// validateForwardedPorts rejects a forwarded-port map this host cannot serve:
// an out-of-range or duplicated port, or one already bound by something else.
//
// Listening is the honest test — a port is free exactly when a listener can
// take it — and it is cheap because it only runs on a save. A port already in
// use is reported with the port number, which is the one fact the operator
// needs to pick another.
func validateForwardedPorts(t *model.TunnelPair, ignorePorts map[int]struct{}) error {
	maps, err := t.ForwardedPortsJSON()
	if err != nil {
		return fmt.Errorf("forwarded ports are not valid: %w", err)
	}
	seen := make(map[string]struct{}, len(maps))
	for _, m := range maps {
		if m.Local <= 0 || m.Local > 65535 {
			return fmt.Errorf("forwarded port must be 1-65535, got %d", m.Local)
		}
		// Identity is (Local, UDP): TCP and UDP on the same port are
		// independent forwards and coexist (BackHaul accept_udp style).
		proto := "tcp"
		if m.UDP {
			proto = "udp"
		}
		key := fmt.Sprintf("%d|%s", m.Local, proto)
		if _, dup := seen[key]; dup {
			return fmt.Errorf("forwarded port %d (%s) is listed twice", m.Local, proto)
		}
		seen[key] = struct{}{}
	}
	// Bind the whole set at once, then release it: checking one port at a time
	// would let a map with two identical-but-distinct bindings slip through,
	// and holding them all while checking proves they can coexist.
	// TCP uses Listen and UDP uses ListenPacket: net.Listen("udp", …) is not
	// a valid call (Go answers "unknown network udp"), which used to reject
	// EVERY UDP forwarded port — including the ones an inbound-via-tunnel
	// route syncs — with a misleading "already in use" error. Holding both
	// kinds in one closers list proves the whole set can coexist.
	closers := make([]io.Closer, 0, len(maps))
	defer func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}()
	for _, m := range maps {
		if _, skip := ignorePorts[m.Local]; skip {
			// This tunnel's own live listener (edit in progress); the update
			// path stops it before binding the new config.
			continue
		}
		addr := fmt.Sprintf("0.0.0.0:%d", m.Local)
		if m.UDP {
			pc, perr := net.ListenPacket("udp", addr)
			if perr != nil {
				return fmt.Errorf("forwarded port %d (udp) is already in use on this panel (%v) — pick another port",
					m.Local, perr)
			}
			closers = append(closers, pc)
			continue
		}
		ln, lerr := net.Listen("tcp", addr)
		if lerr != nil {
			return fmt.Errorf("forwarded port %d (tcp) is already in use on this panel (%v) — pick another port",
				m.Local, lerr)
		}
		closers = append(closers, ln)
	}
	return nil
}

// LinkTest dials the named target over the plain carriers and reports what
// the path is like. It is the operator's "which transport for THIS route"
// answer: a clean fast path recommends TCP, a path that only TLS connects
// through recommends WSS, and a target that refuses everything says so with
// the specific error, not "unreachable".
func (s *TunnelService) LinkTest(host string, port int) *LinkResult {
	res := &LinkResult{Recommended: model.TunnelTransportTCP}
	if strings.TrimSpace(host) == "" || port <= 0 || port > 65535 {
		res.Error = "a valid host and port are required"
		return res
	}
	target := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	start := time.Now()

	// A raw TCP dial: the baseline "does anything connect at all".
	conn, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		res.Error = err.Error()
		// A refused/filtered TCP port is exactly the case where the
		// encrypted carriers still work: the operator's path may allow
		// 443 (WSS) while 443/raw-TCP is closed. Point that out.
		res.Recommended = model.TunnelTransportWSS
		return res
	}
	res.LatencyMs = int(time.Since(start).Milliseconds())
	res.Reachable = true
	// A fast clean path (sub-100ms, no error) is the plain-TCP case.
	// A slow or lossy path (the dial connected but took a while) is where
	// the loss-resistant carriers earn their overhead.
	if res.LatencyMs > 400 {
		res.Recommended = model.TunnelTransportWSS
	}
	conn.Close()
	return res
}

// startOne is the enable path's engine call, isolated so the "re-read the
// row then start" sequence has one owner.
func startOne(t *model.TunnelPair) error {
	// A background restart (port-map delta, approval converge) holds a COPY
	// of the row captured before it was deleted. Without this check it can
	// start an engine for a row that no longer exists and re-bind the very
	// port the operator just freed by deleting the tunnel.
	if db := database.GetDB(); db != nil && t.Id > 0 {
		var exists int64
		if err := db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).Count(&exists).Error; err == nil && exists == 0 {
			return common.NewError("tunnel row no longer exists; start skipped")
		}
	}
	// A start that finds the row already running is a no-op, not an error:
	// the UI's "enable" button can be clicked twice, and the second click
	// must not read as a failure.
	if h, busy := tunnel.DefaultManager().IsRunning(t.Id); busy {
		_ = h
		return nil
	}
	return startEngine(t)
}

// startEngine is the engine's entry point, named separately so a future
// per-role validation can live here without the controller knowing.
func startEngine(t *model.TunnelPair) error {
	return tunnel.DefaultManager().StartOne(t)
}

// ---------------------------------------------------------------------------
// The package-level engine manager. One per process; the service methods and
// the watchdog job both reach it through DefaultManager so there is exactly
// one "who owns the running tunnels" answer.
// ---------------------------------------------------------------------------

// DefaultManager is initialized by the panel's boot (web.go) via
// InitManager. Before that it is a fresh idle manager, so a unit test that
// calls a service method still gets a working (empty) engine.
var defaultManager = tunnel.NewManager()

func init() {
	tunnel.SetDefaultManager(defaultManager)
}

// InitManager is the boot hook: web.go calls it once, passing the manager it
// constructed (so the panel's shutdown path and the watchdog share the same
// object). A nil argument keeps the package-level one.
func InitManager(mgr *tunnel.Manager) {
	if mgr != nil {
		tunnel.SetDefaultManager(mgr)
	}
}

// ---------------------------------------------------------------------------
// Tunnel requests: the approval handshake between the two panels.
//
// A complete tunnel needs both halves, and the halves live on two panels. The
// requester's half is a client row it creates itself; the destination's half
// (a server row listening on the port the client dials) is what the
// destination's operator has to agree to. This is the tunnel half of the node
// pairing flow: the requester sends a request over the peer's token-gated
// node API, the destination's operator sees it on the Tunnels page and
// approves or denies it, and approving creates the server-role half THERE —
// same token, same ports, same transport — and starts it. The requester polls
// the decision; the moment it flips to approved its next dial completes and
// the tunnel is up.
// ---------------------------------------------------------------------------

// Tunnel request states, as the requester's row records them.
const (
	TunnelReqPending     = "pending"
	TunnelReqApproved    = "approved"
	TunnelReqDenied      = "denied"
	TunnelReqNoPeerNode  = "no-peer-node"
	TunnelReqUnreachable = "unreachable"
)

// Tunnel-peer API paths for the tunnel request channel. These are the
// node-free routes (see NodeAPIController.tunnelPeerGate): the caller
// authenticates with the tunnel's own shared token, never a node token, so
// a tunnel asks its peer for approval without any node pairing existing.
// tunnelPeerRoundTrip rewrites the prefix to /panel/node/ for the legacy
// mode (an explicitly configured peer node token).
const (
	tunnelPeerRequestPath     = "/panel/tunnelpeer/tunnels/request"
	tunnelPeerRequestStatusOf = "/panel/tunnelpeer/tunnels/request/" // + id
	tunnelPeerPortsPath       = "/panel/tunnelpeer/tunnels/ports"
)

// RequestTunnel registers an incoming tunnel request on THIS panel (the
// destination). A (requester, name) pair is one request: re-asking refreshes
// the existing row instead of stacking duplicates, and an already-DECIDED row
// is reopened to pending so the peer's retry after a decision gets a fresh
// chance only through the operator.
func (s *TunnelService) RequestTunnel(req *model.TunnelRequest) (*model.TunnelRequest, error) {
	if strings.TrimSpace(req.Requester) == "" {
		return nil, common.NewError("the requester's name is required")
	}
	if strings.TrimSpace(req.Name) == "" {
		return nil, common.NewError("the tunnel's name is required")
	}
	if !isValidTunnelToken(req.Token) {
		return nil, common.NewError("the tunnel's shared token must be 64 hex characters")
	}
	if req.PeerPort <= 0 || req.PeerPort > 65535 {
		return nil, common.NewError("the tunnel's listen port must be 1-65535")
	}
	db := database.GetDB()
	var existing model.TunnelRequest
	err := db.Where("LOWER(TRIM(requester)) = ? AND LOWER(TRIM(name)) = ?",
		strings.ToLower(strings.TrimSpace(req.Requester)),
		strings.ToLower(strings.TrimSpace(req.Name))).First(&existing).Error
	if err != nil {
		req.Status = TunnelReqPending
		req.CreatedAt = time.Now().UnixMilli()
		if cerr := db.Create(req).Error; cerr != nil {
			return nil, cerr
		}
		return req, nil
	}
	// Refresh the row: the peer re-asked (or edited its half), so the latest
	// spec wins. A decision is not overwritten while it stands — the
	// requester's poll reads the standing answer; a re-ask after a deny
	// reopens it to pending, which is the operator's second chance. An
	// approval whose tunnel has since been DELETED stands for nothing: the
	// request reopens, so the next approval re-creates the half.
	if existing.TunnelId > 0 {
		var alive int64
		db.Model(&model.TunnelPair{}).Where("id = ?", existing.TunnelId).Count(&alive)
		if alive == 0 {
			existing.TunnelId = 0
			existing.Status = TunnelReqPending
			existing.DecidedAt = 0
			existing.Note = ""
		}
	}
	existing.Token = req.Token
	existing.PeerHost = req.PeerHost
	existing.PeerPort = req.PeerPort
	existing.Transport = req.Transport
	existing.Tuning = req.Tuning
	existing.ForwardedPorts = req.ForwardedPorts
	existing.RequesterUrl = req.RequesterUrl
	// These shape the half DecideTunnelRequest builds (which side listens,
	// which side dials, and where). Omitting them from the refresh meant a
	// requester EDIT (direction flip, port change) silently kept the FIRST
	// spec on the destination, and the approval built a half that could
	// never handshake with the edited requester.
	existing.Direction = req.Direction
	existing.Role = req.Role
	existing.LocalHost = req.LocalHost
	existing.LocalPort = req.LocalPort
	if existing.Status == TunnelReqDenied || existing.TunnelId == 0 {
		existing.Status = TunnelReqPending
		existing.DecidedAt = 0
		existing.Note = ""
	}
	if uerr := db.Save(&existing).Error; uerr != nil {
		return nil, uerr
	}
	return &existing, nil
}

// ListTunnelRequests is the destination operator's inbox: every incoming
// request, newest first. The shared token is scrubbed on the way out — the
// operator's page does not need it, and the secret must not leave the panel.
func (s *TunnelService) ListTunnelRequests() ([]model.TunnelRequest, error) {
	var out []model.TunnelRequest
	err := database.GetDB().Order("id desc").Find(&out).Error
	for i := range out {
		out[i].ScrubToken()
	}
	return out, err
}

// GetTunnelRequest loads one request (the hub's poll reads the status). The
// caller decides whether the token rides the answer: the poll path scrubs,
// the approve path keeps it (it builds the destination's half from it).
func (s *TunnelService) GetTunnelRequest(id int) (*model.TunnelRequest, error) {
	var req model.TunnelRequest
	if err := database.GetDB().First(&req, id).Error; err != nil {
		return nil, err
	}
	return &req, nil
}

// GetTunnelRequestScrubbed is GetTunnelRequest for any API answer: same row,
// token cleared.
func (s *TunnelService) GetTunnelRequestScrubbed(id int) (*model.TunnelRequest, error) {
	req, err := s.GetTunnelRequest(id)
	if err != nil {
		return nil, err
	}
	return req.ScrubToken(), nil
}

// DecideTunnelRequest is the destination operator's call. Approving creates
// the server-role half HERE (same token, same transport, same forwarded
// ports, listening on the port the requester dials) and starts it, so the
// tunnel comes up the moment the requester's next dial lands. Denying marks
// the row; the requester's poll reads the answer.
func (s *TunnelService) DecideTunnelRequest(id int, approve bool, note string) (*model.TunnelRequest, error) {
	db := database.GetDB()
	req, err := s.GetTunnelRequest(id)
	if err != nil {
		return nil, err
	}
	if req.Status == TunnelReqApproved && req.TunnelId > 0 {
		// "Already decided" only holds while the half built for it still
		// exists. If the operator deleted (or the row vanished with) the
		// destination tunnel, approving again must rebuild it — returning
		// the stale id left the requester polling "approved" against a
		// half that no longer listens.
		var alive int64
		db.Model(&model.TunnelPair{}).Where("id = ?", req.TunnelId).Count(&alive)
		if alive > 0 {
			// Converge the destination's port maps with the requester's
			// current spec: routes added after the first approval
			// (inbound-via-tunnel pins) reach this half whenever the
			// requester re-asks, even if the direct peer push was missed.
			if reqMaps, merr := (&model.TunnelPair{ForwardedPorts: req.ForwardedPorts}).ForwardedPortsJSON(); merr == nil && len(reqMaps) > 0 {
				var row model.TunnelPair
				if gerr := db.First(&row, req.TunnelId).Error; gerr == nil {
					if cur, cerr := row.ForwardedPortsJSON(); cerr == nil {
						_ = s.applyTunnelPortMapsAsync(&row, mergeTunnelPortMaps(cur, reqMaps, nil))
					}
				}
			}
			return req, nil
		}
		req.TunnelId = 0
		req.Status = TunnelReqPending
	}
	if !approve {
		req.Status = TunnelReqDenied
		req.Note = strings.TrimSpace(note)
		req.DecidedAt = time.Now().UnixMilli()
		if serr := db.Save(req).Error; serr != nil {
			return nil, serr
		}
		return req.ScrubToken(), nil
	}
	// Build the destination's half. Direction decides what this panel does:
	//
	//	Reverse — the requester dials in, so THIS panel is the listener: bind
	//	          0.0.0.0 on the port the requester named.
	//	Direct  — the requester dials OUT to a listener here, so THIS panel
	//	          must still listen, on the same port. The difference is which
	//	          side is the Iran box, and that is the operator's own view of
	//	          its row, not something the requester can dictate.
	//
	// The destination's half is the other wire role from the requester. A
	// server destination listens on the port the requester asked for on
	// this panel (wildcard: a specific bind host would only matter for a
	// multi-homed panel, and 0.0.0.0 always works). A client destination
	// dials the requester's own source endpoint instead.
	dir := model.TunnelDirection(req.Direction)
	if dir != model.TunnelDirectionDirect && dir != model.TunnelDirectionReverse {
		dir = model.TunnelDirectionReverse
	}
	// Build the destination's half. The destination takes the OPPOSITE wire
	//
	// role from the requester: a row that listens must be paired with a row
	// that dials, and Direction alone is Iran-relative and identical on both
	// rows, so it cannot decide this. The requester's explicit Role (or, for
	// a request from an older panel, the direction's historical role) is the
	// authority; inverting it is what makes a reverse pair one listener and
	// one dialer instead of two listeners.
	requesterRole := model.TunnelRole(req.Role)
	if requesterRole != model.TunnelRoleClient && requesterRole != model.TunnelRoleServer {
		requesterRole = model.RoleFor(model.TunnelDirection(req.Direction))
	}
	destRole := oppositeTunnelRole(requesterRole)
	if destRole == "" {
		destRole = model.TunnelRoleServer
	}
	// Server destination: listen on the port the requester dials, on this
	// panel (wildcard unless the operator gave a local source address).
	// Client destination: dial the requester's OWN source endpoint, which is
	// the address the peer needs in order to reach this listener. Old
	// requests carried no local endpoint, so they fall back to the peer
	// address they did send.
	destAddr := model.TunnelAddr{Host: "0.0.0.0", Port: req.PeerPort}
	if destRole == model.TunnelRoleClient {
		host := strings.TrimSpace(req.LocalHost)
		port := req.LocalPort
		if host == "" || port <= 0 {
			host, port = req.PeerHost, req.PeerPort
		}
		destAddr = model.TunnelAddr{Host: host, Port: port}
	}
	row := &model.TunnelPair{
		Name:           req.Name,
		Direction:      directionForRole(destRole),
		Role:           destRole,
		Transport:      model.TunnelTransport(req.Transport),
		ServerAddr:     destAddr,
		LocalAddr:      model.TunnelAddr{Host: "0.0.0.0", Port: req.PeerPort},
		ForwardedPorts: req.ForwardedPorts,
		Token:          req.Token,
		Tuning:         req.Tuning,
		Enable:         true,
		// The requester panel auto-detected itself in the request: this
		// half's peer API address (for share links and port-map pushes) is
		// that URL, with the tunnel's own token as the credential. No
		// operator ever types a peer panel URL or a source address here.
		PeerApiUrl: strings.TrimSpace(req.RequesterUrl),
		// Born approved: this half exists BECAUSE the request was approved,
		// so Save must not file a mirror request back at the requester.
		PeerRequestState: TunnelReqApproved,
	}
	saved, serr := s.saveInternal(row, false)
	if serr != nil {
		return nil, common.NewError("the tunnel could not be created on this panel: ", serr)
	}
	req.TunnelId = saved.Id
	req.Status = TunnelReqApproved
	req.Note = strings.TrimSpace(note)
	req.DecidedAt = time.Now().UnixMilli()
	if uerr := db.Save(req).Error; uerr != nil {
		return nil, uerr
	}
	logger.Info("tunnel request", req.Id, "from", req.Requester, "approved: created", destRole, "tunnel", saved.Name, "on port", req.PeerPort)
	// Start the half in the background (see saveInternal): the decision
	// is already durable, and a slow or failing engine start must never
	// hold this HTTP call — the requester's poll has an 8s budget and
	// the operator's click must answer instantly either way.
	go func() {
		if err := startOne(saved); err != nil {
			logger.Warning("tunnel", saved.Name, "approved but could not start:", err)
		}
	}()
	return req.ScrubToken(), nil
}

// oppositeTunnelRole flips a wire role: the destination half of a pair
// must be the other side of the link (a listener pairs with a dialer), not
// a copy of the requester's role.
func oppositeTunnelRole(r model.TunnelRole) model.TunnelRole {
	switch r {
	case model.TunnelRoleClient:
		return model.TunnelRoleServer
	case model.TunnelRoleServer:
		return model.TunnelRoleClient
	}
	return ""
}

// directionForRole is the direction label that matches a wire role, so a
// row created with an explicit role does not carry a label that contradicts
// it (Normalize keeps an explicit role, but the UI and the audit read the
// direction).
func directionForRole(r model.TunnelRole) model.TunnelDirection {
	if r == model.TunnelRoleClient {
		return model.TunnelDirectionDirect
	}
	return model.TunnelDirectionReverse
}

// isValidTunnelToken is the same 64-hex check the tunnel save validates.
func isValidTunnelToken(tok string) bool {
	if len(tok) != 64 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// requestPeerApproval is the REQUESTER's half, run in the background after
// a tunnel is saved: find the peer panel (auto-detected from the tunnel's
// peer host), send the approval request over its token-gated tunnel-peer
// API, and poll the decision so the row's PeerRequestState tells the
// operator what is happening. The tunnel's engine retries its dial
// meanwhile; the moment the decision lands approved and the peer's half
// starts, the next dial completes and the tunnel is up.
//
// The SEND phase retries like the data plane does: a peer panel that is
// down, restarting, or not yet detectable when the tunnel was saved must
// not settle the row "unreachable" until someone happens to press
// Refresh — that single-shot failure is exactly what operators reported
// as "the tunnel request is not sent to the destination server". POST
// attempts repeat every 30s for two hours (the same window the decision
// poll allows a human), re-probing the peer panel each attempt and
// forgetting a cached base that stops answering. The poll phase keeps its
// existing settle rules, including the credential-refusal break: a
// request row deleted on the destination can never answer again.
//
// Best effort on purpose: whatever happens here, the data plane never
// waits on it, and the Setup Link import (below) can always pair the two
// halves with no panel cooperation at all.
// approvalInFlight dedupes concurrent approval handshakes per
// (row, token, peer endpoint): boot re-ask, a manual Refresh and a re-save
// must not spawn competing polls for the same row. A changed token or peer
// endpoint is a new attempt and is not blocked by the old key.
var approvalInFlight sync.Map

func (s *TunnelService) requestPeerApproval(t *model.TunnelPair) {
	key := fmt.Sprintf("%d|%s|%s:%d", t.Id, t.Token, t.ServerAddr.Host, t.ServerAddr.Port)
	if _, dup := approvalInFlight.LoadOrStore(key, true); dup {
		return
	}
	defer approvalInFlight.Delete(key)
	// A panic here runs in a detached goroutine: unrecovered it would
	// take the whole panel process down. Recover, record the state the
	// operator can act on, and let the row be re-asked later.
	defer func() {
		if r := recover(); r != nil {
			logger.Warning("tunnel", t.Name, ": peer approval panic recovered:", r)
			database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", t.Id).
				Updates(map[string]any{"peer_request_state": TunnelReqUnreachable, "last_error": fmt.Sprintf("peer approval panic: %v", r)})
		}
	}()
	db := database.GetDB()
	state := TunnelReqPending
	// Persist "pending" up front: the send+poll below can wait up to two
	// hours, and the card must show the handshake is in flight the whole
	// time instead of a blank peer line.
	db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).
		Update("peer_request_state", state)

	body := map[string]any{
		"requester":      NodeHubIdentity(),
		"requesterUrl":   panelSelfBaseUrl(),
		"name":           t.Name,
		"token":          t.Token,
		"peerHost":       t.ServerAddr.Host,
		"peerPort":       t.ServerAddr.Port,
		"transport":      string(t.Transport),
		"tuning":         t.Tuning,
		"forwardedPorts": t.ForwardedPorts,
		// The direction travels with the request: the peer builds its
		// half with the same meaning, so a Direct tunnel does not become
		// a Reverse one on the other side. The requester's wire role
		// travels too, because the destination must build the opposite
		// role and Direction alone cannot express which half it is.
		"direction": string(t.Direction),
		"role":      string(t.Role),
		"localHost": t.LocalAddr.Host,
		"localPort": t.LocalAddr.Port,
	}

	// Send phase, with retries. The peer panel is AUTO-DETECTED from the
	// tunnel's peer host (and cached on the row when the gate itself
	// answers), authenticated with the tunnel's own shared token. A tunnel
	// does not need to be a node — that conflation is what made the
	// destination's approval inbox permanently empty.
	deadline := time.Now().Add(2 * time.Hour)
	var created *model.TunnelRequest
	var peer *tunnelPeer
	var lastErr error
	for {
		peer = s.discoverTunnelPeer(t)
		if peer == nil {
			lastErr = common.NewError("the peer panel could not be auto-detected from this tunnel's peer address")
		} else {
			var c model.TunnelRequest
			if err := tunnelPeerRoundTrip(peer, "POST", tunnelPeerRequestPath, body, &c); err != nil {
				lastErr = err
				logger.Warning("tunnel", t.Name, ": peer panel", peer.Label, "could not be asked for approval:", err, "(will retry)")
				// Whatever the failure, the cached base is now suspect
				// (panel moved, wrong panel answered, stale caches):
				// forget it so the next attempt re-probes instead of
				// trusting it for two more hours.
				if !peer.Legacy {
					db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).Update("peer_api_url", "")
					t.PeerApiUrl = ""
				}
			} else {
				created = &c
				db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).
					Updates(map[string]any{
						"peer_request_id":    c.Id,
						"peer_request_state": TunnelReqPending,
					})
				t.PeerRequestId = c.Id
				break
			}
		}
		db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).
			Update("last_error", fmt.Sprintf("peer panel could not be asked for approval yet (%v); retrying automatically, or paste a Setup Link on the peer panel", lastErr))
		if time.Now().After(deadline) {
			state = TunnelReqUnreachable
			db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).
				Update("last_error", fmt.Sprintf("peer panel could not be asked for approval (%v); press Refresh on the Tunnels page to retry now, or paste a Setup Link on the peer panel", lastErr))
			break
		}
		time.Sleep(30 * time.Second)
	}

	if created != nil {
		// Poll the decision. Fast (2s) for the first minutes so an
		// operator who approves immediately sees the tunnel come up
		// within seconds; then slow (30s) for up to two hours, because
		// a human decision routinely takes longer than the old flat
		// 15-minute cap — after which the row froze on "pending" even
		// though the peer had long since approved and the link was up.
		// (The link itself never waits on this loop: the engine's dial
		// retries complete it the moment the peer half starts.)
		fastUntil := time.Now().Add(2 * time.Minute)
		deadline := time.Now().Add(2 * time.Hour)
		for time.Now().Before(deadline) {
			if time.Now().Before(fastUntil) {
				time.Sleep(2 * time.Second)
			} else {
				time.Sleep(30 * time.Second)
			}
			var cur model.TunnelRequest
			if err := tunnelPeerRoundTrip(peer, "GET", tunnelPeerRequestStatusOf+fmt.Sprintf("%d", created.Id), nil, &cur); err != nil {
				if isTunnelPeerCredentialRefused(err) {
					// The peer gate answers 401 for a request row that
					// is no longer there (deleted/reset on the
					// destination): this poll will NEVER succeed, and
					// silently retrying it for two hours pinned the
					// row on "pending" while the operator had no way
					// to tell a vanished request from a slow decision.
					// Settle it as unreachable with the reason on the
					// row; the next Refresh/edit re-asks from zero and
					// the destination mints a fresh pending row.
					state = TunnelReqUnreachable
					db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).
						Updates(map[string]any{
							"peer_request_state": state,
							"last_error":         fmt.Sprintf("peer panel no longer holds tunnel request %d (%s); press Refresh on the Tunnels page to re-ask", created.Id, err.Error()),
						})
					break
				}
				continue // a blip must not end the wait
			}
			if cur.Status != state {
				state = cur.Status
				// Persist every transition as it lands: the card's
				// peer line reads this column, and a restart inside
				// the poll must not resurrect a stale label.
				db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).
					Update("peer_request_state", state)
			}
			if state == TunnelReqApproved || state == TunnelReqDenied {
				break
			}
		}
	}
	db.Model(&model.TunnelPair{}).Where("id = ?", t.Id).
		Update("peer_request_state", state)
	logger.Info("tunnel", t.Name, ": peer approval state is now", state)
}

// ReaskPendingApprovals re-runs the approval handshake for every enabled
// tunnel whose last attempt never settled (pending/unreachable — and, since
// v3.2 auto-detection, also "no-peer-node"/empty: rows written by older
// builds that never found a peer panel URL get their auto-detect chance on
// the first boot after upgrading), at panel start. The request poll is a
// goroutine: a restart during the wait used to orphan the row on "pending"
// forever, with the destination possibly having approved long ago.
// Re-asking is idempotent — the destination dedupes by (requester, name)
// and returns the standing decision.
//
// A MANUAL re-ask (the Tunnels page Refresh button) also re-asks tunnels
// whose handshake settled as "approved": an approval is only as alive as
// the half it built, and a destination whose pair row was deleted (panel
// reset, DB cleanup, a second destination) leaves this side approved and
// Down forever — Refresh used to skip exactly those rows, so the one
// button meant for "make it talk again" could never heal the commonest
// stuck state. Re-asking an approved tunnel whose peer half still lives
// is a no-op there (the standing decision comes back); one whose half is
// gone reopens the request as pending for a fresh operator decision.
// The boot re-ask stays unsettled-only, so a restart while the peer is
// unreachable does not stamp a healthy approved row "unreachable".
func (s *TunnelService) ReaskPendingApprovals(manual bool) {
	states := []string{TunnelReqPending, TunnelReqUnreachable, TunnelReqNoPeerNode, ""}
	if manual {
		states = append(states, TunnelReqApproved)
	}
	var rows []model.TunnelPair
	if err := database.GetDB().
		Where("enable = ? AND peer_request_state IN ?", true, states).
		Find(&rows).Error; err != nil {
		return
	}
	for i := range rows {
		row := &rows[i]
		go s.requestPeerApproval(row)
	}
}

// ---------------------------------------------------------------------------
// Inbound-via-tunnel routing.
//
// An inbound may be pinned to one of a tunnel's forwarded ports ("route via
// tunnel" in the inbound form). Selecting it does three things, all kept in
// step by SyncInboundTunnelRoute after every inbound save/delete:
//
//   - this panel's tunnel row gains a port map
//     {Local: routePort, Backend: "127.0.0.1:<inbound port>"} (and its engine
//     restarts so the map binds);
//   - the PEER panel's half gains the same map via the node API token route,
//     so its listener accepts clients on routePort and streams them here;
//   - share links (panel copy buttons and subscriptions) advertise
//     (TunnelShareHost, routePort) instead of (listen, inbound port).
//
// A map row is only ever touched when its Backend already points at THIS
// inbound (or is empty, for the upsert): a forwarded port the operator aimed
// at another local service is never hijacked by selecting it here.
// ---------------------------------------------------------------------------

// protocolTunnelUDP reports whether the inbound's wire is UDP-carried, so the
// forwarded map row matches what clients will actually send.
func protocolTunnelUDP(pr model.Protocol) bool {
	switch pr {
	case model.TUIC, model.Hysteria, model.Hysteria2, model.WireGuard, model.WGC, model.AWG:
		return true
	}
	return false
}

// tunnelRouteBackend is the loopback backend a route map for an inbound
// listening on port points at.
func tunnelRouteBackend(inboundPort int) string {
	return fmt.Sprintf("127.0.0.1:%d", inboundPort)
}

// routedInbound reports whether an inbound currently selects a tunnel route.
func routedInbound(ib *model.Inbound) bool {
	return ib != nil && ib.TunnelRouteId > 0 && ib.TunnelRoutePort > 0
}

// mergeTunnelPortMaps applies upserts (by Local+UDP, incoming wins) and
// removes (Local+UDP AND Backend must all match — a remove only ever
// deletes a row the remover itself owns) to a map list, preserving
// order. TCP and UDP rows on one Local port are independent: an upsert
// for the UDP twin must never clobber the TCP row (or vice versa).
func mergeTunnelPortMaps(existing, upserts, removes []model.TunnelPortMap) []model.TunnelPortMap {
	out := append([]model.TunnelPortMap(nil), existing...)
	for _, r := range removes {
		for i := range out {
			if out[i].Local == r.Local && out[i].UDP == r.UDP && out[i].Backend == r.Backend {
				out = append(out[:i], out[i+1:]...)
				break
			}
		}
	}
	for _, u := range upserts {
		found := false
		for i := range out {
			if out[i].Local == u.Local && out[i].UDP == u.UDP {
				out[i] = u
				found = true
				break
			}
		}
		if !found {
			out = append(out, u)
		}
	}
	return out
}

// tunnelPortDelta computes the upserts/removes that turn oldMaps into
// newMaps, for pushing a tunnel edit to the peer half. Identity is
// (Local, UDP); a backend change on an existing identity is an upsert, a
// vanished identity is a remove carrying its OLD backend (the peer merge
// only deletes rows the remover provably owns).
func tunnelPortDelta(oldMaps, newMaps []model.TunnelPortMap) (upserts, removes []model.TunnelPortMap) {
	key := func(m model.TunnelPortMap) string { return fmt.Sprintf("%d|%t", m.Local, m.UDP) }
	oldByKey := make(map[string]model.TunnelPortMap, len(oldMaps))
	for _, m := range oldMaps {
		oldByKey[key(m)] = m
	}
	newKeys := make(map[string]struct{}, len(newMaps))
	for _, m := range newMaps {
		newKeys[key(m)] = struct{}{}
		if old, ok := oldByKey[key(m)]; !ok || old.Backend != m.Backend {
			upserts = append(upserts, m)
		}
	}
	for _, m := range oldMaps {
		if _, ok := newKeys[key(m)]; !ok {
			removes = append(removes, m)
		}
	}
	return upserts, removes
}

func tunnelPortMapsEqual(a, b []model.TunnelPortMap) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// tunnelRestartMu serializes background engine restarts triggered by
// port-map applies, so two rapid deltas cannot interleave Stop/Start.
var tunnelRestartMu sync.Mutex

// applyTunnelPortMaps writes a forwarded-port list onto the row and restarts
// its engine when enabled, so the change binds immediately. A no-change
// write skips the restart. Operator-initiated callers (inbound save) use
// this synchronous form; peer-triggered callers use the async form below
// so a peer HTTP call never waits on engine readiness.
func (s *TunnelService) applyTunnelPortMaps(t *model.TunnelPair, maps []model.TunnelPortMap) error {
	return s.applyTunnelPortMapsMode(t, maps, false)
}

// applyTunnelPortMapsAsync persists the maps synchronously (durable
// before returning) but restarts the engine in the background. Used on
// every peer-triggered path: approval converge, tunnelpeer port sync and
// control-channel deltas. A failing restart surfaces on the tunnel row
// (status/last_error) via the engine's own reporting, exactly like a
// synchronous start failure — just without blocking anyone's HTTP call.
func (s *TunnelService) applyTunnelPortMapsAsync(t *model.TunnelPair, maps []model.TunnelPortMap) error {
	return s.applyTunnelPortMapsMode(t, maps, true)
}

func (s *TunnelService) applyTunnelPortMapsMode(t *model.TunnelPair, maps []model.TunnelPortMap, asyncRestart bool) error {
	if maps == nil {
		maps = []model.TunnelPortMap{}
	}
	blob := model.ForwardedPortsSet(maps)
	if blob == t.ForwardedPorts {
		return nil
	}
	if err := database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", t.Id).
		Update("forwarded_ports", blob).Error; err != nil {
		return err
	}
	t.ForwardedPorts = blob
	if t.Enable {
		if asyncRestart {
			go func() {
				tunnelRestartMu.Lock()
				defer tunnelRestartMu.Unlock()
				tunnel.DefaultManager().StopOne(t.Id)
				if err := startOne(t); err != nil {
					logger.Warning("tunnel", t.Name, "restart after port-map change failed:", err)
				}
			}()
		} else {
			tunnel.DefaultManager().StopOne(t.Id)
			if err := startOne(t); err != nil {
				logger.Warning("tunnel", t.Name, "restart after port-map change failed:", err)
			}
		}
	}
	return nil
}

// SyncInboundTunnelRoute reconciles tunnel port maps with an inbound's route
// selection after a save (prev = the row as it stood before the edit, nil on
// create) or a delete (cur = nil). Best effort by design: the inbound row is
// already committed when this runs, so a tunnel-side failure is logged, not
// rolled back into the inbound save — re-saving the inbound re-runs this and
// converges both ends.
func (s *TunnelService) SyncInboundTunnelRoute(prev, cur *model.Inbound) {
	type delta struct {
		tunnel          *model.TunnelPair
		upserts, removes []model.TunnelPortMap
	}
	var deltas []delta

	// Strip the PREVIOUS route when it went away or moved.
	if routedInbound(prev) && (!routedInbound(cur) || prev.TunnelRouteId != cur.TunnelRouteId ||
		prev.TunnelRoutePort != cur.TunnelRoutePort || prev.Port != cur.Port) {
		if t, err := s.Get(prev.TunnelRouteId); err == nil && t != nil {
			want := model.TunnelPortMap{Local: prev.TunnelRoutePort, Backend: tunnelRouteBackend(prev.Port)}
			maps, _ := t.ForwardedPortsJSON()
			if next := mergeTunnelPortMaps(maps, nil, []model.TunnelPortMap{want}); !tunnelPortMapsEqual(maps, next) {
				if err := s.applyTunnelPortMaps(t, next); err != nil {
					logger.Warning("inbound", prev.Id, ": removing tunnel route from", t.Name, "failed:", err)
				} else {
					deltas = append(deltas, delta{tunnel: t, removes: []model.TunnelPortMap{want}})
				}
			}
		}
	}

	// Upsert the CURRENT route.
	if routedInbound(cur) {
		want := model.TunnelPortMap{
			Local:   cur.TunnelRoutePort,
			Backend: tunnelRouteBackend(cur.Port),
			UDP:     protocolTunnelUDP(cur.Protocol),
		}
		t, err := s.Get(cur.TunnelRouteId)
		if err != nil || t == nil {
			logger.Warning("inbound", cur.Id, ": tunnel route", cur.TunnelRouteId, "not found; route not synced")
		} else {
			maps, _ := t.ForwardedPortsJSON()
			conflict := ""
			for _, m := range maps {
				if m.Local == want.Local && m.Backend != "" && m.Backend != want.Backend {
					conflict = m.Backend
					break
				}
			}
			if conflict != "" {
				logger.Warning("inbound", cur.Id, ": tunnel", t.Name, "already forwards port", want.Local,
					"to", conflict, "; route not synced (pick another tunnel port)")
			} else if next := mergeTunnelPortMaps(maps, []model.TunnelPortMap{want}, nil); !tunnelPortMapsEqual(maps, next) {
				if err := s.applyTunnelPortMaps(t, next); err != nil {
					logger.Warning("inbound", cur.Id, ": syncing tunnel route to", t.Name, "failed:", err)
				} else {
					deltas = append(deltas, delta{tunnel: t, upserts: []model.TunnelPortMap{want}})
				}
			}
		}
	}

	for _, d := range deltas {
		go s.pushTunnelPortDeltaAsync(d.tunnel, d.upserts, d.removes)
	}
}

// pushTunnelPortDeltaAsync applies a port-map delta to the peer half with
// retries: over the live control channel when the link is up, else the
// peer HTTP API, re-probing the peer panel between attempts. A peer that
// is down, restarting, or still handshaking must not lose the delta just
// because the edit happened first — that gap is exactly why port edits
// used to sit unapplied on the destination until a re-approval. Bounded
// (30 attempts x 20s); the approval re-ask convergence remains the
// backstop beyond that.
func (s *TunnelService) pushTunnelPortDeltaAsync(t *model.TunnelPair, upserts, removes []model.TunnelPortMap) {
	if len(upserts) == 0 && len(removes) == 0 {
		return
	}
	for attempt := 0; attempt < 30; attempt++ {
		if attempt > 0 {
			time.Sleep(20 * time.Second)
		}
		if s.pushTunnelPortDelta(t, upserts, removes) {
			return
		}
	}
	logger.Warning("tunnel", t.Name, ": port-map delta did not reach the peer panel after retries (it converges on the next approval re-ask)")
}

// pushTunnelPortDelta tells the peer panel to apply a port-map delta to
// its half, so its listener binds the same ports. Reports whether the
// delta landed. Best effort per attempt: the caller (the async retry
// loop above, or the inbound-route sync) owns patience; convergence on
// the next approval re-ask remains the backstop.
//
// Direction matters (BackPack semantics): on a Reverse tunnel the abroad
// end is the DIALING client and must never accept inbound connections —
// sync rides the control channel it already opened toward us. On a Direct
// tunnel both panels already accept the peer's dials, so the channel works
// there too. The HTTP push below is only the fallback for a link that is
// not up yet.
func (s *TunnelService) pushTunnelPortDelta(t *model.TunnelPair, upserts, removes []model.TunnelPortMap) bool {
	if tunnel.DefaultManager().SendPortDelta(t.Id, upserts, removes) {
		logger.Info("tunnel", t.Name, ": port-map delta sent over control channel")
		return true
	}
	peer := s.discoverTunnelPeer(t)
	if peer == nil {
		return false
	}
	body := map[string]any{
		"name":    t.Name,
		"token":   t.Token,
		"upserts": upserts,
		"removes": removes,
	}
	if err := tunnelPeerRoundTrip(peer, "POST", tunnelPeerPortsPath, body, nil); err != nil {
		logger.Warning("tunnel", t.Name, ": peer", peer.Label, "port-map sync failed:", err)
		return false
	}
	return true
}

// applyRemotePortDelta is the receiving half of a control-channel port
// delta (tunnel.RemoteMapsHandler). The channel was authenticated by the
// tunnel token during performControl, so — unlike the HTTP
// UpsertTunnelPorts below — there is no second credential to check. The
// merge + apply is the same one the HTTP path runs; applyTunnelPortMaps
// no-ops when the maps are unchanged, so a delta that arrives twice (once
// over the channel, once over HTTP) converges instead of flapping.
func applyRemotePortDelta(tunnelID int, d tunnel.PortDelta) {
	db := database.GetDB()
	var t model.TunnelPair
	// The sender's row ID is local to ITS panel. A delta that arrives over
	// the authenticated channel carries the shared token, which is the
	// only identity both panels agree on (BackPack keys tunnels by token).
	// Falling back to the id keeps a 3.3 peer's older frames readable.
	if tok := strings.TrimSpace(d.Token); tok != "" {
		if err := db.Where("token = ?", tok).First(&t).Error; err != nil {
			logger.Warning("tunnel: control-channel delta for unknown token:", err)
			return
		}
	} else if err := db.First(&t, tunnelID).Error; err != nil {
		logger.Warning("tunnel: control-channel delta for unknown tunnel", tunnelID, ":", err)
		return
	}
	svc := &TunnelService{}
	if d.Delete {
		if _, err := svc.deleteLocal(t.Id); err != nil {
			logger.Warning("tunnel", t.Name, ": peer delete failed:", err)
		}
		return
	}
	if d.Spec != nil {
		if _, err := svc.ApplySpec(t.Token, *d.Spec); err != nil {
			logger.Warning("tunnel", t.Name, ": applying peer spec failed:", err)
		}
		// ApplySpec may have rewritten the port map and restarted the
		// engine. Reload before merging, or a stale row would undo it.
		_ = db.First(&t, t.Id).Error
	}
	if len(d.Upserts) == 0 && len(d.Removes) == 0 {
		return
	}
	maps, _ := t.ForwardedPortsJSON()
	if err := svc.applyTunnelPortMapsAsync(&t, mergeTunnelPortMaps(maps, d.Upserts, d.Removes)); err != nil {
		logger.Warning("tunnel", t.Name, ": applying peer port delta failed:", err)
		return
	}
	logger.Info("tunnel", t.Name, ": peer port maps synced over control channel")
}

func init() {
	tunnel.RemoteMapsHandler = applyRemotePortDelta
}

// UpsertTunnelPorts is the RECEIVING half of pushTunnelPortDelta, behind the
// node token gate. The shared tunnel token must match the row's: the node
// token admits the caller to the panel, the tunnel token proves this delta
// belongs to this tunnel pair.
func (s *TunnelService) UpsertTunnelPorts(name, token string, upserts, removes []model.TunnelPortMap,
	spec *tunnel.TunnelSpec, deleted bool) error {
	// Converge by TOKEN (BackPack's rule), not by name: the two halves may
	// have different names after a local edit, and a name-based lookup used
	// to answer "tunnel not found" on exactly the peer that needed the fix.
	var t model.TunnelPair
	err := database.GetDB().Where("token = ?", strings.TrimSpace(token)).First(&t).Error
	if err != nil {
		return common.NewError("tunnel not found for this token")
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(t.Token)) != 1 {
		return common.NewError("the tunnel token does not match")
	}
	if deleted {
		_, err := s.deleteLocal(t.Id)
		return err
	}
	if spec != nil {
		if _, err := s.ApplySpec(t.Token, *spec); err != nil {
			return err
		}
	}
	if len(upserts) == 0 && len(removes) == 0 {
		return nil
	}
	maps, _ := t.ForwardedPortsJSON()
	if err := s.applyTunnelPortMapsAsync(&t, mergeTunnelPortMaps(maps, upserts, removes)); err != nil {
		return err
	}
	logger.Info("tunnel", t.Name, ": peer-synced port maps applied")
	return nil
}

// TunnelShareHost resolves the host share links advertise for a routed
// inbound: the peer panel's address, the end clients actually connect to.
// Empty means "no better answer than the usual panel/listen resolution".
func TunnelShareHost(t *model.TunnelPair) string {
	if t == nil {
		return ""
	}
	concrete := func(host string) string {
		host = strings.TrimSpace(host)
		switch host {
		case "", "0.0.0.0", "::", "::0":
			return ""
		}
		return host
	}
	if t.Role == model.TunnelRoleServer {
		// This panel listens; clients enter through the PEER. The peer's
		// panel URL is the only peer address a listener half necessarily
		// knows (ServerAddr/LocalAddr describe this panel's own binds).
		if raw := strings.TrimSpace(t.PeerApiUrl); raw != "" {
			if u, err := url.Parse(raw); err == nil {
				if host := concrete(u.Hostname()); host != "" {
					return host
				}
			}
		}
		return ""
	}
	// Client half: ServerAddr is the peer we dial — where clients connect.
	return concrete(t.ServerAddr.Host)
}

// attachTunnelShareHosts fills TunnelShareHost on every routed inbound in a
// list, for the link generators. One PK lookup per distinct routed tunnel;
// rows without a route (the overwhelming majority) cost a branch.
func attachTunnelShareHosts(inbounds []*model.Inbound) {
	byTunnel := make(map[int]string)
	for _, ib := range inbounds {
		if ib == nil || !routedInbound(ib) {
			continue
		}
		host, ok := byTunnel[ib.TunnelRouteId]
		if !ok {
			var t model.TunnelPair
			if err := database.GetDB().First(&t, ib.TunnelRouteId).Error; err == nil && t.Enable {
				host = TunnelShareHost(&t)
			}
			byTunnel[ib.TunnelRouteId] = host
		}
		ib.TunnelShareHost = host
	}
}

// tunnelPeer is the OTHER panel as a tunnel sees it: its node-API base url and
// the credential to call it with. It is deliberately NOT a model.Node — a
// tunnel and a node are different relations between two panels, and requiring
// the node registry made a plain tunnel impossible to set up.
type tunnelPeer struct {
	BaseUrl string
	Token   string
	Label   string
	// Legacy marks the pre-independence mode: PeerApiToken holds the peer
	// panel's NODE API token and the calls go to its node API. Tunnels
	// without an explicit legacy token never take this path — they
	// authenticate with the tunnel's own shared token (Token = t.Token) on
	// the tunnel-peer API, with no node pairing anywhere in sight.
	Legacy bool
}

// resolveTunnelPeer answers "which panel do I ask to build the other half"
// from the row's STORED peer address, when one is known.
//
// A tunnel is node-independent by construction: the credential is the
// tunnel's OWN shared token — the same secret both ends already hold for
// the wire. No node registry lookup, no node token, no node pairing: two
// panels that were never federated can still build a tunnel pair.
//
// The peer panel's API URL is NOT operator input any more. The form carries
// only the peer ADDRESS (the host the tunnel itself dials or listens
// beside); discoverTunnelPeer auto-detects the panel's API base from that
// host and stores the winner back on the row, so this stored-value lookup
// is the steady state and the probe runs once. The requester side is
// likewise learned for free: an approved destination half stores the
// incoming request's RequesterUrl (the requester's own panelSelfBaseUrl).
//
// The one legacy exception: an operator who explicitly filled PeerApiToken
// (the peer panel's node API token, from before tunnels were independent)
// keeps working against the peer's node API until they clear the field.
// Rows with the field set predate the tunnel-peer API; rows without it are
// fully node-free.
func (s *TunnelService) resolveTunnelPeer(t *model.TunnelPair) *tunnelPeer {
	url := strings.TrimSpace(t.PeerApiUrl)
	if url == "" {
		return nil
	}
	if tok := strings.TrimSpace(t.PeerApiToken); tok != "" {
		return &tunnelPeer{BaseUrl: url, Token: tok, Label: url, Legacy: true}
	}
	return &tunnelPeer{BaseUrl: url, Token: t.Token, Label: url}
}

// tunnelPeerCandidates builds the panel-API base URLs worth probing for one
// peer HOST (the tunnel row's peer address host): the standard UniQue panel
// ports over https then http, each with and without the common "/subs" base
// path, best guess first. A host that already carries a scheme (or a port)
// is honoured as written. Pure function — the probing policy lives in
// probeTunnelPeerBase/discoverTunnelPeer and is tested against this list.
func tunnelPeerCandidates(host string) []string {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil
	}
	if strings.Contains(host, "://") {
		return []string{strings.TrimRight(host, "/")}
	}
	h := host
	if i := strings.Index(h, "/"); i >= 0 {
		h = h[:i]
	}
	peerPort := 0
	if hh, pp, err := net.SplitHostPort(h); err == nil {
		h = hh
		peerPort, _ = strconv.Atoi(pp)
	}
	h = strings.Trim(h, "[]")
	if h == "" {
		return nil
	}
	type schemePort struct {
		scheme string
		port   int
	}
	plan := []schemePort{}
	add := func(scheme string, port int) {
		for _, e := range plan {
			if e.scheme == scheme && e.port == port {
				return
			}
		}
		plan = append(plan, schemePort{scheme, port})
	}
	if peerPort > 0 {
		add("https", peerPort)
		add("http", peerPort)
	}
	add("https", 2053)
	add("https", 443)
	add("https", 2056)
	add("http", 2053)
	add("http", 2056)
	add("http", 80)
	add("http", 8080)
	out := []string{}
	for _, e := range plan {
		for _, suffix := range []string{"", "/subs"} {
			u := url.URL{Scheme: e.scheme, Host: net.JoinHostPort(h, strconv.Itoa(e.port)), Path: suffix}
			out = append(out, strings.TrimRight(u.String(), "/"))
		}
	}
	return out
}

// tunnelPeerHTTPClient is the client for peer-panel calls. It does NOT
// verify TLS certificates: peer panels serve HTTPS with self-signed
// certificates in the common case, and default verification rejected
// every such peer — the probe ranked the panel "silent", discovery fell
// back to a guessed base, and the approval request died in TLS before it
// was ever sent ("the request never reached the destination server").
// The credential on these calls is the tunnel's shared token header,
// proven to a gate that self-certifies; TLS here is transport, not
// identity — the same trust model as the bh-* wire handshake to the very
// same host, which authenticates by that token alone.
func tunnelPeerHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed peer panels; the tunnel token is the credential
		},
	}
}

// probeTunnelPeerBase asks one candidate base whether a UniQue panel's
// tunnel-peer API lives there. The gate answers 401 with no credential —
// that answer, and only that answer, proves the panel (rank 2). Any other
// HTTP answer (a 404 from the right panel at the wrong base path, a foreign
// web server) ranks 1: something listens there, just maybe not a panel.
// No answer at all ranks 0.
func probeTunnelPeerBase(base string) int {
	client := tunnelPeerHTTPClient(2 * time.Second)
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(base, "/")+"/panel/tunnelpeer/tunnels/request/1", nil)
	if err != nil {
		return 0
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return 2
	}
	return 1
}

// discoverTunnelPeer resolves the peer panel for a tunnel request: the
// stored address when discovery (or an approval) already found it, else an
// auto-detect probe of the candidates built from the row's peer host. A
// winning probe is persisted onto the row, so the probe runs once and share
// links / port pushes reuse the answer. When nothing answers, the primary
// candidate is returned unstored — the request attempt then produces the
// concrete unreachable error, and the next re-ask probes again instead of
// trusting a guess.
func (s *TunnelService) discoverTunnelPeer(t *model.TunnelPair) *tunnelPeer {
	if p := s.resolveTunnelPeer(t); p != nil {
		if p.Legacy || probeTunnelPeerBase(p.BaseUrl) > 0 {
			return p
		}
		// The stored base stopped answering (panel moved, TLS broke, or
		// an older binary cached a rank-1 false positive here): forget
		// it and re-probe from scratch below instead of POSTing the
		// approval request into the void for the row's whole life.
		database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", t.Id).Update("peer_api_url", "")
		t.PeerApiUrl = ""
	}
	// A server half's ServerAddr is its BIND address (0.0.0.0 in the
	// wizard's normal case), not a peer to probe. Fall back to the local
	// endpoint when it is concrete, otherwise there is genuinely no peer
	// address to discover: the control channel (or the client's pull) owns
	// convergence on this half instead.
	host := strings.TrimSpace(t.ServerAddr.Host)
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = strings.TrimSpace(t.LocalAddr.Host)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return nil
	}
	candidates := tunnelPeerCandidates(host)
	if len(candidates) == 0 {
		return nil
	}
	type result struct{ idx, rank int }
	results := make(chan result, len(candidates))
	var wg sync.WaitGroup
	for i, base := range candidates {
		wg.Add(1)
		go func(idx int, base string) {
			defer wg.Done()
			results <- result{idx, probeTunnelPeerBase(base)}
		}(i, base)
	}
	go func() { wg.Wait(); close(results) }()
	bestIdx, bestRank := -1, 0
	for r := range results {
		if r.rank > bestRank || (r.rank == bestRank && bestRank > 0 && r.idx < bestIdx) {
			bestIdx, bestRank = r.idx, r.rank
		}
	}
	base := candidates[0]
	if bestIdx >= 0 {
		base = candidates[bestIdx]
	}
	// Persist only a rank-2 win (the tunnel-peer gate itself answered
	// 401): a rank-1 answer proves only that something listens there,
	// and caching it as "the peer panel" poisoned every later request.
	if bestRank == 2 {
		database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", t.Id).Update("peer_api_url", base)
		t.PeerApiUrl = base
	}
	return &tunnelPeer{BaseUrl: base, Token: t.Token, Label: base}
}

// isTunnelPeerCredentialRefused reports whether a peer round trip was
// refused by the destination's credential gate (HTTP 401/403) — for a
// request-status poll that means the request ROW no longer exists there
// (the gate cannot match any token against a missing row), which no
// amount of repolling will heal.
func isTunnelPeerCredentialRefused(err error) bool {
	return err != nil && strings.Contains(err.Error(), "refused this panel's tunnel credential")
}

// tunnelPeerRoundTrip calls one route on the PEER panel's node API using the
// tunnel's own credential.
//
// It mirrors nodeAPIRoundTrip on purpose instead of reusing it: that helper
// takes a model.Node and stamps the NODE pairing headers, which a tunnel has no
// business sending. Everything else — JSON body, token header, the hub-name
// header the destination records as the requester, and the response envelope —
// is the same protocol, so the destination needs no separate endpoint.
func tunnelPeerRoundTrip(p *tunnelPeer, method, path string, body any, out any) error {
	if p == nil || strings.TrimSpace(p.BaseUrl) == "" {
		return common.NewError("the peer panel could not be auto-detected from this tunnel's peer address")
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	if p.Legacy {
		// The legacy credential is the peer's node token, and the node API
		// routes live under /panel/node/ — the one place a tunnel still
		// speaks node. Every other tunnel uses the tunnel-peer API and
		// authenticates with its own shared token.
		path = strings.Replace(path, "/panel/tunnelpeer/", "/panel/node/", 1)
	}
	u := strings.TrimRight(p.BaseUrl, "/") + path
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.Legacy {
		req.Header.Set("X-Node-Token", p.Token)
	} else {
		req.Header.Set("X-Tunnel-Token", p.Token)
	}
	req.Header.Set("X-Hub-Name", NodeHubIdentity())
	timeout := nodePollTimeout
	if method == http.MethodGet && path == tunnelSpecPath {
		// Spec pulls run on a 5s convergence beat; an 8s poll would pile
		// overlapping requests onto a peer that is already unreachable.
		timeout = 3 * time.Second
	}
	client := tunnelPeerHTTPClient(timeout)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return common.NewError("the peer panel refused this panel's tunnel credential (HTTP ",
			strconv.Itoa(resp.StatusCode), "); check that both panels hold the same tunnel token for this tunnel")
	}
	if out == nil {
		return nil
	}
	var env struct {
		Success bool            `json:"success"`
		Msg     string          `json:"msg"`
		Obj     json.RawMessage `json:"obj"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if !env.Success {
		return common.NewError(strings.TrimSpace(env.Msg))
	}
	if len(env.Obj) == 0 {
		return nil
	}
	return json.Unmarshal(env.Obj, out)
}

// panelSelfBaseUrl is THIS panel's own base url as the peer should see it,
// composed from the panel settings (domain, port, base path, TLS state). The
// destination only uses it for the operator's context display, so a best
// effort answer is enough: an empty domain falls back to the hostname, and a
// value that cannot be composed at all is "" (the request still lands).
func panelSelfBaseUrl() string {
	ss := &SettingService{}
	domain, _ := ss.GetWebDomain()
	port, _ := ss.GetPort()
	basePath, _ := ss.GetBasePath()
	cert, _ := ss.GetCertFile()
	key, _ := ss.GetKeyFile()
	if strings.TrimSpace(domain) == "" {
		host, err := os.Hostname()
		if err != nil || strings.TrimSpace(host) == "" {
			return ""
		}
		domain = host
	}
	if port <= 0 {
		port = 2083
	}
	scheme := "http"
	if strings.TrimSpace(cert) != "" && strings.TrimSpace(key) != "" {
		scheme = "https"
	}
	return strings.TrimRight(fmt.Sprintf("%s://%s:%d%s", scheme, domain, port, basePath), "/")
}

// ensure the logger import is used by a future warning path; keep it live
// now so the build does not drift.
var _ = logger.Info
var _ = context.Background
// ---------------------------------------------------------------------------
// Setup links: pairing without panel-to-panel HTTP.
//
// The approval handshake above is a convenience: it can create the peer's
// half automatically when the peer panel is reachable and detectable. It
// must never be the only path — when it fails (peer panel behind a port we
// did not probe, TLS oddities, an older binary), the tunnel still has to
// be pairable with zero panel cooperation, exactly like a stock Backhaul
// pair or a BackPack setup link: every setting the mirror half needs is
// encoded in one string the operator copies from one panel and pastes
// into the other. Importing files the same TunnelRequest row the HTTP
// handshake would have filed, then approves it through the same Decide
// path — one code path builds every mirror half.
// ---------------------------------------------------------------------------

// Legacy prefix, read-only: a link minted by an older UniQue build still
// pairs an upgraded panel with a not-yet-upgraded one. New links are minted
// in BackPack's shape by ExportTunnelSetupLinkInfo.
const tunnelSetupLinkPrefix = "unique://tunnel/"

type tunnelSetupPayload struct {
	V              int    `json:"v"`
	Name           string `json:"name"`
	Remark         string `json:"remark,omitempty"`
	Direction      string `json:"direction"`
	Role           string `json:"role"`
	Transport      string `json:"transport"`
	Tuning         string `json:"tuning"`
	ServerHost     string `json:"serverHost"`
	ServerPort     int    `json:"serverPort"`
	LocalHost      string `json:"localHost,omitempty"`
	LocalPort      int    `json:"localPort,omitempty"`
	ForwardedPorts string `json:"forwardedPorts"`
	Token          string `json:"token"`
	TLSFingerprint string `json:"tlsFingerprint,omitempty"`
	ProxyV2        bool   `json:"proxyV2,omitempty"`
	Requester      string `json:"requester"`
	RequesterUrl   string `json:"requesterUrl"`
}

func encodeTunnelSetupLink(p *tunnelSetupPayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return tunnelSetupLinkPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeTunnelSetupLink(link string) (*tunnelSetupPayload, error) {
	s := strings.TrimSpace(link)
	// BackPack's own link shape (v1 and v2) is what the wizard mints now,
	// and what a link pasted from a BackPack build looks like. Decode it
	// into the same payload the legacy UniQue links produce, so the rest of
	// the import path has exactly one shape to build from.
	if strings.Contains(s, backpackLinkScheme) {
		return backpackLinkToPayload(s)
	}
	s = strings.TrimPrefix(s, tunnelSetupLinkPrefix)
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		raw, err = base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, common.NewError("this is not a UniQue tunnel setup link")
		}
	}
	var p tunnelSetupPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, common.NewError("this is not a UniQue tunnel setup link")
	}
	if p.V != 1 {
		return nil, common.NewError("unsupported tunnel setup link version")
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" || len(p.Name) > 128 {
		return nil, common.NewError("the setup link carries no tunnel name")
	}
	if !isValidTunnelToken(p.Token) {
		return nil, common.NewError("the setup link's token is not a valid 64-hex tunnel token")
	}
	if p.ServerPort <= 0 || p.ServerPort > 65535 {
		return nil, common.NewError("the setup link's tunnel port is missing or out of range")
	}
	if p.LocalPort < 0 || p.LocalPort > 65535 {
		return nil, common.NewError("the setup link's local port is out of range")
	}
	if p.Direction != "" && p.Direction != string(model.TunnelDirectionDirect) && p.Direction != string(model.TunnelDirectionReverse) {
		return nil, common.NewError("the setup link's direction is invalid")
	}
	if p.Role != "" && p.Role != string(model.TunnelRoleClient) && p.Role != string(model.TunnelRoleServer) {
		return nil, common.NewError("the setup link's role is invalid")
	}
	if len(p.ForwardedPorts) > 16384 {
		return nil, common.NewError("the setup link is too large")
	}
	if strings.TrimSpace(p.ForwardedPorts) != "" {
		if _, err := (&model.TunnelPair{ForwardedPorts: p.ForwardedPorts}).ForwardedPortsJSON(); err != nil {
			return nil, common.NewError("the setup link's forwarded ports are malformed")
		}
	} else {
		p.ForwardedPorts = "[]"
	}
	if strings.TrimSpace(p.Transport) == "" {
		p.Transport = string(model.TunnelTransportTCP)
	}
	return &p, nil
}

// TunnelSetupLinkInfo is the wizard's "Done" pane: the one line the other
// server needs, plus the two lines BackPack's own wizard prints next to it —
// the command for a kharej that already runs the panel and the one that
// installs it first.
type TunnelSetupLinkInfo struct {
	Link      string `json:"link"`
	Apply     string `json:"apply"`
	Install   string `json:"install"`
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Port      int    `json:"port"`
	Host      string `json:"host"`
	Side      string `json:"side"` // the side the OTHER panel will build
}

const uniqueInstallLine = "curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash"

// ExportTunnelSetupLinkInfo renders one tunnel row as a BackPack setup link:
// the paired half of the tunnel's settings in one paste-anywhere string.
// host is the address THIS panel was reached on (the wizard's request host),
// the same "Iran address" BackPack's wizard puts in the link: the other side
// dials it, so nothing has to be typed twice.
//
// The link carries the shared token — it is compressed and encoded, NOT
// encrypted, and the UI says so next to the copy button.
func (s *TunnelService) ExportTunnelSetupLinkInfo(id int, host string) (*TunnelSetupLinkInfo, error) {
	row, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	row.Normalize()
	host = strings.TrimSpace(host)
	if h, _, e := net.SplitHostPort(host); e == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		host = strings.TrimSpace(row.LocalAddr.Host)
	}
	if host == "" || host == "0.0.0.0" {
		host = strings.TrimSpace(row.ServerAddr.Host)
	}
	from := "kharej"
	if row.Role == model.TunnelRoleServer {
		from = "iran"
	}
	maps, _ := row.ForwardedPortsJSON()
	udp := false
	for _, m := range maps {
		if m.UDP {
			udp = true
			break
		}
	}
	link, err := encodeBackpackSetupLink(&backpackSetupLink{
		V:        1,
		Kind:     "reverse",
		From:     from,
		Name:     row.Name,
		Tok:      row.Token,
		Tr:       string(row.Transport),
		Port:     strconv.Itoa(row.ServerAddr.Port),
		Host:     host,
		Preset:   row.Tuning,
		Ports:    setupLinkPortText(row.ForwardedPorts),
		AcceptUDP: udp,
	})
	if err != nil {
		return nil, err
	}
	side := "kharej"
	if from == "kharej" {
		side = "iran"
	}
	return &TunnelSetupLinkInfo{
		Link:      link,
		Apply:     "Tunnels → Import Setup Link → paste the link → Create This Tunnel",
		Install:   uniqueInstallLine,
		Name:      row.Name,
		Transport: string(row.Transport),
		Port:      row.ServerAddr.Port,
		Host:      host,
		Side:      side,
	}, nil
}

// ExportTunnelSetupLink returns just the link, for callers that do not have
// the request host in hand (tests, scripts, older callers).
func (s *TunnelService) ExportTunnelSetupLink(id int) (string, error) {
	info, err := s.ExportTunnelSetupLinkInfo(id, "")
	if err != nil {
		return "", err
	}
	return info.Link, nil
}

// mapBackpackTransport maps a BackPack transport name onto the carrier this
// engine runs. Names both projects share pass straight through; BackPack's
// raw "udp"/"xdi"/"pck" L3 carriers are not reverse transports, so a link
// naming one is refused rather than silently built as a different tunnel.
func mapBackpackTransport(tr string) (model.TunnelTransport, error) {
	switch model.TunnelTransport(tr) {
	case model.TunnelTransportTCP, model.TunnelTransportTCPTLS,
		model.TunnelTransportStealth, model.TunnelTransportTCPMux,
		model.TunnelTransportWS, model.TunnelTransportWSS,
		model.TunnelTransportWSMux, model.TunnelTransportWSSMux,
		model.TunnelTransportKCP, model.TunnelTransportQUIC,
		model.TunnelTransportBHTCP, model.TunnelTransportBHWS, model.TunnelTransportBHWSS,
		model.TunnelTransportBHTCPMux, model.TunnelTransportBHWSMux, model.TunnelTransportBHWSSMux:
		return model.TunnelTransport(tr), nil
	}
	return "", common.NewError("the setup link names a transport this panel does not run: " + tr)
}

// backpackLinkToPayload turns a decoded BackPack link into the one payload
// shape the import path builds from. Every paired setting the mirror half
// needs is in BackPack's own fields — token, transport, port, host, preset
// and the forwarded-port text — so nothing UniQue-specific has to ride
// along for the pair to match.
func backpackLinkToPayload(link string) (*tunnelSetupPayload, error) {
	l, err := decodeBackpackSetupLink(link)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(l.Port)
	tr, err := mapBackpackTransport(l.Tr)
	if err != nil {
		return nil, err
	}
	producerRole := model.TunnelRoleClient
	if strings.EqualFold(l.From, "iran") {
		producerRole = model.TunnelRoleServer
	}
	ports, err := parseSetupLinkPorts(l.Ports)
	if err != nil {
		return nil, err
	}
	out := &tunnelSetupPayload{
		V:              1,
		Name:           l.Name,
		Direction:      string(directionForRole(producerRole)),
		Role:           string(producerRole),
		Transport:      string(tr),
		Tuning:         l.Preset,
		ServerHost:     strings.TrimSpace(l.Host),
		ServerPort:     port,
		ForwardedPorts: ports,
		Token:          l.Tok,
	}
	if out.Tuning == "" {
		out.Tuning = "turbo"
	}
	if out.Name == "" {
		out.Name = defaultBackpackName(l)
	}
	return out, nil
}

// SetupLinkPreview is the confirmation the operator sees after pasting a
// link: what it will build, with the token hidden. Nothing is written until
// the second click ("Create This Tunnel").
func (s *TunnelService) SetupLinkPreview(link string) (*SetupLinkPreview, error) {
	p, err := decodeTunnelSetupLink(link)
	if err != nil {
		return nil, err
	}
	role := model.TunnelRole(p.Role)
	if role != model.TunnelRoleClient && role != model.TunnelRoleServer {
		role = model.RoleFor(model.TunnelDirection(p.Direction))
	}
	mirror := oppositeTunnelRole(role)
	side := "kharej"
	if mirror == model.TunnelRoleServer {
		side = "iran"
	}
	ports := setupLinkPortText(p.ForwardedPorts)
	existing, _ := s.tunnelByToken(p.Token)
	return &SetupLinkPreview{
		Name:        p.Name,
		Side:        side,
		Transport:   p.Transport,
		Host:        p.ServerHost,
		Port:        p.ServerPort,
		Ports:       ports,
		Preset:      p.Tuning,
		UDP:         strings.Contains(ports, "/udp"),
		TokenHint:   "••••••••••••••••",
		Apply:       "Tunnels → Import Setup Link",
		AlreadyHere: existing != nil,
	}, nil
}

// tunnelByToken is BackPack's "same tunnel, set up again" rule: a link
// re-applied after an edit on the other side converges the existing half
// instead of creating a second one with the same token (which would steal
// the first's connections).
func (s *TunnelService) tunnelByToken(token string) (*model.TunnelPair, error) {
	if database.GetDB() == nil || strings.TrimSpace(token) == "" {
		return nil, common.NewError("no tunnel database")
	}
	var row model.TunnelPair
	if err := database.GetDB().Where("token = ?", token).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// ImportTunnelSetupLink builds this panel's mirror half from a setup link
// minted by the peer panel — the "paste the link and confirm" step of the
// BackPack flow. No panel-to-panel HTTP, no approval request, no operator
// approval on the other side: the link IS the agreement, and the only thing
// that happens after the confirm is writing this half and starting its engine.
//
// The link's producer role decides the mirror: an Iran (server) half produces
// a kharej (client) half that dials the address the link names, and vice
// versa. Re-applying the same link after the other side was edited converges
// the half that already holds its token — BackPack's "tunnel with this token"
// rule — instead of creating a second one that would steal its connections.
func (s *TunnelService) ImportTunnelSetupLink(link string) (*model.TunnelPair, error) {
	p, err := decodeTunnelSetupLink(link)
	if err != nil {
		return nil, err
	}
	producerRole := model.TunnelRole(p.Role)
	if producerRole != model.TunnelRoleClient && producerRole != model.TunnelRoleServer {
		producerRole = model.RoleFor(model.TunnelDirection(p.Direction))
	}
	mirrorRole := oppositeTunnelRole(producerRole)
	if mirrorRole == "" {
		mirrorRole = model.TunnelRoleClient
	}
	addr := model.TunnelAddr{Host: "0.0.0.0", Port: p.ServerPort}
	if mirrorRole == model.TunnelRoleClient {
		addr.Host = strings.TrimSpace(p.ServerHost)
		if addr.Host == "" {
			return nil, common.NewError("the setup link does not say which address to dial")
		}
	}
	row := &model.TunnelPair{
		Name:           p.Name,
		Remark:         p.Remark,
		Direction:      directionForRole(mirrorRole),
		Role:           mirrorRole,
		Transport:      model.TunnelTransport(p.Transport),
		ServerAddr:     addr,
		ForwardedPorts: p.ForwardedPorts,
		Token:          p.Token,
		Tuning:         p.Tuning,
		TLSFingerprint: p.TLSFingerprint,
		ProxyProtoV2:   p.ProxyV2,
		// Born paired: this half exists because the link was applied, so no
		// approval handshake is filed for it.
		PeerRequestState: TunnelReqApproved,
	}
	if strings.TrimSpace(row.Name) == "" {
		row.Name = fmt.Sprintf("tunnel-%d", p.ServerPort)
	}
	if strings.TrimSpace(row.Tuning) == "" {
		row.Tuning = "turbo"
	}
	// Converge by token (BackPack's rule), keeping this panel's own name.
	if existing, e := s.tunnelByToken(p.Token); e == nil && existing != nil {
		row.Id = existing.Id
		row.Name = existing.Name
		if !existing.Enable {
			_ = database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", existing.Id).
				Updates(map[string]any{"enable": true}).Error
		}
	}
	saved, err := s.saveInternal(row, true)
	if err != nil {
		return nil, common.NewError("the setup link could not build a tunnel here: ", err)
	}
	logger.Info("tunnel setup link applied:", saved.Name, "role", saved.Role, "transport", saved.Transport, "port", saved.ServerAddr.Port)
	return saved, nil
}

