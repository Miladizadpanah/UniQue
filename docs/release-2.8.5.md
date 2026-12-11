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
