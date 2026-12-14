package service

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// The account that lives on a NODE and on nothing here is written through
// /panel/api/inbounds/saveAccount, and it is the account a reseller creates when
// they sell a config on a remote node. That write used to be FREE: the balance
// was never touched, so the reseller could sell node-hosted configs of any size
// and the panel carried the traffic.
//
// These tests pin the money rules on that route: the balance is reserved before
// the write, rolled back when the write fails, and a house-owned account is
// never a reseller's to edit.

// upsertFixture is a reseller with a real balance and no local inbound — the
// shape every test below wants.
type upsertFixture struct {
	rs       *ResellerService
	reseller *model.User
	other    *model.User
}

func newUpsertFixture(t *testing.T, allowance int64) *upsertFixture {
	t.Helper()
	newInboundDB(t)
	db := database.GetDB()

	reseller := &model.User{Username: "upsert-reseller", Password: "x", Enable: true, IsReseller: true}
	other := &model.User{Username: "upsert-other", Password: "x", Enable: true, IsReseller: true}
	for _, u := range []*model.User{reseller, other} {
		if err := db.Create(u).Error; err != nil {
			t.Fatalf("create user %s: %v", u.Username, err)
		}
	}
	if err := db.Create(&model.ResellerProfile{UserId: reseller.Id, AllowanceBytes: allowance}).Error; err != nil {
		t.Fatalf("create reseller profile: %v", err)
	}
	return &upsertFixture{rs: &ResellerService{}, reseller: reseller, other: other}
}

// posted is the body /panel/api/inbounds/saveAccount receives: one client entry
// and nothing else. totalGB is a BYTE count (model.Client.TotalGB is a byte
// count despite its name).
func postedUpsert(email string, totalBytes int64) *model.Inbound {
	entry := map[string]any{
		"email":   email,
		"enable":  true,
		"totalGB": totalBytes,
		"subId":   "sub-" + email,
	}
	settings, err := json.Marshal(map[string]any{"clients": []any{entry}})
	if err != nil {
		panic(err)
	}
	return &model.Inbound{Settings: string(settings)}
}

func upsertSpent(t *testing.T, userId int) int64 {
	t.Helper()
	p, err := (&ResellerService{}).ProfileFor(userId)
	if err != nil {
		t.Fatalf("read profile: %v", err)
	}
	return p.SpentBytes
}

func upsertLedger(t *testing.T, email string) *model.ResellerClient {
	t.Helper()
	row := &model.ResellerClient{}
	err := database.GetDB().Where("email = ?", email).First(row).Error
	if err != nil {
		t.Fatalf("read ledger row for %q: %v", email, err)
	}
	return row
}

// A create reserves the balance and records the ownership row, so the reseller's
// own Clients list can show an account that is on no local inbound at all.
func TestPrepareAccountUpsertReservesTheBalanceOnCreate(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	data := postedUpsert("node-only@example.com", 4*oneGB)

	ticket, err := f.rs.PrepareAccountUpsert(f.reseller, data)
	if err != nil {
		t.Fatalf("PrepareAccountUpsert: %v", err)
	}
	if !ticket.Active {
		t.Fatal("a reseller's create produced an inactive ticket: nothing was reserved")
	}
	if got := upsertSpent(t, f.reseller.Id); got != 4*oneGB {
		t.Errorf("spent = %d, want %d", got, 4*oneGB)
	}
	row := upsertLedger(t, "node-only@example.com")
	if row.UserId != f.reseller.Id {
		t.Errorf("ledger row belongs to user %d, want %d", row.UserId, f.reseller.Id)
	}
	if row.ChargedBytes != 4*oneGB {
		t.Errorf("charged = %d, want %d", row.ChargedBytes, 4*oneGB)
	}
}

// The reservation is undone when the write that paid for it fails. A crash
// between the two must not cost the reseller balance.
func TestPrepareAccountUpsertRollbackReturnsTheBalance(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	data := postedUpsert("node-only@example.com", 4*oneGB)

	ticket, err := f.rs.PrepareAccountUpsert(f.reseller, data)
	if err != nil {
		t.Fatalf("PrepareAccountUpsert: %v", err)
	}
	if err := f.rs.Rollback(ticket); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := upsertSpent(t, f.reseller.Id); got != 0 {
		t.Errorf("spent after rollback = %d, want 0", got)
	}
	var n int64
	if err := database.GetDB().Model(&model.ResellerClient{}).
		Where("email = ?", "node-only@example.com").Count(&n).Error; err != nil {
		t.Fatalf("count ledger rows: %v", err)
	}
	if n != 0 {
		t.Errorf("the ledger row survived the rollback: %d rows", n)
	}
}

// The full remaining volume is sellable: a reseller whose balance is exactly
// the account's quota must be able to create it.
func TestPrepareAccountUpsertAcceptsTheFullRemainingVolume(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	data := postedUpsert("exactly-the-rest@example.com", 10*oneGB)

	if _, err := f.rs.PrepareAccountUpsert(f.reseller, data); err != nil {
		t.Fatalf("creating an account worth the whole remaining balance was refused: %v", err)
	}
	if got := upsertSpent(t, f.reseller.Id); got != 10*oneGB {
		t.Errorf("spent = %d, want %d", got, 10*oneGB)
	}
}

// One byte over the balance is refused, and the refusal leaves no ledger row
// behind.
func TestPrepareAccountUpsertRefusesMoreThanTheBalance(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	data := postedUpsert("too-much@example.com", 10*oneGB+1)

	_, err := f.rs.PrepareAccountUpsert(f.reseller, data)
	if !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("error = %v, want ErrInsufficientBalance", err)
	}
	var n int64
	if err := database.GetDB().Model(&model.ResellerClient{}).
		Where("email = ?", "too-much@example.com").Count(&n).Error; err != nil {
		t.Fatalf("count ledger rows: %v", err)
	}
	if n != 0 {
		t.Errorf("a refused create left %d ledger rows behind", n)
	}
}

// A reseller may not write an account the HOUSE owns. The route has no inbound
// to point the grant check at, so this is the only thing standing between one
// reseller and another's customers.
func TestPrepareAccountUpsertRefusesAnAccountTheHouseOwns(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	db := database.GetDB()
	if err := db.Create(&model.Account{Email: "admins-account@example.com"}).Error; err != nil {
		t.Fatalf("create the house account: %v", err)
	}

	data := postedUpsert("admins-account@example.com", oneGB)
	_, err := f.rs.PrepareAccountUpsert(f.reseller, data)
	if !errors.Is(err, ErrClientNotOwned) {
		t.Fatalf("error = %v, want ErrClientNotOwned", err)
	}
}

// Raising the quota of an account the reseller already owns costs the
// difference, and only the difference.
func TestPrepareAccountUpsertPricesATopUp(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	db := database.GetDB()
	if err := db.Create(&model.Account{Email: "owned@example.com"}).Error; err != nil {
		t.Fatalf("create the account: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: "owned@example.com", Total: 2 * oneGB}).Error; err != nil {
		t.Fatalf("create the traffic row: %v", err)
	}
	if err := db.Create(&model.ResellerClient{
		Email: "owned@example.com", UserId: f.reseller.Id, ChargedBytes: 2 * oneGB,
	}).Error; err != nil {
		t.Fatalf("create the ledger row: %v", err)
	}
	// The profile is the reseller's running total: the 2 GB this account already
	// holds is part of what they have spent, so the headroom is 8 GB and not 10.
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", f.reseller.Id).
		Update("spent_bytes", 2*oneGB).Error; err != nil {
		t.Fatalf("seed the spent counter: %v", err)
	}

	data := postedUpsert("owned@example.com", 5*oneGB)
	if _, err := f.rs.PrepareAccountUpsert(f.reseller, data); err != nil {
		t.Fatalf("PrepareAccountUpsert: %v", err)
	}
	if got := upsertSpent(t, f.reseller.Id); got != 5*oneGB {
		t.Errorf("spent = %d, want %d (the whole new quota)", got, 5*oneGB)
	}
	if got := upsertLedger(t, "owned@example.com").ChargedBytes; got != 5*oneGB {
		t.Errorf("charged = %d, want %d", got, 5*oneGB)
	}
}

// A deduct hands back only what the customer has NOT used. The bytes that
// moved are gone, and the reseller cannot claw them back.
func TestPrepareAccountUpsertRefundsOnlyTheUnusedPart(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	db := database.GetDB()
	if err := db.Create(&model.Account{Email: "used@example.com"}).Error; err != nil {
		t.Fatalf("create the account: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{
		Email: "used@example.com", Total: 5 * oneGB, Up: oneGB, Down: 2 * oneGB, AllTime: 3 * oneGB,
	}).Error; err != nil {
		t.Fatalf("create the traffic row: %v", err)
	}
	if err := db.Create(&model.ResellerClient{
		Email: "used@example.com", UserId: f.reseller.Id, ChargedBytes: 5 * oneGB,
	}).Error; err != nil {
		t.Fatalf("create the ledger row: %v", err)
	}
	// The reseller has already been charged the 5 GB, so the profile must start
	// from there.
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", f.reseller.Id).
		Update("spent_bytes", 5*oneGB).Error; err != nil {
		t.Fatalf("seed the spent counter: %v", err)
	}

	data := postedUpsert("used@example.com", 2*oneGB)
	if _, err := f.rs.PrepareAccountUpsert(f.reseller, data); err != nil {
		t.Fatalf("PrepareAccountUpsert: %v", err)
	}
	// 3 GB was consumed, so only 2 GB of the 5 GB charge comes back: 5 - 3 = 2.
	if got := upsertSpent(t, f.reseller.Id); got != 3*oneGB {
		t.Errorf("spent = %d, want %d (the consumed bytes stay spent)", got, 3*oneGB)
	}
	if got := upsertLedger(t, "used@example.com").ChargedBytes; got != 3*oneGB {
		t.Errorf("charged = %d, want %d (never below what was consumed)", got, 3*oneGB)
	}
}

// An unlimited account out of a limited balance is the whole feature bypassed,
// and this route must refuse it exactly like the inbound-addressed one does.
func TestPrepareAccountUpsertRefusesAnUnlimitedAccount(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	data := postedUpsert("unlimited@example.com", 0)

	_, err := f.rs.PrepareAccountUpsert(f.reseller, data)
	if !errors.Is(err, ErrUnlimitedAccount) {
		t.Fatalf("error = %v, want ErrUnlimitedAccount", err)
	}
}

// An admin has no balance, so the same write must cost them nothing and leave
// no ledger row behind.
func TestPrepareAccountUpsertIsFreeForAnAdmin(t *testing.T) {
	f := newUpsertFixture(t, 10*oneGB)
	admin := &model.User{Username: "upsert-admin", Password: "x", Enable: true}
	if err := database.GetDB().Create(admin).Error; err != nil {
		t.Fatalf("create admin: %v", err)
	}

	data := postedUpsert("admins-node-account@example.com", 100*oneGB)
	ticket, err := f.rs.PrepareAccountUpsert(admin, data)
	if err != nil {
		t.Fatalf("PrepareAccountUpsert for an admin: %v", err)
	}
	if ticket.Active {
		t.Error("an admin's write reserved a balance")
	}
}
