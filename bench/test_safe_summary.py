"""Run the benchmark upload selector on clean and contaminated report pairs."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

BENCH = Path(__file__).resolve().parent
CANARY = b"synthetic-private-value"
LEGACY_DOCKER_NOTE = b" (in Docker, 1 GiB memory limit, default settings: `shared_buffers=128MB`, `fsync=on`)"


class BenchmarkOutputTest(unittest.TestCase):
    def check_report(self, mode, json_name, md_name, cases):
        for name, raw, markdown, accepted in cases:
            with (
                self.subTest(mode=mode, case=name),
                tempfile.TemporaryDirectory() as tmp,
            ):
                root = Path(tmp)
                (root / ".we-fixture-owner").write_text("selector-test\n")
                (root / json_name).write_bytes(raw)
                (root / md_name).write_bytes(markdown)
                run = subprocess.run(
                    [sys.executable, BENCH / "safe-summary.py", mode],
                    env={
                        **os.environ,
                        "WE_FIXTURE_OUTPUT_DIR": tmp,
                        "WE_FIXTURE_OWNER": "selector-test",
                    },
                    capture_output=True,
                )
                summary = root / "summary.json"
                self.assertNotIn(CANARY, run.stdout + run.stderr)
                if accepted:
                    self.assertEqual(run.returncode, 0)
                    self.assertEqual(
                        json.loads(summary.read_bytes())["events_stored"],
                        json.loads(raw)["events_stored"],
                    )
                else:
                    self.assertEqual(run.returncode, 1)
                    self.assertEqual(run.stderr.strip(), b"Refusing benchmark output")
                    self.assertFalse(summary.exists())

    def test_recovery_accounting(self):
        data = json.loads((BENCH / "results/chaos-latest.json").read_text())
        md = (BENCH / "results/CHAOS.md").read_bytes()
        counts = dict.fromkeys((
            "offered", "acknowledged", "unknown_transport", "committed", "accepted",
            "admitted_deliveries", "terminals", "admitted_per_second", "terminals_per_second",
            "due_at_end", "delayed_at_end",
            "running_at_end", "receiver_arrivals", "completed_receiver_service_ns",
            "repeated_ack_ids", "occupied_sink_slot_ns",
        ), 0)
        ledger = {
            "binary_sha256": "a" * 64, "harness_sha256": "b" * 64,
            "allocation_sha256": "c" * 64, "machine": "linux/amd64, 4 logical CPUs",
            "durability": ["on", "on", "on"], "api_transport": "peer-checked",
            "pg_witnessed_refusals": 0, "sink_fault_draws": 12345, "receiver_arrivals_after_intervals": 18,
            "intervals": [dict(counts, name=name, refused=None, seconds=1, boundary_read_seconds=0.01)
                          for name in ("fault", "drain", "healthy")],
        }
        data["recovery_accounting"] = ledger
        clean = json.dumps(data).encode()
        ledger["pg_witnessed_refusals"] = CANARY.decode()
        private_witness = json.dumps(data).encode()
        ledger["pg_witnessed_refusals"] = 0
        ledger["intervals"][0]["refused"] = {CANARY.decode(): 1}
        private_reason = json.dumps(data).encode()
        ledger["intervals"][0]["refused"] = None
        ledger["api_transport"] = CANARY.decode()
        private_mode = json.dumps(data).encode()
        ledger["api_transport"] = "inherited"
        ledger["intervals"][1]["occupied_sink_slot_ns"] = CANARY.decode()
        self.check_report("chaos", "chaos-latest.json", "CHAOS.md", [
            ("validated accounting", clean, md, True),
            ("private witness", private_witness, md, False),
            ("private refusal", private_reason, md, False),
            ("private transport", private_mode, md, False),
            ("invalid occupancy", json.dumps(data).encode(), md, False),
        ])

    def reports(self, mode, json_name, md_name):
        raw = (BENCH / "results" / json_name).read_bytes()
        markdown = (BENCH / "results" / md_name).read_bytes()
        data = json.loads(raw)
        if mode == "load":
            private_field = data["scenarios"][0]["note"].encode()
            # The current writer omits the archived run's Docker configuration.
            current_json = raw
            current_markdown = markdown.replace(LEGACY_DOCKER_NOTE, b"")
        else:
            private_field = data["invariants"][0]["statement"].encode()
            current_json = json.dumps({**data, "events_per_second": 77}).encode()
            current_markdown = markdown.replace(
                b"120 events per second", b"77 events per second"
            )
        self.assertIn(private_field, raw)
        self.assertIn(private_field, markdown)
        self.assertNotEqual(current_markdown, markdown)
        number = str(data["events_stored"]).encode()
        self.assertIn(number, markdown)
        self.check_report(
            mode,
            json_name,
            md_name,
            [
                ("published pair", raw, markdown, True),
                ("current format", current_json, current_markdown, True),
                ("appended text", raw, markdown + CANARY + b"\n", False),
                ("appended binary", raw, markdown + b"\x00", False),
                (
                    "changed heading",
                    raw,
                    markdown.replace(b"PostgreSQL", CANARY, 1),
                    False,
                ),
                (
                    "changed measurement",
                    raw,
                    markdown.replace(number, b"123456"),
                    False,
                ),
                (
                    "matching unsafe prose",
                    raw.replace(private_field, CANARY),
                    markdown.replace(private_field, CANARY),
                    False,
                ),
                (
                    "unexpected JSON field",
                    json.dumps({**data, "diagnostic": CANARY.decode()}).encode(),
                    markdown,
                    False,
                ),
                (
                    "duplicate JSON field",
                    raw.replace(b'"date":', b'"date":"' + CANARY + b'","date":', 1),
                    markdown,
                    False,
                ),
            ],
        )

    def test_load(self):
        self.reports("load", "latest.json", "RESULTS.md")

    def test_chaos(self):
        self.reports("chaos", "chaos-latest.json", "CHAOS.md")


if __name__ == "__main__":
    unittest.main()
