# Final transaction outcome regressions

These signed snapshots were recorded from the clean local rippled 3.5.0 source
tag, commit `fc46e966d221aea0b78d9d3088c5c0be4151b79f`, in
`/private/tmp/rippled-350-final-2266`. The source-only `StrictOracleRecorder`
build ran with signature verification enabled and completed 4,614 tests with
zero failures. Setup used ordinary transactions; no ledger objects or fixture
fields were injected or edited after recording.

The 3.5.0 oracle is intentionally identified by source commit only. No official
3.5.0 package or binary checksum is asserted by these fixtures; package and
executable provenance are pinned separately by the release oracle configuration.

`TestFinalOutcomeRegressionSnapshots` pins each file's SHA-256 digest and runs
the strict snapshot executor. Each case preserves the complete parent ledger,
rules, fees, signed input/order, open result/state, and closed transaction/state
bytes. The executor compares open admission, fee effects, closed metadata and
roots, and authenticated replay with signature checks enabled.

| Case | Boundary exercised |
|---|---|
| Batch with inner LoanSet | A Batch containing a LoanSet without its required counterparty returns `temINVALID_INNER_BATCH`. |
| LoanBrokerCoverWithdraw legacy freeze | A legacy cover withdrawal to a deep-frozen destination commits fee-only `tecFROZEN`. |
| AMMCreate directory boundary | Two IOUs from one issuer exercise the owner-directory boundary in Amount/Amount2 order. |
| AMMDeposit freeze before authorization | A frozen first asset takes precedence over a missing authorization line. |
| AMMWithdraw canonical asset precedence | Full withdrawal without explicit amounts follows the AMM's canonical asset order. |
| AMMWithdraw reversed assets at directory boundary | Amountless withdrawal exercises receiver directory ordering at the boundary. |
| PermissionedDomainSet first ticket | With `fixCleanup3_1_3` disabled, ticket 4 creates a domain keyed by raw Sequence=0. |
| PermissionedDomainSet second ticket | A second ticketed create collides with that legacy domain and returns `tefEXCEPTION`. |

