package database

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// writeLegacySanaeiDB writes a database with the shape of an OLDER panel's
// file (the Sanaei 3x-ui backup an operator imports): the shared tables
// exist with rows in them, but WITHOUT the columns UniQue added since —
// including UniQue's own `nodes` columns (base_url, token) on a `nodes`
// table that stores a node's address/api_token instead. This is the exact
// shape that used to kill the import in AutoMigrate.
func writeLegacySanaeiDB(t *testing.T, path string) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(path+"?_busy_timeout=2000"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	defer sqlDB.Close()
	ddls := []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT UNIQUE, password TEXT, enable NUMERIC DEFAULT 1)`,
		`CREATE TABLE inbounds (
			id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER,
			up INTEGER, down INTEGER, total INTEGER, all_time INTEGER DEFAULT 0,
			remark TEXT, enable NUMERIC DEFAULT 1, expiry_time INTEGER DEFAULT 0,
			traffic_reset TEXT DEFAULT 'never', last_traffic_reset_time INTEGER DEFAULT 0,
			listen TEXT, port INTEGER, protocol TEXT,
			settings TEXT, stream_settings TEXT, tag TEXT UNIQUE, sniffing TEXT)`,
		`CREATE TABLE settings (id INTEGER PRIMARY KEY AUTOINCREMENT, key TEXT UNIQUE, value TEXT)`,
		`CREATE TABLE client_traffics (
			id INTEGER PRIMARY KEY AUTOINCREMENT, inbound_id INTEGER,
			enable NUMERIC DEFAULT 1, email TEXT UNIQUE,
			up INTEGER, down INTEGER, all_time INTEGER,
			expiry_time INTEGER, total INTEGER, reset INTEGER DEFAULT 0,
			last_online INTEGER DEFAULT 0)`,
		`CREATE TABLE inbound_client_ips (id INTEGER PRIMARY KEY AUTOINCREMENT, client_email TEXT UNIQUE, ips TEXT)`,
		`CREATE TABLE outbound_traffics (id INTEGER PRIMARY KEY AUTOINCREMENT, tag TEXT UNIQUE, up INTEGER, down INTEGER, total INTEGER)`,
		`CREATE TABLE history_of_seeders (id INTEGER PRIMARY KEY AUTOINCREMENT, seeder_name TEXT)`,
		// Upstream's node shape: address + api_token, no base_url/token.
		`CREATE TABLE nodes (
			id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, remark TEXT,
			address TEXT, port INTEGER, api_token TEXT,
			enable NUMERIC DEFAULT 1, status TEXT DEFAULT 'unknown',
			last_heartbeat INTEGER)`,
		`INSERT INTO users (username, password) VALUES ('admin', 'hash')`,
		`INSERT INTO inbounds (user_id, up, down, total, remark, enable, port, protocol, settings, stream_settings, tag)
			VALUES (1, 0, 0, 0, 'legacy-vless', 1, 443, 'vless', '{"clients":[]}', '{}', 'inbound-443')`,
		`INSERT INTO settings (key, value) VALUES ('webPort', '2096')`,
		`INSERT INTO client_traffics (inbound_id, email, up, down, all_time)
			VALUES (1, 'legacy@example.com', 100, 200, 300)`,
		`INSERT INTO inbound_client_ips (client_email, ips) VALUES ('legacy@example.com', '["1.2.3.4"]')`,
		`INSERT INTO nodes (name, address, port, api_token) VALUES ('de-fra-1', 'node1.example.com', 2053, 'abc123')`,
	}
	for _, stmt := range ddls {
		if _, err := sqlDB.Exec(stmt); err != nil {
			t.Fatalf("legacy schema %q: %v", stmt, err)
		}
	}
}

func columnNames(t *testing.T, table string) map[string]bool {
	t.Helper()
	cols, err := db.Migrator().ColumnTypes(table)
	if err != nil {
		t.Fatalf("columns of %s: %v", table, err)
	}
	out := make(map[string]bool, len(cols))
	for _, c := range cols {
		out[c.Name()] = true
	}
	return out
}

// A Sanaei-shaped backup imports: InitDB migrates it (adding UniQue's
// columns to populated tables), the panel's data survives, and a second
// InitDB is a no-op. Before the NOT NULL defaults + additive fallback,
// this died at nodes.token with "Cannot add a NOT NULL column with default
// value NULL".
func TestInitDBMigratesLegacySanaeiSchema(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SQLite migration tests require Linux with CGO-backed sqlite3")
	}
	path := filepath.Join(t.TempDir(), "vpn-ui.db")
	writeLegacySanaeiDB(t, path)

	// DIAGNOSTIC (temporary): replay InitDB step by step and record the
	// migrated node row after each step. The values name/address die
	// somewhere in bring-up while port/api_token survive; this trace names
	// the step. Remove once the root cause is fixed.
	trace := ""
	lastName := "\x00unset"
	readNode := func(stage string) {
		var nm, ad sql.NullString
		var pt sql.NullInt64
		if err := db.Raw("SELECT name, address, port FROM nodes WHERE id = 1").Row().Scan(&nm, &ad, &pt); err != nil {
			trace += fmt.Sprintf("[%s] READ-ERR %v; ", stage, err)
			return
		}
		// Only transitions are recorded: the trace stays short enough to
		// survive CI annotation truncation, and the transition IS the bug.
		if nm.String != lastName || !nm.Valid {
			trace += fmt.Sprintf("[%s] name=%q(valid=%v) addr=%q port=%d; ", stage, nm.String, nm.Valid, ad.String, pt.Int64)
			lastName = nm.String
		}
	}
	// What the fixture file actually holds before any migration.
	{
		pre, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatalf("pre-read open: %v", err)
		}
		var nm, ad sql.NullString
		if err := pre.Raw("SELECT name, address FROM nodes WHERE id = 1").Row().Scan(&nm, &ad); err != nil {
			t.Fatalf("pre-read fixture: %v", err)
		}
		trace += fmt.Sprintf("[fixture] name=%q addr=%q; ", nm.String, ad.String)
		if sqlDB, derr := pre.DB(); derr == nil {
			_ = sqlDB.Close()
		}
	}

	opened, err := gorm.Open(sqlite.Open(path+sqliteDSNParams), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open: %v\nTRACE: %s", err, trace)
	}
	db = opened
	defer CloseDB()
	readNode("open")
	trace += fmt.Sprintf("HasTable(node)=%v; ", db.Migrator().HasTable(&model.Node{}))
	snap := snapshotTunnelRows()
	readNode("snapshot")
	// Bisect initModels: migrate one model at a time and watch the row.
	for _, m := range allModels() {
		trace += fmt.Sprintf("HasTable(%T)=%v; ", m, db.Migrator().HasTable(m))
		if err := migrateModel(m); err != nil {
			t.Fatalf("migrateModel %T: %v\nTRACE: %s", m, err, trace)
		}
		readNode(fmt.Sprintf("after %T", m))
	}
	readNode("initModels-end")
	if cols, cerr := db.Migrator().ColumnTypes("nodes"); cerr == nil {
		names := ""
		for _, c := range cols {
			names += c.Name() + ","
		}
		trace += fmt.Sprintf("ColumnTypes(nodes)=%s; ", names)
	} else {
		trace += fmt.Sprintf("ColumnTypes ERR %v; ", cerr)
	}
	restoreTunnelRowsIfLost(snap)
	readNode("restore")
	migrateProtocolSlugs()
	readNode("slugs")
	if err := initUser(); err != nil {
		t.Fatalf("initUser: %v\nTRACE: %s", err, trace)
	}
	readNode("initUser")
	migrateSuperAdmin()
	readNode("superAdmin")
	migrateGlobalTwoFactor()
	readNode("twoFactor")
	migrateInboundOwners()
	readNode("owners")
	migrateInboundAccess()
	readNode("access")
	if err := runSeeders(false); err != nil {
		t.Fatalf("runSeeders: %v\nTRACE: %s", err, trace)
	}
	readNode("seeders")

	var ddl string
	_ = db.Raw("SELECT sql FROM sqlite_master WHERE type='table' AND name='nodes'").Row().Scan(&ddl)
	{
		var nm sql.NullString
		_ = db.Raw("SELECT name FROM nodes WHERE id = 1").Row().Scan(&nm)
		if !nm.Valid || nm.String != "de-fra-1" {
			t.Fatalf("node name lost during bring-up\nTRACE: %s\nDDL: %s", trace, ddl)
		}
	}

	var remark sql.NullString
	if err := db.Raw("SELECT remark FROM inbounds WHERE id = 1").Row().Scan(&remark); err != nil {
		t.Fatalf("read migrated inbound: %v", err)
	}
	if !remark.Valid || remark.String != "legacy-vless" {
		// Dump the whole row: if a migration ever loses values again, CI
		// should say exactly which columns went NULL, not just "remark".
		dump := "inbounds row 1 after migration:"
		if rows, rerr := db.Raw("SELECT * FROM inbounds WHERE id = 1").Rows(); rerr == nil {
			defer rows.Close()
			if cols, cerr := rows.Columns(); cerr == nil && rows.Next() {
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if serr := rows.Scan(ptrs...); serr == nil {
					for i, c := range cols {
						dump += fmt.Sprintf(" %s=%v", c, vals[i])
					}
				}
			}
		}
		t.Fatalf("inbound remark = %q (valid=%v), want the imported row preserved\n%s", remark.String, remark.Valid, dump)
	}
	var email string
	var up int64
	if err := db.Raw("SELECT email, up FROM client_traffics WHERE id = 1").Row().Scan(&email, &up); err != nil {
		t.Fatalf("read migrated client_traffics: %v", err)
	}
	if email != "legacy@example.com" || up != 100 {
		t.Fatalf("client_traffics = (%q, %d), want the imported row preserved", email, up)
	}

	inboundCols := columnNames(t, "inbounds")
	for _, want := range []string{"sort_order", "speed_limit_enable", "ip_limit", "traffic_multiplier"} {
		if !inboundCols[want] {
			t.Errorf("inbounds.%s was not added by the migration", want)
		}
	}
	nodeCols := columnNames(t, "nodes")
	for _, want := range []string{"base_url", "token"} {
		if !nodeCols[want] {
			t.Errorf("nodes.%s was not added by the migration (the NOT NULL regression)", want)
		}
	}
	// What did the helper actually write? Reading the raw file before
	// InitDB here would be ideal, but InitDB has already run by now; the
	// dump below at least names every column that came back NULL.
	var nodeName sql.NullString
	if err := db.Raw("SELECT name FROM nodes WHERE id = 1").Row().Scan(&nodeName); err != nil {
		t.Fatalf("read migrated node: %v", err)
	}
	if !nodeName.Valid || nodeName.String != "de-fra-1" {
		dump := "nodes row 1 after migration:"
		if rows, rerr := db.Raw("SELECT * FROM nodes WHERE id = 1").Rows(); rerr == nil {
			defer rows.Close()
			if cols, cerr := rows.Columns(); cerr == nil && rows.Next() {
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if serr := rows.Scan(ptrs...); serr == nil {
					for i, c := range cols {
						dump += fmt.Sprintf(" %s=%v", c, vals[i])
					}
				}
			}
		}
		t.Fatalf("node name = %q (valid=%v), want the imported row preserved\n%s", nodeName.String, nodeName.Valid, dump)
	}

	// Idempotent: a second InitDB over the migrated file also succeeds.
	if err := InitDB(path); err != nil {
		t.Fatalf("second InitDB on the migrated database: %v", err)
	}
}

// A failed InitDB must not leave the global handle pointing at the file it
// just failed on. The import path swaps files under that handle; keeping
// it meant the panel read the imported database by inode while the path
// held the restored fallback, and the failed attempt's WAL then corrupted
// the fallback at the next boot ("database disk image is malformed").
func TestInitDBFailureLeavesNoHandle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SQLite migration tests require Linux with CGO-backed sqlite3")
	}
	// A directory where the database file should be: every open/query
	// fails, deterministically, on any host.
	path := filepath.Join(t.TempDir(), "vpn-ui.db")
	if err := mkdirAll(t, path); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(path); err == nil {
		t.Fatal("InitDB on a directory path succeeded; want a failure")
	}
	if db != nil {
		t.Fatal("global handle survived a failed InitDB (want nil until the next successful open)")
	}
	// And recovery is immediate: a good path opens cleanly afterwards.
	good := filepath.Join(t.TempDir(), "good.db")
	if err := InitDB(good); err != nil {
		t.Fatalf("InitDB after a failure: %v", err)
	}
	defer CloseDB()
	if db == nil {
		t.Fatal("global handle nil after a successful InitDB following a failure")
	}
}

func mkdirAll(t *testing.T, path string) error {
	t.Helper()
	return os.MkdirAll(path, 0o755)
}
