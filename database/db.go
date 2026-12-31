// Package database provides database initialization, migration, and management utilities
// for the vpn-ui panel using GORM — PostgreSQL is the engine (see
// postgres.go), with SQLite retained as the migration source, the backup
// format, and the fallback on hosts without a bundled server.
package database

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/crypto"
	"github.com/mhsanaei/3x-ui/v2/util/secure"
	"github.com/mhsanaei/3x-ui/v2/xray"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

var db *gorm.DB

// IsTestBinary reports whether this process is a Go test binary.
//
// It exists because of a real accident: `go test ./...` run on a production
// host walked the legacy-database discovery list, found the LIVE panel
// database in /opt/vpn-ui, and MOVED it to the test's temporary folder. The
// panel then started on an empty database and lost every inbound, account and
// setting until an operator restored a backup.
//
// InitDB therefore refuses to adopt or move a legacy database when it runs
// inside a test binary. A test must never touch a file outside its own
// TempDir, and the discovery list contains real install paths.
func IsTestBinary() bool {
	return flag.Lookup("test.v") != nil
}

const (
	defaultUsername = "admin"
	defaultPassword = "admin"
)

// allModels is every table the panel owns, in migration order. Kept as one
// list so tests can assert schema invariants (e.g. every NOT NULL column
// carries a default — see modernizeLegacyColumns) over exactly the set the
// migrator runs.
func allModels() []any {
	return []any{
		&model.User{},
		&model.Inbound{},
		&model.InboundAccess{},
		&model.ResellerProfile{},
		&model.ResellerClient{},
		// The accounts layer. Creating these is purely additive: an old binary rolled
		// back onto a migrated database ignores both tables (AutoMigrate never drops
		// what it does not know) and keeps reading settings.clients exactly as before.
		&model.Account{},
		&model.AccountInbound{},
		// The operator's groups. Purely additive: an old binary ignores the tables.
		&model.InboundGroup{},
		&model.InboundGroupMember{},
		// The operator's per-user groups over their own clients. Purely additive,
		// like the inbound groups above: an old binary ignores both tables.
		&model.ClientGroup{},
		&model.ClientGroupMember{},
		// The inbound -> client-group scope link (feature: an inbound "available to"
		// specific client groups). Purely additive: an old binary ignores the table.
		&model.InboundClientGroup{},
		// The multi-node registry: remote panels this dashboard polls and displays.
		// Purely additive, read-only monitoring; an old binary ignores the table.
		&model.Node{},
		// The native tunnel engine's table: the operator's point-to-point tunnels
		// between two panel instances. Purely additive; an old binary ignores it.
		&model.TunnelPair{},
		// BackPack tunnel records (3.3.6, the Zefira model replacing the
		// native engine as the Tunnels section). Purely additive; an old
		// binary ignores the table.
		&model.BackpackTunnel{},
		// 3.4.0 feature wave (Zefira + new 3x-ui parity): audit log,
		// client templates, Telegram shop plans. Purely additive.
		&model.AuditLog{},
		&model.ClientTemplate{},
		&model.ShopPlan{},
		&model.ShopOrder{},
		// Incoming tunnel requests from peer panels, awaiting this operator's
		// approval (the tunnel half of the node pairing handshake). Purely
		// additive; an old binary ignores the table.
		&model.TunnelRequest{},
		// Per-node CPU/RAM/Net gauge samples: one row per beat (push or poll),
		// pruned by the retention job. Purely additive; an old binary ignores it.
		&model.NodeMetrics{},
		// The mirror of every inbound that lives on a federated node. Purely
		// additive; an old binary ignores the table. New rows in this table are
		// never the source of truth — the node's own list is, and the sync
		// rewrites the mirror from it on every pass.
		&model.NodeInbound{},
		// Per-tunnel health events: one row per state transition the watchdog
		// records (up -> stalled, link-test result, ...), pruned to the most
		// recent N per tunnel. Purely additive; an old binary ignores it.
		&model.TunnelHealthEvent{},
		// Webhook delivery attempts: one row per POST to a configured webhook,
		// pruned to the most recent N per URL. Purely additive; an old binary
		// ignores it.
		&model.WebhookDelivery{},
		// Active login sessions: one row per admin login, revocable by the
		// operator or by the max-session-age pruner. Purely additive; an old
		// binary ignores it.
		&model.UserSession{},
		// Scoped API tokens: the operator's granular node-API credentials,
		// one row per minted token with its own scope bitmask. Purely
		// additive; an old binary ignores the table and keeps reading the
		// shared node token exactly as before.
		&model.ApiToken{},
		// Hub-owned accounts hosted on remote nodes' inbounds (federation).
		&model.NodeAccount{},
		// Incoming pairing requests from remote hubs, awaiting this operator's
		// decision. Purely additive; an old binary ignores the table.
		&model.NodePairingRequest{},
		&model.OutboundTraffics{},
		&model.Setting{},
		&model.InboundClientIps{},
		&xray.ClientTraffic{},
		&xray.ClientHwid{},
		&model.HistoryOfSeeders{},
		&model.CustomGeoResource{},
	}
}

func initModels() error {
	return initModelsOn(db)
}

// initModelsOn migrates every table on gdb (the live handle, or a snapshot
// destination during a PostgreSQL export). It runs two passes: on
// PostgreSQL a table whose foreign key points at a not-yet-created parent
// fails its CREATE, so failures are retried once every other table exists.
// SQLite tolerated the forward reference and never needed the retry; running
// the same shape on both engines keeps one code path (a genuinely broken
// model still fails on the second pass and aborts the boot).
func initModelsOn(gdb *gorm.DB) error {
	var failed []any
	for _, model := range allModels() {
		if err := migrateModelOn(gdb, model); err != nil {
			log.Printf("Error auto migrating model %T: %v (retrying once the remaining tables exist)", model, err)
			failed = append(failed, model)
		}
	}
	for _, model := range failed {
		if err := migrateModelOn(gdb, model); err != nil {
			log.Printf("Error auto migrating model %T: %v", model, err)
			return err
		}
	}
	return nil
}

// migrateModel migrates ONE table.
//
// Fresh table: Migrator().CreateTable (CREATE TABLE + indexes) - nothing
// to lose. CreateTable, never AutoMigrate: AutoMigrate reorders through
// ReorderModels(autoAdd=true), which APPENDS every referenced table to the
// migration list — AutoMigrate(NodeAccount) therefore also "migrates"
// nodes (its BelongsTo parent) through the smart-migrate/rebuild path,
// and a rebuild of a populated legacy table loses column values
// (nodes.name/address came back NULL on a Sanaei-shaped import while the
// additive path below preserved them; bisected in
// TestInitDBMigratesLegacySanaeiSchema). CreateTable uses
// ReorderModels(autoAdd=false): it builds exactly the table it was given.
//
// Existing table: ADDITIVE ONLY - add the columns the model declares but
// the table lacks, then create any missing indexes. AutoMigrate is never
// run against a populated table: on a schema drift (column type, DEFAULT
// or nullability differs from an older panel's file) GORM's AutoMigrate
// "smartly migrates" the column, and the glebarez SQLite migrator
// implements that as a full table REBUILD (copy out, drop, recreate). A
// rebuild over a legacy/imported schema can lose column values - observed
// on a Sanaei-shaped backup where inbounds.remark came back NULL after
// bring-up (TestInitDBMigratesLegacySanaeiSchema). A panel booting on an
// existing database only ever needs columns and indexes ADDED; type drift
// on SQLite is tolerated by the driver's flexible typing and GORM's scan
// conversion, so existing columns are never rewritten.
//
// The failure this structure also absorbs: importing a backup from an
// OLDER panel (the reported Sanaei case). Columns added since are
// NOT NULL; SQLite refuses ADD COLUMN ... NOT NULL without a non-null
// DEFAULT on a populated table ("Cannot add a NOT NULL column with
// default value NULL"). Every NOT NULL model field therefore carries a
// default (asserted by TestEveryNotNullColumnHasADefault), which keeps
// the additive path legal. An index that still cannot be built (e.g. a
// unique index over backfilled duplicate defaults) is logged loudly and
// tolerated: a panel that boots with one missing index serves its data;
// a panel that refuses to boot serves nothing.
func migrateModelOn(gdb *gorm.DB, model any) error {
	if !gdb.Migrator().HasTable(model) {
		// CreateTable, not AutoMigrate — see the migrateModel comment:
		// AutoMigrate drags referenced tables into a rebuild migration.
		if err := gdb.Migrator().CreateTable(model); err != nil {
			// Surface CREATE failures: with no table there is nothing to
			// fall back to, and booting on without the table breaks
			// every query against it anyway.
			log.Printf("create table %T failed: %v", model, err)
			return err
		}
		return nil
	}
	return migrateExistingTable(gdb, model)
}

// migrateExistingTable brings a populated legacy table up to the model
// schema additively: missing columns are ALTERed in, missing indexes are
// created. Existing columns and their values are never rewritten.
func migrateExistingTable(gdb *gorm.DB, model any) error {
	sch, err := schema.Parse(model, &sync.Map{}, gdb.NamingStrategy)
	if err != nil {
		return err
	}
	cols, err := gdb.Migrator().ColumnTypes(sch.Table)
	if err != nil {
		return err
	}
	existing := make(map[string]bool, len(cols))
	for _, c := range cols {
		existing[c.Name()] = true
	}
	for dbName, field := range sch.FieldsByDBName {
		if existing[dbName] {
			continue
		}
		ddl := "ALTER TABLE " + sch.Table + " ADD COLUMN " + dbName + " " + gdb.Dialector.DataTypeOf(field)
		// DataTypeOf does not uniformly carry the column DEFAULT (the
		// PostgreSQL dialector returns the bare type), and ADD COLUMN ...
		// NOT NULL on a populated table is only legal WITH a non-null
		// default. Every NOT NULL model field carries one (asserted by
		// TestEveryNotNullColumnHasADefault), so spell it out when the
		// dialector left it off.
		if field.HasDefaultValue && !strings.Contains(strings.ToUpper(ddl), "DEFAULT") {
			ddl += " DEFAULT " + columnDefaultLiteral(field)
		}
		if field.NotNull && field.HasDefaultValue && !strings.Contains(strings.ToUpper(ddl), "NOT NULL") {
			ddl += " NOT NULL"
		}
		if err := gdb.Exec(ddl).Error; err != nil {
			return fmt.Errorf("add missing column %s.%s: %w", sch.Table, dbName, err)
		}
		log.Printf("database: added missing column %s.%s (legacy schema bring-up)", sch.Table, dbName)
	}
	for _, idx := range sch.ParseIndexes() {
		if gdb.Migrator().HasIndex(model, idx.Name) {
			continue
		}
		if err := gdb.Migrator().CreateIndex(model, idx.Name); err != nil {
			log.Printf("WARNING: model %T index %s could not be created (%v); continuing without it", model, idx.Name, err)
		}
	}
	return nil
}

// columnDefaultLiteral renders a field's tag default as a SQL literal for
// the ALTER TABLE fallback above. Booleans normalize to true/false (the
// models carry postgreSQL-safe tags, but a legacy `default:0` shape would
// otherwise produce DEFAULT 0 on a boolean — invalid there); string
// defaults that arrive already quoted (`default:'[]'`) pass through,
// bare ones get quoted here.
func columnDefaultLiteral(field *schema.Field) string {
	v := field.DefaultValue
	switch field.DataType {
	case schema.Bool:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "t", "yes", "on":
			return "true"
		default:
			return "false"
		}
	case schema.String:
		if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
			return v
		}
		return "'" + strings.ReplaceAll(v, "'", "''") + "'"
	default:
		if v == "" {
			return "0"
		}
		return v
	}
}

// migrateProtocolSlugs rewrites renamed protocol identifiers in existing inbound rows so
// they keep matching the code after a slug rename. WireGuard (C) was originally stored as
// "wgvpn"; it is now "wg-c". Best-effort: a failure just leaves the row untouched (the
// inbound would then be unmanaged until re-created), so it never blocks startup.
func migrateProtocolSlugs() {
	renames := map[string]string{"wgvpn": "wg-c"}
	for old, cur := range renames {
		if err := db.Model(&model.Inbound{}).Where("protocol = ?", old).Update("protocol", cur).Error; err != nil {
			log.Printf("protocol slug migration %s -> %s skipped: %v", old, cur, err)
		}
	}
}

// initUser creates a default admin user if the users table is empty.
func initUser() error {
	empty, err := isTableEmpty("users")
	if err != nil {
		log.Printf("Error checking if users table is empty: %v", err)
		return err
	}
	if empty {
		hashedPassword, err := crypto.HashPasswordAsBcrypt(defaultPassword)

		if err != nil {
			log.Printf("Error hashing default password: %v", err)
			return err
		}

		user := &model.User{
			Username:     defaultUsername,
			Password:     hashedPassword,
			IsSuperAdmin: true,
			Enable:       true,
		}
		return db.Create(user).Error
	}
	return nil
}

// migrateSuperAdmin promotes the pre-existing admin on upgrade.
//
// The multi-admin columns land via AutoMigrate defaulting to is_super_admin=0 and
// permissions=0, which would leave an upgraded panel with an admin who can log in
// but do nothing and cannot grant themselves anything back. So the lowest-id user
// (the historic GetFirstUser, which was the panel's implicit root) is promoted,
// and any account predating the Enable column is switched on.
//
// Guarded on there being no super admin at all, which makes it idempotent and
// stops it from re-promoting an account a super admin later demoted on purpose.
func migrateSuperAdmin() {
	var supers int64
	if err := db.Model(&model.User{}).Where("is_super_admin = ?", true).Count(&supers).Error; err != nil {
		log.Printf("super-admin migration skipped: %v", err)
		return
	}
	if supers > 0 {
		return
	}
	first := &model.User{}
	if err := db.Model(&model.User{}).Order("id asc").First(first).Error; err != nil {
		return // no users yet; initUser seeds one as super admin
	}
	if err := db.Model(&model.User{}).Where("id = ?", first.Id).
		Updates(map[string]any{"is_super_admin": true, "enable": true}).Error; err != nil {
		log.Printf("promoting user %d to super admin failed: %v", first.Id, err)
		return
	}
	log.Printf("multi-admin migration: promoted user %q (id %d) to super admin", first.Username, first.Id)
}

// migrateGlobalTwoFactor moves the old panel-wide 2FA onto the super admin.
//
// 2FA used to be one shared secret in the settings table. It is now per-admin, so
// without this an upgrade would silently drop the second factor off an account
// that had deliberately enabled it.
//
// The old settings rows are then CLEARED, not left behind. They are not inert: the
// secret is now the super admin's live second factor, and GetAllSetting serves the
// whole settings table to any admin holding accessPanelSettings, so leaving it
// would hand a sub-admin the super admin's TOTP.
func migrateGlobalTwoFactor() {
	var enable, token model.Setting
	if err := db.Where("key = ?", "twoFactorEnable").First(&enable).Error; err != nil {
		return // never configured
	}
	if enable.Value != "true" {
		return
	}
	if err := db.Where("key = ?", "twoFactorToken").First(&token).Error; err != nil || token.Value == "" {
		return
	}
	super := &model.User{}
	if err := db.Model(&model.User{}).Where("is_super_admin = ?", true).Order("id asc").First(super).Error; err != nil {
		return
	}
	// Copy it over unless the admin already has their own. Deliberately NOT an early
	// return: an earlier build of this migration copied the secret and left the
	// settings rows, so a panel upgraded through that build sits here with
	// TwoFactorEnable already true AND the shared copy still being served. The
	// clearing below has to run either way.
	if !super.TwoFactorEnable {
		err := db.Model(&model.User{}).Where("id = ?", super.Id).Updates(map[string]any{
			"two_factor_enable": true,
			"two_factor_token":  token.Value,
		}).Error
		if err != nil {
			log.Printf("migrating global 2FA to super admin failed: %v", err)
			return
		}
		log.Printf("multi-admin migration: moved panel-wide 2FA onto super admin %q", super.Username)
	}
	// Clear the shared copy now it has an owner. Unconditional: it is the super
	// admin's live second factor and GetAllSetting serves it to anyone holding
	// accessPanelSettings.
	if err := db.Model(&model.Setting{}).Where("key IN ?", []string{"twoFactorEnable", "twoFactorToken"}).
		Update("value", "").Error; err != nil {
		log.Printf("clearing the migrated global 2FA settings failed: %v", err)
	}
}

// migrateInboundOwners assigns ownerless inbounds to the super admin.
//
// GetInbounds has always filtered by user_id; it looked inert only because every
// row carried the single admin's id. Any row with user_id=0 (or pointing at a user
// that no longer exists) would render in nobody's list once a second admin exists,
// so it is adopted by the super admin rather than being silently orphaned.
func migrateInboundOwners() {
	super := &model.User{}
	if err := db.Model(&model.User{}).Where("is_super_admin = ?", true).Order("id asc").First(super).Error; err != nil {
		return
	}
	var ids []int
	if err := db.Model(&model.User{}).Pluck("id", &ids).Error; err != nil {
		return
	}
	// GORM renders an empty slice as `NOT IN (NULL)`, which is NULL for every row and
	// therefore never true, so the statement would silently adopt nothing. Cannot
	// happen today (the super-admin lookup above guarantees at least one id), but the
	// guard that saves it is incidental and one refactor from being removed.
	if len(ids) == 0 {
		return
	}
	res := db.Model(&model.Inbound{}).Where("user_id NOT IN (?) OR user_id IS NULL", ids).
		Update("user_id", super.Id)
	if res.Error != nil {
		log.Printf("adopting ownerless inbounds failed: %v", res.Error)
		return
	}
	if res.RowsAffected > 0 {
		log.Printf("multi-admin migration: assigned %d ownerless inbound(s) to super admin %q",
			res.RowsAffected, super.Username)
	}
}

// migrateInboundAccess seeds the access table from the existing creator column.
//
// Access used to be implied by Inbound.UserId (you saw what you created). It is now
// assigned explicitly, so without this an upgrade would hide every existing inbound
// from the admin who made it: the assignment table starts empty and empty means no
// access. Grants each non-super admin their own rows, once.
//
// Guarded on the table being empty rather than per-row, so a super admin who later
// REVOKES an inbound does not have it silently granted back on the next restart.
func migrateInboundAccess() {
	empty, err := isTableEmpty("inbound_accesses")
	if err != nil || !empty {
		return
	}
	var inbounds []*model.Inbound
	if err := db.Model(&model.Inbound{}).Find(&inbounds).Error; err != nil {
		return
	}
	supers := map[int]bool{}
	var superIds []int
	if err := db.Model(&model.User{}).Where("is_super_admin = ?", true).Pluck("id", &superIds).Error; err == nil {
		for _, id := range superIds {
			supers[id] = true
		}
	}
	granted := 0
	for _, ib := range inbounds {
		// Super admins see everything by role, so an explicit grant would be noise.
		if ib.UserId <= 0 || supers[ib.UserId] {
			continue
		}
		if err := db.Create(&model.InboundAccess{UserId: ib.UserId, InboundId: ib.Id}).Error; err != nil {
			log.Printf("seeding inbound access for inbound %d: %v", ib.Id, err)
			continue
		}
		granted++
	}
	if granted > 0 {
		log.Printf("multi-admin migration: granted %d existing inbound(s) to their creators", granted)
	}
}

// runSeeders migrates user passwords to bcrypt and records seeder execution to prevent re-running.
func runSeeders(isUsersEmpty bool) error {
	empty, err := isTableEmpty("history_of_seeders")
	if err != nil {
		log.Printf("Error checking if users table is empty: %v", err)
		return err
	}

	if empty && isUsersEmpty {
		hashSeeder := &model.HistoryOfSeeders{
			SeederName: "UserPasswordHash",
		}
		return db.Create(hashSeeder).Error
	} else {
		var seedersHistory []string
		db.Model(&model.HistoryOfSeeders{}).Pluck("seeder_name", &seedersHistory)

		if !slices.Contains(seedersHistory, "UserPasswordHash") && !isUsersEmpty {
			var users []model.User
			db.Find(&users)

			for _, user := range users {
				hashedPassword, err := crypto.HashPasswordAsBcrypt(user.Password)
				if err != nil {
					log.Printf("Error hashing password for user '%s': %v", user.Username, err)
					return err
				}
				db.Model(&user).Update("password", hashedPassword)
			}

			hashSeeder := &model.HistoryOfSeeders{
				SeederName: "UserPasswordHash",
			}
			return db.Create(hashSeeder).Error
		}
	}

	return nil
}

// isTableEmpty returns true if the named table contains zero rows.
func isTableEmpty(tableName string) (bool, error) {
	var count int64
	err := db.Table(tableName).Count(&count).Error
	return count == 0, err
}

// sqliteDSNParams are appended to the database path when opening it.
//
// WAL is the entire point. Without it SQLite uses the rollback journal, where a
// writer blocks every reader for the whole transaction - and this panel writes
// constantly: the traffic job every 10s, the IP job every 10s, the speed-limit
// job every second, each overlapping ordinary page loads, the subscription server
// and RADIUS auth. The driver defaults busy_timeout to 5s, so the symptom was
// never an error in the log; readers just stalled, which reads as "the panel is
// slow" rather than as a bug. Measured on this workload: reads go from ~40/s with
// multi-second stalls to ~5,100/s with single-digit-ms worst case.
//
// The rest of the file already assumes WAL and was dead code until now: the
// backup paths checkpoint and copy the -wal/-shm sidecars (main.go,
// panelupdate.go, deploy.sh), and migrateLegacyDB moves them.
//
// synchronous=NORMAL is safe under WAL: a power loss can cost the last
// transaction but cannot corrupt the file. busy_timeout raises the driver's own
// 5s default.
//
// Deliberately NOT set: cache=shared (measured no gain, and it reintroduces
// cross-connection table locking) and foreign_keys=ON (a behaviour change on an
// existing database, unrelated to this fix). Do not add SetMaxOpenConns(1)
// either - it halves read throughput.
//
// The file format is unchanged, so DB export/import, the SQLite magic sniff, and
// stock 3x-ui imports all keep working. Caveat: WAL does not work on network
// filesystems, which matters only if VPNUI_DB_FOLDER points at an NFS/CIFS mount.
const sqliteDSNParams = "?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=10000"

// dbStats is the cheap row probe used to decide whether a database file is worth
// adopting and to report what the panel actually opened at startup.
type dbStats struct {
	Users    int64
	Inbounds int64
	Accounts int64 // client_traffics rows: one per account
}

// carriesData reports whether the database is somebody's panel rather than a
// freshly created, seeded file.
func (s dbStats) carriesData() bool {
	return s.Inbounds > 0 || s.Accounts > 0
}

// inspectDB reads a database file WITHOUT migrating, seeding or writing to it.
// ok is false when the file is missing, is not SQLite, is locked in a way a
// read-only connection cannot handle, or predates the users/inbounds tables.
func inspectDB(dbPath string) (stats dbStats, ok bool) {
	if _, err := os.Stat(dbPath); err != nil {
		return stats, false
	}
	rdb, err := gorm.Open(sqlite.Open(dbPath+"?mode=ro&_busy_timeout=2000"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return stats, false
	}
	sqlDB, err := rdb.DB()
	if err != nil {
		return stats, false
	}
	defer sqlDB.Close()
	for _, name := range []string{"users", "inbounds"} {
		var found int
		if err := sqlDB.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&found); err != nil || found == 0 {
			return stats, false
		}
	}
	_ = sqlDB.QueryRow("SELECT count(*) FROM users").Scan(&stats.Users)
	_ = sqlDB.QueryRow("SELECT count(*) FROM inbounds").Scan(&stats.Inbounds)
	_ = sqlDB.QueryRow("SELECT count(*) FROM client_traffics").Scan(&stats.Accounts)
	return stats, true
}

// InitDB sets up the database connection, migrates models, and runs seeders.
//
// migrateLegacyDB adopts a database left behind by a previous location/name
// (plus its sqlite sidecar files) when the current path has no database at all,
// or only an EMPTY one. That second case is the upgrade trap: the panel keeps its
// DB next to its executable, so reinstalling the binary into a different
// directory (or a deploy that moved it) makes the new binary create a fresh,
// empty vpn-ui.db beside itself — and the operator's inbounds, clients and
// settings appear to have vanished, with nothing in the log to say why. A
// database that carries data is never touched; one that is present but cannot be
// inspected is never second-guessed.
//
// Best-effort: any failure just leaves a fresh DB to be created at the new path.
func migrateLegacyDB(dbPath string) {
	// A test binary must never move or adopt a file outside its own TempDir.
	// The discovery list holds real install paths (/opt/vpn-ui and friends),
	// and a test run on a production host once walked it and carried the LIVE
	// panel database away with it, leaving the panel on an empty database.
	if IsTestBinary() {
		return
	}
	migrateLegacyDBFromUnsafe(dbPath, config.LegacyDBPaths())
}

// migrateLegacyDBFrom is migrateLegacyDB with the candidate list injected, so the
// adoption rules can be exercised without writing to the fixed install prefixes.
func migrateLegacyDBFrom(dbPath string, candidates []string) {
	migrateLegacyDBFromUnsafe(dbPath, candidates)
}

// migrateLegacyDBFromUnsafe is the adoption logic itself. It is separated from
// migrateLegacyDBFrom so the unit tests can exercise the rules against
// throwaway files, while the production entry point keeps its guard.
func migrateLegacyDBFromUnsafe(dbPath string, candidates []string) {
	currentStats, currentOK := inspectDB(dbPath)
	if _, err := os.Stat(dbPath); err == nil {
		if !currentOK {
			// Present but unreadable by the probe. InitDB is the thing that
			// knows how to open it, and replacing a file we could not read
			// would destroy the operator's real data. Leave it alone.
			return
		}
		if currentStats.carriesData() || currentStats.Users > 1 {
			return // the current DB is the panel's own: nothing to migrate
		}
	}

	// Pick the candidate with the most data, so an old empty file shadowing a
	// populated one cannot win.
	best := ""
	var bestStats dbStats
	for _, legacy := range candidates {
		if legacy == dbPath {
			continue
		}
		stats, ok := inspectDB(legacy)
		if !ok || !stats.carriesData() {
			continue // missing, unreadable, or empty — try the next
		}
		if best == "" || stats.Inbounds+stats.Accounts > bestStats.Inbounds+bestStats.Accounts {
			best, bestStats = legacy, stats
		}
	}
	if best == "" {
		return
	}

	// The destination directory may not exist yet when the current path is a
	// brand-new install location (InitDB creates it, but this runs before the file
	// exists and a rename into a missing directory fails).
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		log.Printf("could not create %s for the adopted database: %v", filepath.Dir(dbPath), err)
		return
	}

	// Keep whatever sits at the current path (typically the freshly seeded empty
	// DB from the half-finished upgrade) instead of deleting it, so a wrong
	// adoption is recoverable.
	if _, err := os.Stat(dbPath); err == nil {
		aside := dbPath + fmt.Sprintf(".empty-%d", time.Now().Unix())
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			if _, err := os.Stat(dbPath + suffix); err != nil {
				continue
			}
			if err := os.Rename(dbPath+suffix, aside+suffix); err != nil {
				_ = copyFile(dbPath+suffix, aside+suffix)
			}
		}
		log.Printf("database at %s held no inbounds or accounts; kept it as %s", dbPath, aside)
	}

	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		src, dst := best+suffix, dbPath+suffix
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := os.Rename(src, dst); err != nil {
			// Different filesystem (e.g. /etc vs /root on separate mounts): copy.
			if copyFile(src, dst) == nil {
				_ = os.Remove(src)
			}
		}
	}
	log.Printf("adopted database %s (users=%d inbounds=%d accounts=%d) as %s",
		best, bestStats.Users, bestStats.Inbounds, bestStats.Accounts, dbPath)
}

// DatabaseStats is the database path plus the row counts the panel's pages are
// built from.
type DatabaseStats struct {
	Path     string
	Users    int64
	Inbounds int64
	Accounts int64
}

// GetDatabaseStats reports what the OPEN database holds. It is exported for
// `vpn-ui info`: a panel running on the wrong (or a brand-new) database file is
// otherwise indistinguishable from a panel whose pages are broken, and the
// operator has no way to tell the two apart from the UI.
func GetDatabaseStats(dbPath string) DatabaseStats {
	st := DatabaseStats{Path: dbPath}
	if db != nil {
		_ = db.Model(&model.User{}).Count(&st.Users).Error
		_ = db.Model(&model.Inbound{}).Count(&st.Inbounds).Error
		_ = db.Model(&xray.ClientTraffic{}).Count(&st.Accounts).Error
	}
	return st
}

// ReportDatabase logs one line describing the database the panel actually
// opened, plus the one warning that explains an "everything is empty" panel.
//
// This exists because the alternative is silence: a panel running on the wrong
// (or a brand-new) database looks exactly like a panel whose pages are broken,
// and the operator has no way to tell the two apart from the UI.
func ReportDatabase(dbPath string) {
	st := GetDatabaseStats(dbPath)
	if IsPostgresMode() {
		log.Printf("database: PostgreSQL (users=%d inbounds=%d accounts=%d)", st.Users, st.Inbounds, st.Accounts)
		if st.Inbounds == 0 {
			log.Printf("WARNING: this PostgreSQL database has no inbounds. If the panel was upgraded in place and its inbounds/clients used to be on SQLite, check the migration lines above — a data-bearing vpn-ui.db sitting next to the binary is migrated automatically, and a failure there leaves the panel on SQLite with the file untouched.")
		}
		return
	}
	log.Printf("database: %s (users=%d inbounds=%d accounts=%d)", st.Path, st.Users, st.Inbounds, st.Accounts)
	if st.Inbounds == 0 {
		log.Printf("WARNING: this database has no inbounds. If the panel was upgraded in place and its inbounds/clients used to be here, the running binary is NOT using the old database file. Stop the panel, set VPNUI_DB_FOLDER to the directory that holds the old vpn-ui.db (or x-ui.db), and start it again before adding any new data.")
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// tunnelSnapshotFile is where InitDB parks the pre-migration copy of
// tunnel_pairs. It sits next to the database, is named after it, and is
// rewritten on every boot — a one-generation safety net, not a history.
const tunnelSnapshotSuffix = ".tunnel-snapshot.json"

// tunnelRowSnapshot is the raw shape staged before AutoMigrate: the column
// list and the rows exactly as SQLite returned them, so a restore is an
// INSERT of what was there, not a re-derivation through today's model (which
// may have gained columns since the snapshot).
type tunnelRowSnapshot struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

// snapshotTunnelRows reads tunnel_pairs BEFORE AutoMigrate runs and returns
// what it found. A database with no tunnel_pairs table (a brand new install)
// yields an empty snapshot and costs one query; a read error is logged and
// treated the same way, because a snapshot is a safety net, never a gate on
// starting the panel.
func snapshotTunnelRows() *tunnelRowSnapshot {
	if db == nil {
		return nil
	}
	hasTable := db.Migrator().HasTable("tunnel_pairs")
	if !hasTable {
		return nil
	}
	cols, err := db.Migrator().ColumnTypes("tunnel_pairs")
	if err != nil || len(cols) == 0 {
		log.Printf("tunnel snapshot skipped: %v", err)
		return nil
	}
	names := make([]string, 0, len(cols))
	for _, c := range cols {
		names = append(names, c.Name())
	}
	rows, err := db.Raw("SELECT " + strings.Join(names, ",") + " FROM tunnel_pairs").Rows()
	if err != nil {
		log.Printf("tunnel snapshot skipped: %v", err)
		return nil
	}
	defer rows.Close()
	snap := &tunnelRowSnapshot{Columns: names}
	for rows.Next() {
		vals := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			continue
		}
		row := make([]string, len(vals))
		for i, v := range vals {
			switch t := v.(type) {
			case nil:
				row[i] = ""
			case []byte:
				row[i] = string(t)
			default:
				row[i] = fmt.Sprintf("%v", v)
			}
		}
		snap.Rows = append(snap.Rows, row)
	}
	if len(snap.Rows) == 0 {
		return nil
	}
	log.Printf("tunnel snapshot: staged %d row(s) before migration", len(snap.Rows))
	return snap
}

// restoreTunnelRowsIfLost puts the staged rows back when AutoMigrate left
// fewer tunnel rows than it found. It is deliberately conservative:
//
//   - it only ever ADDS rows back (INSERT OR IGNORE by id), so a row the
//     operator deleted between boots is not resurrected by a stale snapshot;
//   - it runs only when the live count DROPPED, so the happy path is one
//     COUNT query and nothing else;
//   - a failure is logged and ignored — a panel that cannot restore is still
//     better off starting than refusing to boot.
func restoreTunnelRowsIfLost(snap *tunnelRowSnapshot) {
	if snap == nil || len(snap.Rows) == 0 || db == nil {
		return
	}
	var live int64
	if err := db.Table("tunnel_pairs").Count(&live).Error; err != nil {
		log.Printf("tunnel restore skipped: %v", err)
		return
	}
	if live >= int64(len(snap.Rows)) {
		return
	}
	cols, err := db.Migrator().ColumnTypes("tunnel_pairs")
	if err != nil {
		log.Printf("tunnel restore skipped: %v", err)
		return
	}
	present := map[string]bool{}
	for _, c := range cols {
		present[c.Name()] = true
	}
	// Keep only the columns that still exist (a migration may have dropped
	// one); a row's missing values fall back to the column default.
	keep := make([]int, 0, len(snap.Columns))
	names := make([]string, 0, len(snap.Columns))
	for i, n := range snap.Columns {
		if present[n] {
			keep = append(keep, i)
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return
	}
	placeholders := make([]string, len(names))
	for i := range placeholders {
		placeholders[i] = "?"
	}
	// INSERT OR IGNORE is SQLite dialect; PostgreSQL spells the same
	// idempotent insert ON CONFLICT DO NOTHING (GORM's dialector rewrites
	// the ? placeholders to $n either way).
	ins := "INSERT OR IGNORE INTO tunnel_pairs (" + strings.Join(names, ",") + ") VALUES (" + strings.Join(placeholders, ",") + ")"
	if db.Dialector.Name() == "postgres" {
		ins = "INSERT INTO tunnel_pairs (" + strings.Join(names, ",") + ") VALUES (" + strings.Join(placeholders, ",") + ") ON CONFLICT DO NOTHING"
	}
	restored := 0
	for _, row := range snap.Rows {
		args := make([]any, 0, len(keep))
		for _, i := range keep {
			if i < len(row) {
				args = append(args, row[i])
			} else {
				args = append(args, nil)
			}
		}
		if err := db.Exec(ins, args...).Error; err != nil {
			log.Printf("tunnel restore row failed: %v", err)
			continue
		}
		restored++
	}
	log.Printf("tunnel restore: %d row(s) were missing after migration, re-inserted", restored)
}

func InitDB(dbPath string) error {
	dir := path.Dir(dbPath)
	err := os.MkdirAll(dir, fs.ModePerm)
	if err != nil {
		return err
	}
	// Encryption-at-rest master key (3.4.0): beside the database, 0600.
	// A failure here must not block boot; sealed values simply degrade.
	_ = secure.Init(dir)

	currentDBPath = dbPath
	engineKind = engineSQLite

	// Legacy SQLite adoption is skipped once a bundled PostgreSQL owns the
	// data dir: adopting a stray sqlite file over dbPath would fight the
	// live store. (External-DSN installs keep adopting — an empty external
	// PostgreSQL is exactly where an old file should land.)
	if !pgBundledInitialized(dbPath) {
		migrateLegacyDB(dbPath)
	}

	// Engine selection lives in postgres.go: this either puts the process
	// on PostgreSQL (migrating a data-bearing SQLite file onto it
	// automatically the first time it can), or reports that this boot
	// stays on SQLite. The machinery below — tunnel snapshot, additive
	// schema bring-up, seeders — is engine-neutral and runs on either
	// handle unchanged.
	pgMode, pgErr := openConfiguredDatabase(dbPath)
	if pgErr != nil {
		// Hard PostgreSQL failure (forced engine, unreachable operator
		// DSN, failed explicit import): aborting InitDB is the contract
		// the import fallback choreography is built around. Never leave
		// a half-open handle in the global.
		db = nil
		return pgErr
	}
	if !pgMode {
		var gormLogger logger.Interface

		if config.IsDebug() {
			gormLogger = logger.Default
		} else {
			gormLogger = logger.Discard
		}

		c := &gorm.Config{
			Logger: gormLogger,
		}
		opened, err := gorm.Open(sqlite.Open(dbPath+sqliteDSNParams), c)
		if err != nil {
			// gorm.Open returns a NON-NIL partial handle alongside the error
			// (it builds the DB value before the dialer initializes). Leaving
			// it in the global is exactly the half-open state the import
			// failure path then trips over.
			db = nil
			return err
		}
		db = opened
	}

	// Snapshot the tunnel rows BEFORE AutoMigrate touches the schema. A
	// migration that rebuilds a table (SQLite has no ALTER for many column
	// changes, so GORM copies the table out, drops it, and recreates it) can
	// lose rows if it fails midway, and a live panel losing its tunnels is a
	// production outage rather than a cosmetic data change. The snapshot is
	// restored below if the count drops, and is left on disk either way so
	// the operator can inspect it.
	tunnelSnapshot := snapshotTunnelRows()

	if err := initModels(); err != nil {
		// Leave NO half-open handle behind. The global pointed at a database
		// whose migration just failed (the import path swaps files under it);
		// keeping it meant the panel went on reading/writing the imported
		// file by inode while the path held the restored fallback — and the
		// failed attempt's WAL beside the fallback file then surfaced at the
		// next boot as "database disk image is malformed".
		_ = CloseDB()
		return err
	}
	restoreTunnelRowsIfLost(tunnelSnapshot)

	migrateProtocolSlugs()

	isUsersEmpty, err := isTableEmpty("users")
	if err != nil {
		_ = CloseDB()
		return err
	}

	if err := initUser(); err != nil {
		_ = CloseDB()
		return err
	}
	// Order matters: promote a super admin before adopting inbounds, since the
	// adoption needs an owner to assign them to.
	migrateSuperAdmin()
	migrateGlobalTwoFactor()
	migrateInboundOwners()
	migrateInboundAccess()
	if err := runSeeders(isUsersEmpty); err != nil {
		_ = CloseDB()
		return err
	}
	// Say out loud which database this process is on and how much it holds. A
	// panel that started on the wrong (or a brand-new) DB is otherwise
	// indistinguishable from a panel whose pages are broken.
	ReportDatabase(dbPath)
	return nil
}

// GetSettingValue opens the DB and returns a single `settings` value via a plain
// read-only SELECT — NO AutoMigrate and NO seeders (unlike InitDB). This lets a
// short-lived hook process (e.g. `vpn-ui openvpn-auth`, which runs on every login
// alongside the live panel) read a setting without migrating/seeding/locking the DB
// the panel owns. A busy timeout tolerates the panel writing concurrently; a missing
// key yields ("", nil).
func GetSettingValue(dbPath, key string) (string, error) {
	// A PostgreSQL-backed install has no readable .db file for a hook
	// process to open — the settings live in the server. Connect to it
	// (never start it: the panel owns the lifecycle, and a hook running
	// while the panel is down must fail soft into the caller's fallback,
	// not resurrect a database nobody is supervising).
	if dsn, ok := hookPostgresDSN(dbPath); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			return "", err
		}
		if sqlDB, e := rdb.DB(); e == nil {
			defer sqlDB.Close()
		}
		var value string
		err = rdb.WithContext(ctx).Raw("SELECT value FROM settings WHERE key = ?", key).Scan(&value).Error
		return value, err
	}
	rdb, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=3000"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return "", err
	}
	if sqlDB, e := rdb.DB(); e == nil {
		defer sqlDB.Close()
	}
	var value string
	err = rdb.Raw("SELECT value FROM settings WHERE key = ?", key).Scan(&value).Error
	return value, err
}

// CloseDB closes the database connection if it exists, and clears the
// global so a later GetDB can never hand back a closed handle. A second
// CloseDB is a no-op, which the import path relies on when it closes
// around a failed InitDB (already self-cleaned) and then restores.
func CloseDB() error {
	if db == nil {
		return nil
	}
	sqlDB, err := db.DB()
	db = nil
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// GetDB returns the global GORM database instance.
func GetDB() *gorm.DB {
	return db
}

func IsNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

// IsSQLiteDB checks if the given file is a valid SQLite database by reading its signature.
func IsSQLiteDB(file io.ReaderAt) (bool, error) {
	signature := []byte("SQLite format 3\x00")
	buf := make([]byte, len(signature))
	_, err := file.ReadAt(buf, 0)
	if err != nil {
		return false, err
	}
	return bytes.Equal(buf, signature), nil
}

// Checkpoint folds the WAL back into the main database file.
//
// TRUNCATE, not the default PASSIVE. The caller is ServerService.GetDb, which
// checkpoints and then serves ONLY the .db file as the panel's DB download. A
// passive checkpoint yields to any concurrent reader and still reports success,
// so on a busy panel the downloaded backup could quietly be missing the most
// recent writes - the one thing a backup may not do. The other two backup paths
// (main.go, panelupdate.go) already use TRUNCATE; this one was the odd one out.
func Checkpoint() error {
	// PostgreSQL has no WAL sidecar file to fold — a committed row is
	// already durable in the server. Callers checkpoint before reading the
	// .db file as a backup; in PostgreSQL mode they take the logical
	// ExportSQLiteSnapshot instead, so this is a no-op there.
	if IsPostgresMode() {
		return nil
	}
	return db.Exec("PRAGMA wal_checkpoint(TRUNCATE);").Error
}

// RemoveSidecars deletes the -wal/-shm files belonging to dbPath.
//
// Needed wherever a database file is swapped out: the sidecars are named after
// the PATH, not the file, so leaving them next to a freshly imported database
// pairs a foreign WAL with it, which is a documented corruption path. Closing the
// DB normally removes them, but that close is best-effort in both import paths
// (the error is logged, not fatal) and a crash mid-import leaves them behind.
// Missing files are not an error.
func RemoveSidecars(dbPath string) {
	// log, not the project logger: `logger` in this file is gorm's.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(dbPath + suffix); err != nil && !os.IsNotExist(err) {
			log.Printf("database: could not remove %s%s: %v", dbPath, suffix, err)
		}
	}
}

// ValidateSQLiteDB opens the provided sqlite DB path with a throw-away connection
// and runs a PRAGMA integrity_check to ensure the file is structurally sound.
// It does not mutate global state or run migrations.
func ValidateSQLiteDB(dbPath string) error {
	if _, err := os.Stat(dbPath); err != nil { // file must exist
		return err
	}
	gdb, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return err
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	var res string
	if err := gdb.Raw("PRAGMA integrity_check;").Scan(&res).Error; err != nil {
		return err
	}
	if res != "ok" {
		return errors.New("sqlite integrity check failed: " + res)
	}
	return nil
}

// MigrateSuperAdminForTest exposes the super-admin promotion so tests can drive
// the upgrade path against an already-open DB.
func MigrateSuperAdminForTest() { migrateSuperAdmin() }

// MigrateGlobalTwoFactorForTest exposes the 2FA migration so tests can drive the
// upgrade path against an already-open DB.
func MigrateGlobalTwoFactorForTest() { migrateGlobalTwoFactor() }
