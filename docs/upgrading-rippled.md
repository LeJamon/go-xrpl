# Upgrading to a new rippled release

How to move go-xrpl from the rippled release it targets to the next one. The
per-release evidence logs ([release-3.4.1.md](release-3.4.1.md),
[v3.3.0.md](v3.3.0.md)) record what one upgrade found; this page is the
procedure. Work through the steps in order: each one ends with the test that
says it is complete, and later steps assume the earlier ones are green.
[Known manual work](#known-manual-work) lists what no generator or test does
for you.

## The pin

[`internal/testutil/rippled/pin.env`](https://github.com/LeJamon/go-xrpl/blob/main/internal/testutil/rippled/pin.env) is
the only place that names the targeted release: tag, private and public
commits, checkout directory, release package, oracle image tag, and the
version-named fixture locations. Go tests read it as `rippled.Pin`, CI through
`./.github/actions/oracle-pin`, and the scripts, generators and `justfile`
parse the file directly.

`TestPinnedIdentityIsNotDuplicated` checks the pinned commits and directory
names. `TestReleaseTagIsNotHardCoded` checks the current and previous release
tags in Go string literals and identifiers, scripts and workflow configuration.
It also checks tracked file names for compact spellings. In
`.github/workflows/ci.yml`, only job display names and branch filters may name
the release. Both tests report unused exemptions. Remove stale entries after
the bump and review prose and Go comments in step 10.
`TestOracleDockerfileMatchesPin` checks the package URL and checksums in
`scripts/peer-interop/Dockerfile` against the pin.

## Prerequisites

- Read access to `XRPLF/xrpld-private` for the release tag. The public
  `XRPLF/rippled` tag is enough for the inventory tests only; the fixture
  generators reject a checkout whose `origin` is not the private repository.
- The CGO toolchain from [operating.md](operating.md#build-requirements), `just`,
  `jq`, Python 3 and Docker for interop. For peer schema changes, run
  `go run ./internal/peermanagement/proto/internal/protogen -versions`
  to get the required `protoc` and `protoc-gen-go` versions.
- For re-recording the conformance corpus: a C++ toolchain able to build
  rippled (Conan, CMake, Ninja). Replay needs none of it.

Check out the new release next to the repository, clean and at the tag. `NEW`
is the new tag, `OLD` the current `ORACLE_TAG`:

```sh
git clone --branch "$NEW" git@github.com:XRPLF/xrpld-private.git ../rippled-worktrees/v$NEW-oracle
git -C ../rippled-worktrees/v$NEW-oracle rev-parse HEAD      # ORACLE_COMMIT
git ls-remote https://github.com/XRPLF/rippled.git "refs/tags/$NEW^{}"   # ORACLE_PUBLIC_COMMIT
git -C ../rippled-worktrees/v$NEW-oracle diff --name-only "$OLD" "$NEW"
git -C ../rippled-worktrees/v$NEW-oracle log --oneline --no-merges "$OLD..$NEW"
```

The last two commands are the work list. Most of an upgrade is behavioural
parity in existing transactors, RPC, peer and consensus code, which no step
below generates; the commit list is the better unit for that work. Give every
upstream change a disposition, either in a new `docs/release-<NEW>.md`
(modelled on the "Complete upstream release delta" table in release-3.4.1.md)
or in a tracking issue that `docs/release-<NEW>.md` links to.

## Release candidates

Work can start from a release candidate tag. Until the final tag:

- Keep the pin on the current final release. CI checks fixture provenance
  against the pin, so a fixture regenerated from a candidate fails there. Keep
  candidate-derived fixtures in separately named files.
- Register candidate amendments with the candidate's `Supported` and
  `VoteBehavior`, and recheck every value against the final `features.macro`:
  they can change between candidate and final.
- A transaction or ledger-entry type that decodes but is not implemented yet
  stays gated on its amendment. Give each completeness test it trips an
  explicit staged list that fails once the gap closes, and remove those lists
  with the pin bump.

A long-lived release branch is merged with `main` repeatedly. Resolve conflicts
in generated files by regenerating them from the merged inputs, never by hand:

```sh
go generate ./ledger/entry/... ./internal/tx
GOXRPL_ORACLE_DIR=$(cd ../rippled-worktrees/v$OLD-oracle && pwd) go generate ./codec/binarycodec/definitions
python3 scripts/engine-coverage/generate.py --oracle ../rippled-worktrees/v$OLD-oracle
just docs-gen-fast
```

## 1. Bump the pin

Manual. Edit `pin.env`:

- `ORACLE_TAG`, `ORACLE_COMMIT`, `ORACLE_PUBLIC_COMMIT`, `ORACLE_CHECKOUT`.
- `ORACLE_IMAGE`, `ORACLE_PACKAGE_URL`, `ORACLE_PACKAGE_SHA256`,
  `ORACLE_BINARY_SHA256` change together with `scripts/peer-interop/Dockerfile`
  (step 9). `TestPinIsSelfConsistent` requires the image and URL to name the new
  tag, and `TestOracleDockerfileMatchesPin` requires the Dockerfile to match the
  pin. If the package is already published, do step 9's checksum work now;
  otherwise that test fails until step 9.
- `ORACLE_PRIOR_*` identifies the previous release for historical fixtures.
  The inventory checks in step 2 require the new release checkout.
- `ORACLE_CORPUS`, `ORACLE_FINAL_OUTCOMES`, `ORACLE_AMENDMENT_REGISTRY`,
  `ORACLE_DEFINITIONS_*`: updated by the steps that regenerate those artefacts.
  New artefacts go in new version-named paths; do not rename the old ones in
  the same change.

Complete when `go test ./internal/testutil/rippled -run 'TestPin'` passes.
Expect most other oracle tests to fail until the steps below are done; that is
the remaining work list.

## 2. Protocol inventory sources

Manual. `sourceHashes` in `internal/testutil/rippled/source.go` pins the SHA-256
of the eight oracle files the inventory tests parse. Recompute them:

```sh
for f in SField.h detail/sfields.macro detail/transactions.macro detail/ledger_entries.macro TER.h LedgerFormats.h; do
  shasum -a 256 "../rippled-worktrees/v$NEW-oracle/include/xrpl/protocol/$f"
done
for f in LedgerFormats.cpp TxFormats.cpp; do
  shasum -a 256 "../rippled-worktrees/v$NEW-oracle/src/libxrpl/protocol/$f"
done
```

`go test ./internal/testutil/rippled` reads only `LedgerFormats.h`; the other
seven hashes are exercised by the tests in steps 3 and 6. Complete when that
package passes (apart from `TestOracleDockerfileMatchesPin` before step 9).

## 3. Definitions

`codec/binarycodec/definitions/definitions.json` is generated from the oracle's
`SField.h`, `sfields.macro`, `transactions.macro`, `ledger_entries.macro` and
`TER.h`. Run the generator from the repository root.

```sh
GOXRPL_ORACLE_DIR=$(cd ../rippled-worktrees/v$NEW-oracle && pwd) go generate ./codec/binarycodec/definitions
```

The generator preserves the order of existing entries and appends new ones.
The inventory test derives expected counts from the pinned oracle sources.
If the release introduces a new field macro, update the shared parser in
`codec/binarycodec/definitions/oracle_parsers_test.go`, the independent count
in `final_inventory_test.go` and the fixture generator in step 4.
Add any new result codes to `internal/tx/ter/result.go`.

Complete when these pass:

```sh
just test-pkg ./codec/binarycodec/definitions
just test-pkg './internal/tx/ter -run TestResultDefinitionsLockstep'
```

## 4. `server_definitions`

The response tables in `internal/rpc/handlers/server_definitions_tables.go` are
manual: diff the formats and flags in `src/libxrpl/protocol/TxFormats.cpp`,
`LedgerFormats.cpp`, and `include/xrpl/protocol/TxFlags.h` / `LedgerFormats.h`.
A new transaction type with flags, or a new ledger flag, needs a row here. The
expected hashes are generated from the private checkout:

```sh
python3 internal/rpc/testdata/server_definitions_final_oracle.py \
  "$(cd ../rippled-worktrees/v$NEW-oracle && pwd)" \
  --output internal/rpc/testdata/server_definitions_final_hashes.json
```

Copy the printed `FULL_DOCUMENT` length and hash into
`ORACLE_DEFINITIONS_BYTES` and `ORACLE_DEFINITIONS_SHA512_HALF`. If the release
changed how the document is built, the generator needs the same change.

Complete when `just test-pkg './internal/rpc -run ServerDefinitions'` passes;
the per-section hashes in the fixture show which table is wrong.

## 5. Amendments

Generate the oracle's registry snapshot, then point `ORACLE_AMENDMENT_REGISTRY`
at the new file:

```sh
python3 amendment/testdata/generate_oracle_registry.py \
  ../rippled-worktrees/v$NEW-oracle --output amendment/testdata/private${NEW}_registry.json
```

The generator rejects any `features.macro` line it cannot parse, such as a new
`VoteBehavior` value; extend its patterns rather than editing the output.

Then, manually, in `amendment/registry.go`: add each new `XRPL_FEATURE` /
`XRPL_FIX` with the oracle's `Supported` and `VoteBehavior`, update changed
votes (an amendment can become `Obsolete`), and move each `XRPL_RETIRE_*` entry
to `registerRetired`. Retiring an amendment also means deleting the
pre-amendment code path it guarded; grep for its `Feature…` constant. Update
`oracleFeatureSHA256` in `amendment/final_oracle_test.go` to the fixture's
`oracle.sha256`, and `oracleGoOnlyFeatures` if the set of Go-only registrations
changed.

Complete when `just test-pkg ./amendment/...` passes
(`TestOracleFeatureRegistry`, `TestOracleDefaultVotingAcrossProfiles`).
`go run ./scripts/amendment-watch` optionally compares the registry with a live
network.

## 6. Transactions, ledger entries, regeneration

Manual, guided by the release delta. Follow
[CONTRIBUTING.md](https://github.com/LeJamon/go-xrpl/blob/main/CONTRIBUTING.md#the-implement-against-rippled-loop) for
each new or changed transactor. A new transaction type touches:

- `protocol/transaction_type.go` (code and name); then
  `go generate ./internal/tx` writes the `tx.Type…` aliases;
- a package under `internal/tx/<type>/` with one `tx.Descriptor`, registered
  through `internal/tx/all`;
- its field template in `internal/tx/template.go`;
- its flags in `server_definitions_tables.go` (step 4);
- the golden tables in `internal/tx/delegate/registry_test.go` (every type)
  and `internal/tx/descriptor_test.go` (reserve-sponsorable and
  Batch-disallowed types), which fail until updated;
- mirrored tests under `internal/testing/<feature>/`.

Ledger entries are declared in `ledger/entry/schema`; the package comment in
`schema/spec.go` lists the steps, and `go generate` emits the typed model, the
`entry.Type…` constant and `entry.New`. CI regenerates the ledger entries,
peer messages and transaction type aliases together.

```sh
go generate ./ledger/entry/... ./internal/peermanagement/proto ./internal/tx
```

List each entry's macro fields in `ledger_entries.macro` order:
`schema.Formats()`, which `server_definitions` serves, is derived from that
order, and `TestSpecCoversRippledMacro` checks it. The `ledger_entry` selector
(`internal/rpc/handlers/ledger_entry.go`) and the deletion-blocker and
sponsorship tables in `internal/rpc/handlers/account_objects.go` need a decision
for every new type; their completeness tests name any type that lacks one. No
test covers hand-written accessors in `internal/ledger/state` for new fields on
existing entries (`fee_settings.go`, `escrow_entry.go`, `mptoken_entry.go`).

The second `go generate` path regenerates `xrpl.pb.go` and is only needed when
the oracle's `include/xrpl/proto/xrpl.proto` changed. Mirror that diff by hand
into `internal/peermanagement/proto/xrpl.proto` first, preserving the local
schema adaptations. The generator pins are independent of the protobuf
runtime in `go.mod`. After a tool upgrade, inspect the regenerated diff and
run `go test ./internal/peermanagement/proto/...`.

After committing the generated files, repeat the generation command above.
Check the generated paths for drift and run the completeness tests.

```sh
changes=$(git status --porcelain --untracked-files=all -- ledger/entry internal/peermanagement/proto/xrpl.pb.go internal/tx/txtypes_gen.go)
test -z "$changes"
just test-pkg './ledger/entry/... ./keylet/...'
just test-pkg './internal/tx/cmd/txtypegen'
just test-pkg './internal/tx -run "Oracle|TestTransactionTemplateTagsMatchFormats"'
just test-pkg './internal/tx/delegate -run EveryRegisteredType'
just test-pkg './internal/rpc/... -run TestAccountObjectsTablesDecideEveryLedgerEntryType'
just test-pkg './internal/rpc/... -run TestLedgerEntry'
```

`TestSpecCoversRippledMacro`, `TestSerializationStylesMatchRippledTag`,
`TestLedgerSpecificFlags`, `TestDescriptorsMatchOracleTxSettings` and
`TestTemplatesMatchOracle` check the pinned sources.
`TestEveryLedgerEntryTypeHasKeylet` names a missing keylet.

Check ordered fields, presence styles and MPT support in the templates before
changing transaction tags. `TestTransactionTemplateTagsMatchFormats` checks the
Go field names, amount and asset roles, and omission rules. Review the explicit
exceptions for value fields and custom presence handling. `LoanSet` promotes
`CounterpartySignature` from `Common`, and `PaymentChannelCreate` also declares
its own `SourceTag`.

## 7. Fixtures and the conformance corpus

Requires the private checkout and a rippled build. Commit the recorder sources
in `scripts/oracle/` first (the manifest binds them to a commit); update
`oracle_tag` / `oracle_commit` in `strict-corpus-config.json` and the matching
constants in `strict_recorder.cpp`, and add recorder cases for the release's
new transaction types. Then record into a new directory:

```sh
python3 scripts/oracle/record-v4.py --clean-build --record \
  --oracle ../rippled-worktrees/v$NEW-oracle \
  --build-root /tmp/rippled-$NEW-recorder \
  --fixture-dir /tmp/rippled-$NEW-v4-strict \
  --final-outcomes-dir /tmp/rippled-$NEW-final-outcomes
```

Write the strict `manifest.json` from `/tmp/rippled-$NEW-v4-strict` with
`python3 scripts/recorded-corpus-manifest.py`
(`--help` lists the required recorder commit, binary, build identity, config,
recorder sources and coverage limits). The manifest writer automatically
archives `internal/testutil/rippled/pin.env` from the recorder commit and
records its SHA-256. Add a README modelled on the current
corpus's, copy any normalized final outcomes from
`/tmp/rippled-$NEW-final-outcomes` into `ORACLE_FINAL_OUTCOMES`, and set
`ORACLE_CORPUS`. Never pass the combined recorder output or final-outcomes
directory to the strict manifest generator. The amendment profile matrix
(`pinnedProfile` in `internal/testing/conformance/pinned_corpus.go`) is
release-specific: revise it if the release's gating amendments differ.
`ORACLE_FINAL_OUTCOMES` is re-recorded the same way; its README names its
recorder.

The Batch wrapper, checked-payment-addition, vault send-assets and Negative UNL
fixtures each have a test that asserts the commit used for the recording.
Keep that provenance across pin bumps. When re-recording a fixture, update its
expected commit alongside the new recording. The Batch, payment and vault
recorders live in `internal/testing/batch/testdata/wrapper-oracle/`,
`internal/tx/payment/testdata/` and `internal/tx/vault/testdata/send_assets_oracle/`.
To re-record `internal/ledger/service/testdata/unl_modify_vote.json`, start a standalone
validator with a trusted offline validator and enable `NegativeUNL` and
`fixPreviousTxnID` in the ledger. Close ledgers until a flag ledger contains the
disable vote. Capture both headers, the parent state and the child's Negative UNL
entry with binary `ledger_data`, and the vote and metadata with binary `ledger`.

Existing enginefuzz corpus inputs select frozen amendment profiles. Preserve
their names, feature sets and fingerprints across oracle upgrades so the same
inputs continue to exercise the same rules.

If the release adds a transactor method that the coverage inventory should
index, add it to `METHODS` in `scripts/engine-coverage/generate.py`. Then
regenerate the inventory and its count table in `docs/engine-coverage.md`.

```sh
python3 scripts/engine-coverage/generate.py --oracle ../rippled-worktrees/v$NEW-oracle
```

Complete when these pass:

```sh
python3 scripts/engine-coverage/generate.py --oracle ../rippled-worktrees/v$NEW-oracle --check
python3 -B scripts/engine-coverage/generate_test.py
python3 -B scripts/oracle/record-v4_test.py
go test ./internal/testing/conformance ./internal/testing/batch/...
go test ./internal/tx/payment ./internal/tx/vault ./internal/ledger/service \
  -run 'TestCheckedAmountAdditionOracle|TestSendAssetsOracle|TestAcceptConsensusResult_UNLModifyVote'
```

## 8. Conformance triage

```sh
just conformance              # runs ORACLE_CORPUS from the pin
just conformance --failing
just conformance --list-fail
```

A failure is either a Go bug (fix it against the oracle source) or a recording
problem (fix the recorder and re-record; never edit fixture inputs or
expectations). [conformance.md](conformance.md) describes what a pass proves.
Complete when the summary reports zero failed, skipped and excluded cases, as
the CI `conformance-final` job asserts.

## 9. Interop images

Manual, once the release package is published:

```sh
curl -fsSLO "$(sed -n 's/^ORACLE_PACKAGE_URL=//p' internal/testutil/rippled/pin.env)"
shasum -a 256 xrpld_*_amd64.deb                     # ORACLE_PACKAGE_SHA256
```

Put the same URL and checksum in `scripts/peer-interop/Dockerfile`; the
Dockerfile appends `?sha256=<checksum>` to the URL so the CDN cannot serve a
cached copy of another build under the same file name. For the
binary hash, extract the package the way the Dockerfile does (`dpkg-deb -x`,
on Linux or in an `ubuntu:22.04` container) and take `sha256sum` of
`usr/bin/xrpld`; set it in the Dockerfile and `ORACLE_BINARY_SHA256`.

`just test-docker` builds the image, verifies binary, version line and commit
through `scripts/acceptance/oracle-image.sh`, and runs the live peer tests.
The live peer tests and the consensus smoke run against the pinned image only;
their defaults read the pin, so nothing else names the release.

Complete when `go test ./internal/testutil/rippled` (Dockerfile matches the
pin) and `just test-docker` pass.

## 10. Generated docs and stale literals

```sh
just docs-check      # fails if the registry-derived catalogs are stale
just docs-gen        # also reruns the corpus for docs/conformance-status.md
```

Commit the regenerated catalogs. Search for references to the previous
release in prose, Go comments and dotted file names that the tag guard skips.

```sh
OLD_ID="$(printf %s "$OLD" | tr . _)|[Vv]$(printf %s "$OLD" | tr -d .)"
git grep -n -F "$OLD" -- ':!docs/release-*' ':!**/testdata/**' ':!scripts/oracle/recorded/**'
git grep -n -E "$OLD_ID"
git ls-files | grep -F "$OLD"
```

Update each hit that describes the current target; leave history and amendment
names (`fixCleanup…`). Prose that names the release is updated by hand: `README.md`,
`CONTRIBUTING.md`, `CLAUDE.md`, `docs/conformance.md`,
`docs/engine-execution-evidence.md` and `docs/engine-coverage.md`. The count
table in `docs/engine-coverage.md` is written by
`scripts/engine-coverage/generate.py`, and its `--check` fails when the table is
stale.

## 11. Release evidence

Finish `docs/release-<NEW>.md`: oracle identity, the release delta (or a link
to the tracking issue), the definitions and amendment results from steps 3–5,
and the closure checklist. The three CI job names that mention the release and
the `branches:` trigger in `.github/workflows/ci.yml` are literals; rename them
here.

Before pushing, run `just build-all`, `just test`, `just vet`, `just lint` and
`just lint-advisory`. The lint recipes use the Go version in `go.mod` and the
same `.golangci-version` pin as CI. Complete when the
`Release candidate evidence` job is green on the pushed commit. It aggregates
every producer through `scripts/acceptance/final-evidence.sh aggregate` and
rejects mixed oracle identities, so a pin that disagrees with any recorded
artefact fails there.

## Known manual work

No generator or completeness test covers these; budget for them:

- Behavioural parity in existing transactors, invariants, payment paths, RPC,
  peer protocol and consensus. This is most of an upgrade.
- The `server_definitions` tables, `sourceHashes` and amendment registrations.
- Hand-written `internal/ledger/state` accessors for new fields (step 6).
- Parser and generator changes when rippled introduces a new macro form, and
  generator support for new shapes (an inner object without a template, for
  example).
- Recorder cases for new transaction types, and the smaller fixtures in step 7.
- Prose and Go comments that name a release (step 10), the CI job
  names and branch trigger, and the release evidence document.
