// Package tunnel is the panel-owned native tunnel engine: a BackPack-style
// point-to-point tunnel between two panel instances, driven entirely through
// the panel's own UI and settings. Both ends run the SAME binary — one panel
// in the server role listens and exposes forwarded ports, the other in the
// client role dials and carries its local traffic through.
//
// The wire is stdlib-only so every platform the panel builds on works:
//
//	"tcp"       plain TCP relay (a control connection + data connections)
//	"tcp-tls"   TLS 1.3 over TCP
//	"stealth"   TCP under Noise NNpsk0 (BackPack's stealth transport)
//	"tcpmux"    smux-multiplexed streams over TCP (BackPack)
//	"ws"        WebSocket relay
//	"wss"       TLS 1.3 over WebSocket
//	"wsmux"     smux over WebSocket (BackPack)
//	"wssmux"    smux over WSS (BackPack)
//	"kcp"       KCP ARQ+FEC over UDP (BackPack)
//	"quic"      QUIC (TLS 1.3 streams) over UDP (BackPack)
//	"udp"       datagram relay (UDP forwarded ports only — a port mode,
//	            not a standalone carrier)
//
// A shared token gates the control channel: the first bytes of the tunnel are
// the token, verified on both ends. Everything after the control connection is
// established is a stream of (source, target, payload) frames — the
// forwarded-port relay. UDP maps are datagram versions of the same frame.
package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
)

// ErrTokenLength is a token that cannot be a 64-char secret.
var ErrTokenLength = errors.New("tunnel token must be 64 characters")

// isRemoteOnlyHost reports whether host cannot be bound on THIS machine, so the
// listener falls back to the wildcard address.
//
// The row's ServerAddr is the PEER's address (see runServerOne). Binding it
// verbatim is what produced "bind: cannot assign requested address" on a
// healthy panel: the listener tried to claim an IP belonging to the other
// machine. A host is remote-only when it is a literal IP that is not configured
// locally, or a name that resolves only to such addresses.
//
// Resolution is best effort by design: an unresolvable name is treated as
// remote-only (bind the wildcard) rather than failing the start, because the
// listen side never needed the peer's name in the first place.
func isRemoteOnlyHost(host string) bool {
	if host == "" {
		return true
	}
	addrs, err := net.LookupIP(host)
	if err != nil || len(addrs) == 0 {
		// Not resolvable here: certainly not bindable here.
		return !net.ParseIP(host).IsLoopback() && net.ParseIP(host) == nil
	}
	local := localInterfaceAddrs()
	for _, a := range addrs {
		if a.IsLoopback() || a.IsUnspecified() {
			continue
		}
		if _, ok := local[a.String()]; ok {
			return false
		}
	}
	return true
}

// localInterfaceAddrs collects the addresses this host actually holds, so the
// listener can tell "my own IP" from "the peer's IP" without guessing.
func localInterfaceAddrs() map[string]struct{} {
	out := map[string]struct{}{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP != nil {
			out[ipnet.IP.String()] = struct{}{}
		}
	}
	return out
}

// Manager owns every running tunnel on this panel. One process, one Manager:
// the panel's boot (web.go) constructs it and wires the watchdog. A panel in
// the client role runs its own manager against the same table; the ROLE is
// per-row, so one panel can host a server tunnel and a client tunnel at once
// (two different peers).
type Manager struct {
	mu      sync.Mutex
	running map[int]*handle
}

// handle is one running tunnel: its cancel function plus the live counters
// the dashboard and the watchdog read without a restart.
type handle struct {
	cancel context.CancelFunc
	// token is this half's 64-hex shared secret. Control-channel deltas
	// carry it so the peer resolves the tunnel by token, never by the
	// sender's local row id.
	token string

	// ready reports the listener's bind outcome for a server-role start.
	// start() waits for it so "address already in use", a bad certificate
	// or an unusable port returns a real error to the UI instead of being
	// discovered only in the background after the row was already marked
	// "up".
	ready chan error
	// done is closed when the engine goroutine has fully exited: every
	// listener, pool and relay goroutine under its context has been torn
	// down. StopOne waits on it so a delete/disable/edit can never race a
	// listener that is still closing — the "port 8444 is already in use"
	// error the operator got right after deleting a tunnel.
	done chan struct{}
	// clientHandshook is closed once the client's first control handshake
	// completes, so start() can stop reporting a false "up" while the
	// peer is still unreachable.
	clientHandshook chan struct{}
	// connections is the current open stream/dgram count. The watchdog polls
	// it: zero for N beats while the control link is also dead = a stall.
	connections int64
	// connMu guards conn, the live control connection of the current link
	// attempt (nil between attempts). SendPortDelta writes through it;
	// writeFrame's own lock makes the write frame-atomic.
	connMu sync.Mutex
	conn   net.Conn
	// lastByte is the last time either direction moved a byte. A live link
	// with no user traffic still moves keepalive bytes every 15s, so a quiet
	// tunnel does not look stalled.
	lastByte int64 // UnixNano
	// bytesUp/bytesDown are the cumulative user-traffic byte gauges, pushed
	// into the row by the watchdog so the dashboard shows live rates without
	// a separate poll. The relay pipes increment them; keepalive does not
	// (it is a control beat, not user traffic).
	bytesUp   int64
	bytesDown int64
	// rttMs is the control channel's measured round trip (BackPack's real
	// ping). The gauges job reads it onto the row; a dead link resets it.
	rttMs int64
	// settledOn is the carrier the control link actually settled on when it
	// came up. It is the row's active transport when the active carrier
	// answered, or one of the row's fallback carriers when the active one
	// wedged and the client's walk reached a fallback first. The watchdog
	// records a "settled on <carrier>" health event when this differs from
	// the row's active transport, so the dashboard answers "why is this
	// tunnel up when its own carrier is down?" without the log.
	settledOn        int64        // UnixMilli of the last settle, 0 = settled on the active
	settledOnCarrier atomic.Value // model.TunnelTransport, or "" when unset
	// failed is set when this engine ended in a real error (or a start that
	// never got a listener). The goroutine's cleanup must then leave the
	// row on that error instead of overwriting it with a bare "down".
	failed atomic.Bool
}

// NewManager makes an idle manager. StartTunnels is what actually brings the
// configured ones up; it is called at boot and after every UI change.
func NewManager() *Manager {
	return &Manager{running: map[int]*handle{}}
}

// The package-level default manager: one process, one owner of the running
// tunnels. The service layer and the watchdog both reach it through
// DefaultManager so there is exactly one answer to "who is running what".
var (
	defaultManager   *Manager
	defaultManagerMu sync.RWMutex
)

// SetDefaultManager installs the process manager (the panel's boot calls it
// once, passing the manager it constructed so the shutdown path and the
// watchdog share the same object). A nil keeps the current one.
func SetDefaultManager(m *Manager) {
	defaultManagerMu.Lock()
	defer defaultManagerMu.Unlock()
	if m != nil {
		defaultManager = m
	}
	if defaultManager == nil {
		defaultManager = NewManager()
	}
}

// DefaultManager returns the process manager, creating the idle one on first
// use so a unit test that calls a service method before the panel boots
// still has something to call.
func DefaultManager() *Manager {
	defaultManagerMu.RLock()
	m := defaultManager
	defaultManagerMu.RUnlock()
	if m == nil {
		SetDefaultManager(nil)
		defaultManagerMu.RLock()
		m = defaultManager
		defaultManagerMu.RUnlock()
	}
	return m
}

// IsRunning answers "does this tunnel have a live handle" for the enable
// path's idempotency check. The handle pointer is returned so a caller that
// wants the cancel can hold it, but the method's own contract is the bool.
// setConn records the settled control connection so the service layer can
// push in-tunnel deltas over it. clearConn is its pair at pumpFrames exit;
// the identity check keeps a stale teardown from clearing a newer link.
func (h *handle) setConn(c net.Conn) {
	h.connMu.Lock()
	h.conn = c
	h.connMu.Unlock()
}

func (h *handle) clearConn(c net.Conn) {
	h.connMu.Lock()
	if h.conn == c {
		h.conn = nil
	}
	h.connMu.Unlock()
}

func (h *handle) getConn() net.Conn {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	return h.conn
}

func (m *Manager) IsRunning(id int) (*handle, bool) {
	return m.isRunning(id)
}

// StartOne brings up exactly one tunnel by its row: the enable path and the
// "start now" button both call it. A row already running is a no-op.
func (m *Manager) StartOne(t *model.TunnelPair) error {
	if _, busy := m.isRunning(t.Id); busy {
		return nil
	}
	if err := m.start(t); err != nil {
		return err
	}
	return nil
}

// StartAll brings up every ENABLED tunnel row this panel owns. Rows that
// already run are left alone (idempotent under a panel restart that re-reads
// the same table). Each start is independent: one bad row must not take the
// fleet down.
func (m *Manager) StartAll() error {
	rows, err := m.enabledTunnels()
	if err != nil {
		return err
	}
	for i := range rows {
		t := &rows[i]
		if _, busy := m.isRunning(t.Id); busy {
			// A restart in progress keeps the old handle; the caller re-issues
			// StopTunnel first when it wants a clean swap.
			logger.Warning("tunnel", t.Name, "already running; skipping start")
			continue
		}
		if err := m.start(t); err != nil {
			logger.Warning("starting tunnel", t.Name, ":", err)
			m.reportStatus(t.Id, model.TunnelError, err.Error())
			continue
		}
		logger.Info("tunnel", t.Name, "started, role", t.Role, "transport", t.Transport)
	}
	return nil
}

// StopAll tears down every running tunnel: the panel-shutdown path.
func (m *Manager) StopAll() {
	m.mu.Lock()
	handles := make([]*handle, 0, len(m.running))
	for _, h := range m.running {
		handles = append(handles, h)
	}
	m.running = map[int]*handle{}
	m.mu.Unlock()
	for _, h := range handles {
		h.cancel()
	}
}

// StopOne tears down one tunnel by id: the UI's disable/delete path. A second
// call for an already-stopped id is a no-op, not an error.
//
// It WAITS for the engine goroutine to exit before returning. Cancelling the
// context only STARTS the teardown: the server's user-port listeners and the
// bh-* pools close in goroutines woken by ctx.Done, so a create/edit that
// validated its forwarded ports immediately after a delete found the old
// listener still holding 8444 and answered "address already in use" even
// though the row was gone. The wait is bounded so a wedged goroutine can
// never wedge the panel's HTTP handler.
func (m *Manager) StopOne(id int) {
	m.mu.Lock()
	h := m.running[id]
	delete(m.running, id)
	m.mu.Unlock()
	if h == nil {
		return
	}
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(3 * time.Second):
		logger.Warning("tunnel", id, ": engine did not finish stopping within 3s")
	}
}

func (m *Manager) isRunning(id int) (*handle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.running[id]
	return h, ok
}

// enabledTunnels is the table read. A missing database (unit tests) degrades
// to an empty fleet rather than an error: the manager's own job is to run
// what is configured, and "nothing configured" is the empty answer.
func (m *Manager) enabledTunnels() ([]model.TunnelPair, error) {
	if database.GetDB() == nil {
		return nil, nil
	}
	var rows []model.TunnelPair
	if err := database.GetDB().Where("enable = ?", true).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// reportStatus stamps one row's live state. The watchdog job and the engine's
// own failure paths both write through here so the dashboard and the row
// agree on one source of truth.
func (m *Manager) reportStatus(id int, st model.TunnelStatus, lastErr string) {
	updates := map[string]any{"status": st, "updated_at": time.Now().UnixMilli()}
	if lastErr != "" {
		updates["last_error"] = lastErr
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	_ = db.Model(&model.TunnelPair{}).Where("id = ?", id).Updates(updates).Error
}

// Connections returns one running tunnel's open-connection gauge, for the
// dashboard's live "N connections" cell. A stopped tunnel reads 0.
func (m *Manager) Connections(id int) int {
	h, ok := m.isRunning(id)
	if !ok {
		return 0
	}
	return int(atomic.LoadInt64(&h.connections))
}

// LastByteNano returns the UnixNano of one running tunnel's last byte, so the
// watchdog can tell a quiet-but-alive link (keepalive bytes move it) from a
// wedged one (nothing has moved it since the control link died).
// SendPortDelta pushes a forwarded-port delta to the peer over the LIVE
// control connection and reports whether it went out that way. False means
// the tunnel has no settled link right now (down, or still handshaking on
// its first dial); the caller then falls back to the HTTP peer sync, and
// ultimately to convergence on the next approval re-ask. The write rides
// writeFrame's lock, so it is safe alongside the pump's and keepalive's
// writers.
func (m *Manager) SendPortDelta(id int, upserts, removes []model.TunnelPortMap) bool {
	return m.SendTunnelDelta(id, PortDelta{Upserts: upserts, Removes: removes})
}

// SendTunnelDelta writes one convergence delta over the live authenticated
// control channel. It reports whether the peer has the frame; the caller
// owns the retries and the HTTP fallback.
func (m *Manager) SendTunnelDelta(id int, d PortDelta) bool {
	h, ok := m.isRunning(id)
	if !ok {
		return false
	}
	c := h.getConn()
	if c == nil {
		return false
	}
	if d.Token == "" {
		d.Token = h.token
	}
	payload, err := json.Marshal(d)
	if err != nil {
		return false
	}
	return writeFrame(c, frameControl, 0, payload) == nil
}

func (m *Manager) LastByteNano(id int) int64 {
	h, ok := m.isRunning(id)
	if !ok {
		return 0
	}
	return atomic.LoadInt64(&h.lastByte)
}

// BytesUp returns one running tunnel's cumulative user-traffic bytes sent
// over it, for the dashboard's live "out" gauge. A stopped tunnel reads 0.
func (m *Manager) BytesUp(id int) int64 {
	h, ok := m.isRunning(id)
	if !ok {
		return 0
	}
	return atomic.LoadInt64(&h.bytesUp)
}

// BytesDown returns one running tunnel's cumulative user-traffic bytes
// received over it. The keepalive pump does not count: it is a control beat,
// not user traffic.
func (m *Manager) BytesDown(id int) int64 {
	h, ok := m.isRunning(id)
	if !ok {
		return 0
	}
	return atomic.LoadInt64(&h.bytesDown)
}

// SettledOnCarrier returns the carrier the control link settled on, or ""
// when it settled on the row's own active transport (the ordinary case). A
// non-empty answer is a fallback carrier, and it is what the watchdog's
// "settled on <carrier>" health event reports: the dashboard's answer to
// "why is this tunnel up when its own carrier is down?".
// RTTMs returns one running tunnel's control-channel round trip in
// milliseconds, the "real ping" the dashboard shows. A stopped tunnel or
// one whose peer does not speak the ping frames reads 0.
func (m *Manager) RTTMs(id int) int64 {
	h, ok := m.isRunning(id)
	if !ok {
		return 0
	}
	return atomic.LoadInt64(&h.rttMs)
}

func (m *Manager) SettledOnCarrier(id int) string {
	h, ok := m.isRunning(id)
	if !ok {
		return ""
	}
	v, _ := h.settledOnCarrier.Load().(model.TunnelTransport)
	return string(v)
}

// start brings one tunnel up on this panel's side: the role's listener or
// dialer, the control handshake, and the data pump. It is the one place the
// role × transport matrix is walked; everything it hands off is a goroutine
// that dies with the handle's cancel.
func (m *Manager) start(t *model.TunnelPair) error {
	// Validation up front: a 64-hex token, a server role with a listen
	// address, a client role with a dial target, and a usable port. A
	// misconfigured row is refused HERE, not discovered ten lines into the
	// socket code.
	if len(t.Token) != 64 {
		return ErrTokenLength
	}
	for i := 0; i < 64; i++ {
		if !isHex(t.Token[i]) {
			return fmt.Errorf("%w: must be 64 hex characters", ErrTokenLength)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &handle{
		cancel:          cancel,
		token:           t.Token,
		ready:           make(chan error, 1),
		done:            make(chan struct{}),
		clientHandshook: make(chan struct{}),
	}
	m.mu.Lock()
	m.running[t.Id] = h
	m.mu.Unlock()

	token := deriveWireToken(t.Token)
	go func() {
		// A start that dies reports the reason on its row, so the
		// dashboard shows WHY the tunnel is down, not just that it is.
		// The handle comes out of the running map either way: a dead handle
		// left behind makes every later StartOne/StartAll a no-op and the
		// tunnel stays dark with no error anywhere. StopOne already removed
		// its handle, so the pointer check keeps a restarted tunnel's own
		// entry from being cleared by the old goroutine.
		reported := false
		defer func() {
			// Closed LAST (the defers below it have already run): only now
			// is the engine really gone and its ports free again.
			defer close(h.done)
			m.mu.Lock()
			if h2, ok := m.running[t.Id]; ok && h2 == h {
				delete(m.running, t.Id)
			}
			m.mu.Unlock()
			if !reported && !h.failed.Load() {
				m.reportStatus(t.Id, model.TunnelDown, "")
			}
		}()
		// A panic in the engine goroutine must never take the panel down
		// with it: recover, surface it on the row, and let the cleanup
		// defer above (registered first, runs after this one) clear the
		// handle without overwriting the concrete error with a bare down.
		defer func() {
			if r := recover(); r != nil {
				h.failed.Store(true)
				m.reportStatus(t.Id, model.TunnelError, fmt.Sprintf("tunnel engine panic: %v", r))
				logger.Warning("tunnel", t.Name, "engine panic recovered:", r)
			}
		}()
		// Registered LAST among the defers, so it runs FIRST: if an engine
		// ever returns on its own (a carrier died, a peer went away), its
		// context is cancelled BEFORE h.done closes. That releases every
		// ctx.Done watcher holding a forwarded-port listener, so a tunnel
		// cannot die while still squatting on 8444.
		defer cancel()
		if err := m.runRole(ctx, t, h, token); err != nil {
			if ctx.Err() == nil {
				// A real error, not a shutdown: surface it.
				reported = true
				h.failed.Store(true)
				m.reportStatus(t.Id, model.TunnelError, err.Error())
				logger.Warning("tunnel", t.Name, "ended:", err)
				return
			}
			logger.Warning("tunnel", t.Name, "ended:", err)
		}
	}()

	// The wire role is derived from Direction, never read from the stored
	// Role column: that column is a compatibility mirror of an older binary's
	// model, and a row edited through the Direct/Reverse UI updates Direction
	// only. Deriving here is what makes a Direct tunnel actually dial.
	t.Normalize()
	// Asynchronous so a slow loopback probe never delays the listener/handshake.
	go preflightBackends(t)
	if t.Role == model.TunnelRoleServer {
		select {
		case err := <-h.ready:
			if err != nil {
				// Remove the handle: nothing is listening. Failed is set so
				// the engine goroutine's cleanup does not overwrite this
				// concrete error with a bare "down".
				h.failed.Store(true)
				m.StopOne(t.Id)
				m.reportStatus(t.Id, model.TunnelError, err.Error())
				return err
			}
		case <-time.After(3 * time.Second):
			// The listener is still not ready. Do not leak the handle; let
			// the goroutine's shutdown path report the concrete reason.
			h.failed.Store(true)
			m.StopOne(t.Id)
			m.reportStatus(t.Id, model.TunnelError, "tunnel listener did not become ready within 3s")
			return fmt.Errorf("tunnel listener did not become ready within 3s")
		}
		// The listener is bound, so the endpoint is up even with no peer
		// connected yet. Reporting "down" here made a healthy server read as
		// broken until the first client connected — the "source server does
		// not show it is online" report. Connections stays 0 until someone
		// actually arrives, and the stall clock is left at 0 so an idle
		// server is not treated as wedged (the dead-handle path still
		// restarts it if the listener ever dies).
		m.reportStatus(t.Id, model.TunnelUp, "")
	} else {
		// A client that has not completed its handshake is not up yet; the
		// engine keeps dialing and the row stays down with the retry visible
		// in the log rather than claiming a link that is not established.
		m.reportStatus(t.Id, model.TunnelDown, "")
	}
	m.stampUpSince(t.Id)
	return nil
}

// stampUpSince records one tunnel's "up since now" on its row: the watchdog's
// freshness window starts at the last start, not the last save.
func (m *Manager) stampUpSince(id int) {
	db := database.GetDB()
	if db == nil {
		return
	}
	_ = db.Model(&model.TunnelPair{}).Where("id = ?", id).
		Updates(map[string]any{"up_since": time.Now().UnixMilli(), "connections": 0}).Error
}

// isHex is the one-char token validation, table-driven.
func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// runRole is the role's half: a server role listens for the peer's control
// connection and relays; a client role dials it. The matrix:
//
//	server + tcp      -> ListenTCP, accept, performControl, pumpStream
//	server + tcp-tls  -> ListenTCP + TLS (the panel's managed cert)
//	server + ws/wss   -> an HTTP listener that upgrades to WebSocket
//	client + *        -> openTransport (dial), performControl, pumpStream
//
// Fallbacks: the client role walks its chain (active carrier first, then
// the fallbacks in order) until one settles. The server role listens on its
// active carrier; to use another carrier both rows must name it active (or
// be created as two rows on two ports).
func (m *Manager) runRole(ctx context.Context, t *model.TunnelPair, h *handle, token [tokenLen]byte) error {
	if t.Transport == model.TunnelTransportUDP {
		return errors.New("udp is a forwarded-port mode, not a standalone tunnel transport; use tcp, tcp-tls, stealth, tcpmux, ws, wss, wsmux, wssmux, kcp, quic, or a bh-* backhaul transport")
	}
	// Same derivation as start(): Direction decides, Role is the mirror.
	t.Normalize()
	// Backhaul-wire transports run their own control/pool engine; the
	// frame pump below is the native protocol only.
	if model.IsBackhaulTransport(t.Transport) {
		return m.runBackhaul(ctx, t, h)
	}
	if t.Role == model.TunnelRoleServer {
		return m.runServerChain(ctx, t, h, token)
	}
	// Client role: dial the server, then the same pump + listeners. A dial
	// failure is retried every 2s until the peer comes up or the context
	// cancels, retrying on the row's own transport. The interval is
	// deliberately short: the usual wait is a peer whose operator is still
	// approving the request, and once that lands the tunnel must come up in
	// seconds, not after another 10s silence. A dial costs nothing.
	var handshookOnce sync.Once
	for {
		c, err := openTransport(ctx, t, false)
		settled := t.Transport
		if err != nil {
			logger.Debug("tunnel", t.Name, "dial on", settled, "failed:", err, "— retrying")
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
				continue
			}
		}
		applySocketBuffers(c, t.Tuning)
		if err := performControl(c, false, token, roleClient); err != nil {
			// A failed handshake leaves this end idle and retrying, and the
			// running handle must stay observable (the watchdog and UI report
			// the retry state) instead of being removed while the retry loop
			// is still alive.
			c.Close()
			m.reportStatus(t.Id, model.TunnelError, "peer handshake failed: "+err.Error())
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
				continue
			}
		}
		// The link settled on a carrier other than the row's active one:
		// report which, so the dashboard shows "up on wss" rather than a
		// carrier that is actually down. The row's own Transport field is
		// not mutated: the active carrier stays the operator's preference,
		// and the fallbacks are the "the preference is not available" case.
		if settled != t.Transport {
			h.settledOnCarrier.Store(settled)
			atomic.StoreInt64(&h.settledOn, time.Now().UnixMilli())
			logger.Info("tunnel", t.Name, "settled on fallback carrier", settled, "instead of active", t.Transport)
		}
		// Now the control link is really established; only from here may
		// the row say "up".
		m.reportStatus(t.Id, model.TunnelUp, "")
		m.stampUpSince(t.Id)
		handshookOnce.Do(func() { close(h.clientHandshook) })
		// One context per control link: when this link dies its pumps and
		// relay goroutines die with it, while the ENGINE stays alive to
		// re-dial. Returning here (the old behaviour) removed the handle
		// and left the tunnel dark until the 2-minute watchdog restart.
		linkCtx, linkCancel := context.WithCancel(ctx)
		go keepalivePump(linkCtx, c)
		h.setConn(c)
		// On teardown close the control connection too: pumpFrames is
		// blocked in readFrame(c), and leaving it parked kept the engine
		// goroutine (and h.done) alive after StopOne. The attempt-done
		// channel releases this watcher when a link ends normally, so a
		// client that re-dials every 2s cannot accumulate goroutines.
		attemptDone := make(chan struct{})
		go func() {
			select {
			case <-linkCtx.Done():
				c.Close()
			case <-attemptDone:
			}
		}()
		link := newStreamReg()
		pumpFrames(linkCtx, c, t, link, h)
		close(attemptDone)
		linkCancel()
		h.clearConn(c)
		atomic.StoreInt64(&h.rttMs, 0)
		m.reportStatus(t.Id, model.TunnelDown, "")
		// Re-dial immediately, like the bh-* client loop: a peer that
		// restarted its engine is back within seconds, not minutes.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// runServerChain is the server role's half: it listens on the row's active
// carrier only. A single port cannot serve two carriers' handshakes at
// once (a tcp handshake's first bytes are not a wss upgrade, and vice
// versa), and there is no fallback carrier list — the row's transport IS
// the carrier, on both ends.
func (m *Manager) runServerChain(ctx context.Context, t *model.TunnelPair, h *handle, token [tokenLen]byte) error {
	return m.runServerOne(ctx, t, h, token)
}

// runServerOne is the server role's single-carrier path: listen on the
// row's active carrier, accept, and let the FIRST valid control
// connection become the stream channel.
func (m *Manager) runServerOne(ctx context.Context, t *model.TunnelPair, h *handle, token [tokenLen]byte) error {
	// A TLS/WSS server needs the panel's own certificate pair. Resolve it
	// here rather than accepting a half-configured listener that would fail
	// every handshake (or, worse, silently answer with no certificate).
	files := ResolveTLSFiles()
	if t.Transport == model.TunnelTransportTCPTLS || t.Transport == model.TunnelTransportWSS || t.Transport == model.TunnelTransportWSSMux {
		if err := ValidateTLSFiles(files); err != nil {
			return err
		}
	}
	// Listen on THIS panel, never on the peer's address.
	//
	// ServerAddr carries where the PEER is — the address the dialing side
	// connects to. Binding it directly (the old code) made the listener try to
	// claim an IP that belongs to the other machine, so every start failed with
	// "bind: cannot assign requested address" on a perfectly healthy panel.
	// The listen side takes the PORT from the row and binds this panel's own
	// address: LocalAddr when the operator gave one (an IP or a domain that
	// resolves here), otherwise ServerAddr's host, otherwise the wildcard.
	// A non-local host falls back to wildcard rather than failing the start.
	host := strings.TrimSpace(t.LocalAddr.Host)
	if host == "" {
		host = strings.TrimSpace(t.ServerAddr.Host)
	}
	if host == "" || isRemoteOnlyHost(host) {
		host = "0.0.0.0"
	}
	bindAddr := net.JoinHostPort(host, strconv.Itoa(t.ServerAddr.Port))
	// The two UDP carriers own their base listener (a KCP listener, a QUIC
	// listener on a UDP socket); every stream carrier starts from a plain
	// TCP listener that listenTransport then wraps (TLS, WebSocket, Noise,
	// smux). The wrap below is transport-shaped either way.
	var ln net.Listener
	var err error
	switch t.Transport {
	case model.TunnelTransportKCP:
		ln, err = kcpListen(bindAddr, t.Token, t.Tuning)
	case model.TunnelTransportQUIC:
		ln, err = quicListen(bindAddr)
	default:
		ln, err = net.Listen("tcp", bindAddr)
	}
	if err != nil {
		return err
	}
	defer ln.Close()
	ln, cleanup, err := listenTransport(ln, t, files)
	if err != nil {
		h.ready <- err
		return err
	}
	defer cleanup()
	// The accept loop below BLOCKS in Accept, which knows nothing about the
	// handle's context: a StopOne (disable, delete, edit-restart) cancelled
	// the context and left this goroutine parked in Accept forever, holding
	// the port. Every later start of the same tunnel then answered "address
	// already in use" until the panel restarted, and a deleted tunnel's port
	// stayed bound serving nobody. Closing the listener on cancel is what
	// unblocks Accept — the error return is the shutdown path.
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	// The port is now bound and ready; the caller may finish its start.
	h.ready <- nil
	// BackPack's "generation outlives kharej" rule: the forwarded-port
	// listeners are bound ONCE, for the engine's whole life, and each
	// accepted user connection uses WHICHEVER control link is settled at
	// that instant. Returning from the accept loop after the first link
	// died (the old behaviour) closed the control listener AND leaked
	// the forwarded listeners on an un-cancelled context — no ping, no
	// way to accept the peer's re-dial, and 8444 still bound forever.
	var current atomic.Pointer[serverLink]
	go startServerListeners(ctx, t, h, func() *serverLink { return current.Load() })
	// The server accepts a control connection, serves it until it dies,
	// then accepts the NEXT one on the same listener and the same ports.
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		// The preset's socket buffers belong on the control carrier too:
		// every forwarded byte crosses it on the way to the peer.
		applySocketBuffers(c, t.Tuning)
		if err := performControl(c, true, token, roleServer); err != nil {
			c.Close()
			continue
		}
		// The peer completed the handshake: now the control link is up.
		m.reportStatus(t.Id, model.TunnelUp, "")
		m.stampUpSince(t.Id)
		linkCtx, linkCancel := context.WithCancel(ctx)
		link := &serverLink{ctx: linkCtx, conn: c, reg: newStreamReg()}
		current.Store(link)
		go keepalivePump(linkCtx, c)
		h.setConn(c)
		// On teardown close the control connection too: pumpFrames is
		// blocked in readFrame(c), and leaving it parked kept the engine
		// goroutine (and h.done) alive after StopOne. The attempt-done
		// channel releases this watcher when a link ends normally.
		attemptDone := make(chan struct{})
		go func() {
			select {
			case <-linkCtx.Done():
				c.Close()
			case <-attemptDone:
			}
		}()
		pumpFrames(linkCtx, c, t, link.reg, h)
		close(attemptDone)
		linkCancel()
		current.CompareAndSwap(link, nil)
		h.clearConn(c)
		atomic.StoreInt64(&h.rttMs, 0)
		// The listener is STILL up: only the peer's link went away. The
		// row is not "up" until the next handshake completes.
		m.reportStatus(t.Id, model.TunnelDown, "")
	}
}
