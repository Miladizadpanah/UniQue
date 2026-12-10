# Release 2.8.4 — the plan, the evidence and the order of work

Six defects, each reproduced on the two live servers with 2.8.3 installed, in
the order they were found. The last one was found with a real browser, which is
what makes it the most important of the set: it had been silently disabling
parts of the panel's own JavaScript with no error anywhere.

| # | Defect | Where | Proof |
|---|--------|-------|-------|
| 1 | A node-only customer read "∞ Unlimited / No expiry" | `sub/subService.go` | hub sub page `data-totalbyte=0 data-expire=0` for a 10GB/30-day customer |
| 2 | The overview counted client ENTRIES, not customers | `web/service/inbound.go` | hub `total=157 online=28` for 28 customers on 157 entries |
| 3 | The accounts migration aborted on every boot | `web/service/migrationaccounts.go` | hub journal: `account "Milad111" (id 91) has no membership`, pass rolled back |
| 4 | The VPN SERVICES tile read "0 / 17" | `web/controller/util.go` | browser: 17 chips all `off/-`, 14 cores live from the same session |
| 5 | The dashboard's users/online figures | `web/service/inbound.go` | browser: TOTAL USERS 157, ONLINE 34 |
| 6 | The hub's neutral node projections | `web/service/migrationaccounts.go` | `node_accounts` rows written by 2.8.2 with no plan |

## The one worth reading twice

Defect 4. `html/template` treats a value interpolated into a JavaScript context
as a JS **string**: it wraps it in double quotes and escapes the contents. Both
injected blobs were plain Go strings, so every page rendered

```js
const PERMS = Object.assign({}, "{\"accessCoreSettings\":true,...}");
```

`Object.assign` over a string copies its *characters* into numeric keys and
reports no error. Every `PERMS.<slug>` read therefore answered `undefined`, and
every guard written as `if (!PERMS.accessCoreSettings) return;` quietly skipped
its request. The consequences are not limited to the services tile: the same
line breaks `RESELLER`, and any page that asks "may I act" before firing.

It is invisible to every existing check because nothing fails — no console
error, no 404, no toast. The only way to find it is to read the rendered page
and to look at the tile. That is what the new test pins.

## Order of work

1. Item 1 — the federation figures (`nodeAccountTraffic`, the Clash/JSON loops),
   with tests for all three subscription formats.
2. Item 2 — account counts, not entry counts, in `GetClientStatsFor`.
3. Item 3 — the parked-account exemption in `verifyAccountsPass`, with a test.
4. Item 4 — `template.JS` for both injected blobs, with a test that renders the
   real template text.
5. Item 5 — the REMAINING figures a customer's page shows, folded with 1.
6. Item 6 — the boot-time projection backfill, best-effort, outside the pass.
7. Every package compiled and, where the host allows it, run; CI is the gate for
   the sqlite-backed suites because the local box has no C compiler.
8. Verified in the browser against the live hub after deploy: the tile, the
   users tile, a new customer on a node inbound, and the sub page's figures.

## Deploying

The hub and every node both need the build: 1, 4, 5 and 6 are panel-side, 3 is
per-panel, 2 is the hub's overview. The database upgrade is additive
(`node_accounts.total_gb`, `node_accounts.expiry_time`). 2.8.2 and 2.8.3 are
left exactly where they are.