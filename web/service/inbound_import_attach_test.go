package service

import (
	"net"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// An exported-then-imported inbound carries its customers, and the importing
// panel already serves them on another inbound. The import used to be refused
// outright — "Duplicate email ... already used by another client, on inbound
// TCP-Vless" — which left the operator with no way to bring the inbound back at
// all. It now creates the inbound and gives each of those accounts this inbound
// as a second membership, which is the state the accounts layer already models.
func TestAddInboundAttachesAnExistingAccountInsteadOfRefusing(t *testing.T) {
	svc := newInboundDB(t)
	db := database.GetDB()

	// The account this panel already has, served on one inbound.
	existing := &model.Inbound{
		UserId: 1, Tag: "inbound-19688", Port: 19688, Remark: "TCP-Vless",
		Protocol: model.VLESS, Enable: true,
		Settings:       `{"clients":[{"id":"aaaaaaaa-1111-2222-3333-444444444444","email":"Dayana","enable":true,"totalGB":10737418240}]}`,
		StreamSettings: `{"network":"tcp","security":"reality"}`,
	}
	if err := db.Create(existing).Error; err != nil {
		t.Fatalf("create the existing inbound: %v", err)
	}
	account := &model.Account{Email: "Dayana", Enable: true, TotalGB: 10737418240}
	if err := db.Create(account).Error; err != nil {
		t.Fatalf("create the account: %v", err)
	}
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: existing.Id}).Error; err != nil {
		t.Fatalf("create the membership: %v", err)
	}

	// The import: the same customer, on a different port, from another panel.
	// The import carries the same customer on a different port. The port is
	// ephemeral because the save binds it and the panel's own xray can hold
	// any fixed number.
	port := freePortForTest(t)
	inbound := &model.Inbound{
		UserId: 1, Port: port, Remark: "WS-Vless",
		Protocol: model.VLESS, Enable: true,
		Settings:       `{"clients":[{"id":"bbbbbbbb-1111-2222-3333-444444444444","email":"Dayana","enable":true,"totalGB":10737418240}]}`,
		StreamSettings: `{"network":"ws","security":"reality"}`,
	}
	saved, _, err := svc.AddInbound(inbound)
	if err != nil {
		t.Fatalf("the import was refused for an email that already has an account: %v", err)
	}
	if saved.Port != port {
		t.Fatalf("saved port = %d, want the requested %d", saved.Port, port)
	}

	// Two memberships now: the original and the one the import added.
	var memberships []model.AccountInbound
	if err := db.Where("account_id = ?", account.Id).Find(&memberships).Error; err != nil {
		t.Fatalf("read memberships: %v", err)
	}
	if len(memberships) != 2 {
		t.Fatalf("memberships = %d, want 2 (the original plus the imported inbound)", len(memberships))
	}
	found := false
	for _, m := range memberships {
		if m.InboundId == saved.Id {
			found = true
		}
	}
	if !found {
		t.Error("the imported inbound is not one of the account's memberships")
	}
}

// A genuinely DIFFERENT account with the same email is still refused: two
// customers cannot share one address, and the attach path must not paper over
// that. Here the email has no account at all, so the check fires as before.
func TestAddInboundStillRefusesAnEmailThatNamesNoAccount(t *testing.T) {
	svc := newInboundDB(t)
	db := database.GetDB()

	first := &model.Inbound{
		UserId: 1, Tag: "inbound-19688", Port: 19688, Remark: "TCP-Vless",
		Protocol: model.VLESS, Enable: true,
		Settings:       `{"clients":[{"id":"aaaaaaaa-1111-2222-3333-444444444444","email":"Dayana","enable":true}]}`,
		StreamSettings: `{"network":"tcp","security":"reality"}`,
	}
	if err := db.Create(first).Error; err != nil {
		t.Fatalf("create the existing inbound: %v", err)
	}

	// A second inbound re-using that email, with no accounts layer in play.
	inbound := &model.Inbound{
		UserId: 1, Port: 21112, Remark: "WS-Vless",
		Protocol: model.VLESS, Enable: true,
		Settings:       `{"clients":[{"id":"cccccccc-1111-2222-3333-444444444444","email":"Dayana","enable":true}]}`,
		StreamSettings: `{"network":"ws","security":"reality"}`,
	}
	if _, _, err := svc.AddInbound(inbound); err == nil {
		t.Fatal("two different entries sharing one email were accepted")
	}
}

// freePortForTest asks the kernel for an unbound TCP port and closes it again.
// The window is a test-only race on a port nobody else is configured to use.
func freePortForTest(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate a free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}
