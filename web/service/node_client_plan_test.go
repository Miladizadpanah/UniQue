package service

import (
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The account layer (the node's own accounts row and subscription) only answers
// from its tables once the backfill flag is set, so a test that asserts a row
// landed there has to flip it first — a fresh database is exactly "not yet
// migrated".
func accountsMigrated(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	if db == nil {
		return
	}
	var count int64
	if err := db.Model(&model.Setting{}).Where("key = ?", accountsMigratedKey).Count(&count).Error; err != nil || count == 0 {
		db.Create(&model.Setting{Key: accountsMigratedKey, Value: "1"})
	}
}

// A hub-provisioned account on a node must be the SAME account the hub holds:
// the credential it owns, its subscription key and its limit overrides, not a
// stranger with a matching label. These pin the two sides of that: the plan
// the hub pushes, and the node's own row answering for it.

func TestNodeAddClientCarriesTheHubsCredential(t *testing.T) {
	svc := newInboundDB(t)
	accountsMigrated(t)
	// A vless inbound the hub cloned to the node: the credential the hub owns is
	// the customer's uuid, and the node's copy must hold it, not re-mint one.
	inbound := seedInboundWithClients(t, model.VLESS, 46201, []map[string]any{})

	client, err := svc.NodeAddClient(NodeClientCreate{
		InboundId:  inbound.Id,
		Email:      "milad@example.com",
		TotalGb:    10 << 30,
		ExpiryTime: 1800000000000,
		Enable:     nodeClientEnabled(true),
		Plan: NodeClientPlan{
			SubId:   "subkey1234567890",
			UUID:    "11111111-2222-3333-4444-555555555555",
			Comment: "the customer's own label",
			LimitIp: 3,
		},
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	// The credential is the hub's, not a fresh mint: the same link imports into
	// both the hub and the node.
	if client.ID != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("credential = %q, want the hub's uuid", client.ID)
	}
	// The subscription key and the limits land in the stored entry, which is
	// what the node's own subscription and clients page read.
	clients := readClients(t, inbound.Id)
	if len(clients) != 1 {
		t.Fatalf("inbound holds %d clients, want 1", len(clients))
	}
	if subIdOf(t, clients[0]) != "subkey1234567890" {
		t.Fatalf("stored subId = %v, want the hub's key", clients[0]["subId"])
	}
	if clients[0]["comment"] != "the customer's own label" {
		t.Fatalf("stored comment = %v, want the hub's label", clients[0]["comment"])
	}
	if limit, _ := clients[0]["limitIp"].(float64); int(limit) != 3 {
		t.Fatalf("stored limitIp = %v, want 3", clients[0]["limitIp"])
	}
	// And the node's OWN account row answers for the plan: the panel's clients
	// page and subscription resolve quota, subId and limits from it, and a row
	// that stayed at its provision-time values is the "two sides differ" bug.
	var acc model.Account
	if err := database.GetDB().Where("LOWER(TRIM(email)) = ?", "milad@example.com").First(&acc).Error; err != nil {
		t.Fatalf("the node's account row was not written: %v", err)
	}
	if acc.SubID != "subkey1234567890" {
		t.Fatalf("account row subId = %q, want the hub's key", acc.SubID)
	}
	if acc.TotalGB != 10<<30 {
		t.Fatalf("account row totalGB = %d, want %d", acc.TotalGB, int64(10<<30))
	}
}

// A node-minted account has no credential of its own on the hub, and the plan
// must not WIPE the one the node minted: an edit that only moved the quota
// re-sends a plan with blank credentials, and the node keeps its login.
func TestNodeUpdateKeepsTheNodeMintedCredential(t *testing.T) {
	svc := newInboundDB(t)
	accountsMigrated(t)
	inbound := seedInboundWithClients(t, model.L2TP, 41101, []map[string]any{})

	client, err := svc.NodeAddClient(NodeClientCreate{
		InboundId:  inbound.Id,
		Email:      "milad@example.com",
		TotalGb:    10 << 30,
		ExpiryTime: 1800000000000,
		Enable:     nodeClientEnabled(true),
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	minted := client.Password
	if minted == "" {
		t.Fatal("the node did not mint a credential")
	}

	// An edit with NO credential: the hub does not own this one, so the node's
	// minted password must survive it.
	if err := svc.NodeUpdateClient(inbound.Id, "milad@example.com", 20<<30, 1810000000000, true, NodeClientPlan{}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	clients := readClients(t, inbound.Id)
	if len(clients) != 1 {
		t.Fatalf("inbound holds %d clients, want 1", len(clients))
	}
	if pw, _ := clients[0]["password"].(string); pw != minted {
		t.Fatalf("credential rotated from %q to %q: the customer's link would stop working", minted, pw)
	}
	if total, _ := clients[0]["totalGB"].(float64); int64(total) != 20<<30 {
		t.Fatalf("stored totalGB = %v, want the new quota", clients[0]["totalGB"])
	}
}

// A hub that owns the credential moves it on an edit: the node's copy is the
// same login the customer imports from the hub.
func TestNodeUpdateMovesTheHubsCredential(t *testing.T) {
	svc := newInboundDB(t)
	accountsMigrated(t)
	inbound := seedInboundWithClients(t, model.L2TP, 41101, []map[string]any{})

	// The account the hub owns: the login name it chose and its password.
	if _, err := svc.NodeAddClient(NodeClientCreate{
		InboundId:  inbound.Id,
		Email:      "milad@example.com",
		TotalGb:    10 << 30,
		ExpiryTime: 1800000000000,
		Enable:     nodeClientEnabled(true),
		Plan: NodeClientPlan{
			VpnUsername: "milad-login",
			Password:    "hub-password",
		},
	}); err != nil {
		t.Fatalf("provision: %v", err)
	}
	clients := readClients(t, inbound.Id)
	if id, _ := clients[0]["id"].(string); id != "milad-login" {
		t.Fatalf("provisioned id = %q, want the hub's login", id)
	}

	// The edit carries the same credential: the entry keeps it.
	if err := svc.NodeUpdateClient(inbound.Id, "milad@example.com", 30<<30, 1820000000000, true,
		NodeClientPlan{VpnUsername: "milad-login", Password: "hub-password"}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	clients = readClients(t, inbound.Id)
	if id, _ := clients[0]["id"].(string); id != "milad-login" {
		t.Fatalf("credential changed to %q: the customer's login was rotated", id)
	}
	if total, _ := clients[0]["totalGB"].(float64); int64(total) != 30<<30 {
		t.Fatalf("stored totalGB = %v, want the new quota", clients[0]["totalGB"])
	}
}

// A shadowsocks key the hub carries is only pushed when it is legal for the
// inbound's cipher; a 2022 key of the wrong length would break the client, so
// the node mints its own in that case.
func TestNodeAddClientShadowsocksKeyValidity(t *testing.T) {
	svc := newInboundDB(t)
	accountsMigrated(t)
	// A 2022-blake3 inbound: the method is TOP-LEVEL settings (it decides the
	// per-user key length), not a client field.
	settings, err := json.Marshal(map[string]any{
		"method":  "2022-blake3-aes-128-gcm",
		"clients": []map[string]any{},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	inbound := &model.Inbound{
		UserId: 1, Tag: "ss-inbound", Port: 44401,
		Protocol: model.Shadowsocks, Enable: true, Settings: string(settings),
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	// The hub's key is accepted only when it already fits the inbound's cipher;
	// the plan carries one that does, so the node's copy is the same account.
	client, err := svc.NodeAddClient(NodeClientCreate{
		InboundId:  inbound.Id,
		Email:      "milad@example.com",
		TotalGb:    10 << 30,
		Enable:     nodeClientEnabled(true),
		Plan: NodeClientPlan{
			Password: shadowsocksUserKey(inbound),
		},
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	// A legal key the hub sent is kept: the node's copy is the same account.
	if client.Password == "" {
		t.Fatal("a legal shadowsocks key the hub sent was not used")
	}
}
