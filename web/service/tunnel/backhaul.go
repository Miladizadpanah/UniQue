package tunnel

// Backhaul-wire engine: the Musixal/Backhaul control/pool protocol, run
// inside UniQue's tunnel manager so a UniQue panel can peer with another
// UniQue panel OR with a stock Backhaul binary (same token, same wire).
//
// Wire summary (binary.go / signals.go upstream):
//   - framing: SendBinaryString = u16be(len)+payload;
//     SendBinaryTransportString = u16be(len+1)+signalByte+payload.
//   - signals: HB=0, Chan=1, Ping=2, Closed=3, TCP=4, UDP=5, RTT=6.
//   - handshake (per physical connection): client sends
//     transport(token, Chan); server verifies and replies the same.
//   - the first valid connection from a client IP becomes the CONTROL
//     connection (1-byte signals both ways); later connections from the
//     same IP are POOL data connections. The server pins the control
//     source IP and discards pool connections from any other IP.
//   - on the control connection the server sends Chan to request a fresh
//     pool connection, HB on a heartbeat ticker, and reads RTT echoes.
//   - data plane: server takes a pool connection, sends
//     transport(remoteAddr, TCP|UDP), then streams bytes (TCP) or
//     length-prefixed datagrams (UDP) on that connection.
//   - mux variants (bh-tcpmux / bh-wsmux / bh-wssmux): the token handshake
//     still happens on the raw physical connection, then a smux session
//     carries control (first stream) and data streams (addr announced
//     with a plain binary string, per upstream mux mode).
//
// Roles follow Backhaul semantics, which are the REVERSE of the native
// engine's listener/dialer split: the UniQue SERVER role listens on the
// control port AND on every forwarded (user-facing) port, asking the
// client role to dial each map's Backend. The UniQue CLIENT role holds
// no user listeners; it keeps the control link plus a small pool and
// dials whatever address the server names (a bare port means loopback).
//
// Fallback chains do not apply to bh-* transports: the native fallback
// walk settles a single connection, this engine settles a pool. The
// service validation rejects bh-* names inside a fallback list.

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"

	"github.com/gorilla/websocket"
	"github.com/xtaci/smux"
)

// Backhaul signal bytes (upstream signals.go, same values).
const (
	bhSGHeartBeat = 0
	bhSGChan      = 1
	bhSGPing      = 2
	bhSGClosed    = 3
	bhSGTCP       = 4
	bhSGUDP       = 5
	bhSGRTT       = 6
)

const (
	// bhPoolTarget is how many idle data connections the client keeps
	// warm. Upstream's default connection_pool is 8 (its steady-state
	// profile); four starved concurrent clients on connect bursts.
	bhPoolTarget = 8
	// bhChanBuffer bounds queued pool connections on the server.
	bhChanBuffer = 256
	// bhHandshakeTO matches upstream's server-side handshake deadline
	// (with headroom for slow links; a wrong token still dies here).
	bhHandshakeTO = 5 * time.Second
	bhDialTO      = 10 * time.Second
	// bhHeartbeat is the control-channel heartbeat cadence. Upstream
	// defaults to 40s, but that outlives a sane stall cutoff: with the
	// watchdog marking links silent past 45s, a 40s beat false-stalls
	// every idle bh tunnel. 15s matches the native engine's keepalive
	// and still leaves three beats of grace. The byte itself is
	// unchanged, so stock BackHaul peers interoperate at any cadence.
	bhHeartbeat = 15 * time.Second
	// bhUDPIdle closes a server-side UDP session after this much silence.
	bhUDPIdle = 2 * time.Minute
	// bhMaxCtrlFrame caps a control/announce frame. Addresses and the
	// 64-char token are nowhere near this; the cap exists so a corrupt
	// peer cannot make the reader wait on a 64KiB frame that never ends.
	bhMaxCtrlFrame = 8192
)

// bhPoolTargetFor is BackPack's pool sizing applied to the BackHaul wire:
// Balance 4, Turbo 8 (the upstream default), Aggressive 32 refilled ahead
// of demand, Throughput 16 for sustained transfers. Both ends keep their own
// pool, so this is an end-local speed setting, not a paired one.
func bhPoolTargetFor(tuning string) int {
	switch tuning {
	case "balance":
		return 4
	case "aggressive":
		return 32
	case "throughput":
		return 16
	default:
		return bhPoolTarget
	}
}

// bhVariant is the decoded shape of a bh-* transport name.
type bhVariant struct {
	ws  bool // WebSocket physical carrier (vs raw TCP)
	tls bool // TLS under the WebSocket carrier
	mux bool // smux session over the physical connection
}

func bhVariantOf(t model.TunnelTransport) bhVariant {
	switch t {
	case model.TunnelTransportBHWS:
		return bhVariant{ws: true}
	case model.TunnelTransportBHWSS:
		return bhVariant{ws: true, tls: true}
	case model.TunnelTransportBHTCPMux:
		return bhVariant{mux: true}
	case model.TunnelTransportBHWSMux:
		return bhVariant{ws: true, mux: true}
	case model.TunnelTransportBHWSSMux:
		return bhVariant{ws: true, tls: true, mux: true}
	default: // bh-tcp
		return bhVariant{}
	}
}

// --- binary framing (upstream binary.go) ----------------------------------

// bhSendString writes u16be(len)+payload as one write.
func bhSendString(w io.Writer, payload []byte) error {
	var buf [2]byte
	binary.BigEndian.PutUint16(buf[:], uint16(len(payload)))
	if _, err := w.Write(buf[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// bhSendTransport writes u16be(len+1)+signal+payload as one write.
func bhSendTransport(w io.Writer, payload []byte, sig byte) error {
	fr := make([]byte, 0, len(payload)+3)
	var lb [2]byte
	binary.BigEndian.PutUint16(lb[:], uint16(len(payload)+1))
	fr = append(fr, lb[0], lb[1], sig)
	fr = append(fr, payload...)
	_, err := w.Write(fr)
	return err
}

// bhRecvTransport reads one transport string: u16be len, signal, payload.
func bhRecvTransport(r io.Reader) ([]byte, byte, error) {
	var lb [2]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return nil, 0, err
	}
	n := int(binary.BigEndian.Uint16(lb[:]))
	if n < 1 || n > bhMaxCtrlFrame {
		return nil, 0, fmt.Errorf("backhaul: implausible control frame length %d", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, 0, err
	}
	return body[1:], body[0], nil
}

// bhRecvString reads one plain binary string (mux data-stream announce).
func bhRecvString(r io.Reader) ([]byte, error) {
	var lb [2]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(lb[:]))
	if n > bhMaxCtrlFrame {
		return nil, fmt.Errorf("backhaul: implausible announce length %d", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

// bhWriteFrame / bhReadFrame carry one UDP datagram inside a data
// connection: u16be(len)+payload. UniQue-to-UniQue (and UniQue client to a
// UniQue server) only: upstream carries UDP-in-TCP the same length-prefixed
// way on its pool connection, so the shape matches.
func bhWriteFrame(w io.Writer, payload []byte) error {
	return bhSendString(w, payload)
}

func bhReadFrame(r io.Reader) ([]byte, error) {
	var lb [2]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return nil, err
	}
	body := make([]byte, int(binary.BigEndian.Uint16(lb[:])))
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

func bhSendByte(w io.Writer, b byte) error {
	_, err := w.Write([]byte{b})
	return err
}

// bhClientHandshake is the dialing half: announce the token, expect the
// server's echo under SG_Chan.
func bhClientHandshake(c net.Conn, token string) error {
	_ = c.SetDeadline(time.Now().Add(bhHandshakeTO))
	defer c.SetDeadline(time.Time{})
	if err := bhSendTransport(c, []byte(token), bhSGChan); err != nil {
		return err
	}
	payload, sig, err := bhRecvTransport(c)
	if err != nil {
		return err
	}
	if sig != bhSGChan || string(payload) != token {
		return errors.New("backhaul: server rejected the token")
	}
	return nil
}

// bhServerReadToken is the accepting half's first step: read and verify
// the client's token. Registration happens between read and reply (see
// handlePhysical) so a pool connection dialed the instant the handshake
// reply lands can never beat the control registration it depends on.
func bhServerReadToken(c net.Conn, token string) error {
	_ = c.SetDeadline(time.Now().Add(bhHandshakeTO))
	defer c.SetDeadline(time.Time{})
	payload, sig, err := bhRecvTransport(c)
	if err != nil {
		return err
	}
	if sig != bhSGChan || string(payload) != token {
		return errors.New("backhaul: wrong token")
	}
	return nil
}

// bhServerReplyToken echoes the verified token under SG_Chan.
func bhServerReplyToken(c net.Conn, token string) error {
	_ = c.SetWriteDeadline(time.Now().Add(bhHandshakeTO))
	defer c.SetWriteDeadline(time.Time{})
	return bhSendTransport(c, []byte(token), bhSGChan)
}

// bhRemoteIP extracts the host part of a connection's remote address; the
// control-pin compares IPs, not ports (a client NATs from one IP).
func bhRemoteIP(c net.Conn) string {
	addr := c.RemoteAddr().String()
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// bhResolveAddr mirrors upstream ResolveRemoteAddr: the server announces
// "host:port", a bare port, or (from a UniQue row) a Backend that may be
// either. A bare port targets this host's loopback.
func bhResolveAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return addr
	}
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	if _, err := strconv.Atoi(addr); err == nil {
		return "127.0.0.1:" + addr
	}
	return addr
}

// bhBindHost is runServerOne's listen-host rule, shared so a bh server
// binds the same interface the native server would.
func bhBindHost(t *model.TunnelPair) string {
	host := strings.TrimSpace(t.LocalAddr.Host)
	if host == "" {
		host = strings.TrimSpace(t.ServerAddr.Host)
	}
	if host == "" || isRemoteOnlyHost(host) {
		return "0.0.0.0"
	}
	return host
}

// --- counted piping ----------------------------------------------------------

// bhPipeBoth streams both directions on a dedicated data connection. A
// directional EOF is NOT the end of the session: the peer may half-close
// after sending its request and still wait for the response. BackPack issue
// #58 ("TCP half-close discards the remaining response direction") proves
// that closing both ends on the first EOF delivers an empty answer. Upstream
// BackHaul had the same all-or-nothing handler; here the first direction
// CloseWrite's its destination and only the second ends the pair.
// up counts a->b, down counts b->a.
func bhPipeBoth(a, b net.Conn, h *handle, tuning string) {
	size := relayParamsFor(tuning).bufferSize
	type result struct {
		dst   net.Conn
		clean bool
	}
	done := make(chan result, 2)
	go func() { d, c := bhCountedCopy(b, a, h, &h.bytesUp, size); done <- result{d, c} }()
	go func() { d, c := bhCountedCopy(a, b, h, &h.bytesDown, size); done <- result{d, c} }()
	first := <-done
	if first.clean {
		// Keep the other direction alive; a transport that cannot express
		// half-close falls back to the old full-close behaviour.
		if !closeWriteConn(first.dst) {
			a.Close()
			b.Close()
		}
	} else {
		a.Close()
		b.Close()
	}
	<-done
	a.Close()
	b.Close()
}

// bhCountedCopy moves one direction and reports whether it ended cleanly;
// dst is the connection that should receive the directional EOF.
func bhCountedCopy(dst, src net.Conn, h *handle, counter *int64, size int) (net.Conn, bool) {
	buf := make([]byte, size)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if werr := writeAllConn(dst, buf[:n]); werr != nil {
				return dst, false
			}
			atomic.AddInt64(counter, int64(n))
			atomic.StoreInt64(&h.lastByte, time.Now().UnixNano())
		}
		if err != nil {
			return dst, errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)
		}
	}
}

// --- server core -------------------------------------------------------------

type bhServer struct {
	token  string
	tuning string
	v      bhVariant
	h      *handle
	onUp   func()

	poolCh chan net.Conn

	// rttSent is the UnixNano of the one outstanding SG_RTT probe. The
	// stock BackHaul wire uses a bare signal byte for RTT (the client echoes
	// it), so one probe at a time is enough to measure the round trip —
	// BackPack's "real ping" on this carrier.
	rttSent int64

	mu        sync.Mutex
	control   net.Conn
	controlIP string
	poolSet   map[net.Conn]struct{}
	closed    bool
}

func newBHServer(token, tuning string, v bhVariant, h *handle, onUp func()) *bhServer {
	return &bhServer{
		token:   token,
		tuning:  tuning,
		v:       v,
		h:       h,
		onUp:    onUp,
		poolCh:  make(chan net.Conn, bhChanBuffer),
		poolSet: map[net.Conn]struct{}{},
	}
}

// setControl installs c as THE control connection (closing any previous
// one from the same client), then runs its signal reader and writer.
func (s *bhServer) setControl(c net.Conn, ip string) {
	s.mu.Lock()
	old := s.control
	s.control = c
	s.controlIP = ip
	closed := s.closed
	s.mu.Unlock()
	if old != nil && old != c {
		old.Close()
	}
	if closed {
		c.Close()
		return
	}
	if s.onUp != nil {
		s.onUp()
	}
	go s.controlReader(c)
	go s.controlWriter(c)
}

// clearControl forgets c if it is still the installed control, and tears
// down the pool: pooled connections speak to the client that owned the
// dead control, and upstream discards them with it. A stale control's
// death (already replaced) purges nothing.
func (s *bhServer) clearControl(c net.Conn) {
	s.mu.Lock()
	if s.control != c {
		s.mu.Unlock()
		return
	}
	s.control = nil
	s.controlIP = ""
	atomic.StoreInt64(&s.rttSent, 0)
	atomic.StoreInt64(&s.h.rttMs, 0)
	pool := make([]net.Conn, 0, len(s.poolSet))
	for pc := range s.poolSet {
		pool = append(pool, pc)
	}
	s.poolSet = map[net.Conn]struct{}{}
	s.mu.Unlock()
	for _, pc := range pool {
		pc.Close()
	}
}

// controlReader drains 1-byte signals from the client. The client only
// echoes RTT and announces Closed; anything else is ignored, but the
// read itself is the livenessdaemon: its failure ends the control.
func (s *bhServer) controlReader(c net.Conn) {
	defer func() {
		s.clearControl(c)
		c.Close()
	}()
	var one [1]byte
	for {
		if _, err := io.ReadFull(c, one[:]); err != nil {
			return
		}
		// Any control byte (heartbeat, Chan request) is proof of life:
		// stamp it, or an idle-but-healthy link false-stalls on the
		// server half while the pool sits full and silent.
		atomic.StoreInt64(&s.h.lastByte, time.Now().UnixNano())
		if one[0] == bhSGRTT {
			// The client echoed the RTT probe: that round trip is the real
			// ping the dashboard shows. A stock BackHaul client echoes the
			// same byte, so this measures on a mixed pair too.
			if sent := atomic.LoadInt64(&s.rttSent); sent > 0 {
				if ms := (time.Now().UnixNano() - sent) / int64(time.Millisecond); ms >= 0 && ms < 60000 {
					atomic.StoreInt64(&s.h.rttMs, ms)
				}
				atomic.StoreInt64(&s.rttSent, 0)
			}
		}
		if one[0] == bhSGClosed {
			return
		}
	}
}

// controlWriter heartbeats and keeps requesting pool connections while
// the pool is starved (upstream sends Chan from its pool maintainer).
func (s *bhServer) controlWriter(c net.Conn) {
	hb := time.NewTicker(bhHeartbeat)
	defer hb.Stop()
	starve := time.NewTicker(time.Second)
	defer starve.Stop()
	rtt := time.NewTicker(pingInterval)
	defer rtt.Stop()
	for {
		select {
		case <-rtt.C:
			if !s.isControl(c) {
				return
			}
			// One outstanding probe at a time: no queue, no stale echo.
			if atomic.CompareAndSwapInt64(&s.rttSent, 0, time.Now().UnixNano()) {
				if err := bhSendByte(c, bhSGRTT); err != nil {
					return
				}
			}
		case <-hb.C:
			if !s.isControl(c) {
				return
			}
			if err := bhSendByte(c, bhSGHeartBeat); err != nil {
				return
			}
		case <-starve.C:
			if !s.isControl(c) {
				return
			}
			if len(s.poolCh) == 0 {
				if err := bhSendByte(c, bhSGChan); err != nil {
					return
				}
			}
		}
	}
}

func (s *bhServer) isControl(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.control == c && !s.closed
}

func (s *bhServer) addPool(c net.Conn) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		c.Close()
		return
	}
	s.poolSet[c] = struct{}{}
	s.mu.Unlock()
	select {
	case s.poolCh <- c:
	default:
		s.removePool(c)
		c.Close()
	}
}

func (s *bhServer) removePool(c net.Conn) {
	s.mu.Lock()
	delete(s.poolSet, c)
	s.mu.Unlock()
}

// takePool blocks for the next pooled connection or ctx cancellation.
func (s *bhServer) takePool(ctx context.Context) (net.Conn, error) {
	select {
	case c := <-s.poolCh:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// closeAll ends the control link and every pooled connection (shutdown).
func (s *bhServer) closeAll() {
	s.mu.Lock()
	s.closed = true
	c := s.control
	s.control = nil
	s.controlIP = ""
	atomic.StoreInt64(&s.rttSent, 0)
	atomic.StoreInt64(&s.h.rttMs, 0)
	pool := make([]net.Conn, 0, len(s.poolSet))
	for pc := range s.poolSet {
		pool = append(pool, pc)
	}
	s.poolSet = map[net.Conn]struct{}{}
	s.mu.Unlock()
	if c != nil {
		_ = bhSendByte(c, bhSGClosed)
		c.Close()
	}
	for _, pc := range pool {
		pc.Close()
	}
}

// serveMuxSession runs one authenticated physical connection's smux
// session: first stream = control, the rest = pool. The caller has
// already pinned/verified the physical connection's token handshake.
func (s *bhServer) serveMuxSession(c net.Conn, ip string) {
	sess, err := smux.Server(c, smux.DefaultConfig())
	if err != nil {
		c.Close()
		return
	}
	defer sess.Close()
	// Pin check: a second client must not smuggle pool streams into a
	// pool the first control owns.
	s.mu.Lock()
	foreign := s.control != nil && s.controlIP != "" && s.controlIP != ip
	s.mu.Unlock()
	if foreign {
		return
	}
	first := true
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		if first {
			first = false
			s.setControl(st, ip)
		} else {
			s.addPool(st)
		}
	}
}

// handlePhysical finishes one accepted physical connection: handshake,
// then role assignment. wsPath is "/channel" or "/tunnel..." for the
// WebSocket carrier, "" for raw TCP (role by arrival order).
func (s *bhServer) handlePhysical(c net.Conn, wsPath string) {
	ip := bhRemoteIP(c)
	if err := bhServerReadToken(c, s.token); err != nil {
		c.Close()
		return
	}
	if s.v.mux {
		if err := bhServerReplyToken(c, s.token); err != nil {
			c.Close()
			return
		}
		s.serveMuxSession(c, ip)
		return
	}
	// Decide the role and register BEFORE replying: the reply is the
	// client's cue to dial pool connections, and a fast pool dial must
	// find the control already pinned (or, on raw TCP, must not be
	// mistaken for the control itself).
	registered := false
	if s.v.ws {
		switch {
		case wsPath == "/channel":
			s.setControl(c, ip)
			registered = true
		case strings.HasPrefix(wsPath, "/tunnel"):
			s.mu.Lock()
			pinned := s.control != nil && s.controlIP == ip
			s.mu.Unlock()
			if pinned {
				s.addPool(c)
				registered = true
			}
		}
	} else {
		// Raw TCP: the first valid connection from an IP takes control;
		// later ones from the same IP join the pool; any other IP waits
		// until no control is installed (upstream's pinning rule).
		s.mu.Lock()
		if s.control == nil {
			s.mu.Unlock()
			s.setControl(c, ip)
			registered = true
		} else {
			pinned := s.controlIP == ip
			s.mu.Unlock()
			if pinned {
				s.addPool(c)
				registered = true
			}
		}
	}
	if !registered {
		c.Close()
		return
	}
	if err := bhServerReplyToken(c, s.token); err != nil {
		c.Close()
		s.clearControl(c)
	}
}

// wsHandler is the bh-ws/bh-wss accept path: Bearer auth first (upstream
// rejects before upgrade), then the same in-band token handshake inside
// the binary stream.
func (s *bhServer) wsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	up := websocket.Upgrader{
		ReadBufferSize:  16 * 1024,
		WriteBufferSize: 16 * 1024,
		CheckOrigin:     func(*http.Request) bool { return true },
	}
	wc, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.handlePhysical(&wsConn{ws: wc}, r.URL.Path)
}

// handleUserTCP serves one accepted user connection on a forwarded port:
// borrow a pool connection, announce the Backend, stream both ways.
func (s *bhServer) handleUserTCP(ctx context.Context, user net.Conn, target string) {
	atomic.AddInt64(&s.h.connections, 1)
	defer atomic.AddInt64(&s.h.connections, -1)
	defer user.Close()
	for {
		pc, err := s.takePool(ctx)
		if err != nil {
			return
		}
		// Mux data streams announce with a plain binary string (upstream
		// mux mode carries no signal byte); physical pool connections
		// announce with the transport string.
		if s.v.mux {
			err = bhSendString(pc, []byte(target))
		} else {
			err = bhSendTransport(pc, []byte(target), bhSGTCP)
		}
		if err != nil {
			s.removePool(pc)
			pc.Close()
			continue // dead pool conn; try the next
		}
		bhPipeBoth(user, pc, s.h, s.tuning)
		s.removePool(pc)
		pc.Close()
		return
	}
}

// --- server-side UDP sessions ------------------------------------------------

type bhUDPSession struct {
	conn net.Conn
	src  *net.UDPAddr
	mu   sync.Mutex // serialises frame writes
	last int64      // atomic UnixNano of last datagram either way
}

type bhUDPListener struct {
	pc       net.PacketConn
	target   string
	core     *bhServer
	ctx      context.Context
	mu       sync.Mutex
	sessions map[string]*bhUDPSession
}

func (u *bhUDPListener) serve() {
	buf := make([]byte, 65535)
	for {
		n, addr, err := u.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		src, ok := addr.(*net.UDPAddr)
		if !ok {
			continue
		}
		u.dispatch(src, append([]byte(nil), buf[:n]...))
	}
}

func (u *bhUDPListener) dispatch(src *net.UDPAddr, data []byte) {
	key := src.String()
	u.mu.Lock()
	sess := u.sessions[key]
	u.mu.Unlock()
	if sess == nil {
		var err error
		sess, err = u.openSession(src)
		if err != nil {
			return
		}
	}
	sess.mu.Lock()
	err := bhWriteFrame(sess.conn, data)
	sess.mu.Unlock()
	if err != nil {
		u.drop(key, sess)
		return
	}
	atomic.StoreInt64(&sess.last, time.Now().UnixNano())
	atomic.AddInt64(&u.core.h.bytesUp, int64(len(data)))
	atomic.StoreInt64(&u.core.h.lastByte, time.Now().UnixNano())
}

func (u *bhUDPListener) openSession(src *net.UDPAddr) (*bhUDPSession, error) {
	for {
		pc, err := u.core.takePool(u.ctx)
		if err != nil {
			return nil, err
		}
		if err := bhSendTransport(pc, []byte(u.target), bhSGUDP); err != nil {
			u.core.removePool(pc)
			pc.Close()
			continue
		}
		sess := &bhUDPSession{conn: pc, src: src, last: time.Now().UnixNano()}
		u.mu.Lock()
		if u.sessions == nil {
			u.sessions = map[string]*bhUDPSession{}
		}
		u.sessions[src.String()] = sess
		u.mu.Unlock()
		atomic.AddInt64(&u.core.h.connections, 1)
		go u.sessionReader(src.String(), sess)
		return sess, nil
	}
}

func (u *bhUDPListener) sessionReader(key string, sess *bhUDPSession) {
	defer func() {
		u.drop(key, sess)
		atomic.AddInt64(&u.core.h.connections, -1)
	}()
	for {
		payload, err := bhReadFrame(sess.conn)
		if err != nil {
			return
		}
		if _, err := u.pc.WriteTo(payload, sess.src); err != nil {
			return
		}
		atomic.StoreInt64(&sess.last, time.Now().UnixNano())
		atomic.AddInt64(&u.core.h.bytesDown, int64(len(payload)))
		atomic.StoreInt64(&u.core.h.lastByte, time.Now().UnixNano())
	}
}

func (u *bhUDPListener) drop(key string, sess *bhUDPSession) {
	u.mu.Lock()
	if u.sessions[key] == sess {
		delete(u.sessions, key)
	}
	u.mu.Unlock()
	u.core.removePool(sess.conn)
	sess.conn.Close()
}

// reap closes sessions idle past bhUDPIdle; runs until the tunnel stops.
func (u *bhUDPListener) reap() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-t.C:
		}
		cutoff := time.Now().Add(-bhUDPIdle).UnixNano()
		u.mu.Lock()
		var stale []*bhUDPSession
		for key, sess := range u.sessions {
			if atomic.LoadInt64(&sess.last) < cutoff {
				stale = append(stale, sess)
				delete(u.sessions, key)
			}
		}
		u.mu.Unlock()
		for _, sess := range stale {
			u.core.removePool(sess.conn)
			sess.conn.Close()
		}
	}
}

// --- server role -------------------------------------------------------------

// runBackhaulServer is the server-role engine for bh-* transports: bind
// the control listener and every forwarded user port, then answer pool
// requests until stopped. ready is signalled exactly once (bind outcome),
// matching runServerOne's contract with Manager.start.
func (m *Manager) runBackhaulServer(ctx context.Context, t *model.TunnelPair, h *handle) error {
	v := bhVariantOf(t.Transport)
	if v.tls {
		if err := ValidateTLSFiles(ResolveTLSFiles()); err != nil {
			h.ready <- err
			return err
		}
	}
	core := newBHServer(t.Token, t.Tuning, v, h, func() {
		m.reportStatus(t.Id, model.TunnelUp, "")
		m.stampUpSince(t.Id)
	})

	var readyOnce sync.Once
	ready := func(err error) { readyOnce.Do(func() { h.ready <- err }) }

	bindAddr := net.JoinHostPort(bhBindHost(t), strconv.Itoa(t.ServerAddr.Port))
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		ready(err)
		return err
	}

	var closers []io.Closer
	closers = append(closers, ln)
	closeAll := func() {
		for _, c := range closers {
			c.Close()
		}
		core.closeAll()
	}
	go func() {
		<-ctx.Done()
		closeAll()
	}()

	// Control accept path.
	if v.ws {
		var serveLn net.Listener = ln
		if v.tls {
			cert, cerr := tls.LoadX509KeyPair(ResolveTLSFiles().CertFile, ResolveTLSFiles().KeyFile)
			if cerr != nil {
				ready(cerr)
				closeAll()
				return cerr
			}
			cfg := tlsServerConfig(cert)
			serveLn = tls.NewListener(ln, cfg)
			closers = append(closers, serveLn)
		}
		srv := &http.Server{Handler: http.HandlerFunc(core.wsHandler), IdleTimeout: -1}
		closers = append(closers, srv)
		go func() { _ = srv.Serve(serveLn) }()
	} else {
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go core.handlePhysical(c, "")
			}
		}()
	}

	// User-facing listeners, one per forwarded port (Backhaul semantics:
	// the server side owns the listen ports; the client dials Backends).
	portmaps, _ := t.ForwardedPortsJSON()
	for _, pm := range portmaps {
		if pm.Local <= 0 {
			continue
		}
		target := pm.Backend
		if target == "" {
			target = fmt.Sprintf("127.0.0.1:%d", pm.Local)
		}
		addr := net.JoinHostPort(bhBindHost(t), strconv.Itoa(pm.Local))
		if pm.UDP {
			if v.mux {
				logger.Warning("tunnel", t.Name, "bh mux transports carry TCP only; udp port", pm.Local, "skipped")
				continue
			}
			pkt, err := net.ListenPacket("udp", addr)
			if err != nil {
				ready(err)
				closeAll()
				return err
			}
			closers = append(closers, pkt)
			ul := &bhUDPListener{pc: pkt, target: target, core: core, ctx: ctx, sessions: map[string]*bhUDPSession{}}
			go ul.serve()
			go ul.reap()
			continue
		}
		uln, err := net.Listen("tcp", addr)
		if err != nil {
			ready(err)
			closeAll()
			return err
		}
		closers = append(closers, uln)
		go func(ln net.Listener, target string) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				// User traffic crosses THIS socket into the tunnel. Do not
				// pin SO_RCVBUF/SO_SNDBUF here: that disables kernel
				// auto-tuning and costs throughput on a fast uplink
				// (BackPack's so_pin_tcp=false). NoDelay only.
				setTCPNoDelay(c)
				go core.handleUserTCP(ctx, c, target)
			}
		}(uln, target)
	}

	ready(nil)
	<-ctx.Done()
	closeAll()
	return ctx.Err()
}

// --- client role -------------------------------------------------------------

// bhLink is one control-link attempt: the control connection (or mux
// session), its pool, and the tracked closers torn down when it dies.
type bhLink struct {
	ctx    context.Context
	cancel context.CancelFunc
	t      *model.TunnelPair
	h      *handle
	v      bhVariant
	token  string

	control     net.Conn // signal writer sink (physical conn or stream 0)
	sess        *smux.Session
	ctrlWriteMu sync.Mutex

	mu         sync.Mutex
	closers    map[net.Conn]struct{}
	poolTarget int
	pools      int64 // atomic: live pool conns/streams
}

func (l *bhLink) track(c net.Conn) {
	l.mu.Lock()
	l.closers[c] = struct{}{}
	l.mu.Unlock()
}

func (l *bhLink) untrack(c net.Conn) {
	l.mu.Lock()
	delete(l.closers, c)
	l.mu.Unlock()
}

func (l *bhLink) closeAll() {
	l.mu.Lock()
	cs := make([]net.Conn, 0, len(l.closers))
	for c := range l.closers {
		cs = append(cs, c)
	}
	l.closers = map[net.Conn]struct{}{}
	l.mu.Unlock()
	l.signal(bhSGClosed)
	atomic.StoreInt64(&l.h.rttMs, 0)
	if l.sess != nil {
		l.sess.Close()
	}
	if l.control != nil {
		l.control.Close()
	}
	for _, c := range cs {
		c.Close()
	}
}

func (l *bhLink) signal(b byte) {
	if l.control == nil {
		return
	}
	l.ctrlWriteMu.Lock()
	_ = bhSendByte(l.control, b)
	l.ctrlWriteMu.Unlock()
}

// dialPhysical opens one physical connection to the server: raw TCP, or
// a WebSocket upgrade to path ("/channel" for control, "/tunnel/<n>" for
// pool connections — upstream's naming, so a stock server accepts both).
func (l *bhLink) dialPhysical(path string) (net.Conn, error) {
	addr := l.t.ServerAddr.String()
	if l.v.ws {
		scheme := "ws"
		if l.v.tls {
			scheme = "wss"
		}
		dialer := websocket.Dialer{HandshakeTimeout: bhDialTO}
		if l.v.tls {
			// Upstream dials wss with verification off (its server may
			// present any panel cert); the in-band token is the auth.
			dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // Backhaul-wire interop
		}
		hdr := http.Header{}
		hdr.Set("Authorization", "Bearer "+l.token)
		hdr.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/114.0.0.0 Safari/537.36")
		wc, _, err := dialer.DialContext(l.ctx, scheme+"://"+addr+path, hdr)
		if err != nil {
			return nil, err
		}
		return &wsConn{ws: wc}, nil
	}
	d := net.Dialer{Timeout: bhDialTO}
	return d.DialContext(l.ctx, "tcp", addr)
}

// controlReader consumes 1-byte signals: Chan asks for a pool connection,
// RTT gets its echo (upstream's latency probe), Closed/HB need nothing.
// Any read failure ends the link.
func (l *bhLink) controlReader() {
	defer l.cancel()
	var one [1]byte
	for {
		if _, err := io.ReadFull(l.control, one[:]); err != nil {
			return
		}
		switch one[0] {
		case bhSGChan:
			go l.openPool()
		case bhSGRTT:
			l.signal(bhSGRTT)
		case bhSGClosed:
			return
		}
	}
}

// maintainer keeps bhPoolTarget pool connections warm, topping up after
// each served session consumes one. A failed open backs off to the tick.
func (l *bhLink) maintainer() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-t.C:
			for atomic.LoadInt64(&l.pools) < int64(l.poolTarget) {
				if !l.openPool() {
					break
				}
			}
		}
	}
}

// openPool establishes one more data connection (physical or mux stream),
// runs its handshake where the wire needs one, and serves it in the
// background. The pool slot is reserved before dialing so concurrent
// Chan requests cannot overshoot the target.
func (l *bhLink) openPool() bool {
	if atomic.AddInt64(&l.pools, 1) > int64(l.poolTarget+2) {
		atomic.AddInt64(&l.pools, -1)
		return false
	}
	release := func() { atomic.AddInt64(&l.pools, -1) }

	if l.v.mux {
		st, err := l.sess.OpenStream()
		if err != nil {
			release()
			l.cancel()
			return false
		}
		l.track(st)
		go func() {
			defer release()
			defer func() { l.untrack(st); st.Close() }()
			l.servePoolStream(st)
		}()
		return true
	}

	path := ""
	if l.v.ws {
		path = "/tunnel/" + strconv.Itoa(int(rand.Int31()))
	}
	c, err := l.dialPhysical(path)
	if err != nil {
		release()
		return false
	}
	if err := bhClientHandshake(c, l.token); err != nil {
		c.Close()
		release()
		return false
	}
	l.track(c)
	go func() {
		defer release()
		defer func() { l.untrack(c); c.Close() }()
		l.servePoolConn(c)
	}()
	return true
}

// servePoolConn reads the server's announce on a fresh pool connection
// and runs exactly that one session (upstream pool semantics).
func (l *bhLink) servePoolConn(c net.Conn) {
	payload, sig, err := bhRecvTransport(c)
	if err != nil {
		return
	}
	switch sig {
	case bhSGTCP:
		l.dialTCP(string(payload), c)
	case bhSGUDP:
		l.serveUDP(string(payload), c)
	}
}

// servePoolStream is the mux-mode announce: a plain binary string naming
// the target, then raw bytes (mux streams are TCP-only upstream).
func (l *bhLink) servePoolStream(st *smux.Stream) {
	addr, err := bhRecvString(st)
	if err != nil {
		return
	}
	l.dialTCP(string(addr), st)
}

// dialTCP dials the announced target locally and pipes it to the data
// connection until either side ends.
func (l *bhLink) dialTCP(target string, data net.Conn) {
	d := net.Dialer{Timeout: bhDialTO}
	up, err := d.DialContext(l.ctx, "tcp", bhResolveAddr(target))
	if err != nil {
		logger.Debug("tunnel", l.t.Name, "backhaul dial", target, "failed:", err)
		return
	}
	defer up.Close()
	atomic.AddInt64(&l.h.connections, 1)
	defer atomic.AddInt64(&l.h.connections, -1)
	bhPipeBoth(data, up, l.h, l.t.Tuning)
}

// serveUDP runs one datagram session: length-prefixed frames on the data
// connection map to datagrams on a connected UDP socket to the target.
func (l *bhLink) serveUDP(target string, data net.Conn) {
	d := net.Dialer{Timeout: bhDialTO}
	uc, err := d.DialContext(l.ctx, "udp", bhResolveAddr(target))
	if err != nil {
		logger.Debug("tunnel", l.t.Name, "backhaul udp dial", target, "failed:", err)
		return
	}
	defer uc.Close()
	atomic.AddInt64(&l.h.connections, 1)
	defer atomic.AddInt64(&l.h.connections, -1)

	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			payload, err := bhReadFrame(data)
			if err != nil {
				return
			}
			if _, err := uc.Write(payload); err != nil {
				return
			}
			atomic.AddInt64(&l.h.bytesUp, int64(len(payload)))
			atomic.StoreInt64(&l.h.lastByte, time.Now().UnixNano())
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 65535)
		for {
			n, err := uc.Read(buf)
			if err != nil {
				return
			}
			if err := bhWriteFrame(data, buf[:n]); err != nil {
				return
			}
			atomic.AddInt64(&l.h.bytesDown, int64(n))
			atomic.StoreInt64(&l.h.lastByte, time.Now().UnixNano())
		}
	}()
	<-done
	uc.Close()
	data.Close()
	<-done
}

// runBackhaulClient is the client-role engine: hold a control link plus a
// warm pool, re-dialling every 2s while the peer is unreachable (the
// native client loop's cadence, so an approval landing shows up fast).
func (m *Manager) runBackhaulClient(ctx context.Context, t *model.TunnelPair, h *handle) error {
	var handshookOnce sync.Once
	for {
		if err := m.bhClientLink(ctx, t, h, &handshookOnce); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// bhClientLink is one link attempt: dial, handshake, serve until the
// control dies, tear down. Returns nil for a served-then-died link (the
// caller re-dials), ctx.Err() when the parent stops the tunnel.
func (m *Manager) bhClientLink(ctx context.Context, t *model.TunnelPair, h *handle, handshookOnce *sync.Once) error {
	linkCtx, cancel := context.WithCancel(ctx)
	l := &bhLink{
		ctx:     linkCtx,
		cancel:  cancel,
		t:       t,
		h:       h,
		v:       bhVariantOf(t.Transport),
		token:      t.Token,
		poolTarget: bhPoolTargetFor(t.Tuning),
		closers:    map[net.Conn]struct{}{},
	}
	defer cancel()
	defer l.closeAll()

	started := time.Now()
	path := ""
	if l.v.ws {
		path = "/channel"
	}
	phys, err := l.dialPhysical(path)
	if err != nil {
		return err
	}
	if err := bhClientHandshake(phys, l.token); err != nil {
		phys.Close()
		return err
	}
	l.track(phys)

	if l.v.mux {
		sess, err := smux.Client(phys, smux.DefaultConfig())
		if err != nil {
			return err
		}
		l.sess = sess
		ctrl, err := sess.OpenStream()
		if err != nil {
			return err
		}
		l.control = ctrl
		l.track(ctrl)
	} else {
		l.control = phys
	}

	// The control handshake completed: the row may say up, and start()
	// may stop waiting for the first settle.
	handshookOnce.Do(func() { close(h.clientHandshook) })
	m.reportStatus(t.Id, model.TunnelUp, "")
	m.stampUpSince(t.Id)
	atomic.StoreInt64(&h.lastByte, time.Now().UnixNano())
	// The dial + token handshake is a real round trip. On the BackHaul wire
	// the server owns the SG_RTT probe, so this is the client half's ping:
	// refreshed on every re-dial, never a fabricated number.
	if ms := time.Since(started).Milliseconds(); ms >= 0 && ms < 60000 {
		atomic.StoreInt64(&h.rttMs, ms)
	}

	// Prime the pool before signals start arriving, then run the pumps.
	for i := 0; i < l.poolTarget; i++ {
		l.openPool()
	}
	go l.controlReader()
	go l.maintainer()

	<-linkCtx.Done()
	return ctx.Err()
}

// --- dispatch ------------------------------------------------------------------

// runBackhaul is the bh-* half of runRole: same roles, different engine.
func (m *Manager) runBackhaul(ctx context.Context, t *model.TunnelPair, h *handle) error {
	t.Normalize()
	if t.Role == model.TunnelRoleServer {
		return m.runBackhaulServer(ctx, t, h)
	}
	return m.runBackhaulClient(ctx, t, h)
}
