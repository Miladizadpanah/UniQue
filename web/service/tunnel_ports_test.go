package service

import (
	"net"
	"strconv"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// TestForwardedPortInUseIsRefused is the regression for the silent tunnel
// failure: the listening half binds every forwarded port on THIS host, so a
// port the panel already serves on can never also be a tunnel port. Before this
// check the save succeeded, the engine failed to bind, and the operator saw
// only "listener did not become ready within 3s" with the tunnel stuck at down
// and 0 B — no mention of the port that caused it.
func TestForwardedPortInUseIsRefused(t *testing.T) {
	// Occupy a port the way the panel's own services do.
	busy, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("could not reserve a port: %v", err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port

	s := &TunnelService{}
	tun := &model.TunnelPair{
		Name:       "busy",
		Transport:  model.TunnelTransportTCP,
		Role:       model.TunnelRoleServer,
		ServerAddr: model.TunnelAddr{Port: freePort(t)},
		ForwardedPorts: `[{"local":` + strconv.Itoa(port) +
			`,"backend":"127.0.0.1:22","udp":false}]`,
	}
	err = s.validate(tun, nil)
	if err == nil {
		t.Fatalf("a forwarded port already bound by the panel was accepted")
	}
	if !containsPort(err.Error(), port) {
		t.Errorf("the error must name the offending port %d, got: %v", port, err)
	}
}

// TestFreeForwardedPortIsAccepted keeps the check from being a blanket refusal:
// a port nothing holds must pass, which is the normal case on save.
func TestFreeForwardedPortIsAccepted(t *testing.T) {
	s := &TunnelService{}
	tun := &model.TunnelPair{
		Name:       "free",
		Transport:  model.TunnelTransportTCP,
		Role:       model.TunnelRoleServer,
		ServerAddr: model.TunnelAddr{Port: freePort(t)},
		ForwardedPorts: `[{"local":` + strconv.Itoa(freePort(t)) +
			`,"backend":"127.0.0.1:22","udp":false}]`,
	}
	if err := s.validate(tun, nil); err != nil {
		t.Fatalf("a free forwarded port was refused: %v", err)
	}
}

// TestDuplicateForwardedPortIsRefused catches a map that names one port twice:
// the second binding could never succeed, so the tunnel would fail at start
// exactly like a busy port.
func TestDuplicateForwardedPortIsRefused(t *testing.T) {
	p := freePort(t)
	s := &TunnelService{}
	tun := &model.TunnelPair{
		Name:       "dup",
		Transport:  model.TunnelTransportTCP,
		Role:       model.TunnelRoleServer,
		ServerAddr: model.TunnelAddr{Port: freePort(t)},
		ForwardedPorts: `[{"local":` + strconv.Itoa(p) + `,"backend":"127.0.0.1:22"},` +
			`{"local":` + strconv.Itoa(p) + `,"backend":"127.0.0.1:22"}]`,
	}
	if err := s.validate(tun, nil); err == nil {
		t.Fatalf("a duplicated forwarded port was accepted")
	}
}

// TestClientHalfDoesNotBindForwardedPorts documents the exemption: the dialing
// half never listens on these ports (they live on the peer), so a port busy
// HERE must not block saving that half.
func TestClientHalfDoesNotBindForwardedPorts(t *testing.T) {
	busy, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("could not reserve a port: %v", err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port

	s := &TunnelService{}
	tun := &model.TunnelPair{
		Name:       "client",
		Transport:  model.TunnelTransportTCP,
		Role:       model.TunnelRoleClient,
		ServerAddr: model.TunnelAddr{Port: freePort(t)},
		ForwardedPorts: `[{"local":` + strconv.Itoa(port) +
			`,"backend":"127.0.0.1:22","udp":false}]`,
	}
	if err := s.validate(tun, nil); err != nil {
		t.Fatalf("the dialing half must not be blocked by a port busy locally: %v", err)
	}
}

// freePort and indexOf live elsewhere in this package's test files
// (ssh_integration_test.go, mtproto_egress_test.go); reusing them keeps one
// definition in scope.
func containsPort(s string, port int) bool {
	return indexOf(s, strconv.Itoa(port)) >= 0
}
