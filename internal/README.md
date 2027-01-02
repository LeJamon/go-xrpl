# Inside the node

Start with the [architecture guide](../docs/architecture.md) for the dependency
rules and the path from transaction submission to a validated ledger.
The packages here belong to the node. External consumers use the
[public libraries](../docs/api-stability.md).

| When changing… | Start here |
|---|---|
| Startup, shutdown or service wiring | [Node runtime](node/runtime.go) and [consensus setup](node/consensus_setup.go) |
| A transaction rule | [Transaction families](tx/), the [engine](tx/engine/) and the matching [behavior tests](testing/) |
| A ledger read or JSON-RPC response | [Snapshot queries](ledger/query/), [shared account results](ledger/query/result/) and [RPC handlers](rpc/handlers/) |
| Close time or ledger publication | [Timing rules](ledgertime/) and the [ledger service](ledger/service/) |
| Consensus or catch-up | [Consensus engine](consensus/rcl/), [catch-up planner](consensus/adaptor/catchup_planner.go) and [inbound ledgers](ledger/inbound/) |
| Serving ledger data | [Peer ledger provider](peermanagement/ledgersync.go) and the [consensus adaptor](consensus/adaptor/) |

See the [operator guide](../docs/operating.md) for build requirements, the
[conformance guide](../docs/conformance.md) for protocol checks, and the
[decision records](../docs/adr/README.md) for the rationale behind these boundaries.
