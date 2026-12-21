# Release 2.9.0 — node inbounds live on the source panel

## What changed

### Node inbounds appear on the hub automatically
- New `node_inbounds` table: a read-only mirror of every enabled inbound on each
  paired node, keyed by `(node, remote inbound id)`.
- The 60s node tick now reconciles it: what the node reports is inserted/updated,
  what it no longer reports is removed. A node that is down keeps its last mirror
  (a failed read is not treated as "empty").
- `GET /panel/api/inbounds/nodeList` serves the mirror with each inbound's current
  online-account count; `POST /panel/api/nodes/:id/inbounds/sync` forces one node.
- The Inbounds page has a node section with a live lamp (green when an account on
  that inbound is connected), protocol/port, node name and last sync.

### Selecting an existing node inbound
- The client form now lists every enabled inbound on a node, not only the ones the
  panel can mint. Non-mintable ones (mtproxy, wireguard, ...) are tagged
  "existing".
- Saving such a membership adopts the account when it already exists on that
  inbound (ownership row + snapshot + hub account projection) and returns a clear
  error when it does not, instead of silently failing.

### Connection visibility for node memberships
- Each node membership shows its own online state and last-online time (not the
  account-wide stamp), and its credential VPN fields (host/port, username,
  password, PSK) for L2TP/PPTP/OpenVPN/OpenConnect/SSTP/IKEv2/SSH — previously
  only the link was shown, so SSTP/L2TP rows had nothing usable.
- The hub-side inbounds of the same account are shown as the source leg of the
  path ("Also on ..."), so a node connection is no longer ambiguous.

## Build
`GOOS=linux go build ./...` and `go vet` clean; the test suite runs in CI on
ubuntu-latest (the panel is Linux-only).
