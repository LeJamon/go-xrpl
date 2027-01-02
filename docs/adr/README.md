# Architecture Decision Records

An Architecture Decision Record (ADR) captures a significant design decision: the
context that forced a choice, the decision taken, and its consequences. They are
immutable once accepted — a later decision supersedes an earlier one with a new
record rather than editing history.

| # | Decision | Status |
|---|----------|--------|
| [0001](0001-rippled-as-specification.md) | rippled as the specification | Accepted |
| [0002](0002-native-go-not-a-port.md) | Native Go implementation, not a line-by-line port | Accepted |
| [0003](0003-single-writer-engine.md) | Single-writer transaction engine | Accepted |
| [0004](0004-storage-architecture.md) | Content-addressed node store + relational indexes | Accepted |
| [0005](0005-cgo-for-crypto-and-tls.md) | CGO for peer TLS and secp256k1, with a pure-Go fallback | Superseded by ADRs 0006 and 0007 |
| [0006](0006-cgo-required-for-daemon.md) | CGO required for the goxrpl daemon | Accepted |
| [0007](0007-native-secp256k1.md) | Native libsecp256k1 for all secp256k1 operations | Accepted |
| [0008](0008-sync-and-ledger-acquisition.md) | Sync, catch-up and ledger acquisition | Accepted |
| [0009](0009-concurrency-model.md) | Concurrency model | Accepted |
| [0010](0010-portable-codecs.md) | Portable codecs and native seed decoding | Accepted |

## Current source locations

The source locations in older records reflect the tree at the time.
For the reference checkout used by [0001](0001-rippled-as-specification.md),
see the [current pin and upgrade procedure](../upgrading-rippled.md).
The engine described in [0003](0003-single-writer-engine.md) now lives in
[`internal/tx/engine`](https://github.com/LeJamon/go-xrpl/tree/main/internal/tx/engine).
