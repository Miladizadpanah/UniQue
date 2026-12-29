#!/usr/bin/env bash
#
# build.sh — build the complete, self-contained vpn-ui binary. Run it, that's it.
#
#   ./build.sh            the full build, exactly as before
#   ./build.sh --help     every switch, with what it skips and what that costs
#
# The Xray core is pinned as a git submodule (third_party/Xray-core, at a fixed
# commit). On every run it syncs that submodule, builds the Xray core from it, and
# fetches the latest geo files — then compiles build/out/vpn-ui-<arch> with everything
# baked in via go:embed. warpcli.sh is committed project source
# (web/service/warpcli.sh) and embedded directly. The static VPN daemon bundle is
# pinned + slow to build, so it is reused when already present.
#
# Every switch has a matching environment variable (SKIP_CORE=1 and friends) and both
# still work: the switches are the documented surface, the env vars are what the older
# plan files and docs use. A switch wins over its env var, and a skip wins over a force.
#
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$REPO_ROOT"

usage() {
    cat <<'EOF'
vpn-ui build: compiles build/out/vpn-ui-<arch> with the Xray core, the geo data
files and the static VPN daemon bundle baked in.

Usage: ./build.sh [options]          # no options = the full build

Skip work (iterating on Go code):
  -q, --quick             --skip-submodules + --skip-core: recompile the panel from
                          everything already cached. The usual dev loop.
      --skip-submodules   don't touch third_party/*, build whatever is checked out
      --skip-core         reuse the cached Xray core AND geo files
      --skip-bundle       reuse the VPN daemon bundle even when it looks stale
      --skip-postgres     reuse the bundled PostgreSQL tarball even when it looks stale

Force work (picking up new upstream):
      --latest            move the submodules to their tracked branch TIPS and rebuild
                          the core from that. The new pin is left uncommitted; run
                          'git add third_party/<name>' to persist it for everyone else
      --update-submodules hard-sync the submodules back to the RECORDED pins,
                          discarding any local work in them
      --force-core        rebuild the Xray core even when the pin is unchanged
      --force-geo         re-download the geo files, skipping the not-modified check
      --force-bundle      rebuild the static daemon bundle (needs docker, slow)
      --force-postgres    re-download the bundled PostgreSQL server tarball
  -f, --force             all three --force-* above

What lands in the binary:
      --geo-lean          embed ONLY geoip.dat + geosite.dat, dropping the ~118MB of
                          country files; the panel then downloads one the first time
                          a routing rule names it
      --geo-only          refresh the geo files but don't rebuild the core
  -a, --arch GOARCH       target architecture (default: this host's 'go env GOARCH').
                          Cross-building needs a cgo cross compiler in CC

Other:
  -n, --dry-run           print what each step would do, then stop
      --no-color          plain output (same as NO_COLOR=1)
  -h, --help              this message

Environment (all still honored; the matching switch wins):
  SKIP_SUBMODULES  SKIP_CORE  SUBMODULES_LATEST  SUBMODULES_UPDATE
  CORE_FORCE  GEO_FORCE  GEO_LEAN  GEO_ONLY
  SKIP_POSTGRES  FORCE_POSTGRES  PG_VERSION (pinned PostgreSQL build)
  DOCKER_NET       extra 'docker run' flags for the daemon bundle (e.g.
                   --network=host when the default bridge is firewalled)
  XRAY_SRC         build the core from another local checkout
  XRAY_REPO/REF    fork URL / git ref for the fallback clone
  CC               cgo cross compiler, required by -a/--arch off this host's arch

Examples:
  ./build.sh                       full build (what a release ships)
  ./build.sh --quick               Go-only change: reuse the core and the bundle
  ./build.sh --latest              after pushing new Xray-core commits
  ./build.sh --dry-run             what this run would rebuild, without building it
  ./build.sh --geo-lean            ~118MB smaller binary, geo fetched on demand
EOF
}

# Parsing runs before the logging lib is sourced (--no-color has to land first), so
# errors here are plain. Exit 2 = bad usage, distinct from a failed build.
die() { printf 'build.sh: %s\n' "$*" >&2; exit 2; }

# Seed every knob from the environment, then let the switches overwrite it. This is
# what keeps 'SKIP_SUBMODULES=1 SKIP_CORE=1 ./build.sh' (all over the plan files)
# working unchanged alongside './build.sh --quick'.
SKIP_SUBMODULES="${SKIP_SUBMODULES:-0}"
SKIP_CORE="${SKIP_CORE:-0}"
SUBMODULES_LATEST="${SUBMODULES_LATEST:-0}"
SUBMODULES_UPDATE="${SUBMODULES_UPDATE:-0}"
# The bundle switches read the environment too, like every other switch here
# (the help text promises "every switch has a matching environment variable",
# and these two did not). The command-line form still wins.
  SKIP_BUNDLE="${SKIP_BUNDLE:-0}"
FORCE_BUNDLE="${FORCE_BUNDLE:-0}"
SKIP_POSTGRES="${SKIP_POSTGRES:-0}"
FORCE_POSTGRES="${FORCE_POSTGRES:-0}"
DRY_RUN=0
ARCH_FLAG=""

while (( $# )); do
    case "$1" in
        -h|--help)           usage; exit 0 ;;
        -q|--quick)          SKIP_SUBMODULES=1; SKIP_CORE=1 ;;
        --skip-submodules)   SKIP_SUBMODULES=1 ;;
        --skip-core)         SKIP_CORE=1 ;;
        --skip-bundle)       SKIP_BUNDLE=1 ;;
        --skip-postgres)     SKIP_POSTGRES=1 ;;
        --force-postgres)    FORCE_POSTGRES=1 ;;
        --latest)            SUBMODULES_LATEST=1 ;;
        --update-submodules) SUBMODULES_UPDATE=1 ;;
        # The force knobs are read by build/core/build.sh, a separate process, so they
        # have to be exported. A plain shell var would silently not reach it.
        --force-core)        export CORE_FORCE=1 ;;
        --force-geo)         export GEO_FORCE=1 ;;
        --force-bundle)      FORCE_BUNDLE=1 ;;
        -f|--force)          export CORE_FORCE=1 GEO_FORCE=1; FORCE_BUNDLE=1; FORCE_POSTGRES=1 ;;
        --geo-lean)          export GEO_LEAN=1 ;;
        --geo-only)          export GEO_ONLY=1 ;;
        # Both spellings, matching test_unit/run.sh's flags.
        -a|--arch)           [[ $# -ge 2 ]] || die "-a/--arch needs a GOARCH (amd64, arm64, ...)"; ARCH_FLAG="$2"; shift ;;
        --arch=*)            ARCH_FLAG="${1#*=}"; [[ -n "$ARCH_FLAG" ]] || die "--arch= needs a GOARCH (amd64, arm64, ...)" ;;
        -n|--dry-run)        DRY_RUN=1 ;;
        --no-color)          export NO_COLOR=1 ;;
        -*)                  die "unknown option '$1'. Run './build.sh --help' for the list." ;;
        *)                   die "unexpected argument '$1', this script takes options only. Run './build.sh --help'." ;;
    esac
    shift
done

command -v go >/dev/null 2>&1 || die "no 'go' in PATH. The panel, the Xray core and the arch default all need the Go toolchain."
HOST_ARCH="$(go env GOARCH)"
ARCH="${ARCH_FLAG:-$HOST_ARCH}"
# sqlite needs cgo, so a build for another GOARCH invokes a C compiler for THAT arch.
# Without CC set, go reaches for the host gcc and dies pages deep in linker errors
# that say nothing about the real cause. Say it here instead.
if [[ "$ARCH" != "$HOST_ARCH" && -z "${CC:-}" ]]; then
    die "cross-building for '$ARCH' on '$HOST_ARCH' needs a cgo cross compiler, e.g.: CC=aarch64-linux-gnu-gcc ./build.sh --arch $ARCH"
fi

# Colored logging (step/ok/info/warn/err). Falls back to plain echo if the shared
# lib is ever missing, so the build never breaks on it.
# shellcheck source=build/lib/log.sh
source "$REPO_ROOT/build/lib/log.sh" 2>/dev/null || { step(){ echo "==> $*"; }; ok(){ echo "  - $*"; }; info(){ echo "  $*"; }; warn(){ echo "  ! $*" >&2; }; err(){ echo "  x $*" >&2; }; hr(){ :; }; }

# A skip beats a force, because the forced step is the one that doesn't run at all.
# Combining them is never what someone meant, and the loser would otherwise be a
# silent no-op, the exact failure mode that makes a flag-heavy script untrustworthy.
if (( SKIP_SUBMODULES )) && (( SUBMODULES_LATEST || SUBMODULES_UPDATE )); then
    warn "--skip-submodules wins: the submodule step doesn't run, so --latest/--update-submodules do nothing"
fi
if (( SKIP_CORE )) && [[ "${CORE_FORCE:-0}" == "1" || "${GEO_FORCE:-0}" == "1" || "${GEO_ONLY:-0}" == "1" ]]; then
    warn "--skip-core wins: the core step doesn't run, so --force-core/--force-geo/--geo-only do nothing"
fi
if (( SKIP_POSTGRES && FORCE_POSTGRES )); then
    warn "--skip-postgres wins over --force-postgres: the bundled PostgreSQL tarball is left as it is"
    FORCE_POSTGRES=0
fi
if (( SKIP_BUNDLE && FORCE_BUNDLE )); then
    warn "--skip-bundle wins over --force-bundle: the daemon bundle is left as it is"
    # Drop it rather than just ignore it: --force-bundle marks the bundle stale, and
    # the skip path would then report a perfectly good bundle as stale.
    FORCE_BUNDLE=0
fi

# --dry-run executes nothing: each step reports the decision it WOULD take and the
# run stops before the compile. Every staleness check below is read-only, so the plan
# printed here is the plan a real run follows.
do_run() {
    if (( DRY_RUN )); then info "would run: $*"; return 0; fi
    "$@"
}

hr
step "vpn-ui build ${_CD:-}(${ARCH})${_CR:-}"
hr
if (( DRY_RUN )); then info "dry run: nothing is fetched, built or written"; fi

# 0. Pinned upstream (third_party/Xray-core). Clone it
#    ONCE, then reuse. `git submodule status` prefixes a line with '-' when a
#    submodule is uninitialised and '+' when checked out at a different commit
#    than recorded; a leading space means it already matches the pin and there's
#    nothing to fetch. So we only sync when something actually needs it — repeat
#    builds don't re-clone/re-fetch. Use --update-submodules to force a sync
#    (e.g. after bumping a pin), or --skip-submodules to skip entirely.
if [[ "$SKIP_SUBMODULES" != "1" && -f .gitmodules ]]; then
    if [[ "$SUBMODULES_LATEST" == "1" ]]; then
        # --remote fetches each submodule's tracked branch (branch= in .gitmodules)
        # and moves the working tree to its tip — this is how new upstream commits
        # (e.g. a freshly-pushed Xray-core) actually get pulled in. The core rebuild
        # in step 1 then triggers automatically because the .xray.commit marker no
        # longer matches the new HEAD. The parent's recorded pin is left dirty on
        # purpose; commit third_party/* yourself to persist the bump.
        step "pulling LATEST upstream submodule commits (--latest)"
        do_run git submodule update --init --remote --recursive
        info "submodules moved to branch tips — 'git add third_party/*' + commit to persist the new pin"
    elif [[ "$SUBMODULES_UPDATE" == "1" ]]; then
        step "syncing pinned submodules (--update-submodules)"
        do_run git submodule update --init --recursive
    # Capture ONCE into a variable and match with a here-string. Piping into `grep -q`
    # is broken under this script's `set -o pipefail`: grep exits at the first match,
    # git gets SIGPIPE, and the pipeline reports 141 even though the pattern matched,
    # so the check silently evaluated FALSE and this whole block never ran.
    elif sub_status="$(git submodule status --recursive 2>/dev/null || true)"; grep -q '^-' <<<"$sub_status"; then
        # '-' means NOT INITIALISED (fresh clone): there is nothing local to lose, so
        # checking it out at the recorded pin is always safe.
        step "initialising submodules"
        do_run git submodule update --init --recursive
    elif grep -q '^+' <<<"$sub_status"; then
        # '+' means the submodule sits at a DIFFERENT commit than the parent's recorded
        # pin — i.e. someone has local work there (a patch to the Xray-core or telemt
        # fork). `git submodule update` would hard-reset it back to the pin and the build
        # would silently produce a binary WITHOUT that patch, which is exactly how the
        # telemt patches were lost once before. Never rewind implicitly: build what is
        # checked out and say so. Use --update-submodules to force the reset on purpose.
        warn "submodule(s) AHEAD of the recorded pin — building what is checked out, NOT rewinding:"
        grep '^+' <<<"$sub_status" | sed 's/^/    /' || true
        warn "commit the gitlink (git add third_party/<name>) to persist this, or --update-submodules to discard it"
    else
        ok "submodules already at pinned commits — skipping clone/sync"
    fi
else
    ok "submodules: skipped, building whatever is checked out"
fi

# 1. Xray core (built from the pinned third_party/Xray-core submodule) + latest geo.
if [[ "$SKIP_CORE" != "1" ]]; then
    step "Xray core (third_party/Xray-core) + geo files"
    do_run bash build/core/build.sh "$ARCH"
else
    ok "Xray core + geo files: reusing the cached copies"
fi

# Free space for the daemon bundle.
#
# The bundle is built inside Docker: it pulls Alpine images, compiles openvpn,
# ocserv, libreswan, strongswan, accel-ppp and sstpc from source, and keeps
# every layer. On a runner with little room the build dies half-way with a
# "no space left on device" from somewhere inside a container, which says
# nothing about the real cause. Checked HERE, before the expensive part, so
# the failure names itself.
#
# The threshold is deliberately generous: it covers the images, the build
# trees, the archives and the final binary together.
_bundle_free_gb="$(df -BG --output=avail "$REPO_ROOT" 2>/dev/null | tail -1 | tr -dc '0-9')"
if [[ -n "$_bundle_free_gb" ]] && (( _bundle_free_gb < 12 )); then
    die "not enough free disk space for the daemon bundle: ${_bundle_free_gb}GB available, 12GB needed. Free some space (docker system prune -a) and build again."
fi
if [[ -n "$_bundle_free_gb" ]]; then
    ok "free disk space: ${_bundle_free_gb}GB"
fi

# 2. Static VPN daemon bundle (built in Docker/Alpine — pinned + slow, so cached).
#    The cache is keyed on the artifacts themselves: every bundle added since the
#    original build is named here, so a checkout that predates one still picks it
#    up instead of quietly shipping a binary that is missing a whole protocol.
#    Each entry is either a .tgz relocatable tree or a flat binary, by its own name.
#
#    The list is COMPLETE on purpose. It was missing pppd-bundle.tgz, xl2tpd,
#    xl2tpd-control, pptpd, pptpctrl, ocserv, ocserv-worker and occtl, so a
#    cache from an older checkout passed the check while the binary it produced
#    shipped WITHOUT those protocols — the panel would offer an L2TP/IPsec or
#    OpenConnect server it could not actually start. backend.Daemons is the
#    authoritative list of the flat ones; the .tgz trees have no other manifest,
#    so they are named here.
BUNDLE_ARTIFACTS=(
    # Relocatable trees (a daemon that dlopens plugins or shared libraries).
    pppd-bundle.tgz         # PPP daemon + the plugins it dlopens
    libreswan-bundle.tgz     # IPsec, ALL_ALGS / MODP1024
    accel-ppp-bundle.tgz     # SSTP server
    strongswan-bundle.tgz    # IKEv2
    sstpc-bundle.tgz         # SSTP client (a tree: sstpc needs a dlopen'd OpenSSL provider)

    # Flat static binaries — servers.
    xl2tpd                  # L2TP server
    xl2tpd-control
    openvpn                 # OpenVPN server/client
    pptpd                   # PPTP server
    pptpctrl
    ocserv                  # OpenConnect server
    ocserv-worker
    occtl

    # Flat static binaries — clients.
    telemt                  # MTProto Proxy
    pptp                    # PPTP client
    openconnect              # OpenConnect client

    # Not ELFs: the routing/DNS hook openconnect delegates to, and the PPP
    # plugin sstpc cannot handshake without.
    vpnc-script
    sstp-pppd-plugin.so
)
bundle_stale=0
if (( FORCE_BUNDLE )); then
    bundle_stale=1
elif ! compgen -G "backend/bin/$ARCH/*" > /dev/null 2>&1; then
    bundle_stale=1
else
    for a in "${BUNDLE_ARTIFACTS[@]}"; do
        [[ -f "backend/bin/$ARCH/$a" ]] || { bundle_stale=1; info "bundle artifact missing: $a"; }
    done
    # Presence is not enough for openvpn: a bundle built before compression was
    # turned on has the file but cannot dial a server that insists on comp-lzo,
    # and an existence-only check would keep that binary forever. --version exits
    # non-zero by design, hence the `|| true`.
    if [[ -x "backend/bin/$ARCH/openvpn" && "$ARCH" == "$HOST_ARCH" ]]; then
        ovpn_ver="$("backend/bin/$ARCH/openvpn" --version 2>&1 || true)"
        for feat in "[LZO]" "[LZ4]"; do
            if [[ "$ovpn_ver" != *"$feat"* ]]; then
                bundle_stale=1
                info "bundled openvpn was built without $feat"
            fi
        done
    fi
fi
if (( SKIP_BUNDLE )); then
    # Worth a warning, not a quiet skip: the bundle is what carries whole protocols,
    # and a binary built past a stale one is missing a daemon with nothing at runtime
    # to say so.
    if (( bundle_stale )); then
        warn "--skip-bundle: the daemon bundle is stale or incomplete, so this binary may be MISSING a protocol"
    else
        ok "VPN daemon bundle already present, skipping"
    fi
elif (( bundle_stale )); then
    step "VPN daemon bundle"
    if (( FORCE_BUNDLE )); then info "--force-bundle: rebuilding regardless of the cache"; fi
    do_run bash build/backend/build.sh "$ARCH"
else
    ok "VPN daemon bundle already present, skipping"
fi

# 2b. Bundled PostgreSQL server (the database the panel migrates onto; the
#     tarball is cached like the daemon bundle and skipped for arches
#     without a relocatable upstream build).
if (( SKIP_POSTGRES )); then
    if [[ ! -f "pgbundle/pg/$ARCH/postgres.tar.gz" && ( "$ARCH" == "amd64" || "$ARCH" == "arm64" ) ]]; then
        warn "--skip-postgres: no PostgreSQL tarball is cached for $ARCH, so this binary will run on SQLite"
    else
        ok "PostgreSQL bundle: reusing the cached tarball"
    fi
else
    step "PostgreSQL bundle"
    if (( FORCE_POSTGRES )); then info "--force-postgres: re-downloading regardless of the cache"; fi
    do_run env PG_FORCE="$FORCE_POSTGRES" bash build/postgres/build.sh "$ARCH"
fi

# 3. Panel binary (cgo required for sqlite). Output goes to build/out/.
#
# go:embed copies the .sh files byte-for-byte into the binary. A CRLF
# checkout (core.autocrlf=true) would bake a CR into the embedded
# management menu and break `set -euo pipefail` on Linux. .gitattributes
# pins *.sh to LF; this guard strips any stray CR before compiling.
OUT_DIR="$REPO_ROOT/build/out"
OUT_BIN="$OUT_DIR/vpn-ui-$ARCH"
step "compiling vpn-ui"
if (( DRY_RUN )); then
    info "would run: normalize *.sh (strip CR), then CGO_ENABLED=1 GOARCH=$ARCH go build -o build/out/vpn-ui-$ARCH main.go"
    hr
    ok "dry run: nothing was built"
    hr
    exit 0
fi
find "$REPO_ROOT" -name '*.sh' -not -path '*/build/*' -print0 2>/dev/null \
    | xargs -0 sed -i 's/\r$//' 2>/dev/null || true
mkdir -p "$OUT_DIR"

# Compile the panel itself. cgo is required: the native VPN daemons and the
# xray core are linked in, so the binary only builds with CGO_ENABLED=1.
#
# -ldflags stamps the panel's own repo so the in-panel self-updater
# (config.GetPanelRepo / web/service/panelupdate.go) downloads the next release
# from THIS fork rather than the upstream it was forked from. Derive it from
# the remote that actually publishes these releases; fall back to the upstream
# name when the remote is not configured (e.g. a local-only build).
#
# VPNUI_REPO overrides the derivation. The release workflow sets it to
# github.repository, because the derivation reads the "origin" remote — and
# "origin" is whatever the CLONE was pointed at, which in this project is NOT
# always the repository that publishes the release. A binary stamped with the
# wrong repo downloads its updates from the wrong place.
UPSTREAM_REPO="Miladizadpanah/UniQue"
STAMP_REPO="${VPNUI_REPO:-}"
if [[ -z "$STAMP_REPO" ]]; then
    # Derive owner/name from the origin remote: strip the scheme+host prefixes
    # (https://github.com/  or  git@github.com:) and the trailing .git. Two plain
    # sed steps, no command-substitution-in-string quoting.
    REMOTE_URL="$(git remote get-url origin 2>/dev/null || true)"
    STAMP_REPO="${REMOTE_URL#https://github.com/}"
    STAMP_REPO="${STAMP_REPO#git@github.com:}"
    STAMP_REPO="${STAMP_REPO%.git}"
fi
if [[ -z "$STAMP_REPO" ]]; then
    STAMP_REPO="$UPSTREAM_REPO"
fi
LDFLAGS="-X github.com/mhsanaei/3x-ui/v2/config.panelRepoDefault=$STAMP_REPO"
info "stamping in-panel updater repo: $STAMP_REPO"
# ------------------------------------------------------------------------
# CPU compatibility: build for the OLDEST x86-64 CPU.
#
# Three layers must all agree, because ANY one of them carrying an
# AVX2/SSE4.2 requirement makes the kernel reject the binary on an old
# server with "CPU ISA level is lower than required":
#
#   1. GOAMD64=v1        -> the Go compiler emits only baseline x86-64.
#   2. CFLAGS/CCFLAGS   -> the cgo C compiler (gcc) targets x86-64 baseline,
#                          NOT -march=native (which is what modern CI images
#                          use by default).
#   3. GNU property note -> modern linkers stamp a .note.gnu.property that
#                          says "requires x86-64-v2/v3". We strip it after
#                          the build so the kernel's execve check passes.
# ------------------------------------------------------------------------
# The x86-64 baseline trio below is amd64-ONLY: -march=x86-64 is fatal to a
# foreign-arch C compiler (aarch64-gcc rejects it outright), and GOAMD64 means
# nothing off amd64. Other arches get their own floor instead: GOARM=7 pins
# 32-bit ARM to the ARMv7 baseline every supported board has.
if [[ "$ARCH" == "amd64" ]]; then
    export GOAMD64=v1
    # C compiler: force baseline x86-64 for all cgo/C builds (sqlite, openvpn
    # headers, etc.). This is the #1 cause of the CPU ISA error when it is
    # missing, because the CI image's default is -march=native.
    export CGO_CFLAGS="-march=x86-64 -O2"
    export CGO_CXXFLAGS="-march=x86-64 -O2"
elif [[ "$ARCH" == "arm" ]]; then
    export GOARM=7
    # Align the C compiler's arch/FPU/mode attributes with Go's GOARM=7
    # objects. Ubuntu's gnueabihf gcc defaults to armv7-a+fp+Thumb, and
    # binutils' ld.bfd asserts out (elf32-arm.c) at link time when the C
    # objects' .arch/.fpu attributes disagree with the Go objects'.
    export CGO_CFLAGS="-march=armv7-a -mfloat-abi=hard -mfpu=vfpv3-d16 -marm -O2"
    export CGO_CXXFLAGS="$CGO_CFLAGS"
    # GNU ld.bfd (2.46 in CI, but the bug predates it) aborts with
    # "assertion fail ../../bfd/elf32-arm.c:9783" when merging
    # .ARM.attributes across Go + gcc objects of a large cgo binary.
    # lld merges attributes leniently and links the same objects fine,
    # so prefer it whenever it is installed (CI installs the lld package
    # for this leg; local builds without it fall back to ld.bfd).
    if command -v ld.lld >/dev/null 2>&1; then
        export CGO_LDFLAGS="-fuse-ld=lld"
    fi
fi
CGO_ENABLED=1 GOARCH="$ARCH" go build -ldflags "$LDFLAGS" -o "$OUT_BIN" main.go

# Strip the GNU property note (x86-64-v2/v3 CPU requirement) so the binary
# runs on pre-AVX2 server CPUs. The note lives in a .note.gnu.property
# section; we zero out the x86 ISA-level requirement bytes. If the section
# is absent there is nothing to do. amd64-only: no other arch stamps it.
if [[ "$ARCH" == "amd64" ]]; then
    if command -v patchelf >/dev/null 2>&1; then
        patchelf --clear-notes "$OUT_BIN" 2>/dev/null || true
    elif command -v objcopy >/dev/null 2>&1; then
        # Fallback: drop the note section entirely.
        objcopy --remove-section=.note.gnu.property "$OUT_BIN" 2>/dev/null || true
    fi
    info "CPU-compat: GOAMD64=v1 + cgo -march=x86-64 + GNU property note stripped"
fi

hr
ok "done: ${_CB:-}$(ls -lh "$OUT_BIN" | awk '{print $5}')${_CR:-} -> ${_CB:-}build/out/vpn-ui-${ARCH}${_CR:-}"
info "run it:  ./build/out/vpn-ui-${ARCH}"
hr
