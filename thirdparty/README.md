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
