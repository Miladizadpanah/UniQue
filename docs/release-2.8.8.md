# Release 2.8.8 — Tunnel relay is working, not just connected

## What this fixes

The native tunnel engine could report a live connection while the user traffic
path was broken or unreliable. This release fixes the relay end to end, so
both panels carry the same protocol revision and can accept concurrent
connections on the same forwarded port without cross-writing each other's
bytes.

### 1. Stream IDs no longer collide

The old relay used the forwarded port as the stream id. Two simultaneous
connections to the same port overwrote each other in the relay registry and
could deliver data to the wrong stream.

- Every accepted connection now receives its own monotonically increasing
  32-bit stream id.
- The open frame carries the forwarded source port separately, which is what
  the peer uses to resolve its backend.
- Stream ids are not reused immediately, so a lingering peer cannot receive
  data intended for a new stream.

### 2. All transports are now real transports

- TCP is unchanged.
- TCP + TLS now uses the panel's certificate and verifies it on both ends.
- WebSocket and WSS are real HTTP/WebSocket upgrades on a `/tunnel` path,
  including the server-side upgrade listener.
- UDP remains supported as a forwarded-port mode, not as a standalone tunnel
  carrier.

### 3. Frame writing is serialized

Concurrent relays and the keepalive writer could previously interleave a frame
header with another frame's payload. Frames are now written under a
connection-level lock, so one busy tunnel cannot stall the whole panel.

### 4. Keepalive is a real frame

Keepalive used to write a bare frame type byte, desynchronizing the peer.
It is now a normal framed message.

### 5. Startup and edits report real state

A newly created tunnel is enabled and started immediately. An edited tunnel is
restarted so the new address, token, certificate or transport applies without
a second enable click. If a start fails, the row records the concrete error
instead of pretending the tunnel is healthy.

### 6. Bad peers cannot wedge the server

The control handshake now has a deadline, so a peer that connects and sends
nothing cannot hold the accept loop forever.

## Install

The release is the `latest` on the repo, and `install.sh` takes it:

```sh
curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash
```

The tunnel protocol revision changed in this release; both ends must run
2.8.8 or newer.
