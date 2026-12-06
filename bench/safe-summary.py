"""Project fixed numeric measurements into the only benchmark CI upload."""

import json
import math
import os
import re
import sys
from pathlib import Path


def measurements(row, fields):
    result = {key: row[key] for key in fields}
    if any(
        type(n) not in (int, float) or not math.isfinite(n) or n < 0
        for n in result.values()
    ):
        raise ValueError("invalid measurement")
    return result


def scenario(row):
    name = row["name"]
    known = {
        "ingest 1 KiB, no verification, no routes",
        "ingest 1 KiB, GitHub signature verified",
        "ingest 64 KiB",
        "ingest 1 KiB with CEL filter and 1 delivery",
        "end-to-end delivery (ingest to destination)",
        "API list events (100 per page)",
        "API search, term in 20 events",
        "API search, term in 2 % of events",
        "API search, common term",
        "paired 1 KiB clear capture",
        "paired 1 KiB sealed capture",
    }
    if name not in known and not re.fullmatch(
        r"ingest 1 KiB, sustained for [0-9]{1,12} events", name
    ):
        raise ValueError("unknown load scenario")
    return {
        "name": name,
        **measurements(
            row,
            (
                "requests",
                "concurrency",
                "body_bytes",
                "seconds",
                "requests_per_second",
                "errors",
                "p50_ms",
                "p95_ms",
                "p99_ms",
                "max_ms",
                "server_peak_rss_mib",
                "server_cpu_seconds",
            ),
        ),
    }


def main(mode):
    root = Path(os.environ["WE_FIXTURE_OUTPUT_DIR"])
    report, markdown, fields = {
        "chaos": (
            "chaos-latest.json",
            "CHAOS.md",
            [
                "events_stored",
                "requests_acknowledged",
                "requests_received_by_destination",
                "open_deliveries_at_drain_end",
                "seconds_to_settle_after_faults_stopped",
            ],
        ),
        "load": (
            "latest.json",
            "RESULTS.md",
            [
                "db_max_conns",
                "events_stored",
                "database_size_mib_after",
                "idle_rss_mib",
            ],
        ),
    }[mode]
    expected = {report, markdown, ".we-fixture-owner"}
    if (
        root.is_symlink()
        or {p.name for p in root.iterdir()} != expected
        or any(p.is_symlink() or not p.is_file() for p in root.iterdir())
        or (root / ".we-fixture-owner").read_text()
        != os.environ["WE_FIXTURE_OWNER"] + "\n"
    ):
        raise ValueError("unexpected fixture output")
    data = json.loads((root / report).read_bytes())
    result = measurements(data, fields)
    if mode == "load":
        result["scenarios"] = [scenario(row) for row in data["scenarios"]]
    else:
        result["invariants"] = {}
        for row in data["invariants"]:
            if not re.fullmatch(r"I([1-9]|1[0-6])", row["id"]):
                raise ValueError("unexpected invariant")
            result["invariants"][row["id"]] = measurements(
                row, ("checked", "violations")
            )
        result["destination_concurrency"] = {
            path: measurements(
                data["destination_concurrency"][path],
                ("limit", "peak", "requests", "over_limit"),
            )
            for path in ("/hook", "/late", "/c1")
        }
    with (root / "summary.json").open("x") as out:
        json.dump(result, out, allow_nan=False)
        out.write("\n")


if __name__ == "__main__":
    try:
        main(sys.argv[1])
    except (OSError, ValueError, KeyError, OverflowError, TypeError):
        sys.exit("Refusing benchmark output")
