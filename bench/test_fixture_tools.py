"""Run the benchmark helpers as CI runs them, capturing both output streams."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

BENCH = Path(__file__).resolve().parent


class FixtureToolTest(unittest.TestCase):
    def test_go_ci_discards_sensitive_test_output(self):
        canary = "private-fixture-diagnostic"
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "ci_test.go"
            source.write_text(
                """package probe
import ("testing"; "os"; "fmt")
func TestFixture(t *testing.T) {
    value := os.Getenv("WE_CI_TEST_VALUE")
    t.Run(value, func(t *testing.T) { fmt.Fprintln(os.Stderr, value); t.Fatal(value) })
}
"""
            )
            env = {**os.environ, "WE_CI_TEST_VALUE": canary}
            control = subprocess.run(
                ["go", "test", "-v", str(source)], env=env, capture_output=True
            )
            self.assertNotEqual(control.returncode, 0)
            self.assertIn(canary.encode(), control.stdout)
            run = subprocess.run(
                [
                    sys.executable,
                    BENCH.parent / "scripts/fixture-go-test.py",
                    str(source),
                ],
                env=env,
                capture_output=True,
            )
            self.assertNotEqual(run.returncode, 0)
            self.assertIn(b"Go test packages passed: 0", run.stdout)
            self.assertNotIn(canary.encode(), run.stdout + run.stderr)

    def test_consumer_and_driver_must_agree_before_container_lookup(self):
        raw = "postgres://user:p%40ss%2fword@127.0.0.1:5432/we_fixture_test?sslmode=disable"
        env = {
            **os.environ,
            "WE_FIXTURE_DATABASE": "we_fixture_test",
            "WE_FIXTURE_OWNER": "cli",
            "WE_FIXTURE_CONTAINER_ID": "",
            "WE_TEST_DATABASE_URL": raw,
        }
        check = [
            "go",
            "run",
            "./internal/testutil/fixture/cmd/fixture-check",
            "container",
        ]
        for consumer, reason in (
            (raw.replace("%2f", "%2F"), b"full allocated container ID required"),
            (raw.replace("5432", "5433"), b"inconsistent fixture database connection"),
            (
                raw.replace("p%40ss", "other"),
                b"inconsistent fixture database connection",
            ),
        ):
            run = subprocess.run(
                check,
                cwd=BENCH.parent,
                env={**env, "WE_FIXTURE_CONSUMER_URL": consumer},
                capture_output=True,
            )
            self.assertNotEqual(run.returncode, 0)
            self.assertIn(reason, run.stderr)
            self.assertNotIn(b"word", run.stdout + run.stderr)

    def test_contaminated_coverage(self):
        report = json.loads((BENCH / "results/chaos-latest.json").read_text())
        canary = "synthetic-private-diagnostic"
        report["destination_concurrency"]["/late"].update(peak=0, diagnostic=canary)
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "report.json"
            path.write_text(json.dumps(report))
            run = subprocess.run(
                [sys.executable, BENCH / "check-chaos-coverage.py", path],
                capture_output=True,
            )
            self.assertNotEqual(run.returncode, 0)
            self.assertIn(b"/late", run.stderr)
            self.assertNotIn(canary.encode(), run.stdout + run.stderr)

    def test_search_save(self):
        groups = BENCH / "results/search-regular.json"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "output"
            root.mkdir()
            marker = root / ".we-fixture-owner"
            marker.write_text("gate\n")
            env = {
                **os.environ,
                "WE_FIXTURE_OUTPUT_DIR": str(root),
                "WE_FIXTURE_OWNER": "gate",
            }

            def save(target, source=groups):
                return subprocess.run(
                    [
                        sys.executable,
                        BENCH / "search-gate.py",
                        "--regular",
                        "--results",
                        source,
                        "--save",
                        target,
                    ],
                    env=env,
                    capture_output=True,
                ).returncode

            previous = root / "previous.json"
            previous.write_text("previous")
            self.assertNotEqual(save(previous), 0)
            outside = Path(tmp) / "outside.json"
            outside.write_text("outside")
            link = root / "link.json"
            link.symlink_to(outside)
            self.assertNotEqual(save(link), 0)
            self.assertTrue(link.is_symlink())
            self.assertEqual(previous.read_text(), "previous")
            self.assertEqual(outside.read_text(), "outside")
            fresh = root / "fresh.json"
            marker.write_text("foreign\n")
            self.assertNotEqual(save(fresh), 0)
            self.assertFalse(fresh.exists())
            marker.write_text("gate\n")
            invalid = Path(tmp) / "invalid.json"
            data = json.loads(groups.read_text())
            for run in data["candidate"]:
                for row in run["scenarios"]:
                    row["p95_ms"] = 1000
            invalid.write_text(json.dumps(data))
            self.assertNotEqual(save(fresh, invalid), 0)
            self.assertFalse(fresh.exists())
            self.assertNotEqual(save(Path(tmp) / "escape"), 0)
            self.assertFalse((Path(tmp) / "escape").exists())
            self.assertEqual(save(fresh), 0)
            self.assertEqual(fresh.stat().st_mode & 0o777, 0o600)
            self.assertEqual(
                json.loads(fresh.read_text()), json.loads(groups.read_text())
            )

    def test_search_save_refuses_contaminated_comparison(self):
        archive = (BENCH / "results/search-regular.json").read_bytes()
        canary = "synthetic-private-diagnostic"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / ".we-fixture-owner").write_text("gate\n")
            source, target = root / "input.json", root / "comparison.json"

            def assert_refused(contents):
                source.write_bytes(contents)
                run = subprocess.run(
                    [
                        sys.executable, BENCH / "search-gate.py", "--regular",
                        "--results", source, "--save", target,
                    ],
                    env={**os.environ, "WE_FIXTURE_OWNER": "gate", "WE_FIXTURE_OUTPUT_DIR": tmp},
                    capture_output=True,
                )
                self.assertNotIn(canary.encode(), run.stdout + run.stderr)
                self.assertNotEqual(run.returncode, 0)
                self.assertEqual(run.stdout, b"")
                self.assertEqual(run.stderr.strip(), b"Refusing search comparison")
                self.assertFalse(target.exists())

            for path, field, value in (
                (("candidate", 0), "diagnostic", canary),
                ((), canary, []),
                (("parent", 0, "scenarios", 0), "note", canary),
                (("index", 0), "date", canary),
                (("parent", 0, "scenarios", 0), "seconds", {"error": canary}),
                (("index", 0, "scenarios", 0), "errors", False),
                (("candidate", 0), "idle_rss_mib", float("inf")),
            ):
                with self.subTest(path=path, field=field):
                    data = json.loads(archive)
                    row = data
                    for key in path:
                        row = row[key]
                    row[field] = value
                    assert_refused(json.dumps(data).encode())
            with self.subTest(field="duplicate"):
                assert_refused(archive.replace(b'"date":', f'"date":"{canary}", "date":'.encode(), 1))


if __name__ == "__main__":
    unittest.main()
