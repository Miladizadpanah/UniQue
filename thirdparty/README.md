# Vendored tunnel libraries

These directories are local forks wired into the main module with `replace`
directives in `go.mod`, so the panel builds without fetching them (and so a
patched fork can be carried in-tree, the same way BackPack carries its
`internal/thirdparty` forks):

- `noise/` — github.com/flynn/noise v1.1.0 (Noise protocol; the `stealth`
  tunnel transport). Only the standard library and golang.org/x/crypto.
- `smux/` — github.com/xtaci/smux, the BackPack fork (tcpmux / wsmux /
  wssmux tunnel transports).
- `kcp-go/` — github.com/xtaci/kcp-go/v5, the BackPack fork (kcp tunnel
  transport). One deliberate trim from the fork: the SM4 block-crypt
  constructor (and its tjfoc/gmsm dependency) was removed; UniQue derives an
  AES key from the tunnel token exactly like BackPack, so SM4 is dead code
  here.
- `reedsolomon/` — github.com/klauspost/reedsolomon v1.14.2 (FEC for kcp-go).
- `pkg-errors/` — github.com/pkg/errors v0.9.1 (kcp-go dependency; the
  upstream tag ships no go.mod, so a minimal one is provided).

Each directory keeps its upstream LICENSE. Test files were not copied.

## PostgreSQL driver stack

The panel's database engine is PostgreSQL (see `database/postgres.go`); the
driver stack is vendored the same way, so builds never fetch modules:

- `gorm-postgres/` — gorm.io/driver/postgres v1.6.3 (the GORM PostgreSQL
  dialector, a thin wrapper over pgx/stdlib). One deliberate patch: its
  go.mod pins gorm.io/gorm v1.31.2; the panel is on v1.31.1, so the pin was
  lowered to match (the dialector uses only stable Migrator/Dialector APIs).
- `pgx/` — github.com/jackc/pgx/v5 v5.14.1 (driver implementation; the
  panel imports `github.com/jackc/pgx/v5/stdlib` through the GORM driver).
- `puddle/` — github.com/jackc/puddle/v2 v2.2.4 (pgx connection pool).
- `pgpassfile/` — github.com/jackc/pgpassfile v1.0.0 (.pgpass parsing).
- `pgservicefile/` — github.com/jackc/pgservicefile (service file parsing;
  the repo publishes no tags, so this is its main branch head).

Their golang.org/x/{crypto,sync,text,sys} requirements are satisfied by the
versions the main module already requires. Test files were not copied; the
kept code stays byte-identical to upstream apart from the one go.mod pin
noted above.
