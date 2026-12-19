# Release 2.8.12 — Delete means deleted, everywhere, within a minute

## What this fixes

The operator deletes a client and the client keeps showing — on the other
panel, on another inbound, or on the same page after a refresh. Three
independent defects produced that, and each one is fixed:

### 1. A delete left the account's twin copy behind

A settings blob could hold the same email twice under two credentials (a
fed-provisioning artifact). The delete removed the copy the clicked credential
matched and kept the twin — the client stayed listed and serving. Deleting a
client now removes whatever shares its email: the identity is the email, and
two copies are one account stored twice.

### 2. Deleted clients kept riding the inbound's list

The Inbounds page preloads traffic rows BY inbound id, so a row still claiming
an inbound kept the deleted client in that inbound's view even though no blob
named it. A start-time sweep now converges the stored blobs with the rows the
pages read, in both directions:

- duplicate same-email blob entries collapse to the newest copy;
- a row whose email no blob names is parked (`inbound_id = 0`) and disappears
  from the list it no longer serves — with its counters kept, so re-adding
  the account adopts them back;
- a parked row whose account is served again is adopted by the inbound that
  carries it;
- a row naming an inbound whose blob no longer carries the email is repointed
  to the first inbound that does.

The blob remains the truth for existence and placement; enable/plan/quota are
not touched.

### 3. The hub's node-accounts page advertised stale placements

The hub's ownership rows (`node_accounts`) are written at provision time and
on edits, but nothing ever checked them against the node's live state. An
account deleted on the node, or moved to another of its inbounds, stayed
listed where it no longer lived. The 60-second node poll now reconciles the
rows with the node's actual inbounds: a moved account is repointed, an account
the node no longer serves has its row dropped, and an unreachable node keeps
its rows until the next poll (never deleted on a transport failure).

Together with 2.8.10's relay and sync fixes, every surface — both panels, the
clients page, the node-accounts page, the core config and the subscriptions —
now agrees within seconds of an edit.

## Install

The release is the `latest` on the repo, and `install.sh` takes it:

```sh
curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash
```

No protocol or API changes; 2.8.10 and 2.8.11 interoperate.

### 4. (follow-up) A provisioning stack collapsed into one account row

Three ownership rows could exist for one (node, inbound, email) — provisions
that landed on different inbounds over time, each minting its own row. The
reconcile now collapses them to the OLDEST row (the subscription id the
customer's app already holds) and refreshes its inbound snapshot from the
node's LIVE inbound, so the generated link carries the credential the node
actually serves. Every repointed row's snapshot is refreshed the same way.

### CRITICAL follow-up (2.8.13): the reconcile must never merge memberships

One (node, inbound, email) is one INDEPENDENT account with its own credential.
The reconcile shipped in this release repointed every row of an email to the
FIRST inbound naming it and collapsed the rest — silently deleting legitimate
memberships a minute after the operator connected them (found live: three
federated inbounds, two ownership rows gone on the next poll tick, usage and
online state for them gone with it). The reconcile now only drops rows whose
email the node serves nowhere, and refreshes every surviving row's snapshot
from the node's live inbound. Placement is never rewritten; rows are never
merged.
