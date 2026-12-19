# Release 2.8.10 — Tunnel streams carry client bytes again

## What this fixes

### 1. The relay dropped every client→backend byte on the dialing end

When one end of a tunnel opened a stream, the peer dialed its backend and
registered that connection under the stream id — in the REMOTE table. But the
pump's data-frame handler looked the id up ONLY in the LOCAL (parked-listener)
table. So on the backend-dialing end, every byte the client sent was silently
discarded: an SSH session received its banner and then froze on the first
packet it sent (the client's KEXINIT never reached sshd). A browser looked
like a page that never finishes loading. The handler now checks the parked
side first and the dialed backend second — both stream origins relay.

### 2. A peer's close no longer leaks the backend connection

The close handler had the same one-table lookup: on the backend-dialing end
the peer's close closed nothing, so the backend connection leaked (one fd per
stream, forever) and its registry entry stayed behind. It now closes and drops
whichever side holds the id.

### 3. A forwarded port serves its connections concurrently

The accept loop relayed each accepted connection synchronously, so a forwarded
port served ONE connection at a time: while the first client sat idle (a
half-open SSH session is enough), every later connection queued in the kernel —
the port accepted the handshake and then nothing ever flowed. Each connection
now relays in its own goroutine.

### 4. A port that maps to nothing is logged, not silent

A stream whose source port has no backend on this end is closed with a warning
line now. This used to be a silent close, indistinguishable from a dead
tunnel — it cost a full debugging session to tell apart.

### 5. Federation enforcement rows converge (node side)

Two defects kept a hub-provisioned account permanently unenforced on the node
and made every heartbeat re-provision it:

- The enforcement-row lookup scoped by (inbound_id AND email). An account
  already served under another inbound missed the lookup, the INSERT died on
  the panel-wide unique email index ("UNIQUE constraint failed:
  client_traffics.email") and the sync stayed dirty forever. The lookup is now
  keyed on the email — the identity the unique index enforces — and mirrors
  the pushed plan onto the row that is already there, wherever it lives.
- The mirror also wrote `sub_id` into client_traffics, a table that has no
  such column (the field maps with gorm:"-"). One "no such column" error
  discarded the WHOLE update, so quota, expiry and enable never landed. The
  sub_id write is gone; the plan mirrors cleanly and the hub's sync converges,
  which also stops the per-heartbeat core restart churn it caused.

## Install

The release is the `latest` on the repo, and `install.sh` takes it:

```sh
curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash
```

The tunnel frame protocol is unchanged; 2.8.8/2.8.9 and 2.8.10 interoperate —
but both ends must run 2.8.10 for client→backend data to flow on peer-dialed
streams.
