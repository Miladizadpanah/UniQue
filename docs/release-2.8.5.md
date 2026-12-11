# Release 2.8.5 — the faults the live fleet produced

Every item here was reproduced on the two running servers (hub
`ans.uniqueme.ir`, node `pro.uniqueme.ir`) with 2.8.4 installed. 2.8.2, 2.8.3
and 2.8.4 are untouched; this is a new patch release.

| # | Defect | Where | Proof |
|---|--------|-------|-------|
| 1 | A client whose node inbound was deleted could never be deleted from the hub: `Some inbounds still hold this client: NL, NL, NL` | `web/service/node.go` | hub had 3 `node_accounts` rows for inbounds the node no longer had (17/20/6), node answered `inbound not found` |
| 2 | Provisioning live and pulling a node's live traffic answered `node has no xray api configured (read-only)` on a writable node | `web/service/node.go`, `database/model/model.go` | node's gRPC port was never published anywhere for the hub to store |
| 3 | Importing an inbound that carries an existing customer was refused outright: `Duplicate email: "Dayana" is already used by another client, on inbound TCP-Vless` | `web/service/inbound.go` | the imported inbound could not be created at all; no account to attach it to |
| 4 | The attach write ran inside the inbound transaction and died with `database is locked` | `web/service/inbound.go` | CI run 48691183198: `TestAddInboundAttachesAnExistingAccountInsteadOfRefusing` |

## What changed

1. **Delete.** `DeleteNodeMembershipsForEmail` now treats the node's
   `inbound not found` (and `not in the inbound's stored settings`) as success
   for that membership: a row naming an inbound the node does not have
   describes an account that cannot exist there, so the row is dropped. A
   genuine failure — unreachable, refused — still keeps the row and reports the
   node, so an account is never orphaned. `nodeInboundMissing` is the single
   place that decides which answer means "not there".
2. **API port.** `NodeStatus` carries `xrayApiPort`; the node fills it from its
   own live core (`p.GetAPIPort()`), and the hub learns it during the poll it
   already makes. It is only written when the hub does not already hold a
   value, so an explicit API port is never overwritten. No more "read-only" on
   a node that is writable.
3. **Import attach.** `AddInbound` records which of the posted emails already
   name an account on this panel (`accountsForEmails`), and after the inbound
   is persisted it gives each of those accounts the new inbound as a second
   membership (`attachAccountsToInbound`, through the accounts layer's own
   `ApplyMembershipsFrom`). One email, one quota, N inbounds — the state the
   accounts layer already models. An email that names no account is still
   refused, because two customers cannot share one address.
4. **Commit before attach.** The attach runs after the inbound transaction
   commits. The accounts layer writes on its own connection; doing it inside
   the open transaction is exactly the `database is locked` failure the import
   must not die on.

Carried from 2.8.4 (all still present in this build): the federation quota fold
on the subscription page (`nodeAccountTraffic` in `getSubs`, Clash and JSON),
the overview counting customers instead of client entries, the accounts
migration's parked-account exemption, the boot-time neutral projection
backfill, `template.JS` for `PERMS`/`RESELLER`, Jalali dates in the
subscription header, the inbound name in the "Other" remark slot, multi-inbound
federation provisioning, and pairing forget on node delete.

## Regression tests

- `web/service/node_delete_repair_test.go`
  - drops ownership rows for inbounds the node no longer has;
  - keeps the row when the delete genuinely fails;
  - `NodeStatus` round-trips `xrayApiPort` and `nodeHasRemoteApi` honours it.
- `web/service/inbound_import_attach_test.go`
  - an import carrying an existing customer attaches it instead of failing;
  - a duplicate email that names no account is still refused.

## Order of work

1. Reproduce each item on the live fleet, capture the exact evidence in the
   table above.
2. Fix, add the regression test, `go build ./...` for linux/amd64, `go vet`,
   `gofmt`.
3. Push, wait for the Test workflow to go green.
4. Tag `v2.8.5` on the green commit, publish the Release, deploy hub then node,
   verify version, service state, HTTP 200 on 2053/2096, and the DB columns.
5. Browser pass: dashboard tiles, subscription quota and Jalali date, node
   provisioning, delete flow.

## Found after 2.8.5 was first cut, fixed before it ships

| # | Symptom (live) | Cause | Fix |
|---|---|---|---|
| 1 | Editing a client answered `node NL: /panel/node/clients: Something went wrong (inbound not found: 42)` on every save, forever | The hub's membership row named an inbound the node no longer has (the operator deleted it there, or the node's DB was rebuilt and renumbered its inbounds) | `SyncNodeMemberships` repairs a vanished row instead of failing the save: remapped when the node still serves the snapshot's port+protocol (a rebuilt/re-paired node), dropped when the port is gone (`DeleteNodeMembershipsForEmail`'s existing answer). Same tolerance on the sync's removal half. An unreadable node is neither case: it fails loudly and keeps the row |
| 2 | Every inbound of a node was down while the log repeated `Failed to build TLS config ... both file and bytes are empty` every two seconds | One inbound's stream settings asked for TLS with nothing to present; the core refuses the WHOLE config for it | `validateInboundConfig` refuses a TLS inbound with no certificate at save time, and `GetXrayConfig` skips one that got in before that — the listener goes, not the fleet |
| 3 | An L2TP inbound created on the node never appeared in the hub's client form | `nodeMintable` covered only the Xray-native protocols, and it governs both what the form offers and what the node API accepts | It now covers the credential VPNs (l2tp, pptp, openvpn, openconnect, sstp, ikev2, ssh); `NodeAddClient` mints their login name (the customer's email) and password, and reconciles the serving daemon afterwards exactly like a local add does |
| 4 | A client created on a node while the Clients page had been open a while was not offered | the node groups were read once when the page loaded | the membership form refetches the node's inbounds every time it opens; a failure keeps the first paint |
| 5 | NODE-HOSTED ACCOUNTS printed the same customer 4 times (one row per inbound, same subId, same link) | the hub tracks one account per node inbound | the table groups by node+email — one row per account, with an inbound count — and Delete removes the whole account |

## Regression tests added

- `web/service/node_sync_repair_test.go` — drops the row for a vanished
  inbound, remaps it to the re-created inbound on the same port, keeps it when
  the node merely refuses, keeps it when the node's inbound list is unreadable.
- `web/service/node_vpn_client_test.go` — `nodeMintable` covers the credential
  VPNs and still excludes wireguard/awg/gre/mtproto; an l2tp provision mints a
  login name and a password; a second account on a PSK/EAP-TLS IKEv2 inbound is
  refused; `validateInboundConfig` rejects TLS with no certificate and accepts
  reality, plain tcp, an inline cert and a real certificate file.

## The starter account, and why the client list had strangers in it

| # | Symptom (live) | Cause | Fix |
|---|---|---|---|
| 6 | An inbound created from the Add Inbound form had no account at all: nothing to connect with and no subscription link to hand out until the client form was also opened | only the presets seeded an account | the Add form seeds one starter account: a working inbound the moment it exists |
| 7 | Every preset added a new `preset-xxxxxxxx` account, so five inbounds put five strangers in the client list and the operator could not tell them from customers | the seeded email was minted per inbound | ONE account, `starter`, attached to every new inbound — one row, one quota, one subscription link; the credential VPNs keep a per-inbound starter because their login name is unique panel-wide and cannot be shared |

A second inbound renders the starter from the stored account
(`BindSeededClientsToAccounts`), not from a fresh credential: an account carries
ONE uuid, so minting a new one would rotate it and leave every other membership
serving the old value.

## Node-hosted configs: complete, and the right protocol

| # | Symptom (live) | Cause | Fix |
|---|---|---|---|
| 8 | An L2TP account hosted on a node showed a `trojan://` URI as its "config" (`NODE-HOSTED ACCOUNTS` printed the account's email in the link column) | the read model only carried the subscription's quota CARD, and the table cell was wired to `email` | `DescribeNodeAccount` projects server/port/username/password/PSK from the captured inbound snapshot for the credential VPNs (l2tp, pptp, openvpn, openconnect, sstp, ikev2); `Link` is kept only for protocols with a real importable URI. The Nodes page column is now a per-membership config popover, and the Clients page's node memberships render the same credential card a local membership does |

`NodeAccountLink` is unchanged: the subscription still carries the quota card so
the account's usage reaches client apps. This is the UI read model, not the
subscription payload.

## Regression tests added (this pass)

- `web/service/starter_client_test.go` — a new inbound gets exactly one
  `starter`; a supplied client list is untouched; a second inbound reuses the
  stored account's uuid and subId instead of rotating them.
