package tunnel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// testFreePort asks the kernel for a port nothing is listening on and closes
// it again, so the listener binds do not collide with whatever else runs on
// the machine.
func testFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

func testPortsJSON(t *testing.T, port int) string {
	t.Helper()
	bs, err := json.Marshal([]model.TunnelPortMap{
		{Local: port, Backend: "127.0.0.1:9", UDP: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(bs)
}

// A data frame arriving on the backend-dialing end must reach the DIALED
// BACKEND. The old pump looked the stream id up only in the parked-local
// table, so on the end that dialed the backend (the peer opened the stream)
// every client byte was silently dropped: an SSH session got its banner and
// then froze forever on the first packet it sent.
func TestPumpDeliversClientBytesToDialedBackend(t *testing.T) {
	ctrl, peerEnd := net.Pipe()
	defer ctrl.Close()
	defer peerEnd.Close()
	backendLocal, backendEnd := net.Pipe()
	defer backendLocal.Close()
	defer backendEnd.Close()

	reg := newStreamReg()
	reg.putRemote(7, backendLocal)

	tun := &model.TunnelPair{Name: "relay-test"}
	h := &handle{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pumpFrames(ctx, peerEnd, tun, reg, h)

	// The peer's client bytes for the stream whose backend WE dialed.
	if err := writeFrame(ctrl, frameTCPData, 7, []byte("client hello")); err != nil {
		t.Fatalf("writeFrame(data): %v", err)
	}
	buf := make([]byte, len("client hello"))
	backendEnd.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(backendEnd, buf); err != nil {
		t.Fatalf("the dialed backend never received the client's bytes: %v", err)
	}
	if string(buf) != "client hello" {
		t.Fatalf("backend payload = %q, want %q", buf, "client hello")
	}
}

// The peer closing a stream must tear down whatever THIS end holds for the id.
// The old close handler only closed the parked-local side, so on the
// backend-dialing end the backend connection leaked and its registry entry
// stayed behind forever.
func TestPumpClosesDialedBackendOnPeerClose(t *testing.T) {
	ctrl, peerEnd := net.Pipe()
	defer ctrl.Close()
	defer peerEnd.Close()
	backendLocal, backendEnd := net.Pipe()
	defer backendEnd.Close()

	reg := newStreamReg()
	reg.putRemote(7, backendLocal)

	tun := &model.TunnelPair{Name: "relay-test"}
	h := &handle{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pumpFrames(ctx, peerEnd, tun, reg, h)

	if err := writeFrame(ctrl, frameTCPClose, 7, nil); err != nil {
		t.Fatalf("writeFrame(close): %v", err)
	}
	buf := make([]byte, 16)
	backendEnd.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := backendEnd.Read(buf); err == nil {
		t.Fatal("the backend connection stayed open after the peer closed the stream")
	}
	if _, stillThere := reg.getRemote(7); stillThere {
		t.Fatal("the closed stream's backend entry is still registered")
	}
}

// A forwarded port serves its connections concurrently: the second dial must
// be accepted while the first client sits idle. The old accept loop relayed
// each connection synchronously, so one idle client starved every later one —
// the port accepted the TCP handshake and then nothing ever flowed.
func TestLocalListenerServesConcurrentConnections(t *testing.T) {
	port := testFreePort(t)
	ctrl, peerEnd := net.Pipe()
	defer ctrl.Close()
	defer peerEnd.Close()

	tun := &model.TunnelPair{Name: "relay-test", ForwardedPorts: testPortsJSON(t, port)}
	h := &handle{}
	reg := newStreamReg()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go startLocalListeners(ctx, tun, ctrl, reg, h)

	// Wait for the bind, then open two connections back to back.
	deadline := time.Now().Add(2 * time.Second)
	var conn1, conn2 net.Conn
	for time.Now().Before(deadline) {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			conn1 = c
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if conn1 == nil {
		t.Fatal("the forwarded port never came up")
	}
	defer conn1.Close()
	var err error
	conn2, err = net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("second dial while the first client idles: %v", err)
	}
	defer conn2.Close()

	// Both connections must be relayed: two open frames on the control
	// channel, without either client sending a byte.
	peerEnd.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i := 0; i < 2; i++ {
		typ, _, _, err := readFrame(peerEnd)
		if err != nil {
			t.Fatalf("open frame %d never reached the control channel: %v", i+1, err)
		}
		if typ != frameTCPOpen {
			t.Fatalf("frame %d type = %d, want open (%d)", i+1, typ, frameTCPOpen)
		}
	}
}

// BackPack issue #58, finding 3: a directional EOF must NOT close the
// response direction. Proof upstream: send a request, CloseWrite, let the
// backend read to EOF and answer — the client received an EMPTY response.
// On the listener half our relay must announce the directional EOF with a
// half-close frame and leave the socket WRITABLE, so the peer's answer can
// still be delivered to the user who is waiting for it.
func TestRelayLocalTCPHalfCloseKeepsSocketWritable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type accept struct {
		c   net.Conn
		err error
	}
	accepted := make(chan accept, 1)
	go func() {
		c, err := ln.Accept()
		accepted <- accept{c, err}
	}()
	userConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer userConn.Close()
	a := <-accepted
	if a.err != nil {
		t.Fatal(a.err)
	}
	userPeer := a.c.(*net.TCPConn)
	defer userPeer.Close()

	ctrl, peerEnd := net.Pipe()
	defer ctrl.Close()
	defer peerEnd.Close()
	reg := newStreamReg()
	tun := &model.TunnelPair{Name: "half-close-test"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go relayLocalTCP(ctx, tun, ctrl, reg, &handle{}, userConn, 8444)

	peerEnd.SetReadDeadline(time.Now().Add(2 * time.Second))
	typ, id, _, err := readFrame(peerEnd)
	if err != nil || typ != frameTCPOpen {
		t.Fatalf("first frame = %d, err %v, want an open", typ, err)
	}
	if _, err := userPeer.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	typ, _, payload, err := readFrame(peerEnd)
	if err != nil || typ != frameTCPData || string(payload) != "request" {
		t.Fatalf("request frame = %d %q, err %v", typ, payload, err)
	}
	// The user is done sending but waits for the answer.
	if err := userPeer.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	typ, _, _, err = readFrame(peerEnd)
	if err != nil {
		t.Fatalf("no EOF frame after the user's half-close: %v", err)
	}
	if typ != frameTCPHalfClose {
		t.Fatalf("EOF frame = %d, want %d (a bare close kills the answer)", typ, frameTCPHalfClose)
	}
	if _, ok := reg.getLocal(id); !ok {
		t.Fatal("one half-close dropped the stream; the answer has nowhere to go")
	}
	// The pump's answer still reaches the user: the socket's WRITE side
	// was never shut down by our own read EOF.
	answer := reg.connFor(id)
	if err := writeAllConn(answer, []byte("response")); err != nil {
		t.Fatalf("the answer socket was closed by the half-close: %v", err)
	}
	buf := make([]byte, len("response"))
	userPeer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(userPeer, buf); err != nil {
		t.Fatalf("the answer after half-close was dropped: %v", err)
	}
	if string(buf) != "response" {
		t.Fatalf("answer = %q, want response", buf)
	}
}
