# Contributing to go-xrpl

go-xrpl is a native Go implementation of an XRP Ledger node. Contributions are
welcome — most work means porting a piece of [rippled](https://github.com/XRPLF/rippled)
behavior into idiomatic Go while preserving exact protocol semantics.

Before diving in, skim [docs/architecture.md](docs/architecture.md) for how the
node fits together and [docs/conformance.md](docs/conformance.md) for how parity is
verified.

## The core principle: rippled is the spec

There is no formal XRP Ledger specification. rippled's observable behavior *is*
the spec, so the correctness bar for any change is **"does this behave the way
rippled behaves?"** — same field ordering, same TER result codes, same state
mutations, same edge cases. When in doubt about expected behavior, check rippled.

### Getting a rippled checkout

The recorded behavioral fixtures come from `XRPLF/xrpld-private` at commit
`fc46e966d221aea0b78d9d3088c5c0be4151b79f`. For the source-inventory tests,
CI and contributors can use the public [`XRPLF/rippled`](https://github.com/XRPLF/rippled)
tag `3.5.0`, commit `fc46e966d221aea0b78d9d3088c5c0be4151b79f`.
Run these commands from the go-xrpl repository root.

```bash
git clone --depth 1 --branch 3.5.0 --single-branch https://github.com/XRPLF/rippled.git ../rippled-worktrees/v3.5.0-oracle
just test
```

The tests look for `rippled-worktrees/v3.5.0-oracle/` in the repository and its
ancestor directories. To use a checkout elsewhere, run
`GOXRPL_ORACLE_DIR=/absolute/path/to/rippled just test`. The tests verify the
checkout's `HEAD` commit and require a clean working tree, including untracked
files. No rippled build is needed.

What depends on the checkout:

| Task | Needs a rippled checkout? |
|------|---------------------------|
| `just build`, `just lint`, `just docs-check` | No |
| `just test-integration`, `just test-core` | No |
| `just test-tx` | Yes. The transaction descriptor and MPT field tests read the pinned `transactions.macro`. |
| `just conformance --corpus …` and `go test ./internal/testing/conformance` | No. The recorded corpus is committed under `internal/testing/conformance/testdata/rippled-3.5.0-v4`. |
| `just test-libs` | Yes. Source-inventory tests in `codec/binarycodec/definitions`, `ledger/entry` and `ledger/entry/schema` read pinned rippled source files. |
| `just test` | Yes. The full suite includes the transaction and library tests above. |
| `just test-docker` (peer interop) | No checkout. Needs Docker; `scripts/peer-interop/Dockerfile` downloads the checksum-pinned `xrpld` 3.5.0 package from `packages.xrplf.org`. |
| Re-recording the conformance corpus (`scripts/oracle/`) | Requires the pinned private oracle checkout. |

The inventory tests read seven files (`SField.h`, `sfields.macro`,
`transactions.macro`, `ledger_entries.macro`, `TER.h`, `LedgerFormats.h`,
`LedgerFormats.cpp`) and check each against a pinned SHA-256. Those files are
byte-identical in the public and private 3.5.0 trees, which is why the public
checkout is accepted. That equivalence covers these files only, not all release
behavior; the private commit remains the provenance of the recorded fixtures.

Use the local checkout for source inspection:

| What you need | Where it lives in `rippled-worktrees/v3.5.0-oracle/` |
|---------------|------------------------------|
| Transaction logic | `src/libxrpl/tx/transactors/` |
| Transaction headers | `include/xrpl/tx/transactors/` |
| Ledger implementation and helpers | `src/libxrpl/ledger/` |
| Protocol definitions | `src/libxrpl/protocol/` and `include/xrpl/protocol/` |
| Upstream unit tests | `src/test/app/` (e.g. `AccountSet_test.cpp`, `Offer_test.cpp`) |

## The implement-against-rippled loop

When implementing or fixing a feature:

1. **Find the rippled implementation** of the transaction type, ledger entry, or
   RPC method in the tables above, and read its **unit tests** in
   `src/test/app/` — those tests enumerate the behavior you must match.
2. **Implement the Go equivalent**, following Go idioms (interfaces, composition,
   table-driven code) rather than transliterating C++. Match rippled's validation
   logic and error codes; use prefixed error messages that match rippled's TER
   codes (e.g. `temBAD_OFFER: ...`).
3. **Mirror the tests** in Go under `internal/testing/<feature>/` — one directory
   per feature (e.g. `internal/testing/offer/`, `internal/testing/amm/`).
   Transaction types live under `internal/tx/<type>/`. Each declares one
   `tx.Descriptor` (constructor, delegation, privileges, queue consequences,
   Batch and reserve-sponsor eligibility) in its package's `Register()` via
   `tx.Register()`; `internal/tx/all.RegisterAll()` calls every package's
   `Register()` explicitly at startup. A new type also needs its code and name
   in `protocol/transaction_type.go` (then `go generate ./internal/tx` writes
   its `tx.Type…` alias), its field template in `internal/tx/template.go`, and a
   regenerated `definitions.json`; the full list is in
   [the upgrade runbook](docs/upgrading-rippled.md#6-transactions-ledger-entries-regeneration).
4. **Run the build, tests, and lint** (below) until green, plus the conformance
   summary for the area you touched.

Cite the rippled source you followed in a code comment where the behavior is
subtle — it lets reviewers check the port against the original.

## Build, test, lint

The [`justfile`](justfile) is the toolchain entrypoint; all recipes run from the
repository root. See [docs/operating.md](docs/operating.md#build-requirements) for
the native build prerequisites. Run `just setup-mpt-crypto` before running tests
or lint in a fresh checkout. `just build` also prepares these dependencies.

```bash
just build            # build the goxrpl binary
just build-all        # compile every package

just test             # all tests
just test-tx          # transaction-engine tests (./internal/tx/...)
just test-integration # conformance/integration suites (./internal/testing/...)
just test-core        # remaining node packages and tools
just test-libs        # libraries and oracle-backed test utilities
just test-pkg ./internal/tx/offer/...                  # one package
just test-pkg './internal/tx/payment/... -run TestX'   # one test (quote the args)

just vet              # go vet
just lint             # the lint config CI gates on (auto-installs the pinned version)
just lint-advisory    # broader advisory checks used in release evidence
just api-diff         # exported-API changes in the public packages vs origin/main
just fmt              # gofmt -w the module

# Recorded-corpus conformance summary (see docs/conformance.md). The corpus
# path is required.
just conformance --corpus internal/testing/conformance/testdata/rippled-3.5.0-v4
just conformance --corpus internal/testing/conformance/testdata/rippled-3.5.0-v4 --failing

just docs-check       # regenerate the generated docs and fail on drift
```

A change should build, pass the relevant tests, and pass `just lint` (which now
enforces doc comments on exported symbols in the public packages) before you open
a PR.

## Submitting changes

1. Branch from `main`, make focused commits.
2. Use [Conventional Commits](https://www.conventionalcommits.org/) prefixes
   (`feat:`, `fix:`, `docs:`, `test:`, `chore:`, `refactor:`).
3. **Do not mention yourself or any tooling in commit messages** — keep them about
   the change.
4. Open a PR against `main` describing what changed and which rippled behavior it
   matches. If the change touches protocol behavior, note the rippled source and
   the conformance suite that covers it.

## Documentation

Exported symbols in public packages must carry doc comments (enforced by
`just lint`). When adding a public package or symbol, document it; when adding an
RPC method, transaction type, or amendment, the generated catalogs
(`just docs-gen`) will pick it up. Prose guides live in [docs/](docs/).

For the VitePress site, use the Node range and pnpm version in
[docs/package.json](docs/package.json). From `docs/`, run
`pnpm install --frozen-lockfile` and `pnpm run docs:build`. Documentation
PRs build the site without publishing it.
