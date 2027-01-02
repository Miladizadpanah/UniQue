# uq-ui — Migration & Porting Tracker

**Product:** uq-ui «پنل یونیک» (UniQue Panel) · **Target version:** 3.4.0
**Rule:** no release until every legacy capability below is ported or verified
equivalent, and the full build + test suite is green.

## Architecture

Session 1 rebased the product onto the latest upstream architecture (v3.13.5
line): React 19 + Ant Design 6 + Vite frontend (`frontend/`, embedded via
`internal/web/dist`), Go module `github.com/Miladizadpanah/UniQue/v3` with the
`internal/` layout. The legacy template-HTML panel is gone from the working
tree but fully preserved in history:

- **Legacy reference:** tag `legacy-unique` = commit
  `c5094e302ac66ff70f8f631b80a917b6ecef85ad` (UniQue 3.3.5 line, module v2,
  `web/` layout). Browse with `git show legacy-unique:<path>` or
  `git grep <pattern> legacy-unique`.
- **Upstream merge ancestor:** commit `ffc831d71` records upstream v3.13.5 as a
  merge parent, so future upstream updates can be three-way merged
  (`git merge <upstream-tag>`) instead of re-importing.

## Identity (done)

- Name `uq-ui`, display «پنل یونیک» / “UniQue Panel”; emerald dark theme
  (`#10b981` primary, green-tinted charcoal surfaces), UQ monogram logo
  (`frontend/src/assets/brand/uq-mark.svg`, PWA icons, docs logos).
- Binary/service/CLI/paths: `uq-ui`, `/usr/local/uq-ui`, `/etc/uq-ui`,
  `uq-ui.service`, env prefix `UQUI_` (and `UQ_UI_*` window globals).
- Release assets `uq-ui-linux-<arch>.tar.gz` from
  `Miladizadpanah/UniQue` releases; install.sh / update.sh / uq-ui.sh /
  in-app updater all point at this repo. Docker image
  `ghcr.io/miladizadpanah/uq-ui`.
- Upstream author branding, Telegram/Discord community links, donation
  addresses, sponsor feed namespace, docs domain and AI/review automation
  removed or repointed. GPL-3.0 LICENSE retained (required).
- `internal/config/version` = **3.4.0**.

## Porting inventory

Status: ✅ present in new base (verify during QA) · 🔶 partial / verify
equivalence · ⬜ missing — must port. Legacy paths are under
`web/service/` at `legacy-unique`.

### Tier 1 — flagship protocols (user-named)

| Capability | Legacy source | Status |
|---|---|---|
| L2TP/IPsec server (xl2tpd + strongSwan/charon, PSK + certs) | `l2tp.go`, `charon.go`, `ipsec_bundle.go`, `l2tp_ipsec_psk_test.go` | ⬜ |
| RADIUS auth for L2TP/IPsec (incl. EAP) | `radius.go`, `radius_eap.go` | ⬜ |
| SSTP server | `sstp.go` | ⬜ |
| Shared VPN addressing / interface ownership | `vpnaddressing.go`, `vpnrange.go`, `ifaceown.go` | ⬜ |
| Core catalog + host package manager (pppd, accel-ppp, strongSwan, kernel modules, DKMS) | `corecatalog.go`, `coreconfig.go`, `coreattribution.go`, `coreuninstall.go`, `pkgmgr.go`, `procmgr.go`, `distro_support.go`, `preflight.go`, `amneziawg_dkms.go` | ⬜ (port alongside protocols) |

### Tier 2 — remaining protocol suite

| Capability | Legacy source | Status |
|---|---|---|
| IKEv2 server | `ikev2.go` | ⬜ |
| GRE / GRE-over-IPsec tunnels + learning | `gre.go`, `greipsec.go`, `grelearn.go` | ⬜ |
| PPTP server | `pptp.go` | ⬜ |
| OpenConnect (ocserv) server | `openconnect.go` | ⬜ |
| SSH tunneling suite (server, SOCKS, UDP-gw, outbound) | `ssh.go`, `ssh_server.go`, `ssh_socks.go`, `ssh_udpgw.go`, `sshoutbound.go` | ⬜ |
| WARP outbound + SOCKS | `warp.go`, `warpsocks.go`, `warpcli.sh` | ⬜ |
| NordVPN outbound | `nord.go` | ⬜ |
| System-VPN outbounds (AWG/GRE/IKEv2/L2TP/OpenConnect/OpenVPN/PPTP/SSTP/WireGuard) + carrier/via/range | `vpnout_*.go`, `vpnoutbound.go`, `vpnoutcarrier.go`, `vpnoutvia.go` | ⬜ (upstream has Xray-level OpenVPN/AWG/WG outbounds — 🔶 verify overlap first) |
| OpenVPN **server** (inbound; tlscrypt, profiles, DNS) | `openvpn.go` (1272 lines) | ⬜ upstream `internal/openvpn` is **outbound-only** (loopback listener + per-tag runtimes); the server must be ported |
| AmneziaWG (userspace + kernel) | `awg.go`, `wgc.go`, `wgxray.go` | ✅ `internal/amneziawg*` (verify parity) |

### Tier 3 — product modules

| Capability | Legacy source | Status |
|---|---|---|
| Shop / reseller / bulk reseller ops / Telegram shop | `shop.go`, `reseller.go`, `reseller_bulk.go`, `tgbot_shop.go`, `seeded_clients.go` | ⬜ |
| SSL manager suite (ACME, adopt, auto-renew, choices, consumers, ledger, nicknames, preflight, profiles, store, suggest, sync, panel cert) | `ssl*.go` (14 files), `panelcert.go`, `acmedeps.go` | ⬜ (upstream has basic ACME via acme.sh + `inbound_tls` — 🔶 gap analysis first) |
| Backpack (config bundle export/import + guide) | `backpack.go`, `backpack_guide.go` | ⬜ |
| AI assistant | `ai.go` | ⬜ |
| Inbound presets + protocol defaults | `inbound_presets.go`, `protocoldefaults.go`, `protocolvalidate.go` | ⬜ (upstream `inbound_protocol` — 🔶 verify) |
| Client groups | `clientgroup.go`, `inboundclientgroup.go`, `inboundgroup.go` | ✅ `client_groups*` (verify parity) |
| Account projection / membership / limits / rate | `account*.go`, `membershipusage.go`, `clientlimits.go`, `clientrate.go`, `speedlimit.go`, `trafficmultiplier.go` | 🔶 (upstream client_* suite — gap analysis) |
| nftables / blocker automation | `nftables.go`, `blocker.go` | 🔶 (upstream fail2ban — verify) |
| Monitoring: Prometheus endpoint, heartbeats, webhooks, notify channels | `prometheus.go`, `heartbeat_metrics.go`, `node_metrics.go`, `webhook.go`, `notify_channels.go` | 🔶 (upstream `metric_history`, `node_telemetry`, traffic alerts, eventbus — gap analysis) |
| Node federation + encrypted inter-node tunnel | `node*.go`, `tunnel_service.go`, `tunnel/` | ✅ upstream `node*` suite + `internal/tunnelmonitor` (🔶 verify tunnel equivalence) |
| Migration from older panels | `migration.go`, `migrationaccounts.go`, `migrationorphans.go` | 🔶 (upstream `inbound_migration`, orphan suites — verify; add legacy-UniQue DB migration path) |
| MTProto / TUIC / Hysteria2 / MCP / tgbot / Discord / WeChat / API tokens / HWID / Reality scan / geodata / Postgres / backups / multi-admin | various | ✅ present upstream |

### Tier 4 — UX / ops parity checks

- ⬜ Verify every legacy HTML page's capability exists in the React UI
  (clients bulk ops, features page, core page, nodes page, settings tabs).
- ⬜ Legacy one-line installer UX vs upstream installer (both present; verify
  menu `uq-ui.sh` covers legacy `vpn-ui.sh` operations).
- ⬜ In-app updater end-to-end against this repo's releases.
- ⬜ Grafana fleet dashboard + monitoring stack (`monitoring/` in legacy) —
  port or rebuild for the new metrics surface.

## Porting architecture notes (study before coding)

- **Legacy system-VPN pattern:** L2TP/SSTP/OpenVPN/etc. are `model.Inbound`
  rows with a protocol-specific settings JSON; the service generates daemon
  configs (xl2tpd/pppd/charon/accel-ppp), installs nftables TPROXY rules and
  pairs each inbound with an Xray `dokodemo-door` inbound
  (`GetDokodemoConfig`) so VPN traffic enters Xray routing. Clients are
  inbound clients; RADIUS (`radius.go`, `radius_eap.go`) can authenticate.
- **New-base system-protocol pattern:** AmneziaWG / TUIC / MTProto inbounds
  are the template — `internal/web/service/inbound_amneziawg.go`,
  `inbound_tuic.go`, `inbound_mtproto.go`, standalone packages
  `internal/amneziawg*`, `internal/tuic`, `internal/mtproto`, React forms in
  `frontend/src/pages/inbounds/form/protocols/*.tsx` and schemas in
  `frontend/src/schemas/protocols/inbound/*.ts`. Port L2TP/SSTP/OpenVPN-server
  onto this pattern (service package + inbound wiring + controller routes +
  React form + i18n), not the legacy `web/service` shape.
- **Settings/DI:** new base uses `settingService` + `XrayService` accessors
  (e.g. `XrayService.OpenVPNManager()`); controllers live in
  `internal/web/controller/` and register routes in their `Register` funcs.
- **Protobuf:** `internal/util/wirecodec/nodepb` is generated — never
  hand-edit or blanket-sed `.pb.go`; regenerate with the mini-protoc recipe
  (`.local/protocgen` + `protoc-gen-go` built from the module cache) after
  changing `node_wire.proto`.
- **Testing:** run Go tests with the panel preview STOPPED — several tests
  bind the default ports 2053/2096 and fail against a live panel. Browser
  (Playwright) vitest project needs CI (`npx playwright install chromium`
  downloads from a blocked CDN); locally run
  `npx vitest run --project unit --project components`.

## Release pipeline tasks (before tagging v3.4.0)

1. ⬜ **Mirror `mtg-multi`** into `Miladizadpanah/mtg-multi` (release.yml
   downloads its prebuilt binaries; the repo must exist with the same asset
   names). Do NOT fork via GitHub UI (fork badge reveals origin) — push a
   plain copy.
2. ⬜ **Sponsors feed**: `sponsor.go` reads
   `Miladizadpanah/sponsors/UQ/sponsors.json`. Create the repo with an empty
   list (or remove the feature). Failures are cached and hide the slot.
3. ⬜ **Release test gate**: add a `test` job (go vet + go test + frontend
   checks) that `build` needs, mirroring the legacy release.yml safety.
4. ⬜ Decide Windows release job (legacy shipped Linux only; wintun mirror is
   pinned and hash-verified, so Windows can stay if desired).
5. ⬜ Docs hosting (docs/ is a Next.js/Fumadocs site; the old upstream docs
   domain references were repointed to the repo for now). Set a real domain
   later.
6. ⬜ Translate the new README to ar/es/ru/tr/zh (legacy READMEs removed).
7. ⬜ Regenerate `frontend/public/openapi.json` + `docs/public/openapi.json`
   via `npm run gen:api` after route changes; keep titles uq-ui.
8. ⬜ Fresh product screenshots for README/docs (old ones removed).

## Building in the restricted sandbox

Only `github.com`, `codeload.github.com`, `api.github.com`,
`registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org` are reachable.

- **Go 1.27.5**: PyPI wheel `go-bin==1.27.5` (manylinux x86_64) → extract to
  `.local/goroot/go`, `chmod +x` binaries. `GOROOT` points there.
- **Node 26**: npm package `node-linux-x64@26.15.1` →
  `.local/node26/node_modules/node-linux-x64/bin/node`.
- **Go env**: `GOTOOLCHAIN=local GOPROXY=direct GOSUMDB=off GOPRIVATE=*
  GOFLAGS=-mod=mod`. All non-GitHub module paths are replaced with canonical
  GitHub mirrors in `go.mod` (content hash-verified where a third-party mirror
  is used — wintun via `nbdy/wintun-go` matches the upstream go.sum hash).
- **Go build**: `mkdir -p internal/web/dist && touch internal/web/dist/.gitkeep`
  (embed stub) then `go build ./...`; real frontend output replaces the stub.
- **Frontend**: `cd frontend && npm ci && npm run build` (gen:api runs on
  Node 26 type stripping; no Go needed). `npm run typecheck`, `npm run lint`,
  `npm test` (vitest).
- `.local/` is git-ignored: toolchains, legacy checkout copy
  (`.local/legacy-unique`), upstream meta docs (`.local/upstream-meta`).

## Session log

- **Session 1 (2027-01-01):** upstream v3.13.5 imported as base (merge ancestor
  recorded), full mechanical + design rebrand (emerald UQ identity), Go module
  mirrors set up (wintun mirror hash-verified), `node_wire.pb.go` regenerated,
  PORTING.md created. Verified green: `go build ./...`, `go vet ./...`,
  `go test ./...` — **69 packages ok, 0 failures** (run with the panel
  stopped; a live preview clashes on default ports 2053/2096), frontend
  `build` + `typecheck` + `oxlint` (0 errors), vitest `unit` + `components`:
  **316 files / 3395 tests passed** (browser-story project runs in CI only).
  Panel boots and serves the rebranded login/panel (preview creds admin/admin
  via `uq-ui setting`). Next: Tier 1 protocols (L2TP/IPsec + SSTP) onto the
  new-base system-protocol pattern.
