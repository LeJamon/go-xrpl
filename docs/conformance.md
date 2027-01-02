# Conformance

The release oracle is the private **XRPLF/xrpld-private** tag and commit named
by `ORACLE_TAG` and `ORACLE_COMMIT` in
[`pin.env`](https://github.com/LeJamon/go-xrpl/blob/main/internal/testutil/rippled/pin.env); `ORACLE_CHECKOUT` is its
clean local checkout. A public corpus or a version string alone cannot
establish parity with that source. Release sign-off, recorded in
`docs/release-<tag>.md`, remains a separate gate.

## Required signed snapshot corpus

`internal/testing/conformance` executes the committed v4 corpus named by
`ORACLE_CORPUS` during ordinary package tests. `just conformance` runs the
required check against that corpus by default; `--corpus PATH` selects another.
A required `go test` run (`GOXRPL_CONFORMANCE_REQUIRED=1`) has no default and
fails unless `GOXRPL_FIXTURES_DIR` names the corpus.

Relative corpus paths are resolved from the repository root, including when
`go test` runs from the package directory. Absolute paths select external corpora.

```sh
just conformance
GOXRPL_FIXTURES_DIR="$(sed -n 's/^ORACLE_CORPUS=//p' internal/testutil/rippled/pin.env)" \
  GOXRPL_CONFORMANCE_REQUIRED=1 GOXRPL_CONFORMANCE_REPORT=/tmp/conformance-report.json \
  go test -race -count=1 -v ./internal/testing/conformance
```

Each case starts from the C++ recorder's complete parent ledger, captured before
the tested submission: header, state entries, transaction/metadata leaves,
effective rules and fees. Explicit rules must equal the rules loaded from the
authenticated Amendments SLE, including permanent rules. The signed transaction
bytes, optional `pre_submit` history and close inputs are recorded separately
from expectations. Optional `history` entries describe earlier authenticated
parents, signed submissions and closes that establish the queue's fee history.
They execute through the production close and open-ledger acceptance paths.
Serialized `open_ledger_inject` and `open_ledger_erase` inputs reproduce the
recorder's transient view changes without closing them into the parent. They
are explicit diagnostic inputs, never inferred from expected output.

Prior submissions execute in order through the same queue. Go verifies the parent roots, submits
those unchanged bytes with signature checks enabled, and compares the first
observed boundary, symbolic/numeric TER, applied/queued flags, fees and state.
Closing the recorded transaction set must reproduce every state and
transaction/metadata byte, AccountHash, TxHash, full header and ledger hash.
The same closed leaves also execute through production inbound replay. Applied
submissions must retain their signed bytes and returned diagnostic metadata in
the open transaction map; queued submissions must remain in the actual queue.
Rejected transactions must preserve state. Inputs are never autofunded,
renumbered, re-signed, rewritten, or retried to fit an expected result.

The manifest binds fixture bytes and recorder source to SHA-256 checksums. It
records oracle repository/tag/commit, recorder commit, binary hash, build
identity, configuration hash and all 16 combinations of `fixCleanup3_4_0`,
`LendingProtocolV1_1`, `BatchV1_1` and `fixBatchV1_2`. Actual parent rules
must match the advertised profile. Supported profiles must each have executable
cases; incomplete matrices and wholly excluded corpora fail.
Unsupported profiles must have a reason and no fixture files; the generator
accepts `--unsupported-profile ID=REASON` only for fix-enabled, Batch-disabled
combinations. The committed corpus records every combination as supported.

Unknown fields, duplicate JSON keys, unknown amendments, dependency/step fields,
malformed snapshots, changed checksums, mixed oracle identities, missing files,
unreadable files and symlinks fail before replay. Contract tests exercise these
controls and deliberately change expected outcomes/state/metadata to prove the
comparator reports mismatches.

The recorded open-state comparison exposed premature transaction threading in
Go. The shared commit path now leaves `PreviousTxnID`/`PreviousTxnLgrSeq` and
total XRP unchanged during open submission, while charging the account fee and
consuming its sequence or ticket. Closed application performs threading and
fee destruction. Go retains its diagnostic metadata API without committing
previewed threading to the open view. Success, fee-claim recovery, dry runs and
new account creation have regression coverage. Existing threading and metadata
regressions explicitly select closed application or rebuild their setup at
close, preserving their original byte and hash expectations.

## Reading the evidence

The required CI job retains the corpus and engine JSON reports, deterministic
order/soak execution logs, and durable ledger service execution logs. See
[engine evidence](engine-execution-evidence.md) for the execution stages and
limits. Corpus reports reconcile
`discovered = executed + skipped + excluded` and
`executed = passed + failed`, both overall and by suite, transaction family
and amendment profile. Every exclusion or skipped case has a reason. Zero
execution and filtered-out cases fail the required run. The summary command's
optional suite filter, `--failing` and `--list-fail` affect presentation;
the complete corpus still executes. `CONFORMANCE_TIMEOUT` defaults to 300s.

A successful run proves the recorded cases under their recorded profiles.
The manifest's `coverage_limits` and the corpus README describe unrecorded
surfaces. This corpus does not by itself establish full release parity. The
pinned private-oracle peer and consensus jobs verify the oracle artifact and
runtime definitions separately. Historical public-oracle checks remain
compatibility checks; they cannot substitute for private-oracle evidence in the
release gate.

## Recorder and legacy runner

The [runner fidelity audit](conformance-runner-audit.md) reconciles the already
completed safeguards and remaining v3 assumptions with the required v4 path.

See the corpus README for the exact executed C++ build, recording commands,
checksums and coverage inventory. `scripts/recorded-corpus-manifest.py` verifies
the clean private checkout and the recorder commit, inventories already-recorded
files, and never rewrites fixture inputs or expected outputs. Regeneration needs
authorized access to the private oracle; replay of the committed corpus does not.

The v3 runner remains for diagnostic contract tests only. Its historical funding,
AMM-address rewriting, dependency and named-step override machinery is not used
by required conformance or differential fuzz replay. The old
`scripts/conformance-out-of-scope.txt` policy applies only to that legacy runner;
it cannot silently exclude Batch, Vault or other v4 cases.

- [Architecture](architecture.md) describes the transaction pipeline.
- [Upgrading rippled](upgrading-rippled.md) is the runbook for moving to the next release.
- [Contributing](https://github.com/LeJamon/go-xrpl/blob/main/CONTRIBUTING.md) describes the oracle-based implementation workflow.
