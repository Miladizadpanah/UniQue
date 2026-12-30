package service

import (
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// tunnelPortDelta must express an edit as the upserts/removes that turn
// the old map into the new one — identity (Local, UDP), backend changes
// are upserts, vanished identities are removes carrying the OLD backend.
func TestTunnelPortDelta(t *testing.T) {
	old := []model.TunnelPortMap{
		{Local: 443, Backend: "127.0.0.1:443"},
		{Local: 8443, Backend: "127.0.0.1:8443"},
		{Local: 53, UDP: true, Backend: "127.0.0.1:53"},
	}
	newMaps := []model.TunnelPortMap{
		{Local: 443, Backend: "127.0.0.1:443"},
		{Local: 8443, Backend: "127.0.0.1:9090"}, // backend changed
		{Local: 2053},                            // added
		{Local: 53, Backend: "127.0.0.1:53"},     // TCP twin of the UDP row: added, must not clobber
	}
	up, rm := tunnelPortDelta(old, newMaps)
	wantUp := []model.TunnelPortMap{
		{Local: 8443, Backend: "127.0.0.1:9090"},
		{Local: 2053},
		{Local: 53, Backend: "127.0.0.1:53"},
	}
	wantRm := []model.TunnelPortMap{
		{Local: 53, UDP: true, Backend: "127.0.0.1:53"},
	}
	if !reflect.DeepEqual(up, wantUp) {
		t.Fatalf("upserts = %+v, want %+v", up, wantUp)
	}
	if !reflect.DeepEqual(rm, wantRm) {
		t.Fatalf("removes = %+v, want %+v", rm, wantRm)
	}
	// Applying the delta to the old map reproduces the new map.
	merged := mergeTunnelPortMaps(old, up, rm)
	if !reflect.DeepEqual(merged, newMaps) {
		t.Fatalf("merged = %+v, want %+v", merged, newMaps)
	}
	// No change -> no delta.
	if up2, rm2 := tunnelPortDelta(old, old); len(up2) != 0 || len(rm2) != 0 {
		t.Fatalf("unchanged maps produced a delta: +%v -%v", up2, rm2)
	}
}

// mergeTunnelPortMaps keys on (Local, UDP): a UDP upsert must not
// clobber the TCP row on the same port, and a remove must match the
// protocol too.
func TestMergeTunnelPortMapsProtocolAware(t *testing.T) {
	existing := []model.TunnelPortMap{
		{Local: 53, Backend: "127.0.0.1:5353"},
		{Local: 53, UDP: true, Backend: "127.0.0.1:53"},
	}
	got := mergeTunnelPortMaps(existing,
		[]model.TunnelPortMap{{Local: 53, UDP: true, Backend: "127.0.0.1:9999"}},
		nil)
	if len(got) != 2 || got[0].Backend != "127.0.0.1:5353" || got[1].Backend != "127.0.0.1:9999" {
		t.Fatalf("UDP upsert clobbered the TCP twin: %+v", got)
	}
	got = mergeTunnelPortMaps(existing, nil,
		[]model.TunnelPortMap{{Local: 53, UDP: true, Backend: "127.0.0.1:53"}})
	if len(got) != 1 || got[0].UDP {
		t.Fatalf("UDP remove hit the TCP row: %+v", got)
	}
}

// validateForwardedPorts accepts TCP and UDP rows on one port. Ports
// come from freePort(t) and are passed as ignorePorts so the bind-probe
// never collides with another listener in the test environment.
func TestValidateForwardedPortsTCPTwin(t *testing.T) {
	port := freePort(t)
	mk := func(maps []model.TunnelPortMap) *model.TunnelPair {
		return &model.TunnelPair{ForwardedPorts: model.ForwardedPortsSet(maps)}
	}
	ignore := map[int]struct{}{port: {}}
	maps := []model.TunnelPortMap{
		{Local: port, Backend: "127.0.0.1:53"},
		{Local: port, UDP: true, Backend: "127.0.0.1:53"},
	}
	if err := validateForwardedPorts(mk(maps), ignore); err != nil {
		t.Fatalf("TCP+UDP twin rejected: %v", err)
	}
	dup := []model.TunnelPortMap{{Local: port}, {Local: port, UDP: true}, {Local: port, UDP: true}}
	if err := validateForwardedPorts(mk(dup), ignore); err == nil {
		t.Fatal("duplicate UDP row accepted")
	}
}
