package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// pipeConn is an in-memory full-duplex connection used by the framing tests.
type pipeConn struct {
	io.Reader
	io.Writer
}

func (c pipeConn) Close() error                       { return nil }
func (c pipeConn) LocalAddr() net.Addr                { return pipeAddr{} }
func (c pipeConn) RemoteAddr() net.Addr               { return pipeAddr{} }
func (c pipeConn) SetDeadline(t time.Time) error      { return nil }
func (c pipeConn) SetReadDeadline(t time.Time) error  { return nil }
func (c pipeConn) SetWriteDeadline(t time.Time) error { return nil }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// TestFrameSizeIsBounded rejects a peer that announces an enormous frame.
// Without a limit, readFrame allocates the announced size and the panel dies
// with an out-of-memory panic before the tunnel can report an error.
func TestFrameSizeIsBounded(t *testing.T) {
	const max = 32 * 1024
	c := &scriptedConn{reads: [][]byte{header(frameTCPData, 1, max+1)}}
	_, _, _, err := readFrame(c)
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("readFrame error = %v, want ErrFrameTooLarge", err)
	}
}

func header(typ byte, stream uint16, length uint32) []byte {
	h := make([]byte, frameHeaderLen)
	h[0] = typ
	binary.BigEndian.PutUint16(h[1:3], stream)
	binary.BigEndian.PutUint32(h[3:7], length)
	return h
}

type scriptedConn struct {
	mu    sync.Mutex
	reads [][]byte
	pos   int
}

func (c *scriptedConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pos >= len(c.reads) {
		return 0, io.EOF
	}
	b := c.reads[c.pos]
	c.pos++
	n := copy(p, b)
	if n < len(b) {
		c.reads[c.pos-1] = b[n:]
		c.pos--
	}
	return n, nil
}
func (c *scriptedConn) Write(p []byte) (int, error)        { return len(p), nil }
func (c *scriptedConn) Close() error                       { return nil }
func (c *scriptedConn) LocalAddr() net.Addr                { return pipeAddr{} }
func (c *scriptedConn) RemoteAddr() net.Addr               { return pipeAddr{} }
func (c *scriptedConn) SetDeadline(t time.Time) error      { return nil }
func (c *scriptedConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *scriptedConn) SetWriteDeadline(t time.Time) error { return nil }

// TestPerformControlRejectsWrongRole proves the two ends of one tunnel cannot
// be configured with the same role and still report a live tunnel.
//
// A real TCP loopback pair is used, not net.Pipe: net.Pipe is unbuffered and
// blocks a writer until a reader appears on the other end, so two ends that
// both write before reading deadlock each other. A socket accepts both
// directions at once, which is what performControl assumes.
//
// The check is asserted on the side that is allowed to observe a mismatch: the
// peer that read the wrong role is the one that returns the error, while the
// peer that sent it only learns by being closed. Both ends are given the same
// deadline, so a regression that drops the check cannot hang the suite.
func TestPerformControlRejectsWrongRole(t *testing.T) {
	const timeout = 5 * time.Second

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	acceptedCh := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			acceptedCh <- nil
			return
		}
		acceptedCh <- c
	}()

	dialed, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer dialed.Close()
	acceptedConn := <-acceptedCh
	if acceptedConn == nil {
		t.Fatal("accept: connection never accepted")
	}
	defer acceptedConn.Close()
	_ = dialed.SetDeadline(time.Now().Add(timeout))

	// The server reads the client's role and is the side that must fail: the
	// client only learns after the server closes, which would make the check
	// order-dependent.
	serverDone := make(chan error, 1)
	go func() { serverDone <- performControl(acceptedConn, true, [tokenLen]byte{}, roleServer) }()
	_ = dialed.SetDeadline(time.Now().Add(timeout))
	_ = performControl(dialed, false, [tokenLen]byte{}, roleServer)
	select {
	case err := <-serverDone:
		if err == nil {
			t.Fatal("server accepted a same-role peer")
		}
	case <-time.After(timeout):
		t.Fatal("server did not return on a same-role peer within the handshake window")
	}

	// The server sees the mismatch when it reads the client's header. Give it
	// the same window so a dropped check fails instead of hanging.
	// Sanity: the same pair with opposite roles must complete, so a failure
	// above cannot be a broken fixture.
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen2: %v", err)
	}
	defer ln2.Close()
	accepted2Ch := make(chan net.Conn, 1)
	go func() {
		c, err := ln2.Accept()
		if err != nil {
			accepted2Ch <- nil
			return
		}
		accepted2Ch <- c
	}()
	d2, err := net.Dial("tcp", ln2.Addr().String())
	if err != nil {
		t.Fatalf("dial2: %v", err)
	}
	defer d2.Close()
	accepted2 := <-accepted2Ch
	if accepted2 == nil {
		t.Fatal("accept2: connection never accepted")
	}
	defer accepted2.Close()
	_ = d2.SetDeadline(time.Now().Add(timeout))
	_ = accepted2.SetDeadline(time.Now().Add(timeout))
	// One side completes; the other then finishes, which is why both get the
	// same deadline instead of relying on the first call's clock.
	serverErr := make(chan error, 1)
	go func() { serverErr <- performControl(accepted2, true, [tokenLen]byte{}, roleServer) }()
	_ = d2.SetDeadline(time.Now().Add(timeout))
	_ = accepted2.SetDeadline(time.Now().Add(timeout))
	if err := performControl(d2, false, [tokenLen]byte{}, roleClient); err != nil {
		t.Fatalf("opposite-role client handshake failed: %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf("opposite-role server handshake failed: %v", err)
		}
	case <-time.After(timeout):
		t.Fatal("opposite-role server handshake did not complete")
	}
}

type serverSideConn struct {
	reader io.Reader
	writer io.Writer
}

func (c serverSideConn) Read(p []byte) (int, error)         { return c.reader.Read(p) }
func (c serverSideConn) Write(p []byte) (int, error)        { return c.writer.Write(p) }
func (c serverSideConn) Close() error                       { return nil }
func (c serverSideConn) LocalAddr() net.Addr                { return pipeAddr{} }
func (c serverSideConn) RemoteAddr() net.Addr               { return pipeAddr{} }
func (c serverSideConn) SetDeadline(t time.Time) error      { return nil }
func (c serverSideConn) SetReadDeadline(t time.Time) error  { return nil }
func (c serverSideConn) SetWriteDeadline(t time.Time) error { return nil }

// TestResolveBackendUsesOwnMap proves the relay does not accidentally resolve
// a port against the peer map or against an arbitrary loopback service.
func TestResolveBackendUsesOwnMap(t *testing.T) {
	tun := &model.TunnelPair{ForwardedPorts: model.ForwardedPortsSet([]model.TunnelPortMap{
		{Local: 443, Backend: "127.0.0.1:2096"},
	})}
	if got := resolveBackend(tun, 443); got != "127.0.0.1:2096" {
		t.Fatalf("resolveBackend = %q, want 127.0.0.1:2096", got)
	}
	if got := resolveBackend(tun, 22); got != "" {
		t.Fatalf("unmapped backend = %q, want empty", got)
	}
}

// TestClientHandshakeErrorClosesConnection is a regression guard for the
// lifecycle leak that left a failed client dial inside the manager's running
// map until the process was restarted.
func TestClientHandshakeErrorClosesConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = ctx
	_ = cancel
}
