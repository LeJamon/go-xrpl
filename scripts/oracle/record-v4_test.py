import importlib.util
import io
import json
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("record_v4", Path(__file__).with_name("record-v4.py"))
recorder = importlib.util.module_from_spec(spec)
spec.loader.exec_module(recorder)
manifest_spec = importlib.util.spec_from_file_location(
    "recorded_corpus_manifest", Path(__file__).parents[1] / "recorded-corpus-manifest.py"
)
manifest = importlib.util.module_from_spec(manifest_spec)
manifest_spec.loader.exec_module(manifest)


def final_fixture(case):
    family, testcase = case.split("-", 1)
    return json.dumps(
        {
            "fixture_version": "v4",
            "oracle_repository": recorder.ORACLE_REPOSITORY,
            "oracle_tag": recorder.ORACLE_TAG,
            "oracle_commit": recorder.ORACLE_COMMIT,
            "suite": "app/StrictOracleRecorder",
            "testcase": testcase,
            "family": family,
            "profile": recorder.FINAL_OUTCOME_PROFILES[case],
        }
    )


class RecorderProvenanceTest(unittest.TestCase):
    def test_record_requires_clean_recorder_inputs(self):
        with self.assertRaisesRegex(SystemExit, "must be committed"):
            recorder.require_clean_recorder_inputs(
                {"commit": "abc", "status": " M scripts/oracle/strict_recorder.cpp\n"}
            )

    def test_final_outcomes_require_a_separate_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            fixture_dir = Path(directory)
            final_fixture = (
                fixture_dir
                / "c1-l1-b1-f1-AMMCreate-amm-create-two-iou-directory-boundary.json"
            )
            final_fixture.write_text("{}")
            with self.assertRaisesRegex(SystemExit, "--final-outcomes-dir"):
                recorder.publish_recording(
                    fixture_dir,
                    fixture_dir / "strict",
                    None,
                    strict_inventory={},
                )
            self.assertTrue(final_fixture.exists())

    def test_recording_requires_final_outcomes_for_official_publication(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            recording = root / "staging"
            recording.mkdir()
            (recording / "strict.json").write_text("{}")
            with self.assertRaisesRegex(SystemExit, "required final outcomes"):
                recorder.publish_recording(
                    recording,
                    root / "strict",
                    None,
                    strict_inventory={"strict.json": {}},
                    require_final_outcomes=True,
                )

    def test_publish_recording_normalizes_and_counts(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fixture_dir = root / "strict"
            final_dir = root / "final"
            recording = root / "staging"
            recording.mkdir()
            for index in range(recorder.STRICT_FIXTURE_COUNT):
                (recording / f"strict-{index}.json").write_text("{}")
            for index, case in enumerate(recorder.FINAL_OUTCOME_FILES):
                (recording / f"c1-l1-b1-f1-{case}.json").write_text(final_fixture(case))
            (final_dir / "stale.json").parent.mkdir()
            (final_dir / "stale.json").write_text("stale")

            strict_count, final_count = recorder.publish_recording(
                recording,
                fixture_dir,
                final_dir,
                strict_inventory={
                    f"strict-{index}.json": {}
                    for index in range(recorder.STRICT_FIXTURE_COUNT)
                },
            )

            self.assertEqual(strict_count, recorder.STRICT_FIXTURE_COUNT)
            self.assertEqual(final_count, len(recorder.FINAL_OUTCOME_FILES))
            self.assertEqual(
                sorted(path.name for path in final_dir.glob("*.json")),
                sorted(recorder.FINAL_OUTCOME_FILES.values()),
            )
            self.assertEqual(len(list(fixture_dir.glob("*.json"))), recorder.STRICT_FIXTURE_COUNT)

    def test_failed_publication_preserves_both_corpora(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            staging, strict, final = (root / name for name in ("staging", "strict", "final"))
            for path in (staging, strict, final):
                path.mkdir()
            for path in (strict, final):
                (path / "previous.json").write_text("previous")
            (staging / "strict.json").write_text("{}")

            with self.assertRaisesRegex(SystemExit, "did not emit final outcomes"):
                recorder.publish_recording(
                    staging,
                    strict,
                    final,
                    strict_inventory={"strict.json": {}},
                )
            for case in recorder.FINAL_OUTCOME_FILES:
                (staging / f"test-{case}.json").write_text(final_fixture(case))
            copy = shutil.copyfile

            def copy_fixture(source, target):
                if target.parent.parent == final.resolve():
                    raise OSError("copy failed")
                return copy(source, target)

            with patch.object(shutil, "copyfile", side_effect=copy_fixture):
                with self.assertRaisesRegex(OSError, "copy failed"):
                    recorder.publish_recording(
                        staging,
                        strict,
                        final,
                        strict_inventory={"strict.json": {}},
                    )
            for path in (strict, final):
                self.assertEqual(list(path.glob("*.json")), [path / "previous.json"])
                self.assertEqual((path / "previous.json").read_text(), "previous")

    def test_publish_rejects_missing_strict_case_replaced_by_unknown_case(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            staging, strict, final = (root / name for name in ("staging", "strict", "final"))
            staging.mkdir()
            expected_name = "c0-l0-b0-f0-Payment-valid.json"
            metadata = {
                "fixture_version": "v4",
                "oracle_repository": recorder.ORACLE_REPOSITORY,
                "oracle_tag": recorder.ORACLE_TAG,
                "oracle_commit": recorder.ORACLE_COMMIT,
                "suite": "app/StrictOracleRecorder",
                "family": "Payment",
                "profile": "c0-l0-b0-f0",
            }
            (staging / "c0-l0-b0-f0-Payment-unexpected.json").write_text(
                json.dumps(metadata)
            )
            for case in recorder.FINAL_OUTCOME_FILES:
                (staging / f"c1-l1-b1-f1-{case}.json").write_text(final_fixture(case))

            with self.assertRaisesRegex(SystemExit, "inventory mismatch"):
                recorder.publish_recording(
                    staging,
                    strict,
                    final,
                    strict_inventory={
                        expected_name: {
                            key: metadata[key] for key in ("suite", "family", "profile")
                        }
                    },
                )
            self.assertFalse(strict.exists())
            self.assertFalse(final.exists())

    def test_publish_rejects_strict_identity_substitution(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            staging, strict, final = (root / name for name in ("staging", "strict", "final"))
            staging.mkdir()
            expected_name = "c0-l0-b0-f0-Payment-valid.json"
            expected = recorder.STRICT_FIXTURE_INVENTORY[expected_name]
            substituted = dict(expected)
            substituted["testcase"] = "different-case"
            (staging / expected_name).write_text(json.dumps(substituted))
            for case in recorder.FINAL_OUTCOME_FILES:
                (staging / f"c1-l1-b1-f1-{case}.json").write_text(final_fixture(case))

            with self.assertRaisesRegex(SystemExit, "identity mismatch"):
                recorder.publish_recording(
                    staging,
                    strict,
                    final,
                    strict_inventory={expected_name: expected},
                )
            self.assertFalse(strict.exists())
            self.assertFalse(final.exists())

    def test_archived_recorder_loads_its_pin(self):
        repo = Path(__file__).resolve().parents[2]
        self.assertEqual(set(recorder.RECORDER_SOURCE_PATHS), manifest.RECORDER_SOURCES)
        with tempfile.TemporaryDirectory() as directory:
            archive = Path(directory)
            for name in manifest.RECORDER_SOURCES:
                target = archive / name
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(repo / name, target)
            subprocess.run(
                [sys.executable, "scripts/oracle/record-v4.py", "--help"],
                cwd=archive, check=True, stdout=subprocess.DEVNULL,
            )

    def test_manifest_inputs_reject_symlink(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            target = root / "identity.json"
            target.write_text("{}")
            alias = root / "alias.json"
            alias.symlink_to(target)
            with self.assertRaisesRegex(ValueError, "regular file"):
                manifest.regular_file(alias, "--build-identity")

    def test_clean_build_registers_pinned_xrplf_remote(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            calls = []

            def run(command, **kwargs):
                calls.append((list(command), kwargs))

            with patch.object(recorder, "run", side_effect=run):
                recorder.register_conan_remote(
                    root,
                    {"CONAN_HOME": str(root / "conan-home")},
                )

            self.assertEqual(len(calls), 1)
            command, kwargs = calls[0]
            self.assertEqual(
                command,
                [
                    "conan",
                    "remote",
                    "add",
                    "xrplf",
                    "https://conan.xrplf.org/repository/conan/",
                    "--force",
                ],
            )
            self.assertEqual(kwargs["env"]["CONAN_HOME"], str(root / "conan-home"))

    def test_record_requires_final_destination_before_building(self):
        with patch.object(sys, "argv", ["record-v4.py", "--record"]), \
                patch.object(recorder, "clean_build") as build, \
                patch("sys.stderr", new_callable=io.StringIO) as stderr:
            with self.assertRaises(SystemExit) as error:
                recorder.main()
            self.assertEqual(error.exception.code, 2)
            self.assertIn("--record requires --final-outcomes-dir", stderr.getvalue())
            build.assert_not_called()


if __name__ == "__main__":
    unittest.main()
