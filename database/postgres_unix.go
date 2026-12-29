//go:build linux

package database

// The bundled PostgreSQL lifecycle on Linux.
//
// PostgreSQL refuses to run as root, and the panel normally runs as root, so
// the whole server lifecycle (initdb, pg_ctl, and through pg_ctl the
// postmaster itself) runs under a dedicated unprivileged system user,
// `vpnui`, via setuid credentials. The panel (root) creates and owns the
// directories, hands them to that user, and talks to the server over a Unix
// socket in a 0700 directory — no TCP listener, no password, nothing for a
// firewall or a port scan to find.
//
// When the panel itself runs unprivileged (a dev build, a container running
// as a service user), the server simply runs as the invoking user.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mhsanaei/3x-ui/v2/pgbundle"
)

const pgSocketName = ".s.PGSQL.5432"

// ensureBundledPostgres makes the bundled server runnable and running:
// binaries extracted, data directory initialized, managed settings in place,
// postmaster answering on the socket. Idempotent within a process (later
// InitDB calls reuse the running server) and across processes (a server an
// earlier panel left running — or one that survived a SIGKILL — is reused,
// never double-started).
func ensureBundledPostgres(dbPath string) error {
	usr, err := ensureRunUser()
	if err != nil {
		return err
	}
	dataDir, runDir := pgDataDir(dbPath), pgRunDir(dbPath)

	// Binaries first: extraction is root-owned (the panel extracts) but the
	// files are world-executable, which is all the server user needs.
	binDir, err := pgbundle.ExtractTo(pgBinDir(dbPath))
	if err != nil {
		return fmt.Errorf("extracting the bundled PostgreSQL: %w", err)
	}
	if err := probeBinaries(usr, binDir); err != nil {
		return err
	}

	for _, d := range []string{dataDir, runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w", d, err)
		}
		if err := ensureDirOwner(d, usr); err != nil {
			return err
		}
	}
	if err := os.Chmod(dataDir, 0o700); err != nil {
		return fmt.Errorf("restricting %s: %w", dataDir, err)
	}

	if !fileExists(filepath.Join(dataDir, "PG_VERSION")) {
		if err := runInitdb(usr, binDir, dataDir); err != nil {
			return err
		}
	}
	if err := ensureManagedConf(dataDir, usr); err != nil {
		return err
	}

	srv := &bundledPostgresServer{
		dbPath:  dbPath,
		dataDir: dataDir,
		runDir:  runDir,
		binDir:  binDir,
		user:    usr,
	}
	if bundledServer != nil && bundledServer.startedByUs {
		srv.startedByUs = true
	}
	started := false
	if !serverResponding(runDir) {
		if err := startServer(srv); err != nil {
			return err
		}
		started = true
	}
	srv.startedByUs = srv.startedByUs || started
	bundledServer = srv
	log.Printf("database: bundled PostgreSQL %s (user %s)", map[bool]string{true: "started", false: "already running"}[started], usr.username)
	if err := ensureAppDatabase(dbPath); err != nil {
		return err
	}
	if err := verifyPanelDatabase(dbPath); err != nil {
		// The maintenance connection said the panel database exists (or
		// created it), yet the panel database itself refuses the
		// connection. Whatever answered on our socket is not serving
		// this data directory — a temporary server initdb left behind,
		// a postmaster from another install sharing the run dir, a
		// half-recovered cluster. Trusting the maintenance answer got
		// the caller no further than its own failed connect and left
		// the panel on SQLite for this boot; restart the server from
		// OUR data directory and ensure once more, so the server whose
		// databases were checked is the server being connected to.
		log.Printf("database: the PostgreSQL answering on %s is not serving the panel database (%v); restarting it from %s", runDir, err, dataDir)
		if serr := stopServer(srv); serr != nil {
			return fmt.Errorf("restarting the bundled PostgreSQL after the panel-database mismatch: stop: %w (original: %v)", serr, err)
		}
		if err := startServer(srv); err != nil {
			return err
		}
		srv.startedByUs = true
		bundledServer = srv
		if err := ensureAppDatabase(dbPath); err != nil {
			return err
		}
		if err := verifyPanelDatabase(dbPath); err != nil {
			return err
		}
	}
	return nil
}

// verifyPanelDatabase connects to the panel database itself — the exact
// connection the caller is about to make — and reports whether PostgreSQL
// answers on it. ensureAppDatabase's maintenance check cannot prove this:
// it talks to dbname=postgres on whatever is listening on the socket, and
// a listener that is not this data directory's postmaster (initdb's
// temporary server, a foreign install's server) can answer its EXISTS
// query honestly for its own cluster while our database is absent from it.
func verifyPanelDatabase(dbPath string) error {
	gdb, err := openPostgresGorm(bundledPostgresDSN(dbPath))
	if err != nil {
		return err
	}
	if sqlDB, e := gdb.DB(); e == nil {
		_ = sqlDB.Close()
	}
	return nil
}

// ensureAppDatabase creates the panel's database inside the bundled server
// when it does not exist yet. initdb only ever creates the maintenance
// database ("postgres"), so without this the panel's first connection to
// its own database fails with "database \"vpnui\" does not exist" on EVERY
// install — fresh or migrated. Idempotent (probed first), so it also heals
// a data directory whose previous boot died between server start and
// database creation.
func ensureAppDatabase(dbPath string) error {
	maintenanceDSN := fmt.Sprintf("host='%s' user=%s dbname=postgres sslmode=disable",
		strings.ReplaceAll(pgRunDir(dbPath), "'", `\'`), pgSuperUser)
	gdb, err := openPostgresGorm(maintenanceDSN)
	if err != nil {
		return fmt.Errorf("opening the bundled PostgreSQL maintenance connection: %w", err)
	}
	defer func() {
		if sqlDB, e := gdb.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}()
	var exists bool
	if err := gdb.Raw("SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = ?)", pgDBName).Scan(&exists).Error; err != nil {
		return fmt.Errorf("checking for the panel database %q: %w", pgDBName, err)
	}
	if exists {
		return nil
	}
	// pgDBName is a compile-time constant identifier; quote it anyway so the
	// statement stays correct if the constant ever gains a special character.
	if err := gdb.Exec(fmt.Sprintf(`CREATE DATABASE "%s"`, pgDBName)).Error; err != nil {
		return fmt.Errorf("creating the panel database %q: %w", pgDBName, err)
	}
	log.Printf("database: created the PostgreSQL panel database %q", pgDBName)
	return nil
}

// ensureRunUser resolves the account the server runs as, creating the
// dedicated system user when the panel is root and it does not exist yet.
func ensureRunUser() (*pgRunUser, error) {
	if os.Geteuid() != 0 {
		username := ""
		if cu, err := user.Current(); err == nil {
			username = cu.Username
		}
		return &pgRunUser{username: username, uid: os.Geteuid(), gid: os.Getegid()}, nil
	}
	if u, err := lookupRunUser(pgSuperUser); err == nil {
		return u, nil
	}
	// Create it through whichever account tool the distro ships: useradd on
	// glibc systems, busybox adduser on Alpine.
	attempts := [][]string{
		{"useradd", "--system", "--no-create-home", "--shell", "/usr/sbin/nologin", pgSuperUser},
		{"adduser", "-S", "-D", "-H", "-s", "/sbin/nologin", pgSuperUser},
	}
	var lastErr error
	for _, argv := range attempts {
		path, err := exec.LookPath(argv[0])
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		out, err := exec.CommandContext(ctx, path, argv[1:]...).CombinedOutput()
		cancel()
		if err == nil {
			break
		}
		lastErr = fmt.Errorf("%s: %v (%s)", argv[0], err, tailLines(string(out), 3))
	}
	if u, err := lookupRunUser(pgSuperUser); err == nil {
		return u, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no useradd/adduser available to create the %q account", pgSuperUser)
	}
	return nil, fmt.Errorf("the bundled PostgreSQL needs an unprivileged %q user and it could not be created: %w", pgSuperUser, lastErr)
}

// lookupRunUser resolves an existing account without creating anything.
func lookupRunUser(username string) (*pgRunUser, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return nil, err
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("user %q has non-numeric ids (%s/%s)", username, u.Uid, u.Gid)
	}
	return &pgRunUser{username: u.Username, uid: uid, gid: gid}, nil
}

// runAsCmd builds a command that runs as usr. Only root can setuid, and only
// root needs to: an unprivileged panel already IS the server user.
func runAsCmd(ctx context.Context, usr *pgRunUser, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if usr != nil && os.Geteuid() == 0 && usr.uid != 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: uint32(usr.uid), Gid: uint32(usr.gid)},
		}
	}
	return cmd
}

// probeBinaries runs `postgres --version` as the server user. It is the
// cheapest possible proof the extracted tree actually executes on this host
// (right arch, right libc) before initdb invests minutes in a data dir that
// would then refuse to start.
func probeBinaries(usr *pgRunUser, binDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := runAsCmd(ctx, usr, filepath.Join(binDir, "postgres"), "--version").CombinedOutput()
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			// The binaries are right there but the server account cannot
			// execute them — almost always a parent directory of the
			// install that %s cannot traverse (a 750 $HOME, say). Name
			// it, instead of the misleading "does not run on this host".
			return fmt.Errorf("the %s account cannot execute the bundled PostgreSQL binaries under %s (%v): a parent directory of the install is likely not traversable by it (installs under /opt do not have this problem)", usr.username, binDir, err)
		}
		return fmt.Errorf("the bundled PostgreSQL does not run on this host (%v: %s)", err, tailLines(string(out), 2))
	}
	return nil
}

func runInitdb(usr *pgRunUser, binDir, dataDir string) error {
	log.Printf("database: initializing the bundled PostgreSQL data directory at %s", dataDir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := runAsCmd(ctx, usr, filepath.Join(binDir, "initdb"),
		"-D", dataDir,
		"-U", pgSuperUser,
		"--auth=trust",
		"-E", "UTF8",
		"--locale=C",
		"--no-instructions",
	)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("initdb failed (%v): %s", err, tailLines(string(out), 5))
	}
	// initdb ran as the server user, so everything it created is already
	// correctly owned. The conf append below runs as the panel (root) and
	// re-owns its own writes.
	return nil
}

// ensureManagedConf pins listen_addresses = '' in postgresql.conf, once:
// without it the server would also open TCP 5432 on all interfaces — a
// database the panel never asked to expose. The socket DIRECTORY is passed
// at start time (pg_ctl -o) instead of being baked into the conf, so the
// data directory stays relocatable if the install folder moves.
// Re-running is a no-op (guarded by the marker comment); PostgreSQL takes
// the LAST occurrence of a setting, so even a hand-duplicated file behaves.
func ensureManagedConf(dataDir string, usr *pgRunUser) error {
	conf := filepath.Join(dataDir, "postgresql.conf")
	content, _ := os.ReadFile(conf)
	if strings.Contains(string(content), pgConfMarker) {
		return nil
	}
	settings := fmt.Sprintf(`
%s
listen_addresses = ''
`, pgConfMarker)
	f, err := os.OpenFile(conf, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("opening postgresql.conf: %w", err)
	}
	if _, err := f.WriteString(settings); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing postgresql.conf: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(conf, usr.uid, usr.gid); err != nil {
			return fmt.Errorf("handing postgresql.conf to %s: %w", usr.username, err)
		}
	}
	return nil
}

func startServer(srv *bundledPostgresServer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	logPath := filepath.Join(srv.runDir, "postgres.log")
	cmd := runAsCmd(ctx, srv.user, filepath.Join(srv.binDir, "pg_ctl"),
		"-D", srv.dataDir,
		"-l", logPath,
		"-o", "-k "+srv.runDir,
		"-w", "-t", "60",
		"start",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := tailLines(readFileString(logPath), 5)
		if tail == "" {
			tail = tailLines(string(out), 5)
		}
		return fmt.Errorf("starting the bundled PostgreSQL failed (%v): %s", err, tail)
	}
	return nil
}

// stopServer asks pg_ctl for a fast shutdown as the server user.
func stopServer(srv *bundledPostgresServer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := runAsCmd(ctx, srv.user, filepath.Join(srv.binDir, "pg_ctl"),
		"-D", srv.dataDir, "-m", "fast", "-w", "-t", "60", "stop",
	)
	_, err := cmd.CombinedOutput()
	return err
}

// pgPlatformStopBundled stops the server when this process started it.
func pgPlatformStopBundled() {
	if bundledServer == nil || !bundledServer.startedByUs {
		return
	}
	srv := bundledServer
	bundledServer = nil
	if err := stopServer(srv); err != nil {
		log.Printf("database: stopping the bundled PostgreSQL failed (%v); it will be reused on the next start", err)
		return
	}
	log.Printf("database: bundled PostgreSQL stopped")
}

// pgPlatformStopBundledFor stops the bundled server for dbPath at uninstall
// time, whether or not this process started it. Falls back to signaling the
// postmaster from postmaster.pid when pg_ctl/as-user is unavailable (the
// account may have been deleted first).
func pgPlatformStopBundledFor(dbPath string) {
	dataDir, runDir := pgDataDir(dbPath), pgRunDir(dbPath)
	if bundledServer != nil && bundledServer.dbPath == dbPath {
		pgPlatformStopBundled()
		bundledServer = nil
	}
	if serverResponding(runDir) {
		usr, uerr := lookupRunUser(pgSuperUser)
		if uerr != nil && os.Geteuid() != 0 {
			usr = &pgRunUser{uid: os.Geteuid(), gid: os.Getegid()}
			uerr = nil
		}
		stopped := false
		if uerr == nil {
			binDir := pgbundle.BinDir(pgBinDir(dbPath))
			if binDir != "" {
				srv := &bundledPostgresServer{dataDir: dataDir, runDir: runDir, binDir: binDir, user: usr}
				if err := stopServer(srv); err == nil {
					stopped = true
				} else {
					log.Printf("database: pg_ctl stop during uninstall failed (%v); signaling the postmaster directly", err)
				}
			}
		}
		if !stopped {
			signalPostmaster(dataDir)
		}
	}
	// Whatever owned it, this process no longer tracks a server.
	if bundledServer != nil && bundledServer.dbPath == dbPath {
		bundledServer = nil
	}
}

// signalPostmaster sends SIGINT (fast shutdown) to the postmaster named in
// postmaster.pid and waits briefly for it to exit. Last-resort stop for the
// uninstall path.
func signalPostmaster(dataDir string) {
	raw, err := os.ReadFile(filepath.Join(dataDir, "postmaster.pid"))
	if err != nil {
		return
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return
	}
	if err := syscall.Kill(pid, syscall.SIGINT); err != nil {
		log.Printf("database: signaling the PostgreSQL postmaster (pid %d) failed: %v", pid, err)
		return
	}
	for i := 0; i < 30; i++ {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	log.Printf("database: PostgreSQL postmaster (pid %d) did not exit after SIGINT; removing its data dir anyway", pid)
}

// serverResponding reports whether a PostgreSQL is accepting connections on
// our socket. A stale socket file without a listener refuses the dial, which
// is exactly the distinction start-up needs.
func serverResponding(runDir string) bool {
	conn, err := net.DialTimeout("unix", filepath.Join(runDir, pgSocketName), 2*time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// ensureDirOwner gives dir (and, when it is not already the server user's,
// everything under it) to usr. The panel runs as root and creates these
// directories; PostgreSQL insists the data directory belong to the user
// running the server.
func ensureDirOwner(dir string, usr *pgRunUser) error {
	if os.Geteuid() != 0 {
		return nil
	}
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) == usr.uid && int(sys.Gid) == usr.gid {
		return nil
	}
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if err := os.Chown(path, usr.uid, usr.gid); err != nil {
			return fmt.Errorf("handing %s to %s: %w", path, usr.username, err)
		}
		return nil
	})
}

func readFileString(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
