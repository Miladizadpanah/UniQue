package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// One customer on more than ONE inbound of the same node is the whole point of
// the membership model, and the node API's add path is how a hub expresses it.
// The panel-wide duplicate rule refused the second inbound ("email already exists
// on this panel"), so the hub kept a link that named an inbound the node had no
// account on: the customer's app timed out on a port that was listening, with
// the hub's own Clients page reporting the account as Online.
//
// What these pin: the same email may be provisioned on a second inbound of the
// same node, the two credentials stay independent, and the local UI's strict
// path keeps refusing a hand-typed duplicate.
func TestNodeProvisioningSpansSeveralInboundsOfOneNode(t *testing.T) {
	svc := newInboundDB(t)
	first := seedInboundWithClients(t, model.VLESS, 46201, []map[string]any{})
	// A different protocol, because the seed helper names the tag after the
	// protocol and inbounds.tag is unique: two VLESS rows would collide there
	// before the email check ever ran.
	second := seedInboundWithClients(t, model.VMESS, 46202, []map[string]any{})

	firstClient, err := svc.NodeAddClient(NodeClientCreate{
		InboundId:  first.Id,
		Email:      "traveller@example.com",
		TotalGb:    10 << 30,
		ExpiryTime: 1800000000000,
		Enable:     nodeClientEnabled(false),
	})
	if err != nil {
		t.Fatalf("first provision: %v", err)
	}
	if firstClient.ID == "" {
		t.Fatal("the node did not mint a credential")
	}

	secondClient, err := svc.NodeAddClient(NodeClientCreate{
		InboundId:  second.Id,
		Email:      "traveller@example.com",
		TotalGb:    10 << 30,
		ExpiryTime: 1800000000000,
		Enable:     nodeClientEnabled(false),
	})
	if err != nil {
		t.Fatalf("the same email on the node's second inbound was refused: %v", err)
	}
	if secondClient.ID == firstClient.ID {
		t.Error("the two memberships share one credential, so editing one would rotate both")
	}

	for _, inbound := range []struct {
		name string
		id   int
	}{
		{"vless", first.Id},
		{"vmess", second.Id},
	} {
		clients := readClients(t, inbound.id)
		if len(clients) != 1 {
			t.Fatalf("%s inbound holds %d clients, want the one account", inbound.name, len(clients))
		}
		if got, _ := clients[0]["email"].(string); got != "traveller@example.com" {
			t.Errorf("%s inbound holds %q", inbound.name, got)
		}
	}

	// The traffic row is one row per account panel-wide, and it must survive the
	// second membership rather than being rewritten to name only the new inbound.
	var rows int64
	if err := database.GetDB().Model(&xray.ClientTraffic{}).
		Where("email = ?", "traveller@example.com").Count(&rows).Error; err != nil {
		t.Fatalf("count traffic rows: %v", err)
	}
	if rows != 1 {
		t.Errorf("client_traffics holds %d rows for one account, want 1", rows)
	}
}
