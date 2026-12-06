#!/usr/bin/env python3
"""Build and run the pinned v4 C++ recorder without changing the oracle tree."""

from __future__ import annotations

import argparse
import fcntl
import hashlib
import io
import json
import os
import shlex
import shutil
import subprocess
import tarfile
import tempfile
from contextlib import ExitStack
from pathlib import Path


PIN_PATH = "internal/testutil/rippled/pin.env"
PIN = dict(
    line.split("=", 1)
    for line in (Path(__file__).resolve().parents[2] / PIN_PATH).read_text().splitlines()
    if line and not line.startswith("#")
)
ORACLE_COMMIT = PIN["ORACLE_COMMIT"]
ORACLE_TAG = PIN["ORACLE_TAG"]
ORACLE_REPOSITORY = PIN["ORACLE_REPOSITORY"]
ORACLE_VERSION = f"xrpld version {ORACLE_TAG}"
OLD_BINARY_SHA256 = "f05b910157c5e3a416ee723332ce2fbd83cf7e3c02d4a61af09060871e3d6113"
CONAN_REMOTE_NAME = "xrplf"
CONAN_REMOTE_URL = "https://conan.xrplf.org/repository/conan/"
RECORDER_SOURCE_PATHS = (
    PIN_PATH,
    "scripts/oracle/record-v4.py",
    "scripts/oracle/record-v4.sh",
    "scripts/oracle/strict-corpus-config.json",
    "scripts/oracle/strict_recorder.cpp",
)
STRICT_FIXTURE_COUNT = 110
FINAL_OUTCOME_FILES = {
    "AMMCreate-amm-create-two-iou-directory-boundary":
        "amm-create-two-iou-directory-boundary.json",
    "AMMDeposit-amm-deposit-freeze-before-auth":
        "amm-deposit-freeze-before-auth.json",
    "AMMWithdraw-amm-withdraw-canonical-asset-precedence":
        "amm-withdraw-canonical-asset-precedence.json",
    "AMMWithdraw-amm-withdraw-reversed-owner-directory-boundary":
        "amm-withdraw-reversed-owner-directory-boundary.json",
    "Batch-batch-inner-loanset-counterparty":
        "batch-inner-loanset-counterparty.json",
    "LoanBrokerCoverWithdraw-audit-cover-withdraw-legacy-deep-freeze":
        "loan-broker-cover-withdraw-legacy-freeze.json",
    "PermissionedDomainSet-ticket-pre-fixCleanup3_1_3":
        "permissioned-domain-ticket-prefx.fixture.json",
    "PermissionedDomainSet-ticket-second-prefxCleanup3_1_3":
        "permissioned-domain-ticket-second-prefx.fixture.json",
}


def sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def sha256_text(value: str) -> str:
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


def recorder_source_git_identity(repo: Path) -> dict[str, str]:
    commit = subprocess.check_output(
        ["git", "-C", str(repo), "rev-parse", "HEAD"], text=True
    ).strip()
    status = subprocess.check_output(
        [
            "git",
            "-C",
            str(repo),
            "status",
            "--porcelain",
            "--untracked-files=all",
            "--",
            *RECORDER_SOURCE_PATHS,
        ],
        text=True,
    )
    return {"commit": commit, "status": status}


def run(
    command: list[str],
    *,
    cwd: Path | None = None,
    log: Path | None = None,
    env: dict[str, str] | None = None,
) -> None:
    print("+", shlex.join(command))
    if log is None:
        subprocess.run(command, cwd=cwd, check=True, env=env)
        return
    log.parent.mkdir(parents=True, exist_ok=True)
    with log.open("w", encoding="utf-8") as stream:
        subprocess.run(
            command,
            cwd=cwd,
            check=True,
            env=env,
            stdout=stream,
            stderr=subprocess.STDOUT,
        )


def check_oracle(oracle: Path) -> dict[str, str]:
    commit = subprocess.check_output(
        ["git", "-C", str(oracle), "rev-parse", "HEAD"], text=True
    ).strip()
    describe = subprocess.check_output(
        ["git", "-C", str(oracle), "describe", "--tags", "--always", "--dirty"],
        text=True,
    ).strip()
    status = subprocess.check_output(
        ["git", "-C", str(oracle), "status", "--porcelain", "--untracked-files=all"], text=True
    )
    if commit != ORACLE_COMMIT or describe != ORACLE_TAG or status:
        raise SystemExit(
            f"oracle must be clean {ORACLE_TAG} at {ORACLE_COMMIT}; "
            f"got commit={commit!r}, describe={describe!r}, status={status!r}"
        )
    return {"repository": ORACLE_REPOSITORY, "tag": ORACLE_TAG, "commit": commit}


def verify_config(config: Path) -> dict:
    values = json.loads(config.read_text())
    expected_txq = {
        "ledgers_in_queue": 20,
        "queue_size_min": 2000,
        "retry_sequence_percent": 25,
        "minimum_escalation_multiplier": 128000,
        "minimum_txn_in_ledger": 32,
        "minimum_txn_in_ledger_standalone": 1000,
        "target_txn_in_ledger": 256,
        "maximum_txn_in_ledger": 0,
        "maximum_txn_in_ledger_set": False,
        "normal_consensus_increase_percent": 20,
        "slow_consensus_decrease_percent": 50,
        "maximum_txn_per_account": 10,
        "minimum_last_ledger_buffer": 2,
        "standalone": True,
    }
    expected = {
        "fixture_version": "v4",
        "oracle_repository": ORACLE_REPOSITORY,
        "oracle_tag": ORACLE_TAG,
        "oracle_commit": ORACLE_COMMIT,
        "network_id": 0,
        "apply_flags": 0,
        "skip_signature_verification": False,
        "txq_config": expected_txq,
        "fees": {
            "reference_fee_drops": 10,
            "account_reserve_drops": 200_000_000,
            "owner_reserve_increment_drops": 50_000_000,
        },
        "close_policy": {
            "setup": "Fresh genesis with persisted Amendments singleton; fund named accounts, then close before recording parent",
            "request_seconds_after_now": 5,
            "capture": "effective agreed close time computed from the pre-close header and resolution",
        },
    }
    for key, expected_value in expected.items():
        if values.get(key) != expected_value:
            raise SystemExit(
                f"{config} does not match recorder setting {key!r}: "
                f"got {values.get(key)!r}, want {expected_value!r}"
            )
    expected_families = {
        "Payment",
        "AccountSet",
        "TrustSet",
        "TicketCreate",
        "Batch",
        "VaultCreate",
        "LoanBrokerSet",
        "NFTokenAcceptOffer",
        "NFTokenAuth",
        "OfferCreate",
        "EscrowCancel",
        "EscrowToken",
    }
    if set(values.get("families", [])) != expected_families:
        raise SystemExit("strict-corpus-config.json families do not match recorder families")
    expected_overrides = {
        "network_id": {
            "AccountSet/network-id-missing": 1025,
            "AccountSet/network-id-wrong": 1025,
        },
        "queue_history": {
            "AccountSet/queued-low-fee": {
                "txq_config": {
                    "ledgers_in_queue": 2,
                    "queue_size_min": 2,
                    "minimum_txn_in_ledger_standalone": 2,
                    "normal_consensus_increase_percent": 0,
                },
                "internal_config": {
                    "min_ledgers_to_compute_size_limit": 3,
                    "max_ledger_counts_to_store": 100,
                },
                "pre_submit_count": 3,
                "pre_submit_order": "alice->bob, bob->alice, alice->bob",
                "primary": {
                    "engine_result": "terQUEUED",
                    "applied": False,
                    "queued": True,
                },
            },
            "AccountSet/queue-multi-candidate-eviction-order": {
                "txq_config": {
                    "ledgers_in_queue": 2,
                    "queue_size_min": 2,
                    "minimum_txn_in_ledger_standalone": 2,
                    "normal_consensus_increase_percent": 0,
                },
                "internal_config": {
                    "min_ledgers_to_compute_size_limit": 3,
                    "max_ledger_counts_to_store": 100,
                },
                "history_count": 1,
                "history_pre_submit_counts": [0],
                "history_post_close_queue": "captured after an authenticated empty close and replayed into the successor open view",
                "pre_submit_count": 8,
                "pre_submit_order": "alice->bob, bob->alice, alice->bob, charlie fee10, daria fee11, erin fee20, fred fee21, gina fee30",
                "primary": {
                    "engine_result": "tesSUCCESS",
                    "applied": True,
                    "queued": False,
                },
                "coverage": "an authenticated empty warmup close establishes the successor open view, then five authenticated low-fee candidates fill and evict within the bounded queue after three applied payments; high-fee primary remains independently applied",
            },
            "AccountSet/queue-multi-ledger-history": {
                "txq_config": {
                    "ledgers_in_queue": 2,
                    "queue_size_min": 2,
                    "minimum_txn_in_ledger_standalone": 2,
                    "normal_consensus_increase_percent": 0,
                },
                "internal_config": {
                    "min_ledgers_to_compute_size_limit": 3,
                    "max_ledger_counts_to_store": 100,
                },
                "history_count": 3,
                "history_pre_submit_counts": [0, 8, 0],
                "history_post_close_queue": "captured after each authenticated close and replayed into successor open view; the first close has no submissions and establishes the queue lifecycle",
                "primary": {
                    "engine_result": "tesSUCCESS",
                    "applied": True,
                    "queued": False,
                },
                "coverage": "three linked closes, including an authenticated empty warmup and five ordered low-fee candidates after three applied payments, carry queue state through ProcessClosedLedger and acceptance before primary submit",
            },
            "AccountSet/queue-default-network-thresholds": {
                "txq_config": {
                    "ledgers_in_queue": 20,
                    "queue_size_min": 2000,
                    "minimum_txn_in_ledger_standalone": 1000,
                    "normal_consensus_increase_percent": 20,
                },
                "primary": {
                    "engine_result": "tesSUCCESS",
                    "applied": True,
                    "queued": False,
                },
                "coverage": "default network queue thresholds are exercised with authenticated setup and a direct open-ledger submit",
            },
        },
        "persistent_cleanup": {
            "NFTokenAcceptOffer/expired-sell-offer-cleanup": {
                "profile": "c1-l1-b1-f1",
                "engine_result": "tecEXPIRED",
                "applied": True,
                "queued": False,
                "expected_deleted_object": "NFTokenOffer",
            },
            "OfferCreate/expired-offer-cleanup": {
                "profile": "c1-l1-b1-f1",
                "engine_result": "tecKILLED",
                "applied": True,
                "queued": False,
                "expected_deleted_object": "Offer",
                "expected_retained_object": "Offer",
            },
        },
        "invariant_recovery": {
            "EscrowCancel/malformed-escrow-cancel-refund": {
                "profile": "c1-l1-b1-f1",
                "engine_result": "tecINVARIANT_FAILED",
                "applied": True,
                "queued": False,
                "coverage": "malformed parent escrow refund reaches fee-only recovery and records invariant failure",
            },
            "AccountSet/persistent-fee-invariant-recovery": {
                "profile": "c1-l1-b1-f1",
                "engine_result": "tefINVARIANT_FAILED",
                "applied": False,
                "queued": False,
                "coverage": "malformed AccountRoot over-issue persists through fee-only recovery and records fatal invariant failure",
            },
        },
        "transient_open_ledger": {
            "profile": "c1-l1-b1-f1",
            "nf_token_auth": [
                "NFTokenAuth/Unauthorized_buyer_tries_to_create_buy_offer",
                "NFTokenAuth/Seller_tries_to_accept_buy_offer_from_unauth_buyer",
                "NFTokenAuth/Unauthorized_buyer_tries_to_accept_sell_offer",
                "NFTokenAuth/Authorized_broker_tries_to_bridge_offers_from_unauthorized_buyer.",
            ],
            "escrow_token": [
                "EscrowToken/MPT_Finish_Preclaim",
                "EscrowToken/MPT_Cancel_Preclaim",
            ],
            "operation": "capture actual rawInsert/rawErase state deltas before one open-ledger submit; close rebuilds from parent and close_input",
        },
        "seeded_payments": {
            "seed": 2016,
            "profile": "c1-l1-b1-f1",
            "samples": [
                "Payment/seed2016-payment-0-valid-base-fee",
                "Payment/seed2016-payment-1-insufficient-balance",
                "Payment/seed2016-payment-2-valid-fee-edge",
                "Payment/seed2016-payment-3-future-sequence",
            ],
            "coverage": "deterministic signed XRP payments with base/above-base fee, insufficient balance, and future sequence",
        },
    }
    if values.get("scenario_overrides") != expected_overrides:
        raise SystemExit(
            "strict-corpus-config.json scenario overrides do not match recorder scenarios"
        )
    if values.get("batch_wrapper_policy") != (
        "canonical RawTransaction only; non-declared array elements are rejected during "
        "final-tag transaction construction before the open-ledger submit result exists"
    ):
        raise SystemExit("strict-corpus-config.json batch wrapper policy does not match recorder")
    if values.get("submission_policy") != (
        "one direct submit RPC per signed tx_blob; optional pre_submit history uses the same "
        "open ledger and queue; no retries or output-derived setup"
    ):
        raise SystemExit("strict-corpus-config.json submission policy does not match recorder")
    return values


def verify_instrumented_source(oracle: Path, instrumented: Path) -> str:
    """Prove the optimized production object tree came from this oracle commit."""
    if not instrumented.is_dir():
        raise SystemExit(f"instrumented source is missing: {instrumented}")
    oracle_files = {
        path.relative_to(oracle)
        for path in oracle.rglob("*")
        if path.is_file() and ".git" not in path.parts
    }
    instrumented_files = {
        path.relative_to(instrumented)
        for path in instrumented.rglob("*")
        if path.is_file() and ".git" not in path.parts
    }
    if oracle_files != instrumented_files:
        raise SystemExit("instrumented source file set differs from exact oracle source")
    allowed = {Path("src/test/app/Batch_test.cpp")}
    changed = set()
    for relative in oracle_files:
        if sha256(oracle / relative) != sha256(instrumented / relative):
            changed.add(relative)
    if changed != allowed:
        raise SystemExit(
            "instrumented source differs from exact oracle outside the allowed prior "
            f"recorder patch: {sorted(str(path) for path in changed)}"
        )
    return sha256(instrumented / "src/test/app/Batch_test.cpp")


def clean_source(oracle: Path, destination: Path, recorder_source: Path) -> None:
    marker = destination / ".issue-2015-recorder-source"
    if destination.exists():
        if not marker.is_file() or marker.read_text(encoding="utf-8").strip() != (
            f"oracle_commit={ORACLE_COMMIT}\nowner=issue-2015-recorder"
        ):
            raise SystemExit(
                f"refusing to remove preexisting unowned clean source: {destination}"
            )
        shutil.rmtree(destination)
    destination.mkdir(parents=True)
    archive = subprocess.check_output(["git", "-C", str(oracle), "archive", ORACLE_COMMIT])
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:") as stream:
        stream.extractall(destination)
    target = destination / "src/test/app/StrictOracleRecorder_test.cpp"
    target.write_bytes(recorder_source.read_bytes())
    marker.write_text(
        f"oracle_commit={ORACLE_COMMIT}\nowner=issue-2015-recorder\n",
        encoding="utf-8",
    )


def register_conan_remote(clean_root: Path, conan_env: dict[str, str]) -> None:
    run(
        ["conan", "remote", "add", CONAN_REMOTE_NAME, CONAN_REMOTE_URL, "--force"],
        log=clean_root / "conan-remote.log",
        env=conan_env,
    )


def clean_build(
    *, oracle: Path, build_root: Path, recorder_source: Path
) -> tuple[Path, str | None, str | None, dict[str, object]]:
    """Build xrpld from an archived exact commit and the recorder source."""
    clean_root = build_root / "clean"
    source = clean_root / "source"
    install = clean_root / "install"
    build = clean_root / "build"
    clean_source(oracle, source, recorder_source)
    conan_home = clean_root / "conan-home"
    conan_home.mkdir(parents=True, exist_ok=True)
    conan_env = os.environ.copy()
    conan_env["CONAN_HOME"] = str(conan_home)
    run(
        ["conan", "profile", "detect", "--force"],
        log=clean_root / "conan-profile-detect.log",
        env=conan_env,
    )
    register_conan_remote(clean_root, conan_env)
    conan = [
        "conan",
        "install",
        str(source),
        "--output-folder",
        str(install),
        "--build=missing",
        "--lockfile=" + str(oracle / "conan.lock"),
        "--profile:host=default",
        "--profile:build=default",
        "--settings:host=build_type=Release",
        "--settings:build=build_type=Release",
        "--settings:host=compiler.cppstd=gnu23",
        "--settings:build=compiler.cppstd=gnu23",
        "--options:host=xrpl/*:xrpld=True",
        "--options:host=xrpl/*:tests=True",
        "--conf:host=tools.build:jobs=4",
        "--conf:build=tools.build:jobs=4",
        "--conf:all=tools.cmake.cmaketoolchain:user_presets=",
        "--core-conf=core:non_interactive=True",
    ]
    run(conan, log=clean_root / "conan-install.log", env=conan_env)
    cmake = [
        "cmake",
        "-S",
        str(source),
        "-B",
        str(build),
        "-G",
        "Ninja",
        "-DCMAKE_TOOLCHAIN_FILE=" + str(install / "build/generators/conan_toolchain.cmake"),
        "-DCMAKE_BUILD_TYPE=Release",
        "-Dxrpld=ON",
        "-Dtests=ON",
    ]
    cmake_env = os.environ.copy()
    cmake_env.update(
        {
            "FORCE_XRPLD_VERSION": ORACLE_TAG,
            "GITHUB_BRANCH_NAME": ORACLE_TAG,
            "GITHUB_HEAD_SHA": ORACLE_COMMIT,
        }
    )
    run(cmake, log=clean_root / "cmake-configure.log", env=cmake_env)
    build_command = [
        "cmake",
        "--build",
        str(build),
        "--parallel",
        "4",
        "--target",
        "xrpld",
    ]
    run(build_command, log=clean_root / "cmake-build.log")
    binary = build / "xrpld"
    compile_commands = json.loads((build / "compile_commands.json").read_text())
    recorder_compile = next(
        entry
        for entry in compile_commands
        if entry["file"].endswith("/src/test/app/StrictOracleRecorder_test.cpp")
    )
    recorder_compile_text = recorder_compile.get("command")
    if not recorder_compile_text:
        recorder_compile_text = shlex.join(recorder_compile["arguments"])
    recorder_compile_hash = sha256_text(recorder_compile_text)
    commands = subprocess.check_output(
        ["ninja", "-C", str(build), "-t", "commands", "xrpld"], text=True
    ).splitlines()
    link_text = next(
        line for line in reversed(commands) if " -o xrpld" in line
    ).strip()
    if link_text.startswith(": && "):
        link_text = link_text[4:]
    if link_text.endswith(" && :"):
        link_text = link_text[:-5]
    link_hash = sha256_text(link_text)
    return (
        binary,
        recorder_compile_hash,
        link_hash,
        {
            "source": str(source),
            "install": str(install),
            "build": str(build),
            "conan_lock_sha256": sha256(oracle / "conan.lock"),
            "conan_remote": {
                "name": CONAN_REMOTE_NAME,
                "url": CONAN_REMOTE_URL,
            },
            "conan_profile_detect_command_sha256": sha256_text(
                "conan profile detect --force"
            ),
            "configure_command": cmake,
            "configure_command_sha256": sha256_text(shlex.join(cmake)),
            "configure_environment": {
                key: cmake_env[key]
                for key in ("FORCE_XRPLD_VERSION", "GITHUB_BRANCH_NAME", "GITHUB_HEAD_SHA")
            },
            "build_command": build_command,
            "build_command_sha256": sha256_text(shlex.join(build_command)),
            "recorder_compile_command": recorder_compile_text,
            "recorder_compile_command_sha256": recorder_compile_hash,
            "link_command": link_text,
            "link_command_sha256": link_hash,
        },
    )


def copy_build(old_build: Path, build: Path) -> None:
    if build.exists():
        return
    build.parent.mkdir(parents=True, exist_ok=True)
    # Hardlink the verified production objects into a private build directory. No
    # existing object is rebuilt or opened for writing by the recorder linker.
    run(
        [
            "rsync",
            "-a",
            "--link-dest=" + str(old_build) + "/",
            str(old_build) + "/",
            str(build) + "/",
        ]
    )


def compile_recorder(
    *, old_build: Path, build: Path, recorder_source: Path
) -> tuple[Path, str, str]:
    if build.resolve() == old_build.resolve():
        raise SystemExit("recorder build must not alias the verified production build")
    compile_commands = json.loads((old_build / "compile_commands.json").read_text())
    selected = next(
        entry
        for entry in compile_commands
        if entry["file"].endswith("/src/test/app/Batch_test.cpp")
        and "/CMakeFiles/xrpld.dir/" in entry["output"]
    )
    strict_relative = Path("CMakeFiles/xrpld.dir/src/test/app/StrictOracleRecorder_test.cpp.o")
    strict_object = build / strict_relative
    strict_object.parent.mkdir(parents=True, exist_ok=True)
    old_object_suffix = "CMakeFiles/xrpld.dir/src/test/app/Batch_test.cpp.o"
    old_dep_suffix = old_object_suffix + ".d"
    args = shlex.split(selected["command"])
    for index, argument in enumerate(args):
        if argument == selected["file"]:
            args[index] = str(recorder_source)
        elif argument.endswith(old_dep_suffix):
            args[index] = str(strict_object.with_suffix(".d")) if argument.startswith("/") else str(strict_relative.with_suffix(".d"))
        elif argument.endswith(old_object_suffix):
            args[index] = str(strict_object) if argument.startswith("/") else str(strict_relative)
    # The command in compile_commands uses an absolute output path in this build.
    if str(recorder_source) not in args or (
        str(strict_relative) not in args and str(strict_object) not in args
    ):
        raise RuntimeError("could not specialize the pinned test compile command")
    compile_text = shlex.join(args)
    compile_hash = hashlib.sha256(compile_text.encode()).hexdigest()

    commands = subprocess.check_output(
        ["ninja", "-C", str(old_build), "-t", "commands", "xrpld"], text=True
    ).splitlines()
    link_line = next(
        line
        for line in reversed(commands)
        if "CMakeFiles/xrpld.dir/" in line and " -o xrpld" in line
    )
    if link_line.startswith(": && "):
        link_line = link_line[4:]
    if link_line.endswith(" && :"):
        link_line = link_line[:-5]
    link_args = shlex.split(link_line)
    try:
        output_index = link_args.index("-o")
    except ValueError as error:
        raise RuntimeError("pinned xrpld link command has no output argument") from error
    output = build / "xrpld"
    output.unlink(missing_ok=True)
    run(link_args, cwd=build)
    if sha256(output) != OLD_BINARY_SHA256:
        raise SystemExit(
            "reused build objects do not reproduce the verified production binary; "
            "use --clean-build"
        )
    run(args, cwd=build)
    link_args.insert(output_index, str(strict_relative))
    link_text = shlex.join(link_args)
    link_hash = hashlib.sha256(link_text.encode()).hexdigest()
    output.unlink()
    run(link_args, cwd=build)
    return output, compile_hash, link_hash


def publish_recording(
    recording: Path, fixture_dir: Path, final_outcomes_dir: Path | None
) -> tuple[int, int]:
    strict, outcomes = {}, {}
    for path in sorted(recording.glob("*.json")):
        final_name = next(
            (
                final_name
                for case, final_name in FINAL_OUTCOME_FILES.items()
                if path.name.endswith(f"-{case}.json")
            ),
            None,
        )
        if final_name is None:
            strict[path.name] = path
            continue
        if final_name in outcomes:
            raise SystemExit(f"recorder emitted duplicate final outcome: {final_name}")
        outcomes[final_name] = path

    outputs = {fixture_dir.resolve(): strict}
    if final_outcomes_dir is None:
        if outcomes:
            raise SystemExit(
                "recorder emitted final outcomes; rerun with --final-outcomes-dir"
            )
    else:
        if final_outcomes_dir.resolve() in outputs:
            raise SystemExit("--final-outcomes-dir must differ from --fixture-dir")
        missing = set(FINAL_OUTCOME_FILES.values()) - outcomes.keys()
        if missing:
            raise SystemExit(
                "recorder did not emit final outcomes: " + ", ".join(sorted(missing))
            )
        outputs[final_outcomes_dir.resolve()] = outcomes
    if len(strict) != STRICT_FIXTURE_COUNT:
        raise SystemExit(
            f"recorder emitted {len(strict)} strict fixtures; "
            f"expected {STRICT_FIXTURE_COUNT}"
        )

    with ExitStack() as scratch, ExitStack() as rollback:
        for directory in sorted(outputs):
            directory.mkdir(parents=True, exist_ok=True)
            fd = os.open(directory, os.O_RDONLY)
            scratch.callback(os.close, fd)
            fcntl.flock(fd, fcntl.LOCK_EX)

        for directory, files in outputs.items():
            stage = Path(scratch.enter_context(tempfile.TemporaryDirectory(dir=directory)))
            backup = stage / "previous"
            backup.mkdir()
            for name, source in files.items():
                shutil.copyfile(source, stage / name)
            for old in directory.glob("*.json"):
                if old.is_dir():
                    raise IsADirectoryError(old)
                old.replace(backup / old.name)
                rollback.callback((backup / old.name).replace, old)
            for name in files:
                target = directory / name
                (stage / name).replace(target)
                rollback.callback(target.unlink)
        rollback.pop_all()
    return len(strict), len(outcomes)


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument(
        "--oracle",
        type=Path,
        default=Path(__file__).resolve().parents[4] / PIN["ORACLE_CHECKOUT"],
    )
    parser.add_argument(
        "--old-build", type=Path, default=Path("/private/tmp/issue-2011-oracle-build")
    )
    parser.add_argument(
        "--build-root", type=Path, default=Path("/private/tmp/issue-2015-oracle-build")
    )
    parser.add_argument(
        "--fixture-dir",
        type=Path,
        default=Path(__file__).resolve().parents[2] / PIN["ORACLE_CORPUS"],
    )
    parser.add_argument(
        "--final-outcomes-dir",
        type=Path,
        help="write the recorder's eight final-outcome fixtures separately",
    )
    parser.add_argument(
        "--clean-build",
        action="store_true",
        help="archive the exact oracle commit and perform a clean Conan/CMake/Ninja build",
    )
    parser.add_argument("--record", action="store_true")
    args = parser.parse_args()

    if (
        args.final_outcomes_dir is not None
        and args.fixture_dir.resolve() == args.final_outcomes_dir.resolve()
    ):
        raise SystemExit("--final-outcomes-dir must differ from --fixture-dir")

    oracle = args.oracle.resolve()
    old_build = args.old_build.resolve()
    build_root = args.build_root.resolve()
    build = build_root / "build"
    recorder_source = Path(__file__).with_name("strict_recorder.cpp").resolve()
    config = Path(__file__).with_name("strict-corpus-config.json").resolve()
    repository = Path(__file__).resolve().parents[2]
    recorder_git = recorder_source_git_identity(repository)
    if not oracle.is_dir() or not recorder_source.is_file():
        raise SystemExit("exact oracle checkout and recorder source are required")
    oracle_identity = check_oracle(oracle)
    config_values = verify_config(config)
    if args.clean_build:
        strict_binary, compile_hash, link_hash, clean_identity = clean_build(
            oracle=oracle, build_root=build_root, recorder_source=recorder_source
        )
        production_binary = strict_binary
        instrumented_batch_hash = None
        build_method = "git archive exact oracle commit; Conan lockfile; clean CMake/Ninja xrpld target"
    else:
        if not old_build.is_dir():
            raise SystemExit("verified old build is required unless --clean-build is used")
        production_binary = old_build / "build/xrpld"
        if sha256(production_binary) != OLD_BINARY_SHA256:
            raise SystemExit(f"verified {ORACLE_TAG} production binary hash changed")
        instrumented_batch_hash = verify_instrumented_source(
            oracle, old_build / "source"
        )
        version_output = subprocess.check_output([str(production_binary), "--version"], text=True)
        version = version_output.splitlines()[0].strip()
        if version != ORACLE_VERSION:
            raise SystemExit(f"unexpected production binary version: {version_output.strip()}")
        copy_build(old_build / "build", build)
        strict_binary, compile_hash, link_hash = compile_recorder(
            old_build=old_build / "build", build=build, recorder_source=recorder_source
        )
        clean_identity = {}
        build_method = "production objects verified by exact binary relink; newly compiled recorder object; relinked xrpld"
        version_output = subprocess.check_output([str(strict_binary), "--version"], text=True)
        version = version_output.splitlines()[0].strip()
    if args.clean_build:
        version_output = subprocess.check_output([str(strict_binary), "--version"], text=True)
        version = version_output.splitlines()[0].strip()
    if version != ORACLE_VERSION:
        raise SystemExit(f"unexpected recorder binary version: {version_output.strip()}")
    strict_hash = sha256(strict_binary)
    identity = {
        "oracle": oracle_identity,
        "production_source": str(oracle),
        "verified_production_binary": str(production_binary),
        "verified_production_binary_sha256": sha256(production_binary),
        "verified_production_binary_version": version,
        "instrumented_source_root": str(old_build / "source") if not args.clean_build else None,
        "instrumented_batch_test_sha256": instrumented_batch_hash,
        "recorder_source": str(recorder_source),
        "recorder_source_sha256": sha256(recorder_source),
        "recorder_source_git": recorder_git,
        "config": str(config),
        "config_sha256": sha256(config),
        "config_values_verified": config_values,
        "compile_command_sha256": compile_hash,
        "link_command_sha256": link_hash,
        "strict_binary": str(strict_binary),
        "strict_binary_sha256": strict_hash,
        "build_method": build_method,
        "clean_build": clean_identity,
    }
    build_root.mkdir(parents=True, exist_ok=True)
    (build_root / "build-identity.json").write_text(json.dumps(identity, indent=2) + "\n")
    print(json.dumps(identity, indent=2))

    if not args.record:
        return
    record_log = build_root / "record-v4.log"
    command = [str(strict_binary), "--unittest=StrictOracleRecorder", "--unittest-jobs", "1"]
    print("+", shlex.join(command))
    with tempfile.TemporaryDirectory(dir=build_root) as recording:
        env = {**os.environ, "GOXRPL_V4_FIXTURE_DIR": str(Path(recording).resolve())}
        with record_log.open("w", encoding="utf-8") as stream:
            subprocess.run(command, env=env, check=True, stdout=stream, stderr=subprocess.STDOUT)
        strict_count, final_count = publish_recording(
            Path(recording), args.fixture_dir, args.final_outcomes_dir
        )
    print(f"recorded {strict_count} strict fixtures")
    if args.final_outcomes_dir is not None:
        print(f"recorded {final_count} final outcomes")


if __name__ == "__main__":
    main()
