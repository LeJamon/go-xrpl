# Operating a node

This guide covers building, running, and configuring a go-xrpl node. For how the
node is put together internally, see [architecture.md](architecture.md); for the
library API, see [pkg.go.dev](https://pkg.go.dev/github.com/LeJamon/go-xrpl).

## Build requirements

Install the [source build prerequisites](https://github.com/LeJamon/go-xrpl/blob/main/README.md#building-from-source) and
run the following from the repository root.

```bash
just build
../tmp/goxrpl version
```

The build prepares the locked OpenSSL, libsecp256k1, and XRPLF `mpt-crypto`
libraries. The node uses them for peer TLS, signatures, and confidential MPT
operations. The version command reports `Confidential MPT crypto: available`.
Every node supports `ConfidentialTransfer` and defaults to voting no on it.

The recipe embeds `git describe --tags --always --dirty` in the binary. Set
`VERSION` explicitly to override it for a packaged build. For raw `go build`
and `go test` commands, prepare the libraries and load their environment once
in your shell.

```bash
./scripts/setup-mpt-crypto.sh setup
eval "$(./scripts/setup-mpt-crypto.sh env)"
go build -o ../tmp/goxrpl ./cmd/goxrpl
```

The [native backend documentation](https://github.com/LeJamon/go-xrpl/blob/main/crypto/mptcrypto/README.md) lists the
dependency revisions and distribution notes.

The `goxrpl` daemon and `addresscodec.DecodeSeed` require CGO. With
`CGO_ENABLED=0` you can use the other address operations, binary codec, keylets,
ledger entries, relational storage, Ed25519, SHA-512Half, RFC 1751, drops,
protocol, amendments, SHAMap, and key-value and node stores. The `check-native`
recipe fails early when CGO or the required pkg-config metadata is missing.

### Toolchain and native profiles

The `go` directive in [go.mod](https://github.com/LeJamon/go-xrpl/blob/main/go.mod) sets the minimum Go version for
source builds. CI exercises that version. The [Dockerfile](https://github.com/LeJamon/go-xrpl/blob/main/Dockerfile)
pins the release compiler and Alpine builder by tag and multi-platform
digest. It disables automatic Go toolchain switching. When updating the
builder, update the tag and digest together and check the `Go version` line
in the image's `goxrpl version` output. The consensus smoke job saves that
output in `goxrpl-version.txt`.

CI builds the native backend on Ubuntu and macOS. The container uses
Alpine with musl and links the daemon statically. Each build uses Conan's
detected build and host profiles, with the host C++ standard set to C++23.
The lockfile pins recipe revisions. The compiler, C++ runtime, architecture
and OS still determine which native packages the build can reuse.

The standard profile builds static, position-independent MPT code with
upstream tests enabled. Run `just test-mpt-crypto` to execute those tests
and the Go bridge checks. Run `just build` for the daemon and its startup
check.

## Running

```bash
just run                   # go run ./cmd/goxrpl
# or run the built binary
../tmp/goxrpl
# or hot-reload during development (needs `air`)
just dev
```

From the repository root, generate a starter `goxrpl.toml`. The default
Mainnet configuration also creates `validators.toml` in the same directory.

```bash
../tmp/goxrpl generate-config
```

The server examples below assume `goxrpl` is on your `PATH`. For a local build,
use `../tmp/goxrpl` in its place.

A fully-commented example lives at
[`config/examples/goxrpl.toml`](https://github.com/LeJamon/go-xrpl/blob/main/config/examples/goxrpl.toml). Every field there
is **required** unless marked optional — the server refuses to start if a required
field is missing.

### Startup ledger selection

The `server` command accepts one startup mode:

| Flag | Behavior |
|------|----------|
| `--start` | Start from a fresh ledger without consulting local history or the network. |
| `--load` | Load the newest complete ledger available in local storage. |
| `--ledger ID` | Load a locally stored ledger selected by `ID`. |
| `--ledgerfile PATH` | Load a full, expanded rippled ledger JSON file. |
| `--replay --ledger ID` | Load the selected ledger and its parent, then deterministically replay the selected close. |
| `--net` | Ignore local startup history and acquire the initial ledger from peers. |

The modes are mutually exclusive, except that `--replay` requires an explicitly
specified `--ledger`. A ledger identifier may be a 64-character hexadecimal hash,
the case-insensitive word `latest`, or an unsigned 32-bit decimal ledger sequence.
An explicitly empty `--ledger=` also means the latest local ledger.
`--ledgerfile` requires a non-empty path; its input is the full expanded ledger
JSON produced by rippled, including the expanded account state.

Fresh startup seeds the temporary chain with the configured genesis amendments
and does not request a network ledger. Network startup uses an amendment-empty,
unvalidated temporary ledger until a peer ledger is acquired. A successfully
loaded ledger file is stored in the configured node and relational databases, so
later `--load` or `--ledger` startups can select it without the source file.

An explicit local load, file load, or replay failure normally stops startup. Set
`[node_db].fast_load = true` only when falling back is acceptable: a failed
explicit load then starts from genesis in standalone mode or acquires an initial
ledger from the network in networked mode. With no startup flag on a networked
node, `fast_load` first attempts the latest local ledger and otherwise acquires
one from peers.

Fast-load integrity verification uses `[node_db].fast_load_workers` concurrent
workers. Leave it at `0` to select an automatic value based on available CPUs,
or set an explicit value from `1` through `64`. More workers can improve
verification throughput until storage bandwidth is saturated.

Startup replay is separate from the top-level `ledger_replay` setting.
`ledger_replay` advertises and controls peer replay capability; it does not select
a startup mode. `--replay` starts from the selected ledger's stored parent and
stages the selected transactions and close metadata for deterministic application
on the next ledger close.

Common recovery commands:

```bash
# Resume from the newest complete local ledger.
goxrpl server --conf /etc/goxrpl/goxrpl.toml --load

# Recover from a known local sequence (a 64-character hash also works).
goxrpl server --conf /etc/goxrpl/goxrpl.toml --ledger 32570

# Import an expanded ledger snapshot.
goxrpl server --conf /etc/goxrpl/goxrpl.toml --ledgerfile /var/lib/goxrpl/recovery-ledger.json

# Reproduce a stored close from its parent, or bypass suspect local history.
goxrpl server --conf /etc/goxrpl/goxrpl.toml --replay --ledger 32570
goxrpl server --conf /etc/goxrpl/goxrpl.toml --net
```

### Standalone server status

In standalone mode, `server_info` and `server_state` report `server_state: "full"`
and `validation_quorum: 0`. Fresh startup, with or without `--start`, reports
`complete_ledgers: "2"`; the first `ledger_accept` extends it to `"2-3"`.
Genesis ledger 1 is not included. Standalone mode ignores the network-specific
`[node_db].earliest_seq` retention floor.

Standalone admin responses omit two diagnostic fields you may see in
rippled 3.5.0.

- `load` is omitted. Rippled's admin `server_info` and `server_state` report its
  job queue's thread and job statistics; go-xrpl does not collect equivalent
  statistics. The separate fee-related `load_factor` fields remain available.
- `initial_sync_duration_us` is omitted in standalone mode because there is no
  consensus state-accounting tracker measuring the first transition to `full`.
  Networked nodes emit the measured duration, as a microsecond string, after
  their first sync. Standalone `state_accounting` attributes uptime to `full`.

### Time synchronization

Accurate host time is a hard requirement. The peer handshake rejects a connection
when the two nodes' clocks differ by more than 20 seconds, and go-xrpl does not
include an SNTP client. Install and enable a host time service such as `chrony` or
the operating system's NTP daemon, then monitor its synchronization state and
offset. Do not rely on a VM or container clock without a synchronized host.

### Endpoints

The server exposes the protocols configured in the `[server]` `ports` list. With
the example configuration:

| Endpoint | Default (example) | Purpose |
|----------|-------------------|---------|
| JSON-RPC (admin) | `http://127.0.0.1:5005` | Admin-role JSON-RPC, localhost only |
| JSON-RPC (public) | `http://0.0.0.0:5555` | Guest-role JSON-RPC |
| WebSocket (admin) | `ws://127.0.0.1:6006` | Admin-role WS + subscriptions |
| WebSocket (public) | `ws://0.0.0.0:6005` | Guest-role WS + subscriptions |
| Peer protocol | `0.0.0.0:51235` | XRPL peer overlay |
| Health check | `/health` on an HTTP port | Liveness probe |
| gRPC (optional) | `127.0.0.1:50051` | Clio integration (uncomment `[port_grpc]` and add it to `[server].ports`) |

A port gets **admin** role when its `admin` field lists the client's IP (CIDR
supported). When neither `admin` nor `secure_gateway` is configured, direct
loopback requests also receive admin role; other clients receive **guest** role.
Always set `secure_gateway` on a same-host public proxy backend so loopback does
not trigger that admin fallback.

The JSON-RPC handler accepts POST requests only. `GET /health` remains available
as the liveness endpoint, but it is still subject to the configured per-port
Origin and HTTP Basic Auth policy. Arbitrary GET query parameters are never
dispatched as RPC commands.

`server_info` and `server_state` accept `counters` and report shared HTTP/WebSocket
RPC timings, current RPC activity, and the node-store counters available from the
configured backend. The required `job_queue` and current `jobs` containers are
empty because go-xrpl has no central rippled-style JobQueue. For the same reason,
the admin-only `load` field is omitted rather than populated with unrelated
goroutine or client-admission statistics.

### TLS and reverse proxies

The HTTP and WebSocket listeners do not terminate TLS. For public RPC, run a TLS
reverse proxy on the same host and bind the guest RPC ports to loopback rather
than a public interface. The configuration rejects `https` and `wss` protocols
until native TLS termination is available. Set `secure_gateway` on each proxied
guest port to the proxy's exact source IP; for a same-host proxy this is normally
`127.0.0.1` or `::1`:

```toml
[port_rpc_public]
port = 5555
ip = "127.0.0.1"
protocol = "http"
secure_gateway = ["127.0.0.1"]

[port_rpc_admin_local]
port = 5005
ip = "127.0.0.1"
protocol = "http"
admin = ["127.0.0.1"]
```

Expose only the proxy's TLS listener publicly. Configure the proxy to strip
client-supplied forwarding and `X-User` headers before setting its own. Use
`Forwarded` or `X-Forwarded-For` to identify the client. When `Forwarded` is
present, goXRPL uses it even if `X-Forwarded-For` is also present. An empty or
invalid `Forwarded` value attributes the request to the proxy address. Scope
`secure_gateway` to the proxy's address.

Keep admin HTTP and WebSocket ports separate, loopback-only, and absent from the
public proxy configuration. The peer port is different: its TLS handshake feeds
the XRPL session signature, so peers must connect directly or through a
transparent TCP path that preserves TLS end to end. Do not terminate peer TLS in
an HTTP reverse proxy or load balancer.

### Standalone vs networked

The peer-discovery `ips` list and `[port_peer]` connect the node to the XRPL
overlay. For a single-node / local setup, leave `ips` empty (an empty list is
valid) so the node does not dial out. Validator operation additionally requires
`validation_seed` or `validator_token` (see [Validation](#validation)).

## Configuration reference

Fields are grouped as they appear in `goxrpl.toml`. TOML requires all top-level
keys to precede any `[section]` header.

### Unknown keys

A misspelled key stops startup. The loader reports the file and the unknown
keys in sorted order. For example, two typos in the main configuration produce
this error.

```text
unknown configuration keys in /etc/goxrpl/goxrpl.toml: node_db.online_delette, peers_maxx
```

Key names are case-insensitive. The check covers the main file, including
nested tables and active port sections, and a TOML `validators_file`.

- `[logging.partitions]` accepts arbitrary partition names.
- `[server].ports` must list at least one port. Each name identifies a table
  whose settings follow the port schema.
- An unlisted `[port_*]` table can stay in the file while its port is disabled.
  The loader ignores the contents of that table.

Environment variables do not override TOML keys. The server separately reads
`GOXRPL_PPROF` and `GOXRPL_METRICS` to configure diagnostic listeners.

### Top-level — peer protocol

| Key | Example | Meaning |
|-----|---------|---------|
| `compression` | `false` | Enable peer link compression. |
| `peer_private` | `0` | `0` = normal, `1` = private (do not advertise peers). |
| `peers_max` | `21` | Maximum peer connections. |
| `max_transactions` | `250` | Job-queue maximum (100–1000). |
| `ips` | list | Peer-discovery seeds (`"host port"`); empty list is valid. Optional. |
| `ips_fixed` | list | Always-connect fixed peers. Optional. |

### Top-level — Ripple protocol

| Key | Example | Meaning |
|-----|---------|---------|
| `relay_proposals` | `"trusted"` | `all`, `trusted`, or `drop_untrusted`. |
| `relay_validations` | `"all"` | `all`, `trusted`, or `drop_untrusted`. |
| `ledger_history` | `256` | Maximum sequence distance from the latest validated ledger for history: integer, `"full"`, or `"none"`; the boundary is inclusive. |
| `backfill` | `true` | Acquire missing historical ledgers within `ledger_history`; set to `false` to disable history acquisition while retaining live sync and validation. |
| `ledger_cache_size` | `256` | Recent in-memory ledger/transaction-index window and persisted-ledger lookup cache; integer from 1 to 384. |
| `fetch_depth` | `"full"` | Back-fill depth: integer, `"full"`, or `"none"` (values < 10 clamp to 10). |
| `network_id` | `"main"` | `"main"`, `"testnet"`, `"devnet"`, or an integer. |
| `ledger_replay` | `0` | `0` = disabled, `1` = advertise peer replay capability. Unrelated to startup `--replay`. |

### Top-level — client, storage, diagnostics

| Key | Example | Meaning |
|-----|---------|---------|
| `database_path` | `/var/lib/goxrpl/db` | Base directory for SQLite databases. |
| `debug_logfile` | `/var/log/goxrpl/debug.log` | Debug log path. |
| `node_size` | `"medium"` | Resource sizing: `tiny`, `small`, `medium`, `large`, `huge`. |
| `sweep_interval` | `60` | Cache and inbound-history sweep cadence in seconds (10–600); defaults to the `node_size` profile. |
| `beta_rpc_api` | `0` | Expose the beta API version. |
| `validators_file` | — | Path to `validators.toml`/`.txt`. Optional. |
| `genesis_file` | — | Custom genesis; omit for built-in defaults. Optional. |

Validator files may declare empty trust lists: `[validators]`, `[validator_keys]`,
or `[validator_list_keys]` in TXT, or `validators = []` or
`validator_list_keys = []` in TOML. This lets `goxrpl rpc --conf` load the
configuration without local trust anchors. A networked server still requires
at least one trusted validator or validator-list publisher key at startup;
`--standalone` skips the validators file. A file with no trust declaration is
rejected, as are nonempty validator-list sites without publisher keys.

### `[resources]` and `[acquisition]`

| Setting | Default | Meaning |
|---------|---------|---------|
| `resources.memory_mb` | `0` | Total managed-memory allowance in MiB; positive values select a fixed allowance. |
| `resources.available_memory_percent` | `33` | Percentage of available memory sampled at startup when `memory_mb = 0`. |
| `acquisition.memory_mb` | `0` | Optional acquisition/replay ceiling inside the shared allowance. Zero uses the shared pool; positive values must be at least 512 MiB. |

Automatic sizing uses currently available memory, not total installed RAM. On
Linux it uses `MemAvailable`, constrained by remaining cgroup memory limits
(including ancestor limits). A finite Go memory limit also constrains headroom.
The allowance stays fixed until restart: consumers reserve credits as they grow
and return credits when they release owned data. The node does not change
`GOMEMLIMIT`. Automatic sizing supports Linux and macOS; unsupported platforms or
failed probes require an explicit `resources.memory_mb`.

For example, 11 GiB available at startup with the default 33% gives a shared
allowance of about 3.63 GiB. This is the total across participating consumers,
including storage, rather than an additional 3.63 GiB solely for acquisition.
Use a fixed allowance when an operator or orchestrator already sizes the node:

```toml
[resources]
memory_mb = 4096

[acquisition]
memory_mb = 0
```

The pool covers acquisition/replay working data, node-object and FullBelow caches,
transaction relay cache, retained peer payloads and ledger-persistence workspace.
Pebble's block cache and memtable capacities are reserved before storage opens;
rotation includes the temporary third generation and charges the shared block
cache once. Progress reserves protect acquisition, inbound decoding, critical
peer traffic and durable writes from optional caches. The default 96 MiB
FullBelow working set is protected because state-base admission requires its
root completeness marks. Cache entry counts and TTLs
remain additional bounds. The node rejects an allowance that cannot fit its
configured fixed commitments and minimum working sets, with a configuration
error identifying the consumer that does not fit.

With a node database, persistence retains a protected 256 MiB workspace capacity
and charges only the current serialization batch. Transaction ingress and ledger
successors use a separate `speculative` account with a 64 MiB protected minimum
and 256 MiB ceiling. Both accounts remain inside the shared allowance. Temporary
speculative contention waits for budget changes for up to 100 ms without holding
the publication fence; oversized work is rejected immediately. This adds 64 MiB to the minimum
configured commitments needed to start a database-backed node.

After those progress reservations, the remaining capacity `R` determines cache
shares. These shares do not change the total allowance or existing progress
minima:

| Cache | Protected minimum | Maximum |
|-------|-------------------|---------|
| SHAMap clean records | `R / 4` | `R / 2` |
| NodeStore decoded records | `R / 8` | `R / 4` |
| Transaction relay | `0` | `R / 16` |

Each cache can reach its maximum regardless of which cache warms first when
other consumers hold only their minima. Under acquisition pressure the two
record caches can still use their protected minima. Shares round down to bytes;
a maximum that rounds to zero is capped at one byte because zero means
unlimited to the allocator. Such a cap cannot admit a record.

The SHAMap cache assigns one eighth of its maximum to peer records and the rest
to foreground ledger reads. Peer scans can evict only peer records, and peer
hits do not reorder the foreground LRU. Repeated peer requests reuse records
that fit in this segment; larger scans still perform storage reads. A local read
of a peer record promotes it only when a separately charged foreground copy fits
without evicting another foreground record. With a full peer segment, a
foreground working set of at most `3R / 16`, including retained structural
capacity, remains fundable under competing shared-pool pressure. Foreground
traffic can still replace its own working set, and online deletion invalidates
both segments. Tiny caches unable to hold one peer entry retain foreground
capacity instead.

SHAMap child reads consult existing NodeStore entries but admit new records only
into the upper cache. Peer lookups neither admit into nor promote entries in the
NodeStore cache. This avoids double admission on a SHAMap miss while retaining
lower-cache utility for direct NodeStore consumers. Cache misses still verify
node content before SHAMap admission. No cache invokes another cache to reclaim
memory while holding its lock.

`goxrpl_shamap_cache_access_total{class,event}` and
`goxrpl_nodestore_cache_access_total{class,event}` distinguish `foreground` and
`peer` lookups, hits, admissions, bypasses, capacity evictions, terminal admission
denials and failed reservation attempts. A reservation denial can recover after
eviction; it is not a terminal admission denial. `goxrpl_shamap_cache_class_bytes`
reports each segment's limit and retained bytes. Compare these with
`goxrpl_memory_budget_bytes{consumer,state="available"}` for effective shared
headroom; a nominal cache maximum is not its current available capacity.

`acquisition.memory_mb` remains compatible as a child ceiling. Existing explicit
512 MiB settings still constrain acquisition/replay to that amount; remove the
setting or set it to zero to allow elastic use of the shared pool. Optional
prefetch backs off before required work, and persistence admission slows ledger
production while committed writes drain. Memory-limited traversal remains a
partial result and does not imply a complete state tree.

This allowance is conservative accounting of participating allocations and fixed
capacities, not a process RSS limit. Live ledger/history trees with shared
ownership, bounded auxiliary indexes, Go runtime overhead, native allocations,
SQLite and OS page cache still need headroom. Immutable cache payloads retained
by a managed caller may be charged to both owners; these counters do not claim
unique physical-byte measurement. Independent offline replay commands keep their
own storage ownership.

Startup logs show the sizing source, available bytes, total allowance and each
consumer's reserved minimum and ceiling. Prometheus reports
`goxrpl_memory_budget_bytes{consumer,state}` and
`goxrpl_memory_budget_denied_total{consumer}`, released-byte and invalid-release
counters separately from process RSS and Go
heap metrics. Acquisition diagnostics continue to report useful nodes, traversal
visits, request occupancy, memory waits and pressure checkpoints. Bounded memory
alone does not prove that sync is progressing: monitor both state acquisition and
prepared/applied replay ledgers.

`goxrpl_memory_admission_total{origin,outcome}` distinguishes admitted, retried,
oversized, exhausted, canceled and aborted speculative admissions. Origins include peer,
local, RPC, transaction-set learning (`txset`) and successor work. Debug admission
logs include the origin, account, requested/used/limit/capacity bytes, retry count
and outcome. A rejected transaction-set learning attempt does not discard the
acquired set delivered independently to consensus.

Router GET_LEDGER serving reports `goxrpl_router_serve_queued{class}`,
`goxrpl_router_serve_active{class}`, and
`goxrpl_router_serve_retained_bytes{class}` for the queued and active request
work. The `class` label is limited to `ledger` and `txset`; these metrics do not
include peer labels. `goxrpl_router_serve_dropped_total{class}` counts requests
rejected by scheduler queue, per-peer, retained-byte or closed-scheduler limits.

`goxrpl_router_serve_completed_total{class}` and
`goxrpl_router_serve_canceled_total{class}` count admitted jobs by outcome.
`goxrpl_router_serve_queue_wait_seconds{class}` measures time from admission to
worker selection. `goxrpl_router_serve_service_seconds{class}` measures active
worker time; a job canceled while active still contributes a service sample,
while a job canceled while queued contributes neither duration sample. Retained
bytes estimate retained request structs, slice capacities and decoded node IDs,
including jobs being discarded. They exclude response construction and ledger
storage. The existing inbound reservation stays attached to each request until
serving or discard completes.

The router starts with `N = max(2, GOMAXPROCS/2)` serving workers and reduces
that count to the number of maximum-size replies that fit the `peer_serve`
account capacity, retaining at least two workers. The default 256 MiB ceiling
allows at most four workers. It reserves `max(1, N/4)` for transaction sets and
the remainder for ordinary ledger work. Reply admission can still shed work
when the shared node allowance is exhausted or a smaller account cannot fit
both classes' replies.
The classes have 64 and 192 pending slots and 8 MiB and 24 MiB retained-request
limits respectively. Each class allows eight queued and one active request per
peer, caps each peer at a quarter of its byte allowance, and selects peers
round-robin. Classes do not borrow workers or queue
capacity: this leaves capacity idle when only one class is busy, but ensures
that already-running work cannot occupy the other class's workers. Disconnect
and shutdown cancel queued and active jobs; storage calls without a context
finish before the next cancellation checkpoint.

### `[server]` and `[port_*]`

`[server].ports` lists the named port sections to open. Each named
`[port_<name>]` requires `port`, `ip`, and `protocol` (`http`, `ws`, `peer`, or
`grpc`); optional `limit` caps concurrent connections (`0` = unlimited) and
`send_queue_limit` sizes the per-connection WebSocket send buffer. `0` uses the
rippled-compatible default of 100; explicit values must be in the range 1–65535.
List IPs in `admin` to grant those clients admin role. `user` and `password`
enable HTTP Basic Auth and must be configured together. `allowed_origins` is an
exact list of HTTP(S) origins shared by HTTP CORS and WebSocket upgrades; an
empty list rejects browser-originated requests while clients without an Origin
header (including the CLI) remain usable. An admin-capable port that enables a
browser origin must also configure Basic Auth.

`[server].checkpoint_shutdown_grace` is the maximum time allowed to prepare a
fast-load checkpoint during a clean shutdown. It accepts a positive Go duration
string such as `"30m"` and defaults to `"2m"` when omitted. Set the service
manager or container graceful-stop timeout to at least the configured grace plus
one minute, with additional operational headroom, so checkpoint preparation and
the remaining shutdown phases can finish.

### `[node_db]` — content-addressed state store

| Key | Example | Meaning |
|-----|---------|---------|
| `type` | `"pebble"` | Backend engine. |
| `path` | `/var/lib/goxrpl/db/pebble` | Node-store directory. |
| `online_delete` | `512` | Keep this many recent ledgers online (`0` disables online delete). |
| `advisory_delete` | `0` | `1` = only delete on an explicit trigger. |
| `cache_mb` | `256` | Pebble block-cache capacity in MiB (`0` = 256 MiB). The writable and archive generations share this total. |
| `open_files` | `1000` | Pebble open-file soft limit (`0` = 500). Single stores require at least 74; rotating stores require an even value of at least 148 and split it between generations. A rotation briefly opens a third generation and may use another half-limit. |
| `cache_size` | `16384` | Decoded node-object cache entries (`0` = the `node_size` profile). This is independent of `cache_mb`. |
| `cache_age` | `5` | Decoded node-object cache age in minutes (`0` = the `node_size` profile). |
| `fast_load` | `false` | On networked startup, try the newest local ledger by default; also permit explicit load/replay failures to fall back to genesis or network acquisition. |
| `fast_load_workers` | `0` | Concurrent workers for fast-load integrity verification. `0` selects an automatic value based on available CPUs; explicit values may range from `1` to `64`. |
| `earliest_seq` | `32570` | Lowest ledger sequence to retain. |
| `delete_batch` / `back_off_milliseconds` / `age_threshold_seconds` / `recovery_wait_seconds` | `100`/`100`/`60`/`5` | Online-delete pacing (batch size, inter-batch pause, minimum age, catch-up wait). |

Before swapping Pebble generations, online delete refreshes the complete live
state with up to four workers, bounded by the available Go CPUs. Health checks
pause all refresh reads during the configured backoff. The ledger log reports
start, periodic node/rate progress, completion, failure, and cancellation.
Generation metadata advances only after the refreshed writable generation is
synced and the swap is durable. An interrupted refresh restarts its state-tree
walk from the root; any records that remain in the writable generation are
reused, but every live node is read again.

A networked node checks the volumes of `database_path` and `[node_db].path` at
every `sweep_interval` and shuts down cleanly when less than 512 MB is free.

The node store records its record-format version (currently `1`) in a reserved
marker record. A database created before the marker existed is stamped on its
first writable open, with no manual step. Startup fails with
`unsupported nodestore format version` when the database was written by a build
using a different format; run a build that supports that version. The marker is
separate from the rotating store's `<path>.generations.json` manifest, which
versions the generation directories rather than the records inside them.

Before upgrading a plain Pebble store, take an offline backup if you may need
to roll back. Builds that predate the marker can read version 1 nodes, but
their `DeleteBefore` pruning scan stops at the marker with `data corrupt`.
Restore the pre-upgrade backup before using that pruning path on an older
build. Generation-based pruning uses a directory swap and is unaffected.

### `[sqlite]` — relational index databases

Schema version 6 stores ledger headers alongside transaction and account indexes
in `transaction.db`, allowing each validated ledger to commit atomically.
`ledger.db` retains validations and amendment votes. The first startup imports
existing headers and removes indexes without a published header. Its legacy
header table is no longer used. Older binaries reject the upgraded schema;
restore a backup of both databases to return to an older version.

| Key | Example | Meaning |
|-----|---------|---------|
| `journal_mode` | `"wal"` | `delete`, `truncate`, `persist`, `memory`, `wal`, `off`. |
| `synchronous` | `"normal"` | `off`, `normal`, `full`, `extra`. |
| `temp_store` | `"file"` | `default`, `file`, `memory`. |
| `page_size` | `4096` | Power of two, 512–65536. |
| `journal_size_limit` | `1582080` | WAL/journal size cap in bytes. |

### `[overlay]`

| Key | Example | Meaning |
|-----|---------|---------|
| `max_unknown_time` | `600` | Seconds an outbound peer may stay in the "unknown" sanity state before being dropped (300–1800). |
| `max_diverged_time` | `300` | Seconds an outbound peer may stay "diverged" before being dropped (60–900). |
| `max_untrusted_count` | `300` | Maximum cached manifests for unlisted validator masters (50–1000). |
| `max_trusted_count` | `300` | Trusted-manifest allowance used when sizing manifest messages (50–1000). |

Both manifest-count keys are optional and default independently to `300`; an
explicit value must be between `50` and `1000`, inclusive.

### `[transaction_queue]`

Governs fee escalation and queueing (EXPERIMENTAL). Every key is optional;
omit one to use rippled's `TxQ::Setup` default, or set it explicitly
(including `0`, where allowed). Keys: `ledgers_in_queue`, `minimum_queue_size`,
`retry_sequence_percent`, `minimum_escalation_multiplier`,
`minimum_txn_in_ledger`, `minimum_txn_in_ledger_standalone`, `target_txn_in_ledger`,
`maximum_txn_in_ledger` (omit for no maximum), `normal_consensus_increase_percent`,
`slow_consensus_decrease_percent`, `maximum_txn_per_account`,
`minimum_last_ledger_buffer`.

### Optional sections

- **`[validation_archive]`** — persist pruned validations to a `validations` table
  for forensic queries, including partial validations. This go-xrpl extension is
  inspired by rippled's historical validation database. `enabled` (default false), `retention_ledgers`
  (`0` = forever), `batch_size`, `flush_interval_ms`, `delete_batch`,
  `in_memory_ledgers`. Backed by SQLite (shares `ledger.db`); under sustained
  write overload the archive counts drops and rate-limits warnings rather than
  blocking consensus. Independent maintenance drains expired rows in bounded
  batches even while archive writes are idle.
- **`[amendments]`** — `upvote` and `veto` set initial votes by amendment name.
  An upvote takes precedence over a veto in these lists. With SQLite or PostgreSQL, the
  node imports these preferences when it creates the vote table. Once that
  table exists, even if empty, use the admin `feature` RPC to change votes.
  The CLI requires `database_path`. Only programmatic callers that omit the
  relational database read these lists on every startup.

Before deploying to a public network, manually compare that network's amendment
state with this build's registry:

```bash
# Defaults to the XRPL Testnet JSON-RPC endpoint.
go run ./scripts/amendment-watch

# Check another rippled-compatible endpoint and require its expected network.
go run ./scripts/amendment-watch -rpc-url https://example.net:51234/ -network-id 1 -timeout 15s
```

The command exits nonzero when the remote node reports an amendment absent from
the local registry, even if it is disabled, or when a locally unsupported
amendment is enabled or holds majority. A known, disabled unsupported amendment
and an amendment present only in the local registry are safe. The check also
requires the same endpoint to report the expected network ID and a validated
ledger no more than 60 seconds old; HTTPS redirects are not allowed to downgrade
to HTTP.

### Validation

A validator node sets `validation_seed` (a seed) or, preferably, a
`validator_token` (rotatable token from `validator-keys`). Both are optional and
omitted on non-validating nodes. The trusted validator list is supplied via
`validators_file` or the network defaults selected by `network_id`.

## Storage backends

go-xrpl keeps content-addressed state separate from queryable indexes (see
[architecture.md](architecture.md#storage-layering)):

- **Node store** (`[node_db]`) holds serialized ledger objects keyed by hash.
- **Relational databases** (`[sqlite]`, under `database_path`) hold the
  transaction/account/ledger/validation indexes that answer history RPCs. SQLite
  is the default and needs no external service; a PostgreSQL backend
  ([`storage/relationaldb/postgres`](https://github.com/LeJamon/go-xrpl/tree/main/storage/relationaldb/postgres)) is
  available for shared deployments.

The node keeps following the chain when a validated ledger fails to persist.
It writes the relational indexes after the node store saves the ledger. A
failed data write leaves a gap in `complete_ledgers`. A failure publishing
the tip for an already durable ledger leaves that ledger in the range.

After a successful validated save, the node retries recent failed writes from
memory, including when peer backfill is disabled. With backfill enabled, it
can acquire older gaps within `ledger_history` from peers. Online deletion
limits local retries to ledgers at or above the retention floor.

During a clean shutdown, queued writes are settled first. If the current
validated tip is the retained owner of a failed save, it receives one final
queued attempt before the persistence worker drains and exits.

While validated saves keep failing, `server_info` and `server_state` include
a go-xrpl-specific `ledger_persistence` object with `consecutive_failures` and
`last_failed_seq`. The peer-port `/health` endpoint also reports a persistence
warning. A successful validated save clears the warning.

## See also

- [architecture.md](architecture.md) — how the node is structured.
- [conformance.md](conformance.md) — verifying behavior against rippled.
- [`config/examples/goxrpl.toml`](https://github.com/LeJamon/go-xrpl/blob/main/config/examples/goxrpl.toml) — the annotated reference config.
