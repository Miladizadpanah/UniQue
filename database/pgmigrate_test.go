package database

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// seedPanelRows puts representative rows into the tables a SQLite ->
// PostgreSQL migration must not lose, including the shapes most likely to
// differ between engines: boolean defaults, a text JSON blob, an int64
// timestamp, and the one model with real time.Time columns. Returns the
// seeded admin's id.
func seedPanelRows(t *testing.T, gdb *gorm.DB) int {
	t.Helper()
	admin := &model.User{Username: "operator", Password: "hash", IsSuperAdmin: true, Enable: true}
	if err := gdb.Create(admin).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	ib := &model.Inbound{
		UserId:         admin.Id,
		Port:           12001,
		Protocol:       "vless",
		Remark:         "migration probe",
		Enable:         true,
		StreamSettings: `{"network":"tcp","security":"none"}`,
		Tag:            "inbound-12001",
	}
	if err := gdb.Create(ib).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	if err := gdb.Create(&model.Setting{Key: "probe", Value: "works"}).Error; err != nil {
		t.Fatalf("seed setting: %v", err)
	}
	tpl := &model.ClientTemplate{
		Name:           "probe-tpl",
		UsernamePrefix: "u_",
		CreatedAt:      time.Unix(1700000001, 0).UTC(),
		UpdatedAt:      time.Unix(1700000002, 0).UTC(),
	}
	if err := gdb.Create(tpl).Error; err != nil {
		t.Fatalf("seed client template: %v", err)
	}
	return admin.Id
}

func assertProbeRows(t *testing.T, gdb *gorm.DB) {
	t.Helper()
	var u model.User
	if err := gdb.Where("username = ?", "operator").First(&u).Error; err != nil {
		t.Fatalf("operator row missing after copy: %v", err)
	}
	if !u.IsSuperAdmin || !u.Enable {
		t.Fatalf("operator booleans did not survive the copy: super=%v enable=%v", u.IsSuperAdmin, u.Enable)
	}
	var s model.Setting
	if err := gdb.Where("key = ?", "probe").First(&s).Error; err != nil {
		t.Fatalf("setting row missing after copy: %v", err)
	}
	if s.Value != "works" {
		t.Fatalf("setting value = %q, want works", s.Value)
	}
	var tpl model.ClientTemplate
	if err := gdb.Where("name = ?", "probe-tpl").First(&tpl).Error; err != nil {
		t.Fatalf("client template missing after copy: %v", err)
	}
	if tpl.CreatedAt.IsZero() {
		t.Fatal("client template CreatedAt is zero after copy")
	}
	var ib model.Inbound
	if err := gdb.Where("port = ?", 12001).First(&ib).Error; err != nil {
		t.Fatalf("inbound missing after copy: %v", err)
	}
	if ib.StreamSettings == "" {
		t.Fatal("inbound stream settings empty after copy")
	}
}

// TestCopyAllTablesBetweenSQLiteDatabases exercises the migration copy with
// the same code path PostgreSQL uses, but SQLite on both sides so it can run
// in CI without a server: schema creation on the destination, row copy,
// count verification, value fidelity.
func TestCopyAllTablesBetweenSQLiteDatabases(t *testing.T) {
	dirA := t.TempDir()
	pathA := filepath.Join(dirA, "vpn-ui.db")
	if err := InitDB(pathA); err != nil {
		t.Fatal(err)
	}
	seedPanelRows(t, db)

	dstPath := filepath.Join(t.TempDir(), "dst.db")
	dst, err := gorm.Open(sqlite.Open(dstPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := initModelsOn(dst); err != nil {
		t.Fatalf("create destination schema: %v", err)
	}
	if err := copyAllTables(db, dst); err != nil {
		t.Fatalf("copyAllTables: %v", err)
	}
	if err := verifyTableCounts(db, dst); err != nil {
		t.Fatalf("verifyTableCounts: %v", err)
	}
	assertProbeRows(t, dst)
}

// TestExportSQLiteSnapshotRoundTrip: the backup primitive used by GetDb,
// the panel updater, deploy.sh (db-export) and the telegram bot must produce
// a .db that reopens through InitDB with the data intact — on the SQLite
// engine that is checkpoint + file copy.
func TestExportSQLiteSnapshotRoundTrip(t *testing.T) {
	dirA := t.TempDir()
	pathA := filepath.Join(dirA, "vpn-ui.db")
	if err := InitDB(pathA); err != nil {
		t.Fatal(err)
	}
	seedPanelRows(t, db)

	snap := filepath.Join(dirA, "snap.db")
	if err := ExportSQLiteSnapshot(snap); err != nil {
		t.Fatalf("ExportSQLiteSnapshot: %v", err)
	}
	if err := ValidateSQLiteDB(snap); err != nil {
		t.Fatalf("snapshot is not a valid database: %v", err)
	}
	if err := CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(snap); err != nil {
		t.Fatalf("reopen snapshot: %v", err)
	}
	if IsPostgresMode() {
		t.Fatal("a test binary must never switch to PostgreSQL")
	}
	assertProbeRows(t, db)
}

// TestCopySQLiteToPostgresIfAvailable is the real migration proof. It is
// gated on VPNUI_TEST_PG_DSN because CI has no PostgreSQL service; run it
// manually against any throwaway server:
//
//	VPNUI_TEST_PG_DSN='host=/tmp/pgsock user=postgres dbname=paneltest sslmode=disable' \
//	  go test ./database/ -run TestCopySQLiteToPostgresIfAvailable -v
func TestCopySQLiteToPostgresIfAvailable(t *testing.T) {
	dsn := os.Getenv("VPNUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("VPNUI_TEST_PG_DSN not set; skipping the live PostgreSQL migration test")
	}
	dirA := t.TempDir()
	pathA := filepath.Join(dirA, "vpn-ui.db")
	if err := InitDB(pathA); err != nil {
		t.Fatal(err)
	}
	adminID := seedPanelRows(t, db)

	dst, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := wipePostgresSchema(dst); err != nil {
		t.Fatalf("wipe: %v", err)
	}
	if err := initModelsOn(dst); err != nil {
		t.Fatalf("create PostgreSQL schema: %v", err)
	}
	if err := copyAllTables(db, dst); err != nil {
		t.Fatalf("copyAllTables to PostgreSQL: %v", err)
	}
	if err := verifyTableCounts(db, dst); err != nil {
		t.Fatalf("verifyTableCounts: %v", err)
	}
	assertProbeRows(t, dst)

	if err := resetPostgresSequences(dst); err != nil {
		t.Fatalf("resetPostgresSequences: %v", err)
	}
	nu := &model.User{Username: "after-migration", Password: "x", Enable: true}
	if err := dst.Create(nu).Error; err != nil {
		t.Fatalf("insert after migration (sequence collision?): %v", err)
	}
	if nu.Id <= adminID {
		t.Fatalf("new user id = %d, want > %d (sequence not advanced)", nu.Id, adminID)
	}
}
