# Upgrading to a new rippled release

How to move go-xrpl from the rippled release it targets to the next one. The
per-release evidence logs ([release-3.4.1.md](release-3.4.1.md),
[v3.3.0.md](v3.3.0.md)) record what one upgrade found; this page is the
procedure. Work through the steps in order: each one ends with the test that
says it is complete, and later steps assume the earlier ones are green.
[Known manual work](#known-manual-work) lists what no generator or test does
for you.

## The pin

[`internal/testutil/rippled/pin.env`](../internal/testutil/rippled/pin.env) is
the only place that names the targeted release: tag, private and public
commits, checkout directory, release package, oracle image tag, and the
version-named fixture locations. Go tests read it as `rippled.Pin`, CI through
`./.github/actions/oracle-pin`, and the scripts, generators and `justfile`
parse the file directly.

`TestPinnedIdentityIsNotDuplicated` fails if the pinned commits, the checkout
or corpus directory names, or (in code) the tag are hard-coded anywhere outside
its allow-list. `scripts/peer-interop/Dockerfile` cannot read the pin, so
`TestOracleDockerfileMatchesPin` compares its literals with it instead.

`TestReleaseTagIsNotHardCoded` also flags the current and previous release
tags, dotted and compact (`3_4_1`, `V341`), in Go string literals, identifiers,
script lines and file names. Both tests fail on an allow-list entry that no
longer exempts anything, so remove stale entries after the bump. Neither test
reads comments or prose; step 10 covers those.

## Prerequisites

- Read access to `XRPLF/xrpld-private` for the release tag. The public
  `XRPLF/rippled` tag is enough for the inventory tests only; the fixture
  generators reject a checkout whose `origin` is not the private repository.
- The CGO toolchain from [operating.md](operating.md#build-requirements), `just`,
  `jq`, Python 3, Docker (interop), and `protoc` 34.1 with
  `protoc-gen-go@v1.36.11` if the peer protocol changed.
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
go generate ./ledger/entry/...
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
of the seven oracle files the inventory tests parse. Recompute them:

```sh
for f in SField.h detail/sfields.macro detail/transactions.macro detail/ledger_entries.macro TER.h LedgerFormats.h; do
  shasum -a 256 "../rippled-worktrees/v$NEW-oracle/include/xrpl/protocol/$f"
done
shasum -a 256 ../rippled-worktrees/v$NEW-oracle/src/libxrpl/protocol/LedgerFormats.cpp
```

`go test ./internal/testutil/rippled` reads only `LedgerFormats.h`; the other
six hashes are exercised by the tests in steps 3 and 6. Complete when that
package passes (apart from `TestOracleDockerfileMatchesPin` before step 9).

## 3. Definitions

`codec/binarycodec/definitions/definitions.json` is edited by hand; there is no
generator. Diff these oracle files against the previous tag and mirror every
change (new fields, types, transaction and ledger-entry type codes, results):

- `include/xrpl/protocol/SField.h`, `include/xrpl/protocol/detail/sfields.macro`
- `include/xrpl/protocol/detail/transactions.macro`, `ledger_entries.macro`
- `include/xrpl/protocol/TER.h`

Then update the expected counts in
`codec/binarycodec/definitions/final_inventory_test.go` and the transaction
result count in `internal/rpc/server_definitions_test.go`, and, for new result
codes, `internal/tx/ter/result.go`. If the release declares fields with a macro
form the parsers do not know (a new `*_SFIELD` macro, for example), teach the
parser in `final_inventory_test.go` and the generator in step 4.

Complete when these pass:

```sh
just test-pkg './codec/binarycodec/definitions -run TestFinalDefinitionsMatchRippled'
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
[CONTRIBUTING.md](../CONTRIBUTING.md#the-implement-against-rippled-loop) for
each new or changed transactor. A new transaction type touches:

- `protocol/transaction_type.go` (code and name) and the `tx.Type…` alias in
  `internal/tx/types.go`;
- a package under `internal/tx/<type>/` with one `tx.Descriptor`, registered
  through `internal/tx/all`;
- its field template in `internal/tx/template.go`;
- its flags in `server_definitions_tables.go` (step 4);
- the golden tables in `internal/tx/delegate/registry_test.go` (every type)
  and `internal/tx/descriptor_test.go` (reserve-sponsorable and
  Batch-disallowed types), which fail until updated;
- `internal/tx/invariants/invariants.go`, which declares its own type aliases,
  if a new invariant names the type;
- mirrored tests under `internal/testing/<feature>/`.

Ledger entries are declared in `ledger/entry/schema`; the package comment in
`schema/spec.go` lists the steps, and `go generate` emits the typed model, the
`entry.Type…` constant and `entry.New`:

```sh
go generate ./ledger/entry/... ./internal/peermanagement/proto
```

Not covered by any completeness test: the `ledger_entry` RPC selector
(`internal/rpc/handlers/ledger_entry.go`), the deletion-blocker and sponsorship
type tables in `internal/rpc/handlers/account_objects.go`, and hand-written
accessors in `internal/ledger/state` for new fields on existing entries
(`fee_settings.go`, `escrow_entry.go`, `mptoken_entry.go`). Field styles are
declared twice, in `schema/spec.go` and `schema/formats.go`.

The second `go generate` path regenerates `xrpl.pb.go` and is only needed when
the oracle's `include/xrpl/proto/xrpl.proto` changed. Mirror that diff by hand
into `internal/peermanagement/proto/xrpl.proto` first; the Go file is not a
verbatim copy.

Complete when the CI `generate` job's check is clean and the drift and
completeness tests pass:

```sh
git diff --exit-code -- ledger/entry internal/peermanagement/proto/xrpl.pb.go
just test-pkg './ledger/entry/... ./keylet/...'
just test-pkg './internal/tx -run Oracle'
just test-pkg './internal/tx/delegate -run EveryRegisteredType'
```

`TestSpecCoversRippledMacro`, `TestSerializationStylesMatchRippledTag`,
`TestLedgerSpecificFlags`, `TestDescriptorsMatchOracleTxSettings` and
`TestTemplateMPTSupportMatchesOracle` are the oracle comparisons;
`TestEveryLedgerEntryTypeHasKeylet` names a missing keylet.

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

Smaller recorded fixtures live in `internal/testing/batch/testdata/wrapper-oracle/`,
`internal/tx/payment/testdata/`, `internal/tx/vault/testdata/send_assets_oracle/`
and `internal/ledger/service/testdata/unl_modify_vote.json`. The vault test
asserts its fixture's recorded commit (allow-listed in the guard) and survives
a bump unchanged; the others assert `rippled.Pin.Commit`. Re-record each of
those, or give its test the vault test's form. Pointing it at
`rippled.Pin.Prior` holds for one upgrade only. To re-record
`unl_modify_vote.json`, start a standalone
validator with a trusted offline validator and enable `NegativeUNL` and
`fixPreviousTxnID` in the ledger. Close ledgers until a flag ledger contains the
disable vote. Capture both headers, the parent state and the child's Negative UNL
entry with binary `ledger_data`, and the vote and metadata with binary `ledger`.
The `internal/testing/enginefuzz` amendment profile is frozen and independent of
the pin; leave it.

Finally refresh the coverage inventory. The generator lists the transactor
method names it indexes (`METHODS` in `generate.py`); add any new one first.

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

Put the same URL and checksum in `scripts/peer-interop/Dockerfile`. For the
binary hash, extract the package the way the Dockerfile does (`dpkg-deb -x`,
on Linux or in an `ubuntu:22.04` container) and take `sha256sum` of
`usr/bin/xrpld`; set it in the Dockerfile and `ORACLE_BINARY_SHA256`.

`just test-docker` builds the image, verifies binary, version line and commit
through `scripts/acceptance/oracle-image.sh`, and runs the live peer tests. The
`consensus-smoke` CI matrix and the default in
`internal/peermanagement/handshake_interop_test.go` name older public releases
on purpose (backward interop). Optionally add the release you are leaving
there, with its producer name in `required_producers` in
`scripts/acceptance/final-evidence.sh` and the lists in
`internal/testing/conformance/acceptance_evidence_test.go`.

Complete when `go test ./internal/testutil/rippled` (Dockerfile matches the
pin) and `just test-docker` pass.

## 10. Generated docs and stale literals

```sh
just docs-check      # fails if the registry-derived catalogs are stale
just docs-gen        # also reruns the corpus for docs/conformance-status.md
```

Commit the regenerated catalogs. The guard does not cover prose, comments or
the previous release, so list what still names it:

```sh
OLD_ID="$(printf %s "$OLD" | tr . _)|V$(printf %s "$OLD" | tr -d .)"
git grep -n -F "$OLD" -- ':!docs/release-*' ':!**/testdata/**' ':!scripts/oracle/recorded/**'
git grep -n -E "$OLD_ID"
git ls-files | grep -E "$OLD_ID"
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

Before pushing, run `just build-all`, `just test`, `just vet` and
`golangci-lint run --config .golangci.yml ./...`. Complete when the
`Release candidate evidence` job is green on the pushed commit. It aggregates
every producer through `scripts/acceptance/final-evidence.sh aggregate` and
rejects mixed oracle identities, so a pin that disagrees with any recorded
artefact fails there.

## Known manual work

No generator or completeness test covers these; budget for them:

- Behavioural parity in existing transactors, invariants, payment paths, RPC,
  peer protocol and consensus. This is most of an upgrade.
- `definitions.json`, the `server_definitions` tables, `sourceHashes`, the
  count literals in step 3, and amendment registrations.
- The per-type tables in step 6 that no test names, and field styles declared
  in both `schema/spec.go` and `schema/formats.go`.
- Parser and generator changes when rippled introduces a new macro form, and
  generator support for new shapes (an inner object without a template, for
  example).
- Recorder cases for new transaction types, and the smaller fixtures in step 7.
- Prose, comments and identifiers that name a release (step 10), the CI job
  names and branch trigger, and the release evidence document.
