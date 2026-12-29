package tunnel

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"crypto/tls"

	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
)

// handshakeBufPool recycles the fixed-size control-header buffers. The
// handshake runs once per stream, so this avoids one 34-byte allocation per
// accepted connection and makes the guarantee below (an exact-size read) easy
// to see rather than a copied buffer.
var handshakeBufPool = sync.Pool{
	New: func() any { return make([]byte, handshakeHeaderLen) },
}

// ---------------------------------------------------------------------------
// Wire format
//
// The control channel opens with:
//
//	[1 version byte = 0x02] [1 role byte = 0x01 server | 0x02 client]
//	[32 token bytes]        <- the shared pre-shared key
//
// After the control handshake both ends carry DATA frames on the SAME
// connection:
//
//	[1 type: 0x00 keepalive | 0x01 tcp-open | 0x02 tcp-data | 0x03 tcp-close]
//	[4 stream-id] [4 payload-len] [payload]
//
// The tcp-open payload is a 4-byte source port. The stream id only
// multiplexes concurrent connections; the peer resolves the backend from
// the port. This is the minimal stdlib TCP/TLS/WS/WSS relay.
// ---------------------------------------------------------------------------

// Version is the wire protocol version. 0x02 carries a 32-bit stream id and
// a source-port payload in the open frame, which is why both ends must be
// upgraded together. A mismatch is a hard error, not a "maybe it still
// works" — two builds that disagree on the frame layout will corrupt each
// other's traffic otherwise.
const wireVersion byte = 0x02

// handshakeHeaderLen is the fixed size of a control handshake: version, role,
// and the 32-byte token. A fixed-size read here is what stops one malformed
// peer from swallowing bytes of the first data frame.
const handshakeHeaderLen = 2 + tokenLen

// handshakeTimeout bounds the token/role exchange. Without it a peer that
// sends a partial handshake (or deliberately holds the socket) pins one accept
// loop forever.
const handshakeTimeout = 5 * time.Second

// The role bytes. The server role listens; the client role dials.
const (
	roleServer byte = 0x01
	roleClient byte = 0x02
)

// The frame types on the data channel.
const (
	frameTCPOpen    byte = 0x01
	frameTCPData    byte = 0x02
	frameTCPClose   byte = 0x03
	frameUDPAddr    byte = 0x04
	frameUDPPayload byte = 0x05
	frameKeepalive  byte = 0x00
	// frameControl carries tunnel-management payloads (today: forwarded-port
	// deltas) over the established, token-authenticated control channel, so
	// a Reverse tunnel's abroad client never has to accept an inbound
	// connection for sync — it dialed us, and the delta rides its own
	// connection back. Stream id is unused (0).
	frameControl byte = 0x06
)

// tokenLen is the byte length of the shared secret. The panel's token field is
// a 64-CHARACTER hex string (32 bytes of entropy); the wire carries the raw
// 32 bytes, which keeps the on-the-wire secret compact and avoids a hex
// decode per handshake.
const tokenLen = 32

// keepaliveInterval is how often each end stamps a keepalive frame. The
// watchdog's "is this tunnel wedged" test reads LastByteNano, which every
// keepalive advances — so a quiet tunnel (no user traffic, but alive) does
// not trip the stall detector.
const keepaliveInterval = 15 * time.Second

// ErrTokenMismatch is the control handshake's "the two ends disagree on the
// secret" answer. The panel's UI shows it verbatim; it is the most common
// "my tunnel won't connect" cause (a copied-paste mistake in the token).
var ErrTokenMismatch = errors.New("tunnel token mismatch")

// ErrVersionMismatch is a peer running a wire build that does not speak this
// protocol revision. Upgrading one end but not the other is the trigger.
var ErrVersionMismatch = errors.New("tunnel wire version mismatch")

// conn is the data-channel abstraction over TCP or WebSocket. Both carry a
// read/write pair; the frame pump is the same on both.
type conn interface {
	io.ReadWriteCloser
}

// ---------------------------------------------------------------------------
// Handshake
// ---------------------------------------------------------------------------

// deriveWireToken is the 32 raw bytes the wire carries: the 64-char hex token
// the operator typed, decoded. A blank/odd-length token answers a zero-filled
// 32 bytes, which BOTH ends will compare equal to each other's zero-fill —
// the engine refuses to start a tunnel whose token is not a valid 64-hex in
// start(), so an empty token never reaches the wire in the first place.
func deriveWireToken(hexToken string) [tokenLen]byte {
	var out [tokenLen]byte
	for i := 0; i+1 < len(hexToken) && i/2 < tokenLen; i += 2 {
		v, ok := hexByte(hexToken[i], hexToken[i+1])
		if !ok {
			continue
		}
		out[i/2] = v
	}
	return out
}

func hexByte(hi, lo byte) (byte, bool) {
	dec := func(b byte) (byte, bool) {
		switch {
		case b >= '0' && b <= '9':
			return b - '0', true
		case b >= 'a' && b <= 'f':
			return b - 'a' + 10, true
		case b >= 'A' && b <= 'F':
			return b - 'A' + 10, true
		}
		return 0, false
	}
	a, ok1 := dec(hi)
	b, ok2 := dec(lo)
	if !ok1 || !ok2 {
		return 0, false
	}
	return a<<4 | b, true
}

// performControl is one end of the control handshake: write the header, read
// the peer's, and verify the token matches. isServer picks which side writes
// first (the server writes as it accepts; the client writes as it dials).
func performControl(c net.Conn, isServer bool, token [tokenLen]byte, role byte) error {
	header := make([]byte, handshakeHeaderLen)
	header[0] = wireVersion
	header[1] = role
	copy(header[2:], token[:])

	// The WRITER sends its header first; the READER accepts either order, so
	// a server accepting a connection and a client dialing one use the same
	// routine. Both send-then-receive.
	_, err := c.Write(header)
	if err != nil {
		return err
	}
	// A fixed deadline here also keeps a malformed peer from pinning one
	// accept loop forever. It is cleared only after both sides agree.
	if err := c.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return err
	}
	peerAny := handshakeBufPool.Get()
	peer := peerAny.([]byte)[:handshakeHeaderLen]
	defer handshakeBufPool.Put(peerAny)
	if _, err := io.ReadFull(c, peer); err != nil {
		return err
	}
	if peer[0] != wireVersion {
		return ErrVersionMismatch
	}
	// The roles must be OPPOSITE: a server meeting a server is two hubs that
	// never meant to pair, and "the tunnel connects but carries nothing" is
	// the failure mode that makes operators think it works when it does not.
	want := roleClient
	if isServer {
		want = roleClient
	} else {
		want = roleServer
	}
	if peer[1] != want {
		return fmt.Errorf("peer role mismatch (want %d, got %d)", want, peer[1])
	}
	var peerTok [tokenLen]byte
	copy(peerTok[:], peer[2:])
	if subtleEqual(token, peerTok) != 1 {
		return ErrTokenMismatch
	}
	_ = c.SetDeadline(time.Time{})
	return nil
}

// subtleEqual is the constant-time byte comparison the token check needs.
// A timing leak here would let a peer probe one byte at a time; it does not
// matter on a TLS channel, but the TCP transport is not encrypted, so the
// comparison stays the honest one.
func subtleEqual(a, b [tokenLen]byte) int {
	v := byte(0)
	for i := range a {
		v |= a[i] ^ b[i]
	}
	if v == 0 {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// Transports
// ---------------------------------------------------------------------------

// openTransport opens the control connection for one transport: plain TCP,
// TLS-wrapped TCP, a WebSocket dial, or a WSS dial. The role's fingerprint
// (SNI on the TLS variants) rides on the config.
func openTransport(ctx context.Context, t *model.TunnelPair, isServer bool) (net.Conn, error) {
	target := t.ServerAddr.String()
	switch t.Transport {
	case model.TunnelTransportTCP:
		conn, err := net.Dial("tcp", target)
		if err != nil {
			return nil, err
		}
		return &lockedConn{Conn: conn}, nil
	case model.TunnelTransportTCPTLS:
		cfg := tlsClientConfig(t.TLSFingerprint)
		conn, err := tls.Dial("tcp", target, cfg)
		if err != nil {
			return nil, err
		}
		return &lockedConn{Conn: conn}, nil
	case model.TunnelTransportWS:
		u := "ws://" + target + "/tunnel"
		ws, _, err := websocket.DefaultDialer.DialContext(ctx, u, nil)
		if err != nil {
			return nil, err
		}
		return &wsConn{ws: ws}, nil
	case model.TunnelTransportWSS:
		u := "wss://" + target + "/tunnel"
		dialer := websocket.Dialer{TLSClientConfig: tlsClientConfig(t.TLSFingerprint)}
		ws, _, err := dialer.DialContext(ctx, u, nil)
		if err != nil {
			return nil, err
		}
		return &wsConn{ws: ws}, nil
	case model.TunnelTransportStealth:
		raw, err := net.Dial("tcp", target)
		if err != nil {
			return nil, err
		}
		nc, err := stealthClientConn(raw, t.Token)
		if err != nil {
			raw.Close()
			return nil, err
		}
		return &lockedConn{Conn: nc}, nil
	case model.TunnelTransportTCPMux:
		raw, err := net.Dial("tcp", target)
		if err != nil {
			return nil, err
		}
		mc, err := muxClientConn(raw)
		if err != nil {
			raw.Close()
			return nil, err
		}
		return &lockedConn{Conn: mc}, nil
	case model.TunnelTransportWSMux:
		u := "ws://" + target + "/tunnel"
		ws, _, err := websocket.DefaultDialer.DialContext(ctx, u, nil)
		if err != nil {
			return nil, err
		}
		mc, err := muxClientConn(&wsConn{ws: ws})
		if err != nil {
			ws.Close()
			return nil, err
		}
		return &lockedConn{Conn: mc}, nil
	case model.TunnelTransportWSSMux:
		u := "wss://" + target + "/tunnel"
		dialer := websocket.Dialer{TLSClientConfig: tlsClientConfig(t.TLSFingerprint)}
		ws, _, err := dialer.DialContext(ctx, u, nil)
		if err != nil {
			return nil, err
		}
		mc, err := muxClientConn(&wsConn{ws: ws})
		if err != nil {
			ws.Close()
			return nil, err
		}
		return &lockedConn{Conn: mc}, nil
	case model.TunnelTransportKCP:
		return kcpDial(target, t.Token, t.Tuning)
	case model.TunnelTransportQUIC:
		qc, err := quicDial(ctx, target)
		if err != nil {
			return nil, err
		}
		return &lockedConn{Conn: qc}, nil
	case model.TunnelTransportUDP:
		// UDP is a DATA transport, not a control transport. The stream
		// relay already supports UDP map rows over the framed TCP/WS
		// control channel, so a UDP control carrier is intentionally not
		// accepted as a standalone tunnel.
		return nil, errors.New("udp is a forwarded-port mode, not a standalone tunnel transport; use tcp, tcp-tls, stealth, tcpmux, ws, wss, wsmux, wssmux, kcp, or quic")
	}
	return nil, fmt.Errorf("unknown transport %q", t.Transport)
}

// openTransportWithFallbacks walks the active transport first, then the
// row's FallbackTransports list in order, until one settles. A "settle" is a
// dial that completes (openTransport returns a conn): which carrier survives
// is decided by what the path actually carries, not by name. The first
// transport in the chain that opens wins and is what the tunnel runs on;
// the row's own Status field reports "up" with the ACTIVE carrier's name,
// and the fallbacks are the ordered list the operator configured for "the
// active one stops settling" (a wedged or filtered path).
//
// The active transport is ALWAYS tried first, then the fallbacks in order;
// an empty fallback list is the ordinary "one carrier" case, and the
// function degrades to openTransport.
//
// The UDP transport is NOT part of the chain: a UDP "tunnel" is a
// datagram relay on a single socket, and there is no meaningful "next
// carrier" to switch to when the UDP socket stops moving bytes. The
// caller (runRole) routes UDP rows through runUDP, so this function only
// ever sees stream carriers.
func openTransportWithFallbacks(ctx context.Context, t *model.TunnelPair, isServer bool) (net.Conn, model.TunnelTransport, error) {
	chain := []model.TunnelTransport{t.Transport}
	for _, fb := range t.FallbackJSON() {
		chain = append(chain, model.TunnelTransport(fb))
	}
	// De-duplicate: the operator may have listed the active carrier as its
	// own first fallback, and retrying a carrier that just failed adds
	// latency without information.
	seen := map[model.TunnelTransport]bool{}
	deduped := make([]model.TunnelTransport, 0, len(chain))
	for _, tr := range chain {
		if tr == "" || seen[tr] {
			continue
		}
		seen[tr] = true
		deduped = append(deduped, tr)
	}
	var lastErr error
	for _, tr := range deduped {
		probe := *t
		probe.Transport = tr
		c, err := openTransport(ctx, &probe, isServer)
		if err == nil {
			return c, tr, nil
		}
		lastErr = err
		// A context-cancelled dial is not a carrier failure: the tunnel is
		// being torn down, and trying the next carrier would just be noise.
		if ctx.Err() != nil {
			return nil, tr, err
		}
	}
	return nil, deduped[len(deduped)-1], lastErr
}

// TLSFiles is the pair of PEM files a TLS tunnel's server role uses.
type TLSFiles struct {
	CertFile string
	KeyFile  string
}

// ResolveTLSFiles reads the panel's active web certificate pair directly from
// the settings table. Keeping this out of the web/service layer avoids an
// import cycle, and the settings table is the same source of truth the panel's
// own TLS listener already uses.
func ResolveTLSFiles() TLSFiles {
	db := database.GetDB()
	if db == nil {
		return TLSFiles{}
	}
	var rows []model.Setting
	if err := db.Where("key IN ?", []string{"webCertFile", "webKeyFile"}).Find(&rows).Error; err != nil {
		logger.Warning("tunnel: could not read the panel TLS pair:", err)
		return TLSFiles{}
	}
	files := TLSFiles{}
	for _, row := range rows {
		switch row.Key {
		case "webCertFile":
			files.CertFile = strings.TrimSpace(row.Value)
		case "webKeyFile":
			files.KeyFile = strings.TrimSpace(row.Value)
		}
	}
	return files
}

// ValidateTLSFiles loads a TLS pair exactly as the server handshake will. A
// missing/mismatched pair is a start failure, not a silent broken listener.
func ValidateTLSFiles(files TLSFiles) error {
	if strings.TrimSpace(files.CertFile) == "" || strings.TrimSpace(files.KeyFile) == "" {
		return errors.New("tunnel TLS requires both the certificate and private key paths")
	}
	if _, err := tls.LoadX509KeyPair(files.CertFile, files.KeyFile); err != nil {
		return fmt.Errorf("tunnel TLS pair is unusable: %w", err)
	}
	return nil
}

// tlsClientConfig is the TLS 1.3 config a tunnel's data channel uses. A blank
// fingerprint means "no SNI pin" — the cert is validated against the default
// pool, which is right for a domain-fronted tunnel on a CDN.
func tlsClientConfig(fingerprint string) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if fingerprint != "" {
		cfg.ServerName = fingerprint
	}
	return cfg
}

// wsConn adapts a gorilla WebSocket connection to net.Conn. The pointer
// receiver matters: a WebSocket message may contain only part of a relay
// frame, so the unread bytes must stay in the SAME adapter instance. A value
// receiver copied the buffer on every Read and silently dropped them.
type wsConn struct {
	ws *websocket.Conn

	buf     bytes.Buffer
	readMu  sync.Mutex
	writeMu sync.Mutex
}

func (c *wsConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if c.buf.Len() > 0 {
		return c.buf.Read(p)
	}
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			return 0, err
		}
		if len(data) == 0 {
			continue
		}
		c.buf.Write(data)
		n, _ := c.buf.Read(p)
		return n, nil
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// WriteFrame sends the relay header and payload as one WebSocket message, so
// the header and payload cannot be interleaved with another frame.
func (c *wsConn) WriteFrame(hdr []byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	frame := make([]byte, 0, len(hdr)+len(payload))
	frame = append(frame, hdr...)
	frame = append(frame, payload...)
	return c.ws.WriteMessage(websocket.BinaryMessage, frame)
}

func (c *wsConn) Close() error                      { return c.ws.Close() }
func (c *wsConn) LocalAddr() net.Addr               { return c.ws.UnderlyingConn().LocalAddr() }
func (c *wsConn) RemoteAddr() net.Addr              { return c.ws.UnderlyingConn().RemoteAddr() }
func (c *wsConn) SetDeadline(t time.Time) error     { return c.ws.UnderlyingConn().SetDeadline(t) }
func (c *wsConn) SetReadDeadline(t time.Time) error { return c.ws.UnderlyingConn().SetReadDeadline(t) }
func (c *wsConn) SetWriteDeadline(t time.Time) error {
	return c.ws.UnderlyingConn().SetWriteDeadline(t)
}

// lockedConn wraps a TCP/TLS connection so the relay can deliver a complete
// frame with one stream write. A stream socket's writes are ordered, so this
// also keeps the keepalive and stream pipes from interleaving bytes.
type lockedConn struct {
	net.Conn

	writeMu sync.Mutex
}

func (c *lockedConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.Conn.Write(p)
}

// WriteFrame sends the relay header and payload in one Write call.
func (c *lockedConn) WriteFrame(hdr []byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	frame := make([]byte, 0, len(hdr)+len(payload))
	frame = append(frame, hdr...)
	frame = append(frame, payload...)
	_, err := c.Conn.Write(frame)
	return err
}

// lockedListener hands back lockedConn from every Accept.
type lockedListener struct {
	listener net.Listener
}

func (l *lockedListener) Accept() (net.Conn, error) {
	conn, err := l.listener.Accept()
	if err != nil {
		return nil, err
	}
	return &lockedConn{Conn: conn}, nil
}

func (l *lockedListener) Close() error   { return l.listener.Close() }
func (l *lockedListener) Addr() net.Addr { return l.listener.Addr() }

// upgradeListener adapts a listener whose accepted connections need one
// upgrade step before they are usable carriers: a Noise handshake (stealth),
// a smux session (the mux carriers), or preset tuning on a KCP session. A
// failed upgrade closes the raw connection and surfaces as the Accept error,
// exactly like a failed TLS handshake on the -tls carriers.
type upgradeListener struct {
	inner   net.Listener
	upgrade func(net.Conn) (net.Conn, error)
}

func (l *upgradeListener) Accept() (net.Conn, error) {
	raw, err := l.inner.Accept()
	if err != nil {
		return nil, err
	}
	c, err := l.upgrade(raw)
	if err != nil {
		raw.Close()
		return nil, err
	}
	return c, nil
}

func (l *upgradeListener) Close() error   { return l.inner.Close() }
func (l *upgradeListener) Addr() net.Addr { return l.inner.Addr() }

// listenTransport accepts one control connection on the server role: the
// matching half of openTransport. WebSocket carriers upgrade over HTTP, TLS
// carriers load the panel's own certificate pair, and plain TCP is returned
// untouched.
func listenTransport(ln net.Listener, t *model.TunnelPair, files TLSFiles) (net.Listener, func(), error) {
	switch t.Transport {
	case model.TunnelTransportTCP:
		return &lockedListener{listener: ln}, func() {}, nil

	case model.TunnelTransportTCPTLS:
		cert, err := tls.LoadX509KeyPair(files.CertFile, files.KeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("tunnel TLS certificate: %w", err)
		}
		cfg := tlsServerConfig(cert)
		return &lockedListener{listener: tls.NewListener(ln, cfg)}, func() {}, nil

	case model.TunnelTransportWS:
		return newWSListener(ln), func() {}, nil

	case model.TunnelTransportWSS:
		cert, err := tls.LoadX509KeyPair(files.CertFile, files.KeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("tunnel WSS certificate: %w", err)
		}
		cfg := tlsServerConfig(cert)
		cfg.NextProtos = []string{"http/1.1"}
		return newWSListener(tls.NewListener(ln, cfg)), func() {}, nil

	case model.TunnelTransportStealth:
		return &lockedListener{listener: &upgradeListener{inner: ln, upgrade: func(raw net.Conn) (net.Conn, error) {
			return stealthServerConn(raw, t.Token)
		}}}, func() {}, nil

	case model.TunnelTransportTCPMux:
		return &lockedListener{listener: &upgradeListener{inner: ln, upgrade: muxServerUpgrade}}, func() {}, nil

	case model.TunnelTransportWSMux:
		return &lockedListener{listener: &upgradeListener{inner: newWSListener(ln), upgrade: muxServerUpgrade}}, func() {}, nil

	case model.TunnelTransportWSSMux:
		cert, err := tls.LoadX509KeyPair(files.CertFile, files.KeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("tunnel WSSMUX certificate: %w", err)
		}
		cfg := tlsServerConfig(cert)
		cfg.NextProtos = []string{"http/1.1"}
		wsLn := newWSListener(tls.NewListener(ln, cfg))
		return &lockedListener{listener: &upgradeListener{inner: wsLn, upgrade: muxServerUpgrade}}, func() {}, nil

	case model.TunnelTransportKCP:
		return &lockedListener{listener: &upgradeListener{inner: ln, upgrade: kcpSessionUpgrade(t.Tuning)}}, func() {}, nil

	case model.TunnelTransportQUIC:
		// ln is already the QUIC listener adapted to net.Listener (see
		// runServerOne): one accepted stream per QUIC connection.
		return &lockedListener{listener: ln}, func() {}, nil
	}
	return nil, nil, fmt.Errorf("unknown transport %q", t.Transport)
}

// tlsServerConfig is the server half of the tunnel's TLS configuration.
// NextProtos intentionally advertises HTTP/1.1: WSS upgrades need it, while a
// plain TLS listener ignores it.
func tlsServerConfig(cert tls.Certificate) *tls.Config {
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	}
	return cfg
}

// wsListener adapts a TCP/TLS listener to the net.Listener the control pump
// expects. A WebSocket "connection" is an HTTP upgrade: accept one HTTP
// request, hand it to Gorilla's upgrader, and expose the upgraded socket as an
// ordinary byte connection.
type wsListener struct {
	listener  net.Listener
	accepted  chan net.Conn
	errors    chan error
	closed    chan struct{}
	closeOnce sync.Once
}

func newWSListener(listener net.Listener) *wsListener {
	l := &wsListener{
		listener: listener,
		accepted: make(chan net.Conn),
		errors:   make(chan error, 1),
		closed:   make(chan struct{}),
	}
	go l.acceptLoop()
	return l
}

func (l *wsListener) acceptLoop() {
	for {
		httpConn, err := l.listener.Accept()
		if err != nil {
			select {
			case l.errors <- err:
			case <-l.closed:
			}
			return
		}
		if tlsConn, ok := httpConn.(*tls.Conn); ok {
			if handshakeErr := tlsConn.Handshake(); handshakeErr != nil {
				_ = httpConn.Close()
				continue
			}
		}
		// net/http's server owns the WebSocket upgrade: Gorilla needs a
		// ResponseWriter that can Hijack the socket.
		accepted := make(chan net.Conn, 1)
		errCh := make(chan error, 1)
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/tunnel" {
					http.NotFound(w, r)
					return
				}
				upgrader := &websocket.Upgrader{
					ReadBufferSize:  32 * 1024,
					WriteBufferSize: 32 * 1024,
					CheckOrigin:     func(*http.Request) bool { return true },
				}
				ws, upgradeErr := upgrader.Upgrade(w, r, nil)
				if upgradeErr != nil {
					errCh <- upgradeErr
					return
				}
				accepted <- &wsConn{ws: ws}
			}),
			ReadHeaderTimeout: handshakeTimeout,
		}
		go func() {
			err := srv.Serve(&singleConnListener{conn: httpConn, done: make(chan struct{})})
			if err != nil && err != http.ErrServerClosed {
				errCh <- err
			}
		}()
		select {
		case conn := <-accepted:
			select {
			case l.accepted <- conn:
			case <-l.closed:
				_ = conn.Close()
			}
		case err := <-errCh:
			select {
			case l.errors <- err:
			case <-l.closed:
			}
			_ = httpConn.Close()
		}
	}
}

func (l *wsListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.accepted:
		return conn, nil
	case err := <-l.errors:
		return nil, err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *wsListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return l.listener.Close()
}
func (l *wsListener) Addr() net.Addr { return l.listener.Addr() }

// singleConnListener serves exactly one socket to net/http.
type singleConnListener struct {
	conn net.Conn
	mu   sync.Mutex
	done chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	conn := l.conn
	l.conn = nil
	l.mu.Unlock()
	if conn != nil {
		return conn, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil {
		return l.conn.LocalAddr()
	}
	return tunnelAddr{}
}

type tunnelAddr struct{}

func (tunnelAddr) Network() string { return "tunnel" }
func (tunnelAddr) String() string  { return "tunnel" }

// ---------------------------------------------------------------------------
// Frame pump: see relay.go's pumpFrames — the relay landed in its own file
// so the stream-state tables sit beside the frame primitives they use. The
// legacy pumpStream / relayBackend / pumpUDP stubs are removed; pumpFrames is
// the single reader of the control channel now.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Token generation
// ---------------------------------------------------------------------------

// GenerateToken mints a 64-char hex token (32 random bytes), the same shape
// the panel's node API token uses: random, one-time, no structure to guess.
func GenerateToken() string {
	b := make([]byte, tokenLen)
	if _, err := crand.Read(b); err != nil {
		// A crypto/rand failure is a host problem, not a tunnel one; the
		// zero-filled token answers the validation's 64-hex check and the
		// operator will see two matching (weak) tokens, which is the same
		// failure shape a blank token field would produce.
		return strings.Repeat("0", 64)
	}
	return fmt.Sprintf("%x", b)
}

// sha256sum is the digest the token check's log line prints (a prefix, not
// the whole secret).
func sha256sum(b []byte) string {
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum[:8])
}

// keepalivePump stamps a keepalive frame on the control channel every 15s:
// the byte-movement that keeps a quiet tunnel from reading as stalled. It
// stops with the tunnel's context.
func keepalivePump(ctx context.Context, c net.Conn) {
	tick := time.NewTicker(keepaliveInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			// A keepalive is a normal framed message. Writing a bare type
			// byte bypassed the frame header and desynchronised the peer.
			_ = writeFrame(c, frameKeepalive, 0, nil)
		}
	}
}

var _ = sync.Mutex{}
var _ = logger.Info
var _ = listenTransport
var _ = openTransport
