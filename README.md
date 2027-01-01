# uq-ui — UniQue Panel

**The next-generation Xray web panel.** Multi-node federation, a modern React
dashboard, and the widest protocol coverage in its class — in one self-contained
binary.

[![Release](https://img.shields.io/github/v/release/Miladizadpanah/UniQue?color=10b981)](https://github.com/Miladizadpanah/UniQue/releases)
[![License](https://img.shields.io/badge/license-GPL--3.0-10b981)](LICENSE)
[![Stars](https://img.shields.io/github/stars/Miladizadpanah/UniQue?color=10b981)](https://github.com/Miladizadpanah/UniQue/stargazers)

🌐 **English** | [فارسی](README.fa_IR.md)

## One-line install

```bash
curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash
```

Then open the panel, create your admin account, and start adding inbounds.
Manage everything from the terminal with the built-in menu:

```bash
uq-ui
```

Update from inside the panel (**Settings → Update**) or re-run the installer.

## Features

- **Multi-node federation** — run a fleet of servers from one hub: node-hosted
  inbounds, per-node exit IPs, health enrollment, traffic accounting and
  automatic reconciliation.
- **Widest protocol coverage** — VLESS + REALITY (XTLS Vision), VMess, Trojan,
  Shadowsocks-2022, Hysteria2, TUIC v5, MTProto Fake-TLS, WireGuard,
  AmneziaWG 2.0 (embedded userspace — no kernel module needed) and a managed
  OpenVPN server.
- **Modern dashboard** — React 19 + Ant Design 6, dark emerald identity, live
  charts, per-client device binding (HWID), bulk operations and client groups.
- **Subscriptions everywhere** — share links and subscription endpoints for
  Xray, sing-box, mihomo/Clash and more, with per-client QR codes.
- **Bots & alerts** — Telegram and Discord bots for admin actions, traffic caps
  and expiry warnings; WeChat Work notifications; traffic-alert webhooks.
- **Security automation** — bundled Fail2ban IP limiting, ACME TLS with
  auto-renewal, API tokens, multi-admin roles, audit trail and MCP integration.
- **Flexible storage** — SQLite out of the box, PostgreSQL for fleets;
  scheduled traffic resets, backups and one-command migration.

### Roadmap (porting from the UniQue legacy panel)

L2TP/IPsec (strongSwan + xl2tpd), SSTP, SSH tunneling, WARP outbound,
reseller/shop module and the extended SSL manager are being ported to this
architecture and land in upcoming 3.4.x releases.

## Docker

```bash
docker compose up -d
```

Images are published at `ghcr.io/miladizadpanah/uq-ui`.

## Documentation

Full documentation — installation, configuration, operations and the complete
API reference — lives in [`docs/`](docs/README.md).

## Donate

If the project helps you, consider supporting its development:

🔹 USDT-BEP20: `0xC26dbBB64eA5AD8BfF1cFa6063eEC2660bD8167d`
🔹 USDT-TRC20: `TPdzJd2N13ziufwsYtroD5GsWPJ5ca65bC`
🔹 USDT-ERC20: `0xC26dbBB64eA5AD8BfF1cFa6063eEC2660bD8167d`

## License

GPL-3.0 — see [LICENSE](LICENSE).
