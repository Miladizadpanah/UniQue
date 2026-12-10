#!/bin/sh
#
# build/backend/fetch.sh — the download helper for the daemon-bundle recipes.
#
# WHY IT EXISTS
#   The daemon bundle is built inside disposable Alpine containers that fetch
#   their sources over the network. wget exits 4 on a NETWORK failure, and the
#   release build runs on a shared runner whose hiccups are not the project's
#   fault: one dropped connection failed the whole 2.8.1 release with nothing
#   but "exit code 4" to show for it.
#
# HOW IT IS USED
#   The recipes that download a tarball mount this file into their container
#   and source it:
#
#       docker run ... -v "$REPO_ROOT/build/backend/fetch.sh:/fetch.sh:ro" ...
#       # inside the recipe:
#       . /fetch.sh
#       fetch "https://example.org/src.tar.gz" "src.tar.gz"
#
#   It is ONE file, mounted into every container that needs it, on purpose: a
#   helper defined in the HOST shell is not visible inside `docker run ... sh
#   -euxc '...'`, and an earlier attempt at this fix defined the function in
#   exactly that wrong shell — the container died with "sh: fetch: not found".
#
# WHY IT IS POSIX sh
#   Every one of these recipes runs under busybox ash inside Alpine, so the
#   helper must not use bash-only syntax. It does not: no arrays, no [[ ]],
#   no local, no $'...'.
#
# WHY wget AND NOT curl
#   The Alpine recipes install wget (the GNU wget apk package) and the
#   commands are already written around it. Alpine's PATH puts /usr/bin before
#   /bin, so the apk-installed GNU wget wins over busybox's applet.
#
# WHY -T BUT NOT -t
#   Only the flags BOTH implementations understand are used: -q (quiet), -O
#   (output file), -T (timeout). busybox's wget has no "-t tries" flag, so a
#   helper that passed one would break if the busybox applet ever won the PATH
#   race. The retry count lives in this helper's own loop instead.
#
# WHY THERE IS A curl FALLBACK
#   Every recipe installs wget, but a helper that dies with "wget: command not
#   found" when a package list changes is a self-inflicted outage. curl is in
#   every Alpine image already, so the helper uses it when wget is missing.

# _fetch_once URL OUTPUT
#   One download attempt. Returns 0 on success, non-zero on any failure.
_fetch_once() {
    _f_url="$1"
    _f_out="$2"
    if command -v wget >/dev/null 2>&1; then
        wget -q -T 30 "$_f_url" -O "$_f_out"
    elif command -v curl >/dev/null 2>&1; then
        curl -fsSL --connect-timeout 30 -o "$_f_out" "$_f_url"
    else
        echo "FATAL: neither wget nor curl is available in this container" >&2
        return 127
    fi
}

# fetch URL OUTPUT
#   Downloads URL into OUTPUT, retrying up to 5 times with a growing backoff.
#   On success returns 0. If every attempt fails, prints the url that gave up
#   and returns 1 (the recipe's `set -e` then stops the build).
fetch() {
    _url="$1"
    _out="$2"
    _try=1
    while [ "$_try" -le 5 ]; do
        if _fetch_once "$_url" "$_out"; then
            return 0
        fi
        echo ":: download attempt $_try failed: $_url" >&2
        _try=$((_try + 1))
        sleep $((_try * 5))
    done
    echo "FATAL: could not download $_url after 5 attempts" >&2
    return 1
}

# fetch_git URL DIRECTORY [GIT_ARGS...]
#   Clones URL into DIRECTORY, retrying on a network failure. A clone that
#   half-succeeded is removed first, so a retry never inherits a broken tree.
fetch_git() {
    _url="$1"
    _dir="$2"
    shift 2
    _try=1
    while [ "$_try" -le 5 ]; do
        rm -rf "$_dir"
        if git clone "$@" "$_url" "$_dir"; then
            return 0
        fi
        echo ":: clone attempt $_try failed: $_url" >&2
        _try=$((_try + 1))
        sleep $((_try * 5))
    done
    echo "FATAL: could not clone $_url after 5 attempts" >&2
    return 1
}
