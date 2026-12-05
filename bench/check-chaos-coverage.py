"""Reject an ordinary chaos report that did not measure all three destination limits."""

import json
from pathlib import Path
import sys


def check(report):
    if (
        report.get("open_deliveries_at_drain_start", -1) < 0
        or report.get("open_deliveries_at_drain_end") != 0
    ):
        raise ValueError("missing or incomplete queue drain measurement")
    samples = report.get("destination_concurrency", {})
    limits = {"/hook": 32, "/late": 4, "/c1": 1}
    if set(samples) != set(limits):
        raise ValueError("missing per-destination concurrency evidence")
    for path, limit in limits.items():
        sample = samples[path]
        if not (
            0 < sample["peak"] <= limit == sample["limit"]
            and sample["requests"] >= sample["peak"]
            and sample["over_limit"] == 0
        ):
            raise ValueError(f"invalid concurrency measurement for {path}: {sample}")
    if (
        sum(s["requests"] for s in samples.values())
        != report["requests_received_by_destination"]
    ):
        raise ValueError(
            "metered arrivals do not account for every request to the sink"
        )
    if not report["pass"] or not any(
        c["id"] == "I16" and c["violations"] == 0 for c in report["invariants"]
    ):
        raise ValueError("no passing I16 result")


if __name__ == "__main__":
    check(json.loads(Path(sys.argv[1]).read_text()))
