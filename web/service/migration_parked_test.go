package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// verifyAccountsPass used to demand that EVERY account row has a membership. A
// parked account — one no inbound serves, which SaveAccountWithoutInbound
// creates on purpose — has none, so the pass aborted and rolled back on a live
// hub on every boot: "account Milad111 (id 91) has no membership". Every other
// customer on that panel then ran on the legacy client model for the life of the
// install.
//
// What these pin: the pass succeeds with a parked account present, and the
// parked row itself survives the pass untouched.
func TestMigrationAccountsPassKeepsAParkedAccount(t *testing.T) {
	// The same bootstrap migrationaccounts_test.go uses: VPNUI_DB_FOLDER points
	// config.GetDBPath at the test database, so the pre-flight backup has a real
	// file to copy instead of silently skipping the whole pass.
	svc := newAccountsDB(t)
	db := database.GetDB()

	// One inbound with one client, which the pass migrates into an account plus
	// a membership.
	inbound := seedInboundWithClients(t, model.VLESS, 47300, []map[string]any{
		testClient("served@example.com"),
	})

	// And one account nothing serves: the operator took it off every inbound, or
	// the node path created it with no inbound at all.
	parked := &model.Account{Email: "parked@example.com", Enable: true}
	if err := db.Create(parked).Error; err != nil {
		t.Fatalf("create parked account: %v", err)
	}

	svc.MigrationAccounts()
	if !svc.AccountsMigrated() {
		t.Fatal("the pass did not complete with a parked account present; the panel stays on the legacy model")
	}

	var served model.Account
	if err := db.Where("LOWER(TRIM(email)) = ?", "served@example.com").First(&served).Error; err != nil {
		t.Fatalf("the served account was not created: %v", err)
	}
	var memberships int64
	if err := db.Model(&model.AccountInbound{}).Where("account_id = ? AND inbound_id = ?", served.Id, inbound.Id).Count(&memberships).Error; err != nil {
		t.Fatalf("count memberships: %v", err)
	}
	if memberships != 1 {
		t.Errorf("memberships = %d, want 1 for the served account", memberships)
	}

	var stillThere model.Account
	if err := db.Where("LOWER(TRIM(email)) = ?", "parked@example.com").First(&stillThere).Error; err != nil {
		t.Fatalf("the parked account did not survive the pass: %v", err)
	}
}