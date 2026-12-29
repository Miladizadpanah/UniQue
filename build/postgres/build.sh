#!/usr/bin/env bash
#
# build/postgres/build.sh — fetch the pinned relocatable PostgreSQL server
# tree, trim it to what the panel drives, smoke-test it, and place the
# tarball where pgbundle's go:embed picks it up (pgbundle/pg/<arch>/).
#
#   bash build/postgres/build.sh <GOARCH>
#
# The panel migrates its database onto this bundled PostgreSQL automatically
# (database.InitDB), so the server ships INSIDE the binary rather than coming
# from the host's package manager: one tested version, every distro, no
# operator step. Upstream tarballs are the theseus-rs/postgresql-binaries
# releases (built relocatable: binaries find their lib/share relative to the
# executable, which is exactly what an embedded tree needs).
#
# Only amd64/arm64 have upstream relocatable builds. Every other GOARCH
# warns and skips — those panel builds keep running on SQLite.
#
# Env:
#   PG_VERSION   upstream version to pin (default below)
#   PG_FORCE=1   re-download even when the cached tarball matches the pin
#
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"

# shellcheck source=../lib/log.sh
source "$REPO_ROOT/build/lib/log.sh" 2>/dev/null || { step(){ echo "==> $*"; }; ok(){ echo "  - $*"; }; info(){ echo "  $*"; }; warn(){ echo "  ! $*"; }; err(){ echo "  x $*"; }; hr(){ :; }; }

GOARCH="${1:-$(go env GOARCH 2>/dev/null || uname -m)}"
PG_VERSION="${PG_VERSION:-17.12.0}"
PG_FORCE="${PG_FORCE:-0}"

declare -A TUPLE=(
    [amd64]="x86_64-unknown-linux-gnu"
    [arm64]="aarch64-unknown-linux-gnu"
)
tuple="${TUPLE[$GOARCH]:-}"
if [[ -z "$tuple" ]]; then
    warn "no relocatable PostgreSQL build for '$GOARCH' — the panel will run on SQLite there"
    exit 0
fi

OUT_DIR="$REPO_ROOT/pgbundle/pg/$GOARCH"
OUT="$OUT_DIR/postgres.tar.gz"
mkdir -p "$OUT_DIR"

if [[ "$PG_FORCE" != "1" && -f "$OUT" && -f "$OUT_DIR/.version" && "$(cat "$OUT_DIR/.version")" == "$PG_VERSION" ]]; then
    ok "PostgreSQL $PG_VERSION ($GOARCH) already bundled — skipping"
    exit 0
fi

asset="postgresql-${PG_VERSION}-${tuple}.tar.gz"
url="https://github.com/theseus-rs/postgresql-binaries/releases/download/${PG_VERSION}/${asset}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

step "PostgreSQL $PG_VERSION ($GOARCH) from $url"
curl -fsSL --retry 3 -o "$tmp/$asset" "$url" \
    || { err "download failed: $url"; exit 1; }

# Integrity: upstream publishes a .sha256 next to the tarball. A mismatch (or
# a missing checksum asset for the pinned version) aborts the build — a
# database server is the last binary to accept on faith.
expected="$(curl -fsSL --retry 3 "${url}.sha256" | awk '{print $1}')"
actual="$(sha256sum "$tmp/$asset" | awk '{print $1}')"
if [[ -z "$expected" || "$expected" != "$actual" ]]; then
    err "sha256 mismatch for $asset (expected ${expected:-none}, got $actual)"
    exit 1
fi
ok "sha256 verified"

mkdir -p "$tmp/extract"
tar -xzf "$tmp/$asset" -C "$tmp/extract"
# NOT `tar -tzf ... | head -1`: under pipefail, head closing the pipe makes
# tar die with SIGPIPE ("stdout: write error", exit 2) — exactly the
# bordered failure this must not be. The listing is a few hundred lines;
# materialize it and read the first entry from the file.
tar -tzf "$tmp/$asset" > "$tmp/listing.txt"
rootdir="$(head -1 "$tmp/listing.txt" | cut -d/ -f1)"
root="$tmp/extract/$rootdir"
[[ -x "$root/bin/initdb" && -x "$root/bin/postgres" ]] \
    || { err "unexpected tarball layout: no bin/initdb under $rootdir"; exit 1; }

# Trim to the runtime the panel drives. Headers/docs/man pages never run;
# of the binaries only the server trio, psql (smoke test + operator),
# pg_isready and pg_dump (logical backups) stay.
rm -rf "$root/include" "$root/share/doc" "$root/share/man" 2>/dev/null || true
keep=" postgres initdb pg_ctl psql pg_isready pg_dump "
for bin in "$root"/bin/*; do
    name="$(basename "$bin")"
    case "$keep" in
        *" $name "*) ;;
        *) rm -rf "$bin" ;;
    esac
done
# Stripped symbols are dead weight inside an embed. `strip` is a host tool;
# this build runs natively for the two arches it serves.
if command -v strip >/dev/null 2>&1; then
    find "$root/bin" "$root/lib" -type f \( -name '*.so' -o -name '*.so.*' \) -exec strip {} + 2>/dev/null || true
    find "$root/bin" -type f -exec strip {} + 2>/dev/null || true
fi

pg_smoke() {
    local root="$1" work="$2"
    mkdir -p "$work/data" "$work/run"
    "$root/bin/initdb" -D "$work/data" -U vpnui --auth=trust -E UTF8 --locale=C --no-instructions >/dev/null 2>&1 || return 1
    "$root/bin/pg_ctl" -D "$work/data" -l "$work/pg.log" \
        -o "-k $work/run -c listen_addresses=" -w -t 30 start >/dev/null 2>&1 || return 1
    local ok=1
    "$root/bin/psql" -h "$work/run" -U vpnui -d postgres -tAc 'SELECT 1' 2>/dev/null | grep -qx 1 && ok=0
    "$root/bin/pg_ctl" -D "$work/data" -m fast -w -t 30 stop >/dev/null 2>&1 || true
    return $ok
}

host_machine="$(uname -m)"
native=0
[[ "$GOARCH" == "amd64" && "$host_machine" == "x86_64" ]] && native=1
[[ "$GOARCH" == "arm64" && "$host_machine" == "aarch64" ]] && native=1
if (( native )); then
    if [[ $EUID -eq 0 ]]; then
        # initdb/postgres refuse to run as root by design. The CI release
        # build runs as a normal user and DOES smoke-test; a root local build
        # skips with a warning rather than pretending it verified anything.
        warn "running as root: skipping the expand-and-run smoke test (initdb refuses root)"
    else
        step "smoke test: initdb + start + SELECT 1 (relocatability proof)"
        pg_smoke "$root" "$tmp/smoke" || { err "bundled PostgreSQL failed its smoke test — not shipping it embedded"; exit 1; }
        ok "smoke test passed"
    fi
else
    info "cross build for $GOARCH: smoke test runs on the release runner for that arch"
fi

# Only THIS arch's tarball may sit in the embed tree: pgbundle embeds the
# whole pg/ directory, so a previous arch's tarball would ship dead weight
# (tens of MB) inside the wrong binary.
for other in "$REPO_ROOT"/pgbundle/pg/*/postgres.tar.gz; do
    [[ "$other" == "$OUT" ]] && continue
    rm -f "$other" "$other.version" 2>/dev/null || true
    rm -f "$(dirname "$other")/.version" 2>/dev/null || true
done

tar -czf "$OUT" -C "$tmp/extract" "$rootdir"
printf '%s\n' "$PG_VERSION" > "$OUT_DIR/.version"
ok "bundled: $(du -h "$OUT" | cut -f1) -> pgbundle/pg/$GOARCH/postgres.tar.gz"
