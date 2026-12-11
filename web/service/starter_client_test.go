package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// The Add Inbound form used to persist an inbound with an empty client list: a
// port that listens and authenticates nobody, with no subscription link to hand
// out until the operator had also opened the client form. Presets seeded an
// account; the plain form did not. Every client-capable inbound now starts with
// one starter account.
func TestSeedStarterClientGivesANewInboundOneAccount(t *testing.T) {
	svc := newInboundDB(t)

	in := &model.Inbound{
		UserId: 1, Protocol: model.VLESS, Port: 48001,
		Settings: `{"clients":[],"decryption":"none"}`,
	}
	svc.SeedStarterClient(in)

	clients, ok := parseSettingsClients(in.Settings)
	if !ok {
		t.Fatalf("settings no longer parse: %s", in.Settings)
	}
	if len(clients) != 1 {
		t.Fatalf("seeded %d clients, want exactly one starter account", len(clients))
	}
	email, _ := clients[0]["email"].(string)
	if email != starterClientEmail {
		t.Errorf("starter email = %q, want %q: one recognizable account, not a per-inbound mint", email, starterClientEmail)
	}
	if id, _ := clients[0]["id"].(string); id == "" {
		t.Error("the starter has no uuid, so the inbound still authenticates nobody")
	}
	if sub, _ := clients[0]["subId"].(string); sub == "" {
		t.Error("the starter has no subId, so it has no subscription link to hand out")
	}
}

// A body that already names its clients is left exactly as it is: an import, a
// clone or an API caller must not gain a stranger.
func TestSeedStarterClientLeavesAClientListAlone(t *testing.T) {
	svc := newInboundDB(t)

	in := &model.Inbound{
		UserId: 1, Protocol: model.VLESS, Port: 48002,
		Settings: `{"clients":[{"email":"customer","id":"5b7c1a0e-0a55-4d33-9a9c-1c1f4a2f0000"}]}`,
	}
	before := in.Settings
	svc.SeedStarterClient(in)
	if in.Settings != before {
		t.Fatalf("settings were rewritten:\n before %s\n after  %s", before, in.Settings)
	}
}

// The starter is ONE account across inbounds, and an account carries one uuid.
// A second inbound must therefore render the credential that already exists,
// or the attach would rotate the uuid and every other membership would keep
// serving the old one.
func TestSeedStarterClientReusesTheExistingAccountsCredential(t *testing.T) {
	svc := newInboundDB(t)
	db := database.GetDB()

	account := &model.Account{
		Email:  starterClientEmail,
		SubID:  "starter-sub-id",
		UUID:   "aaaaaaaa-1111-2222-3333-444444444444",
		Enable: true,
	}
	if err := db.Create(account).Error; err != nil {
		t.Fatalf("create the starter account: %v", err)
	}

	in := &model.Inbound{
		UserId: 1, Protocol: model.VLESS, Port: 48003,
		Settings: `{"clients":[]}`,
	}
	svc.SeedStarterClient(in)

	clients, ok := parseSettingsClients(in.Settings)
	if !ok || len(clients) != 1 {
		t.Fatalf("settings = %s, want one seeded client", in.Settings)
	}
	if id, _ := clients[0]["id"].(string); id != account.UUID {
		t.Errorf("seeded uuid = %q, want the stored account's %q: a new one would rotate the credential on every other inbound", id, account.UUID)
	}
	if sub, _ := clients[0]["subId"].(string); sub != account.SubID {
		t.Errorf("seeded subId = %q, want the stored account's %q", sub, account.SubID)
	}
}
