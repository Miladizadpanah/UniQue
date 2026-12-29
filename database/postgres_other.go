//go:build !linux

package database

// Non-Linux builds have no bundled-server lifecycle: PostgreSQL refuses to
// run as root, on Linux the setuid launch solves that; elsewhere the panel
// simply reports the bundled server unavailable and openConfiguredDatabase
// stays on SQLite (an external VPNUI_DB_DSN still works, as the connection
// path is platform-neutral).

import "errors"

func ensureBundledPostgres(dbPath string) error {
	return errors.New("the bundled PostgreSQL server is only supported on Linux")
}

func pgPlatformStopBundled() {}

func pgPlatformStopBundledFor(dbPath string) {}
