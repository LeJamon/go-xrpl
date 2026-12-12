# Private rippled 3.5.0 signed snapshot corpus

These strict files were emitted by the executed C++ `app/StrictOracleRecorder`
linked against `XRPLF/xrpld-private` tag `3.5.0`, commit
`fc46e966d221aea0b78d9d3088c5c0be4151b79f`. `manifest.json` authenticates every
strict fixture, the five recorder inputs, the recorder source commit, the clean
recorder binary, the archived build identity, the configuration and all 16
amendment profiles. The same recorder emits eight final-outcome regressions;
`record-v4.py` moves those to the separate final-outcomes archive before the
strict manifest is generated.

| Submitted transaction family | Cases |
| --- | ---: |
| AccountSet | 29 |
| Batch | 40 |
| EscrowCancel | 1 |
| EscrowToken | 2 |
| LoanBrokerSet | 1 |
| NFTokenAcceptOffer | 1 |
| NFTokenAuth | 4 |
| OfferCreate | 1 |
| Payment | 18 |
| TicketCreate | 5 |
| TrustSet | 4 |
| VaultCreate | 4 |

The final tag recursively enforces each array's declared element wrapper while
constructing a transaction. Consequently, the inherited `CreatedNode` Batch
wrapper case is not an open-ledger submission: `submit.result` does not exist
after rippled rejects the blob during transaction construction. It is omitted
from this engine-result corpus rather than represented with fabricated TER
fields. The canonical `RawTransaction` Batch cases remain recorded across all
enabled Batch profiles; local wrapper admission is covered by the dedicated
issue tests.

## Recorded transient and queue boundaries

The six transient rows submit against an authenticated pre-transaction open
ledger without closing it first. Four rows exercise `NFTokenAuth` and two
exercise `EscrowToken`. Each row records authenticated `rawInsert` and
`rawErase` deltas, applies them before submission and records an independent
close input and closed result.

Queue rows record default thresholds, five-candidate fee ordering and eviction,
and a three-close history with an authenticated empty warmup. Cleanup rows
assert expired Offer and NFTokenOffer removal. Invariant rows intentionally emit
the malformed Escrow `tecINVARIANT_FAILED` and persistent AccountRoot
`tefINVARIANT_FAILED` diagnostics while the suite still passes. Seed `2016`
produces four bounded signed XRP Payment samples; replay does not generate new
oracle inputs. AMM test-fidelity gap #1498 remains outside this corpus.

## Executed build and provenance

The recorder was built from the clean exact commit on macOS arm64 with the
CommandLineTools libc++ SDK (required by the final source's C++23 `<flat_set>`):

```sh
DEVELOPER_DIR=/Library/Developer/CommandLineTools \
SDKROOT=/Library/Developer/CommandLineTools/SDKs/MacOSX26.5.sdk \
python3 scripts/oracle/record-v4.py --clean-build --record \
  --oracle /private/tmp/rippled-350-final-2266 \
  --build-root /private/tmp/rippled-350-recorder \
  --fixture-dir /tmp/private-3.5.0-strict \
  --final-outcomes-dir /tmp/private-3.5.0-final
```

The clean build archived the exact oracle commit, used its Conan lockfile and
registered the pinned public package remote
`https://conan.xrplf.org/repository/conan/`. The source oracle was not modified.
The build identity is archived at
`scripts/oracle/recorded/7ecf8ac2b66058fb392a2c0747ba912c0b989fc4/build-identity.json`.

| Identity | Value |
| --- | --- |
| Recorder source commit | `7ecf8ac2b66058fb392a2c0747ba912c0b989fc4` |
| Recorder binary SHA-256 | `1fcf03518bd096642c23fb2b4b13ba9d8fe3c2fa319e0b3f5de1f172c1be2a8b` |
| Build identity archive SHA-256 | `27edecc1a67cf3a7f0d2369e8865edfe5fe9a3559e73a15ff13cdc90caf34c96` |
| Recorder C++ source SHA-256 | `59cbf437b0e7006102a9d53624af79226934b8f910fcaf589a15f9f074e37856` |
| Recorder configuration SHA-256 | `a61b7e1848772d59603eb164c0368cb0d18eb9ec95d8c69a4e271191a1581a38` |
| Compile command SHA-256 | `37ad2207ce8895460246767b37a2cca297b0fe07597b5b868e8b3d1b0ee219e6` |
| Link command SHA-256 | `9ba0233af17cf1c1bf553f8b172f7251cc93c7331bb70a33c5f068cf459c49ef` |
| Conan lock SHA-256 | `1c363e31a26483da4afc94d139e8694e2086da58d5f8d84b6146dcf165cf761b` |

The recorder emits 118 files in total: 110 strict fixtures for this manifest and
eight normalized final-outcome fixtures for `ORACLE_FINAL_OUTCOMES`.

```text
xrpl.app.StrictOracleRecorder had 0 failures.
1 suite, 1 case, 3990 tests total, 0 failures
```

## Regeneration and replay

Run from the goXRPL checkout after committing the five recorder inputs:

```sh
python3 scripts/oracle/record-v4.py --clean-build --record \
  --oracle /path/to/clean/private-3.5.0 \
  --build-root /tmp/private-3.5.0-recorder \
  --fixture-dir /tmp/private-3.5.0-strict \
  --final-outcomes-dir /tmp/private-3.5.0-final
```

Generate the strict `manifest.json` from `/tmp/private-3.5.0-strict` with
`scripts/recorded-corpus-manifest.py`, supplying the actual recorder commit,
binary, build identity, configuration, recorder-source paths and all coverage
limits. Do not pass the combined recorder output or the final-outcomes directory
as `--corpus`: the manifest is for exactly 110 strict fixtures. The recorder
normalizes the eight final filenames to match the committed archive; copy those
files to `ORACLE_FINAL_OUTCOMES` after verifying their hashes. Manifest
generation checks source bytes against that commit, archives the sources and
never rewrites fixture inputs or observations.

Replay needs no private checkout or C++ build:

```sh
GOXRPL_FIXTURES_DIR=internal/testing/conformance/testdata/rippled-3.5.0-v4 \
  GOXRPL_CONFORMANCE_REQUIRED=1 \
  GOXRPL_CONFORMANCE_REPORT=/tmp/conformance-report.json \
  GOXRPL_ENGINE_EVIDENCE_REPORT=/tmp/engine-report.json \
  GOXRPL_ENGINE_SOAK_SECONDS=10 \
  go test -race -count=1 -v ./internal/testing/conformance
```
