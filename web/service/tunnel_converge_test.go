package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service/tunnel"
)

// An edit on the authoritative (Iran/server) half must reach the kharej
// half on the next convergence beat, with no engine flapping on repeats.
func TestApplySpecConvergesClientHalfOnce(t *testing.T) {
	newTunnelTestDB(t)
	tok := strings.Repeat("0123456789abcdef", 4)
	row := &model.TunnelPair{
		Name: "Tehran", Role: model.TunnelRoleClient, Direction: model.TunnelDirectionDirect,
		Transport: model.TunnelTransportTCP, Tuning: "turbo",
		ServerAddr:     model.TunnelAddr{Host: "pro.example.com", Port: 62050},
		ForwardedPorts: `[{"local":8444,"backend":"127.0.0.1:23664"}]`,
		Token:          tok, Enable: false,
	}
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatal(err)
	}
	server := &model.TunnelPair{
		Name: "Tehran", Role: model.TunnelRoleServer, Transport: model.TunnelTransportTCPMux,
		Tuning: "aggressive", ServerAddr: model.TunnelAddr{Host: "pro.example.com", Port: 62058},
		ForwardedPorts: `[{"local":8444,"backend":"127.0.0.1:23664"},{"local":8445,"backend":""}]`,
		Enable:         false,
	}
	spec := tunnel.SpecFromRow(server)
	if spec.Rev == "" {
		t.Fatal("spec has no revision")
	}
	svc := &TunnelService{}
	changed, err := svc.ApplySpec(tok, spec)
	if err != nil {
		t.Fatalf("ApplySpec: %v", err)
	}
	if !changed {
		t.Fatal("a new spec revision did not converge")
	}
	var got model.TunnelPair
	if err := database.GetDB().First(&got, row.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.Transport != model.TunnelTransportTCPMux || got.Tuning != "aggressive" ||
		got.PeerSpecRev != spec.Rev || got.ServerAddr.Port != 62058 ||
		!strings.Contains(got.ForwardedPorts, "8445") {
		t.Fatalf("client half did not converge: %+v", got)
	}
	// Same revision again: no writes, no restart, no flap.
	again, err := svc.ApplySpec(tok, spec)
	if err != nil || again {
		t.Fatalf("re-applying the same spec changed something: %v, %v", again, err)
	}
	// A server half is authoritative and must never be overwritten.
	serverRow := &model.TunnelPair{
		Name: "Iran", Role: model.TunnelRoleServer, Transport: model.TunnelTransportTCP,
		ServerAddr: model.TunnelAddr{Host: "127.0.0.1", Port: 1}, Token: strings.Repeat("f", 64),
	}
	if err := database.GetDB().Create(serverRow).Error; err != nil {
		t.Fatal(err)
	}
	if changed, _ := svc.ApplySpec(serverRow.Token, spec); changed {
		t.Fatal("server half was overwritten by a peer spec")
	}
}

// Deleting a tunnel must free its row, its inbound route references and the
// convergence caches, so a fresh create on the same forwarded port works.
func TestDeleteLocalClearsRowAndRoutes(t *testing.T) {
	newTunnelTestDB(t)
	row := &model.TunnelPair{
		Name: "Tehran", Role: model.TunnelRoleServer, Direction: model.TunnelDirectionReverse,
		Transport: model.TunnelTransportTCP, ServerAddr: model.TunnelAddr{Host: "0.0.0.0", Port: 62050},
		ForwardedPorts: `[{"local":8444,"backend":"127.0.0.1:23664"}]`,
		Token:          strings.Repeat("a", 64), Enable: false,
	}
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatal(err)
	}
	ib := &model.Inbound{Port: 23664, TunnelRouteId: row.Id, TunnelRoutePort: 8444}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := (&TunnelService{}).deleteLocal(row.Id); err != nil {
		t.Fatal(err)
	}
	var count int64
	_ = database.GetDB().Model(&model.TunnelPair{}).Where("id = ?", row.Id).Count(&count).Error
	if count != 0 {
		t.Fatal("deleted tunnel row still exists")
	}
	var got model.Inbound
	if err := database.GetDB().First(&got, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.TunnelRouteId != 0 || got.TunnelRoutePort != 0 {
		t.Fatalf("inbound still points at the deleted tunnel: %+v", got)
	}
	// Idempotent: a peer delete for an already-gone tunnel is a no-op.
	if err := (&TunnelService{}).ApplyPeerDelete(row.Name, row.Token); err != nil {
		t.Fatalf("repeated peer delete failed: %v", err)
	}
}
