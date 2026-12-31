package tunnel

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xtaci/smux"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestOpenTransportWSUsesHTTPUpgrade(t *testing.T) {
	upgraded := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			t.Errorf("Upgrade header = %q, want websocket", r.Header.Get("Upgrade"))
		}
		up, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer up.Close()
		upgraded <- struct{}{}
		_, _, _ = up.ReadMessage()
	}))
	defer ts.Close()

	host, port := splitHostPort(t, ts.URL)
	tun := &model.TunnelPair{
		Transport:  model.TunnelTransportWS,
		ServerAddr: model.TunnelAddr{Host: host, Port: port},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := openTransport(ctx, tun, false)
	if err != nil {
		t.Fatalf("openTransport(ws): %v", err)
	}
	defer conn.Close()

	select {
	case <-upgraded:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive a WebSocket upgrade")
	}
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatalf("write over ws: %v", err)
	}
}

func TestOpenTransportWSSUsesTLSAndUpgrade(t *testing.T) {
	cert := newTestCertificate(t, "localhost")
	// openTransport uses the process's normal TLS trust store, so the
	// self-signed test certificate has to be published through
	// SSL_CERT_FILE. Production tunnels use the panel's real certificate
	// and continue to validate against the system roots.
	t.Setenv("SSL_CERT_FILE", writeTestCertPEM(t, cert))
	upgraded := make(chan struct{}, 1)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer up.Close()
		upgraded <- struct{}{}
		_, _, _ = up.ReadMessage()
	}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	ts.StartTLS()
	defer ts.Close()

	host, port := splitHostPort(t, ts.URL)
	tun := &model.TunnelPair{
		Transport:      model.TunnelTransportWSS,
		ServerAddr:     model.TunnelAddr{Host: host, Port: port},
		TLSFingerprint: "localhost",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := openTransport(ctx, tun, false)
	if err != nil {
		t.Fatalf("openTransport(wss): %v", err)
	}
	defer conn.Close()

	select {
	case <-upgraded:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive a TLS WebSocket upgrade")
	}
}

func TestListenTransportWSServesUpgradedConnection(t *testing.T) {
	cert := newTestCertificate(t, "localhost")
	certFile, keyFile := writeTestCertificate(t, cert)
	tun := &model.TunnelPair{
		Transport:      model.TunnelTransportWSS,
		TLSFingerprint: "localhost",
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := listenTransport(ln, tun, TLSFiles{CertFile: certFile, KeyFile: keyFile})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer ln.Close()

	dialer := websocket.Dialer{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: "localhost",
		RootCAs:    certPool(t, cert),
	}}
	ws, _, err := dialer.Dial("wss://"+ln.Addr().String()+"/tunnel", nil)
	if err != nil {
		t.Fatalf("dial wss: %v", err)
	}
	defer ws.Close()

	accepted, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	defer accepted.Close()
	go func() { _, _ = accepted.Write([]byte("pong")) }()
	typ, data, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("read upgraded message: %v", err)
	}
	if typ != websocket.BinaryMessage || string(data) != "pong" {
		t.Fatalf("message = (%d, %q), want binary pong", typ, data)
	}
}

func TestListenTransportTCPTLSServesTLS(t *testing.T) {
	cert := newTestCertificate(t, "localhost")
	certFile, keyFile := writeTestCertificate(t, cert)
	tun := &model.TunnelPair{Transport: model.TunnelTransportTCPTLS, TLSFingerprint: "localhost"}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := listenTransport(ln, tun, TLSFiles{CertFile: certFile, KeyFile: keyFile})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer ln.Close()

	accepted := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			_, err = c.Write([]byte("ok"))
			_ = c.Close()
		}
		accepted <- err
	}()

	conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: "localhost",
		RootCAs:    certPool(t, cert),
	})
	if err != nil {
		t.Fatalf("tls dial: %v", err)
	}
	defer conn.Close()
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ok" {
		t.Fatalf("payload = %q, want ok", buf)
	}
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
}

func TestFrameWritesAreSerialized(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id uint32) {
			defer wg.Done()
			payload := bytesOfSize(1024, byte(id))
			for j := 0; j < 25; j++ {
				if err := writeFrame(client, frameTCPData, id, payload); err != nil {
					t.Errorf("writeFrame: %v", err)
					return
				}
			}
		}(uint32(i + 1))
	}

	readErr := make(chan error, 1)
	go func() {
		for i := 0; i < 12*25; i++ {
			typ, id, payload, err := readFrame(server)
			if err != nil {
				readErr <- err
				return
			}
			if typ != frameTCPData || len(payload) != 1024 {
				readErr <- errors.New("corrupt frame header or payload")
				return
			}
			for _, b := range payload {
				if b != byte(id) {
					readErr <- errors.New("interleaved frame payload")
					return
				}
			}
		}
		readErr <- nil
	}()

	wg.Wait()
	if err := <-readErr; err != nil {
		t.Fatal(err)
	}
}

func TestReadFrameRejectsOversizedPayload(t *testing.T) {
	header := make([]byte, frameHeaderLen)
	header[0] = frameTCPData
	binary.BigEndian.PutUint32(header[5:9], maxFramePayload+1)
	c := &bytesConn{Reader: bytes.NewReader(header)}
	_, _, _, err := readFrame(c)
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("readFrame error = %v, want ErrFrameTooLarge", err)
	}
}

type bytesConn struct{ io.Reader }

func (c *bytesConn) Write(p []byte) (int, error)        { return len(p), nil }
func (c *bytesConn) Close() error                       { return nil }
func (c *bytesConn) LocalAddr() net.Addr                { return dummyAddr{} }
func (c *bytesConn) RemoteAddr() net.Addr               { return dummyAddr{} }
func (c *bytesConn) SetDeadline(t time.Time) error      { return nil }
func (c *bytesConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *bytesConn) SetWriteDeadline(t time.Time) error { return nil }

type dummyAddr struct{}

func (dummyAddr) Network() string { return "pipe" }
func (dummyAddr) String() string  { return "pipe" }

func splitHostPort(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	u := strings.TrimPrefix(rawURL, "https://")
	u = strings.TrimPrefix(u, "http://")
	host, portText, err := net.SplitHostPort(u)
	if err != nil {
		t.Fatal(err)
	}
	var port int
	if _, err := fmt.Sscan(portText, &port); err != nil {
		t.Fatal(err)
	}
	return host, port
}

func bytesOfSize(n int, b byte) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func newTestCertificate(t *testing.T, host string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: host},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{host},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func writeTestCertificate(t *testing.T, cert tls.Certificate) (string, string) {
	t.Helper()
	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyDER, err := x509.MarshalECPrivateKey(cert.PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func writeTestCertPEM(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test-cert.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Certificate[0],
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func certPool(t *testing.T, cert tls.Certificate) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(leaf)
	return pool
}

// ---------------------------------------------------------------------------
// BackPack-family carriers: stealth (Noise), tcpmux (smux), kcp, quic.
// Each test runs the real production pair — openTransport dials, the
// matching base listener + listenTransport serves — and proves bytes echo
// through the carrier in both directions.
// ---------------------------------------------------------------------------

const testTunnelToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// echoCarrierAccept accepts one carrier connection and echoes one message.
func echoCarrierAccept(t *testing.T, ln net.Listener) {
	t.Helper()
	c, err := ln.Accept()
	if err != nil {
		t.Errorf("accept carrier: %v", err)
		return
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 5)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Errorf("server read: %v", err)
		return
	}
	if string(buf) != "hello" {
		t.Errorf("server got %q, want hello", buf)
		return
	}
	if _, err := c.Write([]byte("pong!")); err != nil {
		t.Errorf("server write: %v", err)
	}
}

func echoCarrierClient(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("client read: %v", err)
	}
	if string(buf) != "pong!" {
		t.Fatalf("client got %q, want pong!", buf)
	}
}

func addrParts(t *testing.T, addr net.Addr) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr.String())
	if err != nil {
		t.Fatalf("split %s: %v", addr, err)
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("port %q: %v", portStr, err)
	}
	return host, port
}

func TestStealthTransportRoundTrip(t *testing.T) {
	tun := &model.TunnelPair{Transport: model.TunnelTransportStealth, Token: testTunnelToken}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := listenTransport(ln, tun, TLSFiles{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer ln.Close()
	go echoCarrierAccept(t, ln)

	host, port := addrParts(t, ln.Addr())
	dialTun := &model.TunnelPair{
		Transport:  model.TunnelTransportStealth,
		Token:      testTunnelToken,
		ServerAddr: model.TunnelAddr{Host: host, Port: port},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := openTransport(ctx, dialTun, false)
	if err != nil {
		t.Fatalf("openTransport(stealth): %v", err)
	}
	echoCarrierClient(t, conn)
}

func TestStealthWrongTokenRejected(t *testing.T) {
	tun := &model.TunnelPair{Transport: model.TunnelTransportStealth, Token: testTunnelToken}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := listenTransport(ln, tun, TLSFiles{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer ln.Close()
	// The server side rejects the handshake in Accept; drain attempts until
	// the test ends.
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := stealthClientConn(raw, "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("stealth handshake with a wrong token succeeded, want rejection")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stealth handshake with a wrong token did not fail within 10s")
	}
}

func TestTCPMuxTransportRoundTrip(t *testing.T) {
	tun := &model.TunnelPair{Transport: model.TunnelTransportTCPMux, Token: testTunnelToken}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := listenTransport(ln, tun, TLSFiles{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer ln.Close()
	go echoCarrierAccept(t, ln)

	host, port := addrParts(t, ln.Addr())
	dialTun := &model.TunnelPair{
		Transport:  model.TunnelTransportTCPMux,
		Token:      testTunnelToken,
		ServerAddr: model.TunnelAddr{Host: host, Port: port},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := openTransport(ctx, dialTun, false)
	if err != nil {
		t.Fatalf("openTransport(tcpmux): %v", err)
	}
	echoCarrierClient(t, conn)
}

func TestKCPTransportRoundTrip(t *testing.T) {
	tun := &model.TunnelPair{Transport: model.TunnelTransportKCP, Token: testTunnelToken, Tuning: "turbo"}
	base, err := kcpListen("127.0.0.1:0", testTunnelToken, "turbo")
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := listenTransport(base, tun, TLSFiles{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer ln.Close()
	go echoCarrierAccept(t, ln)

	host, port := addrParts(t, ln.Addr())
	dialTun := &model.TunnelPair{
		Transport:  model.TunnelTransportKCP,
		Token:      testTunnelToken,
		Tuning:     "turbo",
		ServerAddr: model.TunnelAddr{Host: host, Port: port},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := openTransport(ctx, dialTun, false)
	if err != nil {
		t.Fatalf("openTransport(kcp): %v", err)
	}
	echoCarrierClient(t, conn)
}

func TestQUICStreamRoundTrip(t *testing.T) {
	tun := &model.TunnelPair{Transport: model.TunnelTransportQUIC, Token: testTunnelToken}
	base, err := quicListen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := listenTransport(base, tun, TLSFiles{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer ln.Close()
	go echoCarrierAccept(t, ln)

	host, port := addrParts(t, ln.Addr())
	dialTun := &model.TunnelPair{
		Transport:  model.TunnelTransportQUIC,
		Token:      testTunnelToken,
		ServerAddr: model.TunnelAddr{Host: host, Port: port},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := openTransport(ctx, dialTun, false)
	if err != nil {
		t.Fatalf("openTransport(quic): %v", err)
	}
	echoCarrierClient(t, conn)
}

// --- Backhaul-wire transports ----------------------------------------------
// A bhServer core and a bhLink client speak the upstream binary protocol
// through the real engine pieces (handshake, control pinning, pool
// announce, counted piping). The echo target stands in for the Backend
// the client side dials.

func bhEchoTarget(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func bhStartServerCore(t *testing.T, v bhVariant) (*bhServer, net.Listener) {
	t.Helper()
	core := newBHServer(testTunnelToken, "turbo", v, &handle{}, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	if v.ws {
		srv := &http.Server{Handler: http.HandlerFunc(core.wsHandler)}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { srv.Close() })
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
	return core, ln
}

func bhStartClientLink(t *testing.T, v bhVariant, ln net.Listener, transport model.TunnelTransport) *bhLink {
	t.Helper()
	host, port := addrParts(t, ln.Addr())
	tun := &model.TunnelPair{
		Transport:  transport,
		Token:      testTunnelToken,
		ServerAddr: model.TunnelAddr{Host: host, Port: port},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	l := &bhLink{
		ctx:     ctx,
		cancel:  cancel,
		t:       tun,
		h:       &handle{},
		v:       v,
		token:   testTunnelToken,
		closers: map[net.Conn]struct{}{},
	}
	path := ""
	if v.ws {
		path = "/channel"
	}
	phys, err := l.dialPhysical(path)
	if err != nil {
		t.Fatalf("dial physical: %v", err)
	}
	if err := bhClientHandshake(phys, testTunnelToken); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	l.track(phys)
	if v.mux {
		sess, err := smux.Client(phys, smux.DefaultConfig())
		if err != nil {
			t.Fatalf("smux client: %v", err)
		}
		l.sess = sess
		ctrl, err := sess.OpenStream()
		if err != nil {
			t.Fatalf("open control stream: %v", err)
		}
		l.control = ctrl
		l.track(ctrl)
	} else {
		l.control = phys
	}
	go l.controlReader()
	t.Cleanup(l.closeAll)
	return l
}

func bhRoundTrip(t *testing.T, core *bhServer, target string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go core.handleUserTCP(ctx, c, target)
		}
	}()
	uc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	if err := uc.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	msg := []byte("hello backhaul pool")
	if _, err := uc.Write(msg); err != nil {
		t.Fatalf("user write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(uc, buf); err != nil {
		t.Fatalf("user read: %v", err)
	}
	if string(buf) != string(msg) {
		t.Fatalf("echo mismatch: got %q want %q", buf, msg)
	}
}

func TestBackhaulTCPTransportRoundTrip(t *testing.T) {
	target := bhEchoTarget(t)
	v := bhVariant{}
	core, ln := bhStartServerCore(t, v)
	l := bhStartClientLink(t, v, ln, model.TunnelTransportBHTCP)
	l.openPool()
	l.openPool()
	bhRoundTrip(t, core, target)
	// The consumed pool connection is gone; a fresh one carries the next.
	l.openPool()
	bhRoundTrip(t, core, target)
}

func TestBackhaulWSMuxTransportRoundTrip(t *testing.T) {
	target := bhEchoTarget(t)
	v := bhVariant{ws: true, mux: true}
	core, ln := bhStartServerCore(t, v)
	l := bhStartClientLink(t, v, ln, model.TunnelTransportBHWSMux)
	l.openPool()
	l.openPool()
	bhRoundTrip(t, core, target)
}

func TestBackhaulWrongTokenRejected(t *testing.T) {
	v := bhVariant{}
	_, ln := bhStartServerCore(t, v)
	host, port := addrParts(t, ln.Addr())
	tun := &model.TunnelPair{
		Transport:  model.TunnelTransportBHTCP,
		Token:      testTunnelToken,
		ServerAddr: model.TunnelAddr{Host: host, Port: port},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &bhLink{
		ctx:     ctx,
		cancel:  cancel,
		t:       tun,
		h:       &handle{},
		v:       v,
		token:   testTunnelToken,
		closers: map[net.Conn]struct{}{},
	}
	raw, err := l.dialPhysical("")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	done := make(chan error, 1)
	go func() {
		done <- bhClientHandshake(raw, "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff")
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("handshake with a wrong token succeeded, want rejection")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("wrong-token handshake did not fail within 10s")
	}
}
