# Release 2.8.9 — A stored duplicate can no longer freeze an inbound

## What this fixes

A settings blob that carried the same client email twice poisoned the inbound
it was stored on: every later additive write carries the stored entries along,
so the duplicate check tripped on the stale copy of an account the operator was
not even adding. Found live on a federated node: its vmess inbound stored
`starter` twice, and from then on every client add / node provision failed with
`Duplicate email: starter is already used by another client`. The same class of
damage could take the whole panel down at the core level: a federation sync
that appended the hub's accounts onto a list that already held them produced
two entries with one email, and the xray core refused to start on it
(`proxy/vmess/inbound: User IRAN already exists`), killing every inbound of the
panel with it.

### 1. Stored blobs heal themselves

`dedupeStoredClientEntries` repairs a STORED blob that repeats an identity,
keeping the LAST copy (the operator's newest edit) at the first copy's
position, and trims each surviving email the same way the write path does. It
runs on the stored side only — the merge base in add-inbound-client and the
blob the node provision appends to — so a duplicate the operator posts right
now is still refused loudly. No hand-editing of SQLite to make an inbound
writable again.

### 2. The core config carries one entry per email

`GetXrayConfig` skips a later client entry whose email was already emitted.
The first entry wins (it is the one the panel's own pages read); a duplicate
is the same account saying the same thing twice. A poisoned blob can no longer
stop the core — and with it the whole panel — from starting.

### 3. Test infrastructure

The import-attach test binds an ephemeral port instead of a hardcoded one, so
a zombie xray from an earlier run can no longer false-fail it with
`port already in use`. Regression tests pin the heal: repeated entries
collapse to the newest, clean blobs stay byte-identical, email-less entries
(protocol placeholders) are never collapsed.

## Install

The release is the `latest` on the repo, and `install.sh` takes it:

```sh
curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash
```

The tunnel protocol is unchanged in this release; 2.8.8 and 2.8.9 interoperate.
