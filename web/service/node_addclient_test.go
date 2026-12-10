package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// The hub re-sends a client on every edit so the node's quota, expiry and
// enabled flag follow the hub's. NodeAddClient used to answer that second send
// with "email already exists on this panel", so an edited plan never reached
// the node: the customer kept the cap the account was created with, and a
// membership that failed half-way could not be retried at all.
//
// What these pin: the second send is an UPDATE of the same account, the
// credential the node minted is KEPT (the customer's link is built from it),
// and the limits land in the stored settings and in client_traffics.
func nodeClientEnabled(v bool) *bool { return &v }

func TestNodeAddClientResendUpdatesLimitsAndKeepsCredential(t *testing.T) {
	svc := newInboundDB(t)
	inbound := seedInboundWithClients(t, model.VLESS, 46201, []map[string]any{})

	first, err := svc.NodeAddClient(NodeClientCreate{
		InboundId:  inbound.Id,
		Email:      "customer@example.com",
		TotalGb:    10 << 30,
		ExpiryTime: 1700000000000,
		// Disabled: the gRPC half is skipped in the harness (see newInboundDB).
		Enable: nodeClientEnabled(false),
	})
	if err != nil {
		t.Fatalf("first provision: %v", err)
	}
	if first.ID == "" {
		t.Fatal("the node did not mint a credential")
	}

	// The edit: a bigger quota and a later deadline, same email, same inbound.
	if _, err := svc.NodeAddClient(NodeClientCreate{
		InboundId:  inbound.Id,
		Email:      "customer@example.com",
		TotalGb:    40 << 30,
		ExpiryTime: 1800000000000,
		Enable:     nodeClientEnabled(false),
	}); err != nil {
		t.Fatalf("re-sending an existing email must UPDATE, not fail: %v", err)
	}

	clients := readClients(t, inbound.Id)
	if len(clients) != 1 {
		t.Fatalf("inbound holds %d clients after the update, want exactly 1", len(clients))
	}
	got := clients[0]
	if got["id"] != first.ID {
		t.Fatalf("credential changed from %q to %q: the customer's existing link would stop working",
			first.ID, got["id"])
	}
	if total, _ := got["totalGB"].(float64); int64(total) != 40<<30 {
		t.Fatalf("stored totalGB = %v, want %d", got["totalGB"], int64(40<<30))
	}
	if exp, _ := got["expiryTime"].(float64); int64(exp) != 1800000000000 {
		t.Fatalf("stored expiryTime = %v, want 1800000000000", got["expiryTime"])
	}

	// client_traffics is what the enforcement sweep reads; a quota that only
	// reached the settings blob would be overwritten on the next sweep.
	var traffic struct {
		Total      int64
		ExpiryTime int64
	}
	if err := database.GetDB().Model(&xray.ClientTraffic{}).
		Where("email = ?", "customer@example.com").
		Select("total", "expiry_time").Scan(&traffic).Error; err != nil {
		t.Fatalf("read client_traffics: %v", err)
	}
	if traffic.Total != 40<<30 {
		t.Fatalf("client_traffics.total = %d, want %d", traffic.Total, int64(40<<30))
	}
	if traffic.ExpiryTime != 1800000000000 {
		t.Fatalf("client_traffics.expiry_time = %d, want 1800000000000", traffic.ExpiryTime)
	}
}

// A genuinely different account on the same panel is still refused, so the
// update path above cannot be abused to silently take over an address.
func TestNodeAddClientStillRefusesAnotherInboundsEmail(t *testing.T) {
	svc := newInboundDB(t)
	first := seedInboundWithClients(t, model.VLESS, 46202, []map[string]any{})
	// A different protocol, because the seed helper names the tag after the
	// protocol and inbounds.tag is unique: two VLESS rows would collide there
	// before the email check ever ran.
	second := seedInboundWithClients(t, model.Trojan, 46203, []map[string]any{})

	if _, err := svc.NodeAddClient(NodeClientCreate{
		InboundId: first.Id,
		Email:     "taken@example.com",
		Enable:    nodeClientEnabled(false),
	}); err != nil {
		t.Fatalf("first provision: %v", err)
	}
	if _, err := svc.NodeAddClient(NodeClientCreate{
		InboundId: second.Id,
		Email:     "taken@example.com",
		Enable:    nodeClientEnabled(false),
	}); err == nil {
		t.Fatal("provisioning an email another inbound already owns was accepted")
	}
}
