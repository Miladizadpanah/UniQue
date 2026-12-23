# Release 2.9.1 — точный лампочка, hızlı tünel, node hızı

Base: v2.9.0 (01ab5f6).

## Tunnels actually start

- The listener bound `ServerAddr` — the PEER's address — so every start died
  with `bind: cannot assign requested address` and the UI only reported
  "tunnel listener did not become ready within 3s" on a healthy panel. The
  listen side now takes the PORT from the row and binds the wildcard address
  (or a host that genuinely belongs to this machine), while the dial side keeps
  using `ServerAddr` for what it is: where the peer lives.

## The per-config lamp tells the truth

- `membershipLampClass` and `membershipOnlineText` were called by the Clients
  page but defined nowhere, so each config row had no per-config source and
  inherited the whole-account state: an account connected over its fifth config
  lit the first one, and an account riding a node also lit its local row. Both
  helpers now exist and read the membership's OWN last-online stamp — the
  inbound client for a local config, the node's stamp for a node membership.
- Connection is judged from two signals: a positive live rate (bytes moving
  right now) or a last-seen stamp inside the same five-minute window the
  backend uses. An idle session no longer looks connected forever, and a live
  connection passing no bytes still reads online.

## Switches on every membership

- A local config row gets its own enable switch (`switchEnableClient`), and a
  node membership gets one too. The node switch posts to a new route
  `POST /panel/api/nodes/:id/clientEnable`, which writes the NODE first and the
  hub row only after it accepted — the 5s usage sweep copies the node's own
  enable flag back, so a hub-only write would be reverted within one tick and
  the switch would spring back.

## Node-hosted accounts show a real rate

- The rate column read this panel's core only, which never contains a
  node-hosted account, so those rows showed a permanent zero. The 5s node sweep
  already fetches each account's cumulative up/down for usage sync; those
  samples now feed the same tracker (`ObserveNodeAccounts`), so a node account's
  rate is the delta over real elapsed time with no extra node request.

## Verification

- `go build ./...`, `go vet ./...` clean.
- `go test ./...` green: 17 packages, zero failures.
