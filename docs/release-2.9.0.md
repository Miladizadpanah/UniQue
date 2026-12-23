# Release 2.9.0 — tunnels speak Direct and Reverse, nodes mirror in five seconds

Base: v2.8.15 (325bd98). This release carries every fix below on that base.

## Tunnels

- **Direct / Reverse replace client / server.** The operator now picks the
  tunnel's DIRECTION and the wire role is derived from it: Reverse means this
  (Iran) panel listens and the abroad peer dials in; Direct means this panel
  dials out and the peer listens. `TunnelPair.Direction` is the source of
  truth; `Role` is a compatibility mirror kept in sync on every save, and
  rows written by older binaries are recovered through `Normalize`
  (client -> direct, server -> reverse) so an upgrade never reinterprets a
  standing tunnel.
- The request/approval handshake now runs for BOTH directions and carries
  `direction` with the request, so the destination builds its half with the
  same meaning. The engine derives its role from Direction at start time —
  a Direct tunnel actually dials now instead of silently running the
  reverse path.

## Upgrades can no longer drop tunnel rows

- `tunnel_pairs.direction` is pinned to `type:text`: a named Go type without a
  pinned SQL type made GORM's SQLite migrator REBUILD the table on upgrade,
  which is how a live panel lost its tunnels (reported on 2.9.0-rc). At worst
  the migrator now adds a column.
- Belt and braces: `InitDB` snapshots `tunnel_pairs` before AutoMigrate and
  restores any rows the migration lost (INSERT OR IGNORE by id, so a row the
  operator deleted stays deleted). The snapshot is written next to the
  database for inspection.

## Nodes: a mirror that is actually in sync

- New `node_inbounds` table mirrors EVERY inbound a node serves, including
  the protocols the federation API cannot provision (mtproxy, wireguard,
  gre, ...). The old picker dialed each node live on every form open and
  dropped non-mintable protocols — an operator-built inbound on the
  destination was invisible on the source.
- The node poll tick moved from 60s to **5s** and the inbound mirror rides
  it, next to liveness, usage and the account reconcile: an inbound created
  or deleted on the destination follows on the source within one tick, and
  a node that cannot be reached leaves its mirror untouched instead of
  looking wiped.
- The client form's node/inbound picker reads the mirror (with a one-shot
  live fallback for a just-paired node), so choices survive a node blip and
  non-mintable protocols are no longer hidden.
- Node-hosted memberships now carry the same lamp and credential block as
  local ones: per-membership online state from the node's own last-online
  stamp, plus username / password / PSK / server:port for the
  username/password VPNs.
- SSTP and L2TP memberships on the Clients page no longer show blank
  credentials when the snapshot lost its client list — the read falls back
  to the hub's account row (VpnUsername / Password).

## Clients page

- Column widths tightened (email 190, quota 148, expiry 128, last-online 84)
  and a new **Rate** column sits before last-online, showing live
  up/down throughput (`UP:250KB | DOWN:500KB` style) per account.
- Live rates come from a dedicated sampler: a non-resetting read of the
  core's cumulative counters every 10s tick, diffed into bytes/second per
  account (`/panel/api/inbounds/clientRates`, ownership-filtered like the
  other read surfaces). It deliberately does NOT share the billing read,
  which resets the counters.

## Verification

- `go build ./...`, `go vet ./...` clean.
- `go test ./...` green: 17 packages, zero failures.
