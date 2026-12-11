# Release 2.8.6 — Hub↔Node parity, every protocol

## What this fixes

The federation (hub panel → destination node) had a family of bugs where the
hub believed it had provisioned or edited an account on a node while the node
held a DIFFERENT account: a node-minted credential the hub did not know, a
subscription key that only the hub answered, and a plan the node's own clients
page still showed from the account's first provision. L2TP was the reported
case, but the shape of the bug was per-protocol, so every family is fixed here.

### 1. The node's account row was never the hub's account

`NodeAddClient` wrote the client into the inbound's `settings.clients` and into
`client_traffics`, but the node's own `accounts` row (the one the destination
panel's Clients page and subscription resolve from) was created by the account
layer from whatever the entry carried. A hub-provisioned entry carried no
`subId`, no comment and no limit overrides, so the destination's copy of the
account read as a different plan from the hub's.

- `NodeAddClient` now writes the account row from the SAME entry it writes to
  settings, so the two can never disagree again.
- `saveClientToInbound` (the edit path) does the same for every client it
  touches, and mirrors the subscription key onto `client_traffics` too, so the
  destination's subscription answers the account.

### 2. The credential the hub owns now reaches the node

`NodeClientCreate` and `NodeClientUpdate` carry a `Plan` (the hub's
`NodeClientPlan`): the credential the hub owns — its uuid for VLESS/VMess,
its VPN login name and password for L2TP/PPTP/OpenVPN/OpenConnect/SSTP/IKEv2/
SSH, its auth for Hysteria — plus the subscription key and the limit
overrides.

- **Create** uses the hub's credential when the hub carries one, and mints its
  own when it does not (a node-only account the hub has no row for yet, the
  pre-change shape, still works).
- **Edit** moves the credential only when the hub carries it; an edit that
  only moved the quota never rotates a login the customer already holds.
- **Shadowsocks** keeps its own rule: a key the hub sent is only used when it
  is already legal for the node's cipher, otherwise the node mints one — the
  same rule the local projector has, so a 2022-blake3 key of the wrong length
  can never break the client.
- **VMess** now carries the `security` method the account holds, the one field
  the node's copy used to lack.

### 3. A hub rename now moves the account on the node

A rename on the hub left the node's client entry addressed by the OLD email,
and the edit propagation found nothing to re-apply. The rename now travels
with the propagation (`RenameOldEmail`), and the node moves the entry from one
name to the other on every inbound it carried.

### 4. The node's update route no longer skips disabled inbounds or lies

`/panel/node/updateClient` used to walk only ENABLED inbounds and to report
success even when it had moved nothing. It now:

- updates an account on a disabled inbound too (re-enabling one must not
  resurrect the old plan), and
- reports a concrete "no client" error when the account is on no inbound, so
  the hub's toast names the node instead of believing an edit that reached
  nothing.

### 5. The hub's ownership rows follow the plan

`PropagateAccountEditToNodes` (and its rename-aware form) now push the plan the
hub just saved, so a quota raise, a limit override or a subscription-key
rotation the operator made on the hub reaches the node, not just the hub's
own row.

## Install

The release is the `latest` on the repo, and `install.sh` takes it:

```sh
curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash
```
