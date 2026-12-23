# Release 2.9.3 — the release line lands on main

Everything below shipped across 2.9.0–2.9.2 on the release branch and never
reached `main`; 2.9.3 is the first release published FROM main, so the default
branch and the shipped binary are finally the same tree.

## Tunnels

- **A pair has two halves.** `Normalize()` derived the wire role from the
  tunnel's DIRECTION, and `RoleFor(reverse)` is always `server` — so both ends
  of a reverse pair resolved to the listening role, neither dialed, the
  forwarded ports never opened and throughput sat at `0 B` while both panels
  reported the tunnel as up. Role and direction are separate questions now: a
  row keeps the role it carries, and only an unset role falls back to the
  direction's default.
- **Listen on THIS panel.** The listener bound `ServerAddr` — the PEER's
  address — so every start died with `bind: cannot assign requested address`
  and the UI only ever said "listener did not become ready within 3s". The
  listen side takes the port from the row and binds the wildcard.
- **Busy forwarded ports are refused before the tunnel is built.** A port the
  panel already serves on (web UI, core listeners, sshd) can never also be a
  tunnel port; the save now names the offending port instead of failing
  silently, and rejects duplicates and out-of-range values. The dialing half is
  exempt — its map describes the peer's ports.

## Clients page

- **The per-config lamp is real.** `membershipLampClass` and
  `membershipOnlineText` were called but defined nowhere, so every config row
  inherited the whole-account state: an account connected over its fifth config
  lit the first one, and an account riding a node also lit its local row. Both
  now read the membership's own last-online stamp, and a positive live rate also
  counts as connected.
- **Every membership has a switch**, local and node alike. The node route writes
  the node first and the hub row after it, because the 5s sweep copies the
  node's flag back — a hub-only write was reverted within one tick.

## Rates

- The rate column read a permanent zero: the billing read queries the core WITH
  reset, and the sampler ran AFTER it, so every observation was taken against
  freshly zeroed counters. The sampler now runs BEFORE the billing read, and a
  second source (the panel's own cumulative counters) fills the accounts the
  core never reports — node-hosted ones included — without ever overwriting a
  fresher core observation.

## Nodes

- `node_inbounds` mirrors every inbound a node serves, including protocols the
  federation API cannot provision (mtproxy, wireguard, …). The node tick runs
  every **5s** and the mirror rides it, so an inbound created or deleted on the
  destination follows on the source within one tick.
- The client form's node picker reads the mirror (with a one-shot live fallback
  for a just-paired node) and exposes the full list with a mintable flag, so
  existing non-mintable inbounds are selectable instead of hidden.

## Verification

- `go build ./...`, `go vet ./...` clean.
- `go test ./...` green: 17 packages, zero failures.
- Regression tests cover the tunnel role rules, forwarded-port validation, and
  the rate tracker (resetting read, fallback-only-fills, counter rewind).
