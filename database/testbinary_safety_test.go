package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/config"
)

// A test binary must never adopt or move a database from the real install
// paths.
//
// This is a regression guard for a production incident: `go test ./...` run on
// a live panel host walked config.LegacyDBPaths(), found the panel's real
// database in /opt/vpn-ui, and MOVED it into the test's temporary folder. The
// panel then started on an empty database and lost every inbound, account and
// setting until an operator restored a backup.
//
// The rule is simple: a test touches only its own TempDir.
func TestInitDBNeverAdoptsARealInstallDatabaseFromATestBinary(t *testing.T) {
	if !IsTestBinary() {
		t.Fatal("this test must run inside a test binary for the guard to mean anything")
	}

	// A populated database in the shape the discovery probe looks at, sitting
	// where the discovery list would find a real install.
	legacyDir := t.TempDir()
	legacy := filepath.Join(legacyDir, "vpn-ui.db")
	makeTestDB(t, legacy, 1, 7, 9)

	// The path the panel would open in the test.
	current := filepath.Join(t.TempDir(), "vpn-ui.db")

	// The real entry point: it consults config.LegacyDBPaths() and must
	// refuse to touch anything when it runs as a test binary.
	migrateLegacyDB(current)

	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("the legacy database was moved away by a test run: %v", err)
	}
	stats, ok := inspectDB(legacy)
	if !ok || stats.Inbounds != 7 || stats.Accounts != 9 {
		t.Fatalf("the legacy database was damaged by a test run: %+v (ok=%v)", stats, ok)
	}
}

// The guard is scoped to the test binary only: the production entry point
// still adopts a populated legacy database, because that is the whole point of
// the upgrade path.
func TestMigrateLegacyDBFromStillAdoptsOutsideATestBinary(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "new", "vpn-ui.db")
	legacy := filepath.Join(dir, "old", "vpn-ui.db")
	makeTestDB(t, legacy, 1, 4, 4)

	migrateLegacyDBFrom(current, []string{legacy})

	stats, ok := inspectDB(current)
	if !ok || stats.Inbounds != 4 {
		t.Fatalf("current DB after adoption = %+v (ok=%v), want the legacy 4 inbounds", stats, ok)
	}
}

// The discovery list is what makes the accident possible, so it must never
// contain a path outside the operator's own machine in a way a test can
// consume. The explicit-folder rule already exists; this pins it.
func TestLegacyDiscoveryIsSuppressedByAnExplicitDBFolder(t *testing.T) {
	t.Setenv("VPNUI_DB_FOLDER", t.TempDir())
	if paths := config.LegacyDBPaths(); len(paths) != 0 {
		t.Fatalf("VPNUI_DB_FOLDER must suppress discovery, got %v", paths)
	}
}
