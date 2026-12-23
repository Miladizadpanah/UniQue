# Release 2.9.2 — the pair has two halves

Base: v2.9.1 (b797969).

## Reverse tunnels actually carry traffic

`Normalize()` derived the WIRE ROLE from the tunnel's DIRECTION:

```go
t.Role = RoleFor(t.Direction)   // RoleFor(reverse) == server, always
```

Direction describes the pair as a whole and is identical on both rows — "reverse"
means the Iran side listens. Deriving the role from it stamped `server` on BOTH
halves, so neither end ever dialed. Both panels reported the tunnel as **up**,
the forwarded ports never opened, throughput stayed at `0 B ↑ / 0 B ↓`, and the
only symptom an operator could see was silence.

Role and direction are now separate questions. A row that already carries a
role keeps it — one half listens and the other dials, regardless of direction.
Only an unset role falls back to the direction's default, which keeps rows
written by older binaries working. Covered by three regression tests
(`database/model/tunnel_role_test.go`): both halves keep their own role, an
unset role follows the direction, and a legacy role implies the direction.

## Port maps

- The forwarded-port form takes the ports the operator actually serves on the
  SOURCE panel: `local` is the port opened on this side, `backend` is where the
  relay lands (`127.0.0.1:<port>` for a service on the same host). Ports already
  bound by the panel's own services cannot also be claimed by the tunnel — the
  listener fails and the whole tunnel stays down, which is why the port list is
  validated rather than accepted blindly.

## Verification

- `go build ./...`, `go vet ./...` clean.
- `go test ./...` green: 17 packages, zero failures.
