package tunnel

import (
	"context"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/xtaci/kcp-go/v5"
	"github.com/xtaci/smux"

)

// This file carries the BackPack-family transports that ride on a framed
// net.Conn just like TCP/WS do: KCP (reliable ARQ over UDP with FEC), QUIC
// (TLS 1.3 streams over UDP) and the smux-multiplexed carriers (tcpmux over
// TCP, wsmux/wssmux over WebSocket). The stealth transport (Noise over TCP)
// lives in stealth.go. In every case the frame protocol in relay.go — and
// the performControl token handshake above it — is unchanged: only the
// carrier under the frames differs, which is exactly BackPack's own split
// between transport and engine.

// ---------------------------------------------------------------------------
// KCP
// ---------------------------------------------------------------------------

// kcpParams is one tunnel's KCP tuning, derived from its Tuning preset the
// way BackPack derives its from a preset (internal/manage/tunnelspec):
// latency-first ARQ everywhere (MTU 1250, 10 ms tick, resend=2, no-delay,
// no congestion window, immediate ACKs), with the window and FEC shard
// counts varying by preset. FEC is NOT negotiated — both ends must derive
// the same shard counts from the same tuning, which they do because the
// derivation is deterministic.
type kcpParams struct {
	mtu       int
	interval  int
	resend    int
	nodelay   int
	sndWnd    int
	rcvWnd    int
	ackNoDelay bool
	dataShards   int
	parityShards int
}

func kcpParamsFor(tuning string) kcpParams {
	// The latency-first base every preset shares.
	p := kcpParams{
		mtu: 1250, interval: 10, resend: 2, nodelay: 1,
		ackNoDelay: true,
	}
	switch tuning {
	case "balance":
		// 512 x 1250 / 100 ms ≈ 51 Mbit/s — the lightest gaming profile.
		// 10:2 repairs up to 2 lost packets in every 12 (~17% loss).
		p.sndWnd, p.rcvWnd = 512, 512
		p.dataShards, p.parityShards = 10, 2
	case "aggressive":
		// BackPack's Aggressive: a deeper KCP window (2048) with congestion
		// control off, and 10:4 FEC so a burst of loss is repaired instead
		// of retransmitted. The latency-first tick and immediate ACKs stay.
		p.sndWnd, p.rcvWnd = 2048, 2048
		p.dataShards, p.parityShards = 10, 4
	case "throughput":
		// BackPack's throughput preset undoes the latency-first defaults
		// that cost bandwidth: a 20 ms tick, batched ACKs, a 4096 window
		// (~196 Mbit/s at 200 ms RTT) and only 10:1 FEC — parity is a
		// straight tax on capacity, and a transfer would rather retransmit
		// than pay it.
		p.interval = 20
		p.ackNoDelay = false
		p.sndWnd, p.rcvWnd = 4096, 4096
		p.dataShards, p.parityShards = 10, 1
	default: // turbo (and anything unrecognised): BackPack's recommended default.
		// 1024 x 1250 / 100 ms ≈ 102 Mbit/s; 10:3 (~33% loss tolerated,
		// 30% overhead): the middle of the loss the tuned routes see.
		p.sndWnd, p.rcvWnd = 1024, 1024
		p.dataShards, p.parityShards = 10, 3
	}
	return p
}

// kcpKeys caches the derived KCP key per token. The derivation is a hundred
// thousand PBKDF2 rounds by design; the client redials on its retry loop, so
// each reconnect would otherwise pay it again (BackPack caches the same way).
var kcpKeys sync.Map

// kcpBlockCrypt derives the KCP block cipher from the tunnel token. KCP has
// no handshake of its own, so this both encrypts the datagrams and makes the
// tunnel unreadable to anyone who does not hold the token.
func kcpBlockCrypt(token string) (kcp.BlockCrypt, error) {
	if key, ok := kcpKeys.Load(token); ok {
		return kcp.NewAESBlockCrypt(key.([]byte))
	}
	key := pbkdf2SHA256([]byte(token), []byte("backpack-kcp-v1"), 100_000, 32)
	kcpKeys.Store(token, key)
	block, err := kcp.NewAESBlockCrypt(key)
	if err != nil {
		return nil, fmt.Errorf("kcp: failed to derive cipher: %w", err)
	}
	return block, nil
}


// pbkdf2SHA256 is PBKDF2-HMAC-SHA256 (RFC 8018) inlined: the tunnel token is
// the password and the output is the AES-256 key. Inlined rather than
// imported so the derivation cannot drift with x/crypto's pbkdf2 API churn —
// both ends must derive the identical key forever.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	mac := hmac.New(sha256.New, password)
	var dk []byte
	for block := 1; len(dk) < keyLen; block++ {
		mac.Reset()
		mac.Write(salt)
		var blk [4]byte
		binary.BigEndian.PutUint32(blk[:], uint32(block))
		mac.Write(blk[:])
		u := mac.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iter; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

// applyKCPSettings pushes the preset tuning onto a live KCP session. It is
// called on every accepted and dialled session, on both sides.
func applyKCPSettings(sess *kcp.UDPSession, p kcpParams) {
	sess.SetNoDelay(p.nodelay, p.interval, p.resend, 1) // nc=1: KCP's AIMD window out of the path
	sess.SetWindowSize(p.sndWnd, p.rcvWnd)
	sess.SetMtu(p.mtu)
	// Stream mode: the session carries a byte stream (our frames), not
	// datagrams, so a short write joins the segment already queued instead
	// of going out part-empty. WriteDelay off still flushes on the next tick.
	sess.SetStreamMode(true)
	sess.SetWriteDelay(false)
	sess.SetACKNoDelay(p.ackNoDelay)
	// DSCP 46 (Expedited Forwarding) asks routers that honour it to treat
	// the tunnel as low-latency traffic. Networks that ignore it are
	// unaffected.
	_ = sess.SetDSCP(46)
}

// kcpDial opens a KCP session to target and applies the preset tuning.
func kcpDial(target, token, tuning string) (net.Conn, error) {
	block, err := kcpBlockCrypt(token)
	if err != nil {
		return nil, err
	}
	p := kcpParamsFor(tuning)
	sess, err := kcp.DialWithOptions(target, block, p.dataShards, p.parityShards)
	if err != nil {
		return nil, err
	}
	applyKCPSettings(sess, p)
	return &lockedConn{Conn: sess}, nil
}

// kcpListen opens the KCP listener on bindAddr. The FEC shard counts are
// NOT negotiated on the wire, so the listener must be created with the same
// counts the dialer derives from the same tuning preset — hence the tuning
// parameter. listenTransport applies the rest of the preset tuning to each
// accepted session.
func kcpListen(bindAddr, token, tuning string) (net.Listener, error) {
	block, err := kcpBlockCrypt(token)
	if err != nil {
		return nil, err
	}
	p := kcpParamsFor(tuning)
	ln, err := kcp.ListenWithOptions(bindAddr, block, p.dataShards, p.parityShards)
	if err != nil {
		return nil, err
	}
	return ln, nil
}

// kcpSessionUpgrade adapts the preset tuning onto each accepted KCP
// session (the upgradeListener step between the KCP listener and
// listenTransport's locked wrapper).
func kcpSessionUpgrade(tuning string) func(net.Conn) (net.Conn, error) {
	p := kcpParamsFor(tuning)
	return func(c net.Conn) (net.Conn, error) {
		if sess, ok := c.(*kcp.UDPSession); ok {
			applyKCPSettings(sess, p)
		}
		return c, nil
	}
}

// ---------------------------------------------------------------------------
// QUIC
// ---------------------------------------------------------------------------

// quicALPN is the application protocol both ends advertise on the TLS
// handshake. It has to match or the handshake fails before a single tunnel
// byte flows — which doubles as a cheap first filter against anything that
// is not us.
const quicALPN = "backpack-quic"

// quicInitialPacketSize is the UDP payload size QUIC starts from, before
// Path MTU Discovery has measured the route: 1232 fits a 1280-byte path in
// either address family (1280 minus IPv6 + UDP headers), and discovery
// climbs to the real figure within the first few round trips.
const quicInitialPacketSize = 1232

func quicConfig() *quic.Config {
	return &quic.Config{
		KeepAlivePeriod: 15 * time.Second,
		MaxIdleTimeout:  30 * time.Second,
		// Generous stream ceilings: the tunnel opens one stream per control
		// connection, and a low ceiling would block it, not protect anyone.
		MaxIncomingStreams: 1 << 16,
		InitialPacketSize:  quicInitialPacketSize,
	}
}

// quicServerTLS builds the server's TLS config: an ephemeral self-signed
// certificate and the fixed ALPN. The certificate is never verified by the
// client — the tunnel token is the shared secret, exactly as on KCP — so a
// fresh throwaway cert each start is all it needs to satisfy TLS 1.3.
func quicServerTLS() (*tls.Config, error) {
	cert, err := quicSelfSignedCert()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{quicALPN},
		MinVersion:   tls.VersionTLS13,
	}, nil
}

// quicClientTLS builds the client's TLS config. It does not verify the
// server certificate: QUIC forces TLS, but the trust here is the token
// carried over the first stream, not a PKI. InsecureSkipVerify only skips
// the certificate check, not the encryption.
func quicClientTLS() *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{quicALPN},
		MinVersion:         tls.VersionTLS13,
	}
}

func quicSelfSignedCert() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("quic: generate key: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: quicALPN},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("quic: create certificate: %w", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// quicStreamConn adapts one QUIC bidirectional stream to net.Conn. The
// stream carries the tunnel's framed control channel exactly as a TCP or
// WebSocket connection does. Closing it tears down the whole QUIC
// connection and its UDP socket: quic-go never closes a socket the caller
// supplied, so without this the socket would outlive the stream and a
// restart could not rebind its own port.
type quicStreamConn struct {
	stream    *quic.Stream
	conn      *quic.Conn
	udp       *net.UDPConn
	closeOnce sync.Once
}

func (c *quicStreamConn) Read(p []byte) (int, error)  { return c.stream.Read(p) }
func (c *quicStreamConn) Write(p []byte) (int, error) { return c.stream.Write(p) }

// Close ends the stream, then tears the QUIC connection down. The order
// matters: closing the stream queues a FIN behind every byte already
// written, so the peer receives them all in order; closing the connection
// first would put a CONNECTION_CLOSE on the wire that races (and can beat)
// data still in flight — the peer then reads "Application error 0x0
// (remote)" and loses the tail. So the connection teardown runs on a short
// grace timer after the FIN: long enough for the peer to drain what was
// queued, short enough that a stopped tunnel frees its UDP socket at once.
func (c *quicStreamConn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.stream.Close()
		go func() {
			time.Sleep(250 * time.Millisecond)
			_ = c.conn.CloseWithError(0, "")
			if c.udp != nil {
				_ = c.udp.Close()
			}
		}()
	})
	return nil
}

func (c *quicStreamConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *quicStreamConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

func (c *quicStreamConn) SetDeadline(t time.Time) error      { return c.stream.SetDeadline(t) }
func (c *quicStreamConn) SetReadDeadline(t time.Time) error  { return c.stream.SetReadDeadline(t) }
func (c *quicStreamConn) SetWriteDeadline(t time.Time) error { return c.stream.SetWriteDeadline(t) }

// quicDial opens a QUIC connection to target and opens the one stream the
// tunnel's frames ride on. The dial is bounded (30s) so a dead peer fails
// into the caller's retry loop instead of hanging it.
func quicDial(ctx context.Context, target string) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	remoteAddr, err := net.ResolveUDPAddr("udp", target)
	if err != nil {
		return nil, fmt.Errorf("quic: resolve %s: %w", target, err)
	}
	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, fmt.Errorf("quic: listen udp: %w", err)
	}
	conn, err := quic.Dial(dialCtx, udpConn, remoteAddr, quicClientTLS(), quicConfig())
	if err != nil {
		_ = udpConn.Close()
		return nil, fmt.Errorf("quic: dial %s: %w", target, err)
	}
	stream, err := conn.OpenStreamSync(dialCtx)
	if err != nil {
		_ = conn.CloseWithError(0, "")
		_ = udpConn.Close()
		return nil, fmt.Errorf("quic: open stream: %w", err)
	}
	return &quicStreamConn{stream: stream, conn: conn, udp: udpConn}, nil
}

// quicListenerAdapter presents a quic.Listener as a net.Listener whose
// Accept yields the first stream of each incoming QUIC connection — the
// stream the dialer opened for its frames.
type quicListenerAdapter struct {
	ln  *quic.Listener
	udp *net.UDPConn
}

func (l *quicListenerAdapter) Accept() (net.Conn, error) {
	conn, err := l.ln.Accept(context.Background())
	if err != nil {
		return nil, err
	}
	stream, err := conn.AcceptStream(context.Background())
	if err != nil {
		_ = conn.CloseWithError(0, "")
		return nil, err
	}
	return &quicStreamConn{stream: stream, conn: conn}, nil
}

func (l *quicListenerAdapter) Close() error {
	err := l.ln.Close()
	if l.udp != nil {
		_ = l.udp.Close()
	}
	return err
}

func (l *quicListenerAdapter) Addr() net.Addr { return l.udp.LocalAddr() }

// quicListen opens a QUIC listener on bindAddr (UDP), adapted to net.Listener.
func quicListen(bindAddr string) (net.Listener, error) {
	tlsConf, err := quicServerTLS()
	if err != nil {
		return nil, err
	}
	udpAddr, err := net.ResolveUDPAddr("udp", bindAddr)
	if err != nil {
		return nil, fmt.Errorf("quic: resolve %s: %w", bindAddr, err)
	}
	udpConn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, fmt.Errorf("quic: listen udp %s: %w", bindAddr, err)
	}
	ln, err := quic.Listen(udpConn, tlsConf, quicConfig())
	if err != nil {
		_ = udpConn.Close()
		return nil, fmt.Errorf("quic: failed to listen on %s: %w", bindAddr, err)
	}
	return &quicListenerAdapter{ln: ln, udp: udpConn}, nil
}

// ---------------------------------------------------------------------------
// smux-multiplexed carriers (tcpmux / wsmux / wssmux)
// ---------------------------------------------------------------------------

// muxConfig is the smux configuration both ends settle on. BackPack
// negotiates the mux version on its control channel because it must stay
// compatible with older builds speaking version 1; UniQue's mux transports
// are new, both ends are this binary, and one deterministic choice cannot
// disagree with itself — so version 2 everywhere, no negotiation.
func muxConfig(tuning string) *smux.Config {
	cfg := smux.DefaultConfig()
	cfg.Version = 2
	// BackPack's preset moves the session and per-stream windows: Turbo is
	// smux's own default (4 MiB session / 64 KiB stream), Balance the light
	// one, Aggressive the low-first-byte one, Throughput the transfer one.
	// Both ends derive the same values from the same preset in the link.
	switch tuning {
	case "balance":
		cfg.MaxReceiveBuffer, cfg.MaxStreamBuffer = 2<<20, 256<<10
	case "aggressive":
		cfg.MaxReceiveBuffer, cfg.MaxStreamBuffer = 8<<20, 4<<20
	case "throughput":
		cfg.MaxReceiveBuffer, cfg.MaxStreamBuffer = 8<<20, 8<<20
	}
	// Lossy-route tuning. smux defaults (10s ping / 30s timeout) drop
	// the session after ~30s without a ping answer — on a throttled or
	// jittery Iran<->abroad path that reads as constant flap/reconnect
	// cycling. BackHaul runs 20s/40s; we run 15s/90s: pings stay cheap,
	// a bad minute no longer tears the tunnel down, and the panel
	// watchdog's stall-restart still catches a genuinely wedged link.
	// These are local settings — each end pings and times out by its
	// own config — so stock BackHaul peers interoperate unchanged.
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.KeepAliveTimeout = 90 * time.Second
	return cfg
}

// muxClientConn opens a smux client session over raw and returns its first
// stream as the tunnel's connection. The frame protocol rides inside the
// stream (smux is the carrier, frames are the tunnel's own stream language).
func muxClientConn(raw io.ReadWriteCloser, tuning string) (net.Conn, error) {
	sess, err := smux.Client(raw, muxConfig(tuning))
	if err != nil {
		return nil, err
	}
	stream, err := sess.OpenStream()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	return &muxConn{Conn: stream, sess: sess}, nil
}

// muxServerUpgrade is the server half of muxClientConn: wrap an accepted raw
// connection in a smux server session and return the first stream the client
// opens on it.
func muxServerUpgrade(raw net.Conn, tuning string) (net.Conn, error) {
	sess, err := smux.Server(raw, muxConfig(tuning))
	if err != nil {
		return nil, err
	}
	stream, err := sess.AcceptStream()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	return &muxConn{Conn: stream, sess: sess}, nil
}

// muxConn is one smux stream as a net.Conn. Closing it closes the whole
// session (and with it the raw connection underneath): the tunnel owns
// exactly one stream per carrier connection, so a torn-down tunnel must not
// leave the session — or its socket — behind.
type muxConn struct {
	net.Conn
	sess *smux.Session
}

func (m *muxConn) Close() error {
	err := m.sess.Close()
	_ = m.Conn.Close()
	return err
}

// NetConn is the smux stream under this adapter.
func (m *muxConn) NetConn() net.Conn { return m.Conn }
