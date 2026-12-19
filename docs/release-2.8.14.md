# Release 2.8.14 — the hub reads the node's meter, and a dead tunnel comes back

## What this fixes

### 1. A node-hosted account showed 0.0B on the hub while the node counted
the traffic

`SyncNodeUsageToHub` walked a node's inbounds and wrote each inbound's
counters onto the one account-wide `client_traffics` row as it went. An
account hosted on several inbounds therefore ended the sync with the **last**
inbound's numbers — often `0/0` when the last inbound was idle. The hub
reported zero while the node (and the customer) moved traffic, and the two
panels disagreed.

The sync now sums every inbound's counters per account and writes that total
once, and keeps the per-inbound split on the `node_accounts` ownership rows
that the account card renders. Liveness is taken from the node's own
`lastOnline` stamp, never from the sync clock, so an account the node has not
seen goes offline instead of looking connected because a poll ran.

### 2. A customer connected through a node read offline on the hub

The hub's xray core only sees its own inbounds, so a node-hosted account
was absent from the online list and its row lamp stayed dark while the node
showed it online. The hub now folds the node's reported liveness into the
same online sets the panel already uses, for both the account-wide lamp and
the per-membership expander (naming the inbound that actually carried the
traffic). The window is the same five minutes the node's own status uses.

### 3. A tunnel that crashed stayed dark with no error

The tunnel engine kept its handle in the running map after its goroutine
ended, so every later start was a no-op: the row stayed `down`/`stalled`,
the UI showed no reason, and neither the panel nor the watchdog restarted
it. The handle is now removed on exit and the concrete error is kept
instead of being overwritten by a bare `down`.

The tunnel watchdog also starts an enabled tunnel that has no engine again
(two-minute cooldown) and restarts one wedged past the stall grace
(five-minute cooldown), so a dead peer or a wedged control link recovers
instead of pinning the row forever.

## Install

The release is the `latest` on the repo, and `install.sh` takes it:

```sh
curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash
```

No protocol or API changes; 2.8.13 interoperates.
