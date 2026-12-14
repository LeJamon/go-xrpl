# Architecture

go-xrpl implements an XRP Ledger node in one Go module,
`github.com/LeJamon/go-xrpl`. A [pinned rippled release](conformance.md)
defines the protocol behavior to match. The [API stability policy](api-stability.md)
covers the libraries available to other modules.

## Package layout

### Dependency direction

`cmd/goxrpl` starts `internal/cli`. For the server command, `internal/node`
constructs the ledger service, consensus components and transports. Each
consumer declares the operations it needs. For example, the router and
the adaptor both use the ledger service constructed by the node.

The [import rules](https://github.com/LeJamon/go-xrpl/blob/main/.golangci.yml)
enforce these boundaries.

| Code | Boundary |
|---|---|
| Public libraries | Production files must keep the node’s `internal/` tree out of their imports. |
| `internal/ledger` and `internal/ledgertime` | Production files stay independent of consensus. Ledger and consensus code share the close-time rules in `internal/ledgertime`. |
| `internal/consensus/rcl` and `internal/consensus/csf` | The algorithm and simulator stay independent of the ledger implementation. The adaptor connects the algorithm to a real ledger. |
| `internal/rpc`, `internal/grpc` and `internal/ledger/query` | Production code uses consumer interfaces for ledger service operations. The rule allows `internal/ledger/service/svcerr` for shared errors. |

For a JSON-RPC account query, `ResolveLedger` resolves the selector to a
snapshot. The RPC adapter runs a read-only query on that snapshot.
`internal/ledger/query/result` holds the dependency-free types for
`account_lines`, `account_offers`, `account_channels` and `account_objects`.
The query and RPC packages alias those types, so both the production adapter
and the RPC test environment can return the same values directly. Request
defaults and response presentation stay in RPC. Operations that need live
state, such as submission, simulation and history lookup, use the service.
gRPC selects a ledger and reads its state directly.

### Public packages (importable by external consumers)

| Package | Responsibility | rippled analogue |
|---------|----------------|------------------|
| [`amendment`](https://github.com/LeJamon/go-xrpl/tree/main/amendment) | Amendment/feature registry and the per-ledger `Rules` that gate feature-dependent behavior | `Feature.cpp`, `amendmentTable` |
| [`codec/addresscodec`](https://github.com/LeJamon/go-xrpl/tree/main/codec/addresscodec) | base58 address/seed/key encoding (classic + X-addresses) | `tokens.cpp`, `AccountID.cpp` |
| [`codec/binarycodec`](https://github.com/LeJamon/go-xrpl/tree/main/codec/binarycodec) | Canonical binary serialization of XRPL objects | `STObject`, `Serializer` |
| [`config`](https://github.com/LeJamon/go-xrpl/tree/main/config) | `goxrpl.toml` parsing and validation; unknown keys are rejected | `Config.cpp` (`rippled.cfg`) |
| [`crypto`](https://github.com/LeJamon/go-xrpl/tree/main/crypto) | native libsecp256k1-backed secp256k1 keys/signing/verification plus Ed25519; `sha512half` provides SHA-512Half | `PublicKey.cpp`, `SecretKey.cpp` |
| [`drops`](https://github.com/LeJamon/go-xrpl/tree/main/drops) | Type-safe XRP amount arithmetic and reserve math | `XRPAmount.h` |
| [`keylet`](https://github.com/LeJamon/go-xrpl/tree/main/keylet) | Derivation of the 256-bit keys identifying ledger entries | `Indexes.cpp` (`keylet::`) |
| [`ledger/entry`](https://github.com/LeJamon/go-xrpl/tree/main/ledger/entry) | Serializable Ledger Entries (SLEs) and ledger-object definitions | `SLE`, `LedgerFormats` |
| [`log`](https://github.com/LeJamon/go-xrpl/tree/main/log) | Structured logging on `log/slog` with Trace/Fatal levels and named partitions | `Journal`, `Logs` |
| [`protocol`](https://github.com/LeJamon/go-xrpl/tree/main/protocol) | Protocol constants, hash prefixes, wire-type tags | `HashPrefix.h`, `Protocol.h` |
| [`shamap`](https://github.com/LeJamon/go-xrpl/tree/main/shamap) | SHA-512Half tree (SHAMap) backing ledger state and tx-set hashing. [`shamap/store`](https://github.com/LeJamon/go-xrpl/tree/main/shamap/store) adapts a node store to it | `SHAMap` |
| [`storage`](https://github.com/LeJamon/go-xrpl/tree/main/storage) | Persistence: `kvstore` (memory/Pebble), `nodestore` (content-addressed state), `relationaldb` (SQLite/PostgreSQL indexes) | `NodeStore`, `SQLiteDatabase` |
| [`version`](https://github.com/LeJamon/go-xrpl/tree/main/version) | The node's software and build versions | `BuildInfo.cpp` |

The address and binary codecs, `keylet`, and `ledger/entry` support
`CGO_ENABLED=0`. `addresscodec.DecodeSeed` selects a concrete signing
algorithm and is available in CGO builds. The daemon requires native
dependencies under [ADR 0006](adr/0006-cgo-required-for-daemon.md).
See [operating the node](operating.md#build-requirements) for the build profiles and
[ADR 0010](adr/0010-portable-codecs.md) for the codec boundary.

### Internal packages

| Package | Responsibility |
|---------|----------------|
| `cmd/goxrpl`, `internal/cli` | CLI entrypoint (Cobra). Subcommands: `server` (the default), `rpc`, `compare`, `generate-config`, `migrate-rotation-state`, `version`, and `replay` / `replay-range` from `internal/replaytool` |
| `internal/node` | Composition root. Builds every subsystem in stages, starts them, and shuts them down in order (`runtime.go`) |
| `internal/tx` | Transaction engine (`engine`), invariant checks (`invariants`), and one subpackage per transaction family; `all` registers them |
| `internal/ledger` | Ledger type and lifecycle: `service`, `query` (snapshot queries and shared account results), `openledger`, `inbound`, `shamapstore`, `cleaner`, `genesis`, `header`, `skiplist`, `selector`, `localtxs`, `negativeunl`, `replayfault`, `state` |
| `internal/ledgertime` | Resolution changes, midpoint rounding and monotonic ledger close times |
| `internal/consensus` | Consensus: the `rcl` engine, the `adaptor` that binds it to the node, the `csf` simulation framework, `ledgertrie`, the vote producers (`feevote`, `amendmentvote`, `negativeunlvote`) and the validation `archive` |
| `internal/txq` | Transaction queue and fee escalation |
| `internal/feetrack` | Local load-fee tracker (rippled's `LoadFeeTrack`) |
| `internal/rpc` | JSON-RPC + WebSocket server, `handlers`, `subscription` |
| `internal/grpc` | gRPC `XRPLedgerAPIService` (`GetLedger`, `GetLedgerEntry`, `GetLedgerData`, `GetLedgerDiff`) |
| `internal/peermanagement` | Peer overlay: handshake, peers, discovery, relay, serving; `peertls` (OpenSSL-backed TLS), `resource` (per-endpoint charging), `cluster`, `message`, `proto` |
| `internal/manifest` | Validator manifest parsing, verification, caching and persistence |
| `internal/validator/list` | Publisher-signed validator lists (rippled's `ValidatorList` + `ValidatorSite`) |
| `internal/watchdog` | Detects stalled event loops and forces terminal recovery at the abort threshold |
| `internal/membudget` | Node-local byte admission pool: each consumer has a protected minimum and shares the remaining capacity |
| `internal/observability` | Prometheus collectors and process-level metric sources |
| `internal/cmdexit` | Sentinel error for a non-zero CLI exit without an extra error line |
| `internal/testing` | Behavioral test suites, one directory per feature, and the `conformance` corpus runner |
| `internal/testutil` | Test helpers; `rippled` locates the pinned rippled sources for inventory tests |
| `internal/statecompare` | Client for the xrpl-state-compare replay data plane |

## Transaction flow

The transaction families register their types through `all.RegisterAll()`.
See the generated [transaction catalog](supported-transactions.md) for
the current set. The engine in `internal/tx/engine` processes a transaction
against a ledger view in three stages.

1. **Preflight** checks the format, amendments, flags and transaction
   structure. A type usually implements `Transaction.Validate()` for
   context-free checks and can supply additional rule-dependent checks.
   Batch and flag-aware types have dedicated preflight paths. Signature
   checks follow the structural checks.
2. **Preclaim** checks ledger-dependent conditions such as account sequence,
   fees and signing authority. Types that implement `Preclaimer` run additional
   checks on a read-only view.
3. **Apply** executes the transaction and produces metadata. For an applied
   `tec` result, the engine discards the transaction changes, charges the fee,
   consumes the sequence or ticket, and performs result-specific cleanup.
   Retry and fail-hard flags can leave a `tec` unapplied. Invariants run
   before commit.

The engine maps validation errors to transaction engine results (TERs).
Field order, presence and support for multi-purpose tokens (MPTs) are
checked against the pinned formats. Go struct tags also control how values
are projected to the wire. Step 6 of the [upgrade guide](upgrading-rippled.md)
describes the checks and the fields with special handling.

One writer applies transactions to a given open ledger in order
([ADR 0003](adr/0003-single-writer-engine.md)). During submission,
`OpenLedger.SubmitDetailed` can ask `internal/txq` to apply a transaction
now or hold it with `terQUEUED`. On close the queue can refill the next open
ledger.

## Ledger lifecycle

Ledger state is a pair of SHAMaps — the account-state tree and the transaction
tree — whose root hashes, together with the header fields, determine the ledger
hash. `internal/ledger/service` owns this lifecycle and tracks three frontiers:

- **Open ledger** (`openledger`) — the mutable ledger under construction;
  transactions apply here as they arrive.
- **Closed ledger** — at close time the agreed transaction set is applied in
  canonical order and the resulting state and transaction trees are hashed into
  a new header, mirroring rippled's `NetworkOPs`/`LedgerMaster` accept path.
  Consensus uses `Service.AcceptConsensusResultWithPublicationGuard`.
  Standalone mode uses `Service.AcceptLedger`.
- **Validated ledger** — the newest ledger with a quorum of trusted
  validations. The adaptor reports its sequence, hash and signing time through
  `Service.SetValidatedLedgerAt`.

Around those frontiers:

- **Persistence worker** — closed ledgers are queued and written by a single
  background goroutine. It writes the state and transaction node deltas to the
  node store before the header, then updates the relational index. Shutdown
  drains the queue.
- **History window** — `ledger_cache_size` (default 256) bounds the ledgers and
  indexes kept in memory. `ledger_history` is a different setting: it sets how
  far back the node acquires history from peers and is cross-checked against
  `online_delete`.
- **Online delete** (`shamapstore`) — with `[node_db] online_delete` set, a
  rotator deletes complete ledgers below the rotation boundary from the node
  store and the relational index once enough validated ledgers have passed.
- **Integrity** — `cleaner` verifies stored ledgers in the background;
  `replayfault` durably records a replay failure, which stops the node from
  proposing and signing validations until it is resolved
  (see [replay-fault-recovery.md](replay-fault-recovery.md)).

## Consensus

`internal/consensus` defines the `Engine` and `Adaptor` interfaces
(`engine.go`). Three packages matter most:

- **`rcl`** — the consensus engine (Ripple Consensus Ledger): proposals,
  disputes, the close-time tie-break, validation tracking, and preferred-ledger
  selection through `ledgertrie`. There is one engine implementation.
- **`adaptor`** — the production implementation of `consensus.Adaptor`. It
  bridges the engine to the ledger service, the peer overlay and the transaction
  queue. It owns the inbound message `Router`, the validator identity, the
  outbound sender, the operating mode, and the catch-up, replay and acquisition
  machinery described in the next section. `NewFromConfig` builds the whole
  group as a `Components` value. At startup it passes the same service through
  separate ledger interfaces to the adaptor, router, catch-up coordinator and
  peer ledger provider. Each keeps only the methods it uses. The node owns
  service startup and shutdown.
- **`csf`** — the *Consensus Simulation Framework*. It drives the same
  `rcl.Engine` through a simulated adaptor, with a manual tick and no real
  network or clock, for deterministic tests of the algorithm.

Supporting voting subsystems live alongside them: `feevote` (fee voting),
`amendmentvote` (amendment activation), and `negativeunlvote` (Negative UNL).
`archive` persists validations evicted from memory when `[validation_archive]`
is enabled.

## Sync and catch-up

`internal/ledger/inbound` handles an individual ledger acquisition. The
router in `internal/consensus/adaptor` drives the catch-up coordinator.
For each target the coordinator captures local progress, peer evidence,
capacity and the current `syncPhase`. The pure `planCatchup` function
returns one action. If an attempt declines, the coordinator can record that
outcome and ask for the next action in the same turn.

The registry tracks work already in flight. Admission checks peers, limits
and memory before a new fetch. The replay pipeline prepares consecutive
ledgers on workers and publishes them in order through the router. Recovery
can freeze a pivot for a full-state fetch, retry a missing ledger or replace a
stale acquisition. The session phase controls when replay can advance.
Consensus role and node operating mode are separate.

See [ADR 0008](adr/0008-sync-and-ledger-acquisition.md) for action priority,
fallback paths, phase transitions and bounds.

## Peer overlay

`internal/peermanagement` implements the XRPL peer protocol:

- **`Overlay`** owns the listener, the peer set, discovery and relay. **`Peer`**
  owns one connection with a read, a write and a ping loop.
- **Handshake** — `peertls` provides TLS over an OpenSSL CGO shim and exposes the
  session's shared value, which the handshake signs
  (see [ADR 0006](adr/0006-cgo-required-for-daemon.md)).
- **Bounded inbound lanes** — messages leave the overlay on separate bounded
  channels per traffic class: consensus, consensus control, ledger data,
  transactions, manifests and service traffic. Consensus and acquisition lanes
  apply backpressure to the sending peer's read loop; the transaction and
  service lanes shed and count the drop.
- **Read budgets** — a peer reserves bytes in an overlay-wide budget before it
  reads a large frame (default three maximum-size messages), and each frame has
  a time budget derived from its size.
- **Resource charging** — `resource` keeps a decaying balance per endpoint;
  misbehaving peers are warned, then dropped.
- **Serving** — requests for ledger data are executed by a bounded
  `ServeScheduler` with per-peer queue and concurrency limits. Replay deltas,
  proof paths and fetch packs carry the request context through the ledger
  provider to storage. The scheduler and metrics collectors share snapshots
  from `internal/peermanagement/servestats`.

[ADR 0009](adr/0009-concurrency-model.md) documents lane capacities, goroutine
ownership, panic boundaries and lock ordering.

## Storage layering

go-xrpl separates content-addressed state from queryable indexes, matching
rippled's split between its NodeStore and its relational databases
(see [ADR 0004](adr/0004-storage-architecture.md)):

- **`storage/kvstore`** — the low-level key/value interface, with an in-memory
  backend (`memorydb`) and a persistent Pebble backend (`pebble`).
- **`storage/nodestore`** — content-addressed storage of serialized ledger
  objects, keyed by their SHA-512Half hash. The SHAMap and ledger layers compute
  the keys; the nodestore treats payloads as opaque and never recomputes them.
  It adds positive and negative caches and batched reads.
- **`shamap`** — reads and writes tree nodes through the `shamap.Family`
  interface. Use `shamap/store.New(db)` for an injected database or
  `shamap/store.NewMemory()` for an in-memory family. Both keep Pebble out
  of the import graph. The existing `shamap/backend` package includes the
  Pebble openers and retains its original types and constructors.
- **Rotation** — when online delete is enabled the node store runs on a
  rotating Pebble store (`nodestore.RotatingKVDatabase`). Deletion happens by
  rotating generations instead of deleting keys one at a time.
- **`storage/relationaldb`** — SQL-backed secondary indexes (ledgers,
  transactions, the account-transaction index, validations, amendment votes) that
  answer history queries the content-addressed store cannot. Default backend is
  `sqlite` (pure-Go, with ledger headers and indexes committed together in `transaction.db`);
  `postgres` is an alternative for shared deployments, selected by a
  `postgres://` `database_path`.

## RPC and gRPC

- **Transports** — `internal/node` binds HTTP JSON-RPC, WebSocket and gRPC
  listeners from the named port sections in `[server].ports`. The peer overlay
  owns the peer listener.
- **Methods** — `internal/rpc/handlers` holds one handler per method, built into
  a registry. [rpc-methods.md](rpc-methods.md) is the generated catalog.
- **Admission** — each request gets a role (guest, user, admin, identified,
  proxy) from its port configuration and source address. Dispatch checks load
  first, then the method's required role, then charges the client's resource
  balance.
- **Subscriptions** — `internal/rpc/subscription` tracks WebSocket and URL
  subscribers; the ledger service and consensus publish events to it.
- **gRPC** — `internal/grpc` serves the ledger-data API. No gRPC listener
  starts unless a port section with the `grpc` protocol is configured.

## Node assembly and shutdown

`internal/node/runtime.go` runs startup in order. A failure enters the same
shutdown path as a running node, with only the components built so far.

1. Configure memory budgets, storage, the ledger service and maintenance.
   In-memory startup leaves the optional persistent SHAMap family unset.
2. The `configureConsensus` stage in `runtime.go` wires the network components
   using the constructors in `consensus_setup.go`.
   Standalone mode creates its own resource manager and skips the overlay,
   router and consensus engine.
3. Configure the watchdog, bind RPC services and event streams, then open the
   transport listeners.
4. Start the components, serve RPC, start the watchdog when enabled, and
   start the load manager.

`consensus_status.go` binds read-only views for consensus, operating state,
peers and the router. Validator queries in `validator_keys.go` read the
current trust set after a reload. Without a router, transaction-ingress
metrics still report work done by the ledger service. Commands such as
connecting to a peer or requesting a ledger go through separate bindings.

Shutdown stops the load manager, watchdog and sampler, then cancels the run
context. The node shuts down the transports and stops acquisitions before
stopping maintenance, the peer connection scheduler and consensus. The
ledger service drains persistence before checkpoint preparation and store
closure. If a timed-out worker could still access a store, shutdown reports an
error and leaves that store open. Cleanup releases the installed metrics
callbacks on both normal exit and failed startup.

## Where to go next

- [operating.md](operating.md) — running and configuring a node.
- [conformance.md](conformance.md) — how rippled-parity is verified.
- [adr/](adr/) — the design decisions behind this structure.
- [Contributing](https://github.com/LeJamon/go-xrpl/blob/main/CONTRIBUTING.md) — the implement-against-rippled workflow.
- [pkg.go.dev/github.com/LeJamon/go-xrpl](https://pkg.go.dev/github.com/LeJamon/go-xrpl) — full API reference.
