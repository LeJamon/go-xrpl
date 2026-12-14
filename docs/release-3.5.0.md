# rippled 3.5.0 compatibility

The `v3_5_0` branch targets rippled commit `fc46e966d221aea0b78d9d3088c5c0be4151b79f`. The source tag, Linux package and executable checksums, and recording directories are in the [oracle pin](https://github.com/LeJamon/go-xrpl/blob/main/internal/testutil/rippled/pin.env). The [release comparison in issue #2350](https://github.com/LeJamon/go-xrpl/issues/2350) identifies the changes made after the initial 3.5.0 port.

| Area | Release behavior and verification |
| --- | --- |
| Wire definitions | All 86 transaction descriptors and all ten sections of `server_definitions` match the final reference. The canonical definitions cover 84,398 bytes with SHA-512Half `E4538EC5BCAC8A5811C7DB7311A426E108C6545E7481652DE8F2A8FDC7425191`. |
| Amendment rules | `fixCleanup3_5_0` is supported with a default vote of no. `XChainBridge` and `fixXChainRewardRounding` are obsolete. See the [amendment catalog](amendments.md) for all support and voting flags. |
| Transaction and ledger replay | The [strict corpus](https://github.com/LeJamon/go-xrpl/tree/main/internal/testing/conformance/testdata/rippled-3.5.0-v4) contains 110 signed cases across 16 amendment profiles. Go verifies the recorded outcomes, metadata and ledger state. A separate service test replays the cases from persisted parent ledgers and verifies the results after restart. |
| Final outcome regressions | [Eight signed snapshots](https://github.com/LeJamon/go-xrpl/tree/main/internal/testing/conformance/testdata/final-outcomes-3.5.0) exercise AMM authorization, rounding and owner-directory boundaries, Batch LoanSet, broker cover and freeze, and permissioned-domain tickets. |
| Networking and RPC | The peer interop job connects to the checksum-pinned final Linux binary. Focused Go tests exercise validator manifest admission and relay, peer reply correlation, RPC pagination and charging, and the funded-amount boundary in `book_offers`. |
| Local load fees | With the default `local_load_fee_updates = true`, goXRPL checks once per second whether the open-ledger fee level exceeds the transaction queue’s reference level. Rippled checks node-wide job queue pressure. The two nodes can therefore report different local fees under load. |

## Explicitly enabled test amendments

Cosign, Smart Escrow, LendingProtocolV1_2 and ConfidentialMPTKeyRotation are marked unsupported by the final reference. Their execution paths can be exercised on a ledger that explicitly enables them. For Smart Escrow the final tag leaves WASM execution unfinished. For ConfidentialMPTKeyRotation it leaves proof verification unfinished for mirror replacement and holder rotation or recovery. On those proof-bearing paths goXRPL returns `tecBAD_PROOF`. Recovery cancellation and the confidential transaction epoch checks are implemented.

## Reproduce the checks

Set `GOXRPL_ORACLE_DIR` to a clean checkout at the pinned commit. Run the following from the module root.

```sh
go test ./...
go test ./internal/testing/conformance -run '^TestFinalOutcomeRegressionSnapshots$' -count=1
go test ./internal/ledger/service -run '^TestServiceSnapshotExecutionFromDurableParent$' -count=1
just test-docker
```

The [generated conformance report](conformance-status.md) shows the executed strict cases and their coverage limits. The [release upgrade guide](upgrading-rippled.md) describes how to regenerate the recordings and compare their provenance.
