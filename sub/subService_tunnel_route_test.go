package sub

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// A tunnel-routed inbound has ONE dial target: the peer panel on the
// tunnel's forwarded port. The inbound's own listen port is an internal
// backend detail (the tunnel map streams to it) and must never appear in a
// share link or subscription. The plain-text sub honoured this; the JSON
// and Clash builders used inbound.Port with the request host straight
// through, so those subscriptions dialled the origin panel on the real
// port — bypassing the tunnel the operator deliberately routed through.

func tunnelRouteFixture(t *testing.T) (*SubService, model.Client, func(port, routePort int) *model.Inbound) {
	t.Helper()
	newSubTestDB(t)

	tunnel := &model.TunnelPair{
		Name:   "to-peer",
		Enable: true,
		Role:   model.TunnelRoleClient,
		ServerAddr: model.TunnelAddr{
			Host: "peer.example.com",
			Port: 62050,
		},
	}
	if err := database.GetDB().Create(tunnel).Error; err != nil {
		t.Fatalf("create tunnel: %v", err)
	}

	svc := NewSubServiceForFederation(service.InboundService{}, "origin.example.com")
	client := model.Client{
		ID:     "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		Email:  "route@example.com",
		SubID:  "sub-route-1",
		Enable: true,
	}
	settings, err := json.Marshal(map[string]any{
		"clients": []model.Client{client},
	})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	makeInbound := func(port, routePort int) *model.Inbound {
		ib := &model.Inbound{
			UserId:         1,
			Tag:            "inbound-routed",
			Port:           port,
			Remark:         "Routed",
			Protocol:       model.VLESS,
			Enable:         true,
			Settings:       string(settings),
			StreamSettings: `{"network":"tcp","security":"none"}`,
		}
		if routePort > 0 {
			ib.TunnelRouteId = tunnel.Id
			ib.TunnelRoutePort = routePort
		}
		return ib
	}
	return svc, client, makeInbound
}

func TestTunnelRouteIsTheShareCriterionEverywhere(t *testing.T) {
	svc, client, makeInbound := tunnelRouteFixture(t)

	// The resolver itself: peer host + forwarded port, never origin:44003.
	inbound := makeInbound(44003, 8444)
	addr, port := svc.resolveInboundShare(inbound)
	if addr != "peer.example.com" || port != 8444 {
		t.Fatalf("resolveInboundShare = %s:%d, want peer.example.com:8444", addr, port)
	}
	if _, _, routed := svc.routedShare(inbound); !routed {
		t.Fatal("routedShare = false for a tunnel-routed inbound")
	}

	// JSON subscription: same criterion.
	js := NewSubJsonService("", "", "", "", svc)
	var jsonParts []string
	for _, raw := range js.getConfig(makeInbound(44003, 8444), client, "origin.example.com") {
		jsonParts = append(jsonParts, string(raw))
	}
	joined := strings.Join(jsonParts, "\n")
	if len(jsonParts) == 0 {
		t.Fatal("JSON getConfig produced nothing for the routed inbound")
	}
	if !strings.Contains(joined, "peer.example.com") || !strings.Contains(joined, "8444") {
		t.Fatalf("JSON config does not dial the tunnel peer on the forwarded port:\n%s", joined)
	}
	if strings.Contains(joined, "origin.example.com") || strings.Contains(joined, "44003") {
		t.Fatalf("JSON config still carries the origin host/real port:\n%s", joined)
	}

	// Clash subscription: same criterion.
	cs := NewSubClashService(svc)
	proxies := cs.getProxies(makeInbound(44003, 8444), client, "origin.example.com")
	if len(proxies) != 1 {
		t.Fatalf("Clash getProxies = %d proxies, want 1", len(proxies))
	}
	if proxies[0]["server"] != "peer.example.com" || fmt.Sprintf("%v", proxies[0]["port"]) != "8444" {
		t.Fatalf("Clash proxy = server %v port %v, want peer.example.com:8444", proxies[0]["server"], proxies[0]["port"])
	}
}

// A route port that numerically equals the inbound's own port is still a
// route: the host changes even when the number does not. The old
// routedShare shortcut (port unchanged => not routed) silently handed out
// the origin host in exactly that case.
func TestTunnelRouteWithPortEqualToInboundPortStillRoutes(t *testing.T) {
	svc, _, makeInbound := tunnelRouteFixture(t)

	inbound := makeInbound(8444, 8444)
	addr, port, routed := svc.routedShare(inbound)
	if !routed {
		t.Fatal("routedShare = false when the route port equals the inbound port, want routed (the host still moves to the peer)")
	}
	if addr != "peer.example.com" || port != 8444 {
		t.Fatalf("routedShare = %s:%d, want peer.example.com:8444", addr, port)
	}
}

// Control: a direct (unrouted) inbound keeps the legacy targets — request
// host and its own port — in the structured subscriptions.
func TestDirectInboundKeepsOriginTargetInStructuredSubs(t *testing.T) {
	svc, client, makeInbound := tunnelRouteFixture(t)

	js := NewSubJsonService("", "", "", "", svc)
	var jsonParts []string
	for _, raw := range js.getConfig(makeInbound(44003, 0), client, "origin.example.com") {
		jsonParts = append(jsonParts, string(raw))
	}
	joined := strings.Join(jsonParts, "\n")
	if !strings.Contains(joined, "origin.example.com") || !strings.Contains(joined, "44003") {
		t.Fatalf("direct JSON config lost its origin target:\n%s", joined)
	}

	cs := NewSubClashService(svc)
	proxies := cs.getProxies(makeInbound(44003, 0), client, "origin.example.com")
	if len(proxies) != 1 || proxies[0]["server"] != "origin.example.com" || fmt.Sprintf("%v", proxies[0]["port"]) != "44003" {
		t.Fatalf("direct Clash proxy = %+v, want origin.example.com:44003", proxies)
	}
}
