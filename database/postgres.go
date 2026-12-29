package database

// PostgreSQL is the panel's database engine. This file owns everything that
// is engine selection and server lifecycle:
//
//   - openConfiguredDatabase decides, on every InitDB, whether this process
//     runs on PostgreSQL or on the legacy SQLite file, and migrates a
//     data-bearing SQLite file onto PostgreSQL the first time it can —
//     automatically, on plain panel update, with no operator step.
//   - The server itself is the pgbundle-embedded relocatable build (see
//     pgbundle and build/postgres/build.sh), extracted next to the database
//     file and supervised by the panel: initdb on first use, pg_ctl start,
//     socket-only networking. An external server can be pointed at instead
//     with VPNUI_DB_DSN (or DATABASE_URL) and is then used as-is.
//   - ExportSQLiteSnapshot / BeginPostgresImport are the two primitives the
//     backup, import and update paths build on. The snapshot FORMAT stays a
//     .db SQLite file forever, so every existing backup, the encrypted
//     envelope, and stock imports keep working whatever engine is live.
//
// The migration is deliberately boring: models are the schema on both
// engines (GORM), rows are copied struct-to-struct, counts are verified,
// serial sequences are reset, and only then is the old SQLite file renamed
// aside (never deleted). Any failure before that point leaves the SQLite
// file exactly where it was and the panel boots on it — the automatic path
// retries on the next start and can never lose the panel its data.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/pgbundle"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

type dbEngineKind int

const (
	engineSQLite dbEngineKind = iota
	enginePostgres
)

var (
	engineKind    = engineSQLite
	currentDBPath string

	// bundledServer tracks the panel-supervised PostgreSQL this process is
	// responsible for. It is populated by the platform file (linux) when the
	// bundled server is ensured; external-DSN installs never set it.
	bundledServer *bundledPostgresServer
)

const (
	pgSuperUser        = "vpnui"
	pgDBName           = "vpnui"
	pgDataDirName      = "postgres-data"
	pgRunDirName       = "postgres-run"
	pgBinDirName       = "postgres-bin"
	pgImportMarkerName = "postgres.import"
	pgConfMarker       = "# vpn-ui managed settings"
)

// bundledPostgresServer is the panel-supervised server's state. The platform
// file fills it in during the first ensure and clears startedByUs ownership
// semantics on stop: we only stop what this process started.
type bundledPostgresServer struct {
	dbPath      string
	dataDir     string
	runDir      string
	binDir      string
	user        *pgRunUser
	startedByUs bool
}

// pgRunUser identifies the unprivileged account the bundled server runs as.
// PostgreSQL refuses to run as root, and the panel normally runs AS root, so
// the server (initdb/pg_ctl/postgres) is always launched under this user:
// a dedicated system account when the panel is root, the invoking user
// otherwise.
type pgRunUser struct {
	username string
	uid      int
	gid      int
}

// IsPostgresMode reports whether the live database is PostgreSQL. Every
// backup/import/checkpoint path branches on this instead of assuming the
// .db file is the live store.
func IsPostgresMode() bool {
	return engineKind == enginePostgres
}

func pgDataDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), pgDataDirName)
}

func pgRunDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), pgRunDirName)
}

func pgBinDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), pgBinDirName)
}

func pgImportMarker(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), pgImportMarkerName)
}

// pgBundledInitialized reports whether a bundled PostgreSQL data directory
// already exists next to dbPath — i.e. this install has completed its
// migration (or a fresh initdb) and PostgreSQL owns the data.
func pgBundledInitialized(dbPath string) bool {
	_, err := os.Stat(filepath.Join(pgDataDir(dbPath), "PG_VERSION"))
	return err == nil
}

// bundledPostgresDSN is the connection string for the panel-supervised
// server: Unix socket only (no TCP listener, no port to collide with or
// firewall), trust auth on a 0700 socket directory owned by the server user.
func bundledPostgresDSN(dbPath string) string {
	return fmt.Sprintf("host='%s' user=%s dbname=%s sslmode=disable",
		strings.ReplaceAll(pgRunDir(dbPath), "'", `\'`), pgSuperUser, pgDBName)
}

// externalPostgresDSN returns the operator-supplied PostgreSQL DSN, if any.
// VPNUI_DB_DSN is the panel's own knob; XUI_DB_DSN is honoured for the old
// installs that already use that prefix, DATABASE_URL is the 12-factor
// convention every PaaS sets.
func externalPostgresDSN() string {
	for _, key := range []string{"VPNUI_DB_DSN", "XUI_DB_DSN", "DATABASE_URL"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

// hookPostgresDSN resolves the DSN a short-lived hook process (openvpn-auth
// reading the RADIUS secret) should use. It never STARTS a server: if the
// bundled PostgreSQL is initialized it is expected to be running already
// (the panel started it), and a connect failure falls back to the legacy
// file on the caller's side.
func hookPostgresDSN(dbPath string) (string, bool) {
	if IsTestBinary() {
		return "", false
	}
	if dsn := externalPostgresDSN(); dsn != "" {
		return dsn, true
	}
	if pgBundledInitialized(dbPath) {
		return bundledPostgresDSN(dbPath), true
	}
	return "", false
}

// openConfiguredDatabase selects the engine for this process.
//
// Return contract for InitDB:
//   - (true, nil):  PostgreSQL is live; the global db is set and
//     engineKind is enginePostgres.
//   - (false, nil): stay on/fall back to SQLite this boot (the caller logs
//     nothing; the reasons are already logged here). Automatic migration
//     failures land here so a bad night can never brick the panel.
//   - (false, err): hard failure — the caller must abort InitDB rather than
//     silently serving a different store. Reserved for explicit intent:
//     VPNUI_DB_DRIVER=postgres, an operator-supplied DSN that does not
//     answer, and a pending postgres.import marker whose load failed.
func openConfiguredDatabase(dbPath string) (bool, error) {
	// Tests must never touch a real server (or a real data dir): the suite
	// runs on throwaway SQLite files, exactly as before this engine existed.
	if IsTestBinary() {
		return false, nil
	}
	forced := strings.ToLower(strings.TrimSpace(os.Getenv("VPNUI_DB_DRIVER")))
	if forced == "sqlite" {
		return false, nil
	}

	dsn := externalPostgresDSN()
	external := dsn != ""
	if !external {
		extracted := pgbundle.ExtractedOK(pgBinDir(dbPath))
		if !pgbundle.HasPostgres() && !extracted {
			if forced == "postgres" {
				return false, fmt.Errorf("VPNUI_DB_DRIVER=postgres but this build carries no bundled PostgreSQL for its architecture (and none is extracted on disk)")
			}
			log.Printf("database: no bundled PostgreSQL in this build; staying on SQLite")
			return false, nil
		}
		dsn = bundledPostgresDSN(dbPath)
		if err := ensureBundledPostgres(dbPath); err != nil {
			if forced == "postgres" {
				return false, fmt.Errorf("starting bundled PostgreSQL: %w", err)
			}
			log.Printf("database: bundled PostgreSQL unavailable (%v); staying on SQLite this boot, will retry on the next start", err)
			return false, nil
		}
	}

	gdb, err := openPostgresGorm(dsn)
	if err != nil {
		if forced == "postgres" || external {
			return false, fmt.Errorf("opening PostgreSQL: %w", err)
		}
		log.Printf("database: PostgreSQL unreachable (%v); staying on SQLite this boot", err)
		return false, nil
	}
	closeOnFail := func() {
		if sqlDB, e := gdb.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}

	marker := fileExists(pgImportMarker(dbPath))
	if marker {
		// An explicit import (panel DB import, `vpn-ui db-import`, a
		// deploy.sh rollback) asked for the SQLite file at dbPath to
		// BECOME the database. Wipe, recreate, load — any failure is hard,
		// because the caller choreographed a fallback around InitDB
		// reporting it.
		if err := wipePostgresSchema(gdb); err != nil {
			closeOnFail()
			return false, fmt.Errorf("postgres import: clearing the current database: %w", err)
		}
		if err := initModelsOn(gdb); err != nil {
			closeOnFail()
			return false, fmt.Errorf("postgres import: creating schema: %w", err)
		}
		if err := migrateSQLiteFile(dbPath, gdb); err != nil {
			closeOnFail()
			return false, fmt.Errorf("postgres import failed: %w (remove %s to boot on the SQLite file at %s instead)", err, pgImportMarker(dbPath), dbPath)
		}
		finishSQLiteMigration(dbPath)
	} else if isPostgresFresh(gdb) {
		// First PostgreSQL boot for this install. Build the schema, then
		// adopt a data-bearing SQLite file if one sits at dbPath — this is
		// the automatic migration an ordinary panel update triggers.
		if err := initModelsOn(gdb); err != nil {
			closeOnFail()
			if forced == "postgres" || external {
				return false, fmt.Errorf("creating PostgreSQL schema: %w", err)
			}
			log.Printf("database: PostgreSQL schema creation failed (%v); staying on SQLite this boot", err)
			return false, nil
		}
		// Adopt the SQLite file whenever it holds a panel identity, not
		// only inbounds/clients: an install whose operator changed the
		// admin credentials or panel settings but never added an inbound
		// still carries state (users, settings) that a fresh PostgreSQL
		// seed would silently reset to admin/admin + defaults.
		if stats, ok := inspectDB(dbPath); ok && (stats.Users > 0 || stats.carriesData()) {
			if err := migrateSQLiteFile(dbPath, gdb); err != nil {
				log.Printf("database: SQLite -> PostgreSQL migration failed (%v); the SQLite file is untouched and the panel boots on it. It will retry on the next start.", err)
				// Clear the partial copy so the retry starts from an
				// empty schema (the fresh check also treats empty
				// tables as fresh, so even a failed wipe retries).
				if werr := wipePostgresSchema(gdb); werr != nil {
					log.Printf("database: clearing the partial PostgreSQL copy failed (%v); the empty-tables check will still retry the migration", werr)
				}
				closeOnFail()
				return false, nil
			}
			finishSQLiteMigration(dbPath)
		} else {
			log.Printf("database: PostgreSQL initialized (fresh install, nothing to migrate)")
		}
	}

	db = gdb
	engineKind = enginePostgres
	return true, nil
}

// isPostgresFresh reports whether this PostgreSQL holds no panel yet: either
// the users table does not exist, or it (and inbounds) are empty — the state
// a failed first migration leaves behind, which must be retried rather than
// mistaken for an established database.
func isPostgresFresh(gdb *gorm.DB) bool {
	if !gdb.Migrator().HasTable(&model.User{}) {
		return true
	}
	var users, inbounds int64
	_ = gdb.Model(&model.User{}).Count(&users).Error
	_ = gdb.Model(&model.Inbound{}).Count(&inbounds).Error
	return users == 0 && inbounds == 0
}

// openPostgresGorm opens and waits for PostgreSQL to answer. gorm.Open is
// lazy with the pgx driver, so without the ping loop a starting server
// looks identical to a dead one.
func openPostgresGorm(dsn string) (*gorm.DB, error) {
	var gormLogger logger.Interface
	if config.IsDebug() {
		gormLogger = logger.Default
	} else {
		gormLogger = logger.Discard
	}
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: gormLogger})
	if err != nil {
		return nil, err
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, err
	}
	var lastErr error
	for i := 0; i < 60; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		lastErr = sqlDB.PingContext(ctx)
		cancel()
		if lastErr == nil {
			return gdb, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	_ = sqlDB.Close()
	return nil, fmt.Errorf("PostgreSQL did not answer within 30s: %w", lastErr)
}

// wipePostgresSchema empties a PostgreSQL database by dropping and
// recreating the public schema. Used by the import path (replace all data)
// and to clear a partial first migration.
func wipePostgresSchema(gdb *gorm.DB) error {
	if err := gdb.Exec("DROP SCHEMA public CASCADE").Error; err != nil {
		return err
	}
	return gdb.Exec("CREATE SCHEMA public").Error
}

// migrateSQLiteFile copies every panel table from the SQLite file at
// dbPath into gdb (PostgreSQL), verifies row counts, and resets the serial
// sequences. It does not touch the SQLite file beyond reading it, and it
// does not rename it: finishSQLiteMigration does that, only after this
// returns success.
func migrateSQLiteFile(dbPath string, gdb *gorm.DB) error {
	src, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=10000"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return fmt.Errorf("opening the SQLite source: %w", err)
	}
	defer func() {
		if sqlDB, e := src.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}()
	if err := copyAllTables(src, gdb); err != nil {
		return err
	}
	if err := verifyTableCounts(src, gdb); err != nil {
		return err
	}
	if err := resetPostgresSequences(gdb); err != nil {
		return err
	}
	return nil
}

// finishSQLiteMigration runs after a successful SQLite -> PostgreSQL load:
// the import marker is consumed and the SQLite file is renamed aside with a
// timestamp (kept, never deleted — it is the operator's rollback). The
// rename also removes dbPath from the picture so no later boot mistakes the
// old file for a database that still needs migrating.
func finishSQLiteMigration(dbPath string) {
	_ = os.Remove(pgImportMarker(dbPath))
	if _, err := os.Stat(dbPath); err != nil {
		return
	}
	aside := dbPath + ".pre-postgres-" + time.Now().Format("20060102-150405")
	if err := os.Rename(dbPath, aside); err != nil {
		_ = copyFile(dbPath, aside)
	}
	// The moved file's WAL/SHM are named after dbPath, not after the aside
	// name; leaving them would pair a foreign WAL with whatever lands at
	// dbPath next.
	RemoveSidecars(dbPath)
	log.Printf("database: migrated SQLite -> PostgreSQL; previous SQLite file kept at %s", aside)
}

// copyAllTables copies every model table from src to dst, struct to struct.
// Associations are omitted on write (the rows are the flat records; relation
// fields come back empty from a plain Find and must not be re-saved).
func copyAllTables(src, dst *gorm.DB) error {
	for _, m := range allModels() {
		t := reflect.TypeOf(m)
		if t.Kind() != reflect.Ptr {
			return fmt.Errorf("copy: model %T is not a pointer", m)
		}
		slicePtr := reflect.New(reflect.SliceOf(t))
		if err := src.Find(slicePtr.Interface()).Error; err != nil {
			return fmt.Errorf("copy: reading %T from the source: %w", m, err)
		}
		rows := slicePtr.Elem()
		if rows.Len() == 0 {
			continue
		}
		if err := dst.Omit(clause.Associations).CreateInBatches(rows.Interface(), 500).Error; err != nil {
			return fmt.Errorf("copy: writing %T to the destination: %w", m, err)
		}
	}
	return nil
}

// verifyTableCounts is the migration's seatbelt: every table must hold the
// same number of rows on both sides before the SQLite file is renamed away.
func verifyTableCounts(src, dst *gorm.DB) error {
	for _, m := range allModels() {
		var a, b int64
		if err := src.Model(m).Count(&a).Error; err != nil {
			return fmt.Errorf("verify: counting %T in the source: %w", m, err)
		}
		if err := dst.Model(m).Count(&b).Error; err != nil {
			return fmt.Errorf("verify: counting %T in the destination: %w", m, err)
		}
		if a != b {
			return fmt.Errorf("verify: row count mismatch for %T (source %d, destination %d)", m, a, b)
		}
	}
	return nil
}

// resetPostgresSequences advances every serial sequence past the copied
// ids. Bulk-inserting explicit ids does not move PostgreSQL's sequences, so
// without this the first post-migration insert reuses id 1 and collides.
func resetPostgresSequences(gdb *gorm.DB) error {
	if !strings.EqualFold(gdb.Dialector.Name(), "postgres") {
		return nil
	}
	for _, m := range allModels() {
		sch, err := schema.Parse(m, &sync.Map{}, gdb.NamingStrategy)
		if err != nil {
			return fmt.Errorf("sequences: parsing %T: %w", m, err)
		}
		for _, field := range sch.Fields {
			if !field.PrimaryKey {
				continue
			}
			var seq sql.NullString
			err := gdb.Raw("SELECT pg_get_serial_sequence(?, ?)",
				`"`+sch.Table+`"`, field.DBName).Scan(&seq).Error
			if err != nil {
				return fmt.Errorf("sequences: locating the sequence for %s.%s: %w", sch.Table, field.DBName, err)
			}
			if !seq.Valid || seq.String == "" {
				continue // not a serial column (composite/natural PK)
			}
			var maxID int64
			if err := gdb.Raw(`SELECT COALESCE(MAX("` + field.DBName + `"), 1) FROM "` + sch.Table + `"`).Scan(&maxID).Error; err != nil {
				return fmt.Errorf("sequences: reading max %s.%s: %w", sch.Table, field.DBName, err)
			}
			if err := gdb.Exec("SELECT setval(?::regclass, ?)", seq.String, maxID).Error; err != nil {
				return fmt.Errorf("sequences: advancing %s: %w", seq.String, err)
			}
			log.Printf("database: sequence %s advanced to %d", seq.String, maxID)
		}
	}
	return nil
}

// ExportSQLiteSnapshot writes the live database to dest as a .db SQLite
// file — the panel's permanent backup format. On SQLite that is a
// checkpoint + file copy; on PostgreSQL a logical row copy into a fresh
// SQLite file. Either way the result is an ordinary .db an older panel (or
// the import path) can open.
func ExportSQLiteSnapshot(dest string) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if engineKind == engineSQLite {
		if err := Checkpoint(); err != nil {
			return err
		}
		return copyFile(currentDBPath, dest)
	}

	tmp := dest + ".exporting"
	_ = os.Remove(tmp)
	RemoveSidecars(tmp)
	dst, err := gorm.Open(sqlite.Open(tmp), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return fmt.Errorf("export: opening the snapshot file: %w", err)
	}
	fail := func(err error) error {
		if sqlDB, e := dst.DB(); e == nil {
			_ = sqlDB.Close()
		}
		_ = os.Remove(tmp)
		RemoveSidecars(tmp)
		return err
	}
	if err := initModelsOn(dst); err != nil {
		return fail(fmt.Errorf("export: creating the snapshot schema: %w", err))
	}
	if err := copyAllTables(db, dst); err != nil {
		return fail(err)
	}
	if sqlDB, e := dst.DB(); e == nil {
		_ = sqlDB.Close()
	}
	_ = os.Remove(dest)
	if err := os.Rename(tmp, dest); err != nil {
		return fmt.Errorf("export: placing the snapshot: %w", err)
	}
	return nil
}

// BeginPostgresImport stages a PostgreSQL import: the live handle is closed,
// the SQLite file at srcPath is copied to dbPath, and the import marker is
// written so the next InitDB wipes PostgreSQL and loads the file instead of
// booting the old data. The caller owns the fallback snapshot taken before
// this call (see server.landImportedDBPostgres) and re-stages it the same
// way if the load reports failure.
func BeginPostgresImport(dbPath, srcPath string) error {
	if err := CloseDB(); err != nil {
		log.Printf("database: closing the current handle before import failed (%v); continuing", err)
	}
	_ = os.Remove(dbPath)
	RemoveSidecars(dbPath)
	if err := copyFile(srcPath, dbPath); err != nil {
		return fmt.Errorf("staging the import file: %w", err)
	}
	if err := os.WriteFile(pgImportMarker(dbPath), []byte("import\n"), 0o644); err != nil {
		return fmt.Errorf("writing the import marker: %w", err)
	}
	return nil
}

// RequestPostgresImport only writes the import marker (deploy.sh does the
// same with touch). The SQLite file must already sit at dbPath.
func RequestPostgresImport(dbPath string) error {
	return os.WriteFile(pgImportMarker(dbPath), []byte("import\n"), 0o644)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ShutdownPostgres stops the bundled PostgreSQL iff this process started
// it. External servers are never ours to stop. Called from the panel's
// signal-driven shutdown; a hard kill leaves the server running, which the
// next boot simply reuses.
func ShutdownPostgres() {
	pgPlatformStopBundled()
}

// TeardownBundledPostgres is the uninstall inverse of ensureBundledPostgres:
// stop the bundled server (however it is running) and remove its data, run
// and bin directories plus the import marker. Returns the paths removed.
func TeardownBundledPostgres(dbPath string) []string {
	var removed []string
	if !pgBundledInitialized(dbPath) && !fileExists(pgBinDir(dbPath)) {
		return nil
	}
	pgPlatformStopBundledFor(dbPath)
	for _, p := range []string{pgDataDir(dbPath), pgRunDir(dbPath), pgBinDir(dbPath), pgImportMarker(dbPath)} {
		if err := os.RemoveAll(p); err == nil {
			removed = append(removed, p)
		}
	}
	// The asides finishSQLiteMigration parked (vpn-ui.db.pre-postgres-*)
	// are operator backups and deliberately stay.
	return removed
}

// ensureBundledPostgres and the stop helpers are platform files: the server
// lifecycle (dedicated user, setuid launch, pg_ctl) is Linux-only, like the
// rest of the panel. Non-Linux builds get stubs that report "unavailable",
// which openConfiguredDatabase already treats as stay-on-SQLite.
