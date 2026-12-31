package tunnel

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// BackPack's portForwarder is SERVER-side. Both halves binding the same
// forwarded port made each half dial its own listener: open frame -> open
// frame -> open frame, "up" with a green ping, 0 B of traffic and a client
// that timed out. These tests hold the ownership rule still.
func TestOnlyServerHalfBindsForwardedPorts(t *testing.T) {
	port := testFreePort(t)
	maps := testPortsJSON(t, port)
	ctrl, peerEnd := net.Pipe()
	defer ctrl.Close()
	defer peerEnd.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := &model.TunnelPair{Name: "kharej", Role: model.TunnelRoleClient, ForwardedPorts: maps}
	go startLocalListeners(ctx, client, ctrl, newStreamReg(), &handle{})
	// Let a (wrong) bind happen if it were going to.
	time.Sleep(50 * time.Millisecond)
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
	if err == nil {
		c.Close()
		t.Fatal("client half bound a forwarded port; that closes the relay loop on itself")
	}

	server := &model.TunnelPair{Name: "iran", Role: model.TunnelRoleServer, ForwardedPorts: maps}
	go startLocalListeners(ctx, server, ctrl, newStreamReg(), &handle{})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, err = net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		if err == nil {
			c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server half never bound its forwarded port")
}

// A server half receiving an open from the peer must refuse it rather than
// dial its own backend (which is what used to start the open-frame storm).
func TestServerHalfRefusesPeerStreamOpen(t *testing.T) {
	port := testFreePort(t)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	backend := fmt.Sprintf("127.0.0.1:%d", testFreePort(t))
	maps, err := jsonMarshalMaps(port, backend)
	if err != nil {
		t.Fatal(err)
	}
	tun := &model.TunnelPair{Name: "iran", Role: model.TunnelRoleServer, ForwardedPorts: maps}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pumpFrames(ctx, a, tun, newStreamReg(), &handle{})

	var pb [4]byte
	binary.BigEndian.PutUint32(pb[:], uint32(port))
	if err := writeFrame(b, frameTCPOpen, 7, pb[:]); err != nil {
		t.Fatal(err)
	}
	b.SetReadDeadline(time.Now().Add(2 * time.Second))
	typ, id, _, err := readFrame(b)
	if err != nil {
		t.Fatalf("server did not answer the open: %v", err)
	}
	if typ != frameTCPClose || id != 7 {
		t.Fatalf("server answered type %d for stream %d, want close for 7", typ, id)
	}
}

func jsonMarshalMaps(local int, backend string) (string, error) {
	b, err := json.Marshal([]model.TunnelPortMap{{Local: local, Backend: backend}})
	return string(b), err
}

// A forwarded-port listener is one GENERATION: it outlives any single
// control connection. When the peer re-dials (or convergence restarts its
// engine), the SAME listener must serve the new link without re-binding
// the port. Re-binding per link was what left 8444 "already in use" after
// a reconnect and made the whole pair read as down with no ping.
func TestServerListenersSurviveControlLinkSwap(t *testing.T) {
	port := testFreePort(t)
	tun := &model.TunnelPair{
		Name: "iran", Role: model.TunnelRoleServer,
		ForwardedPorts: testPortsJSON(t, port), Tuning: "turbo",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var current atomic.Pointer[serverLink]
	first, firstPeer := net.Pipe()
	defer first.Close()
	defer firstPeer.Close()
	current.Store(&serverLink{ctx: ctx, conn: first, reg: newStreamReg()})
	go startServerListeners(ctx, tun, &handle{}, func() *serverLink { return current.Load() })

	expectOpen := func(peer net.Conn, label string) {
		t.Helper()
		peer.SetReadDeadline(time.Now().Add(2 * time.Second))
		var c net.Conn
		var err error
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			c, err = net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
			if err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("%s: forwarded port never came up: %v", label, err)
		}
		defer c.Close()
		typ, _, payload, err := readFrame(peer)
		if err != nil {
			t.Fatalf("%s: no stream open on the control link: %v", label, err)
		}
		if typ != frameTCPOpen || binary.BigEndian.Uint32(payload) != uint32(port) {
			t.Fatalf("%s: got frame %d payload %v, want an open for %d", label, typ, payload, port)
		}
		// The relay sends a close frame when the local connection ends.
		// net.Pipe writes block until read, and writeFrame's fallback lock
		// is global: an undrained peer would pin every later frame too.
		go io.Copy(io.Discard, peer)
	}
	expectOpen(firstPeer, "first link")

	second, secondPeer := net.Pipe()
	defer second.Close()
	defer secondPeer.Close()
	current.Store(&serverLink{ctx: ctx, conn: second, reg: newStreamReg()})
	expectOpen(secondPeer, "second link")
}
