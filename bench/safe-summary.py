"""Project fixed numeric measurements into the only benchmark CI upload.

The two .md.tmpl files allowlist the human report text independently of the Go
writers. Reconstruct the complete report from checked fields before selecting
the summary. Raw diagnostics, including chaos violation examples, stay private.
"""

import json
import os
import re
import sys
from pathlib import Path

from report_fields import (
    DATE, GO_VERSION, MACHINE, POSTGRES_VERSION, SCENARIO_MEASUREMENTS,
    measurements, reject_extra_fields, require_match, unique_object,
)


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
    result = {
        "name": name,
        **measurements(row, SCENARIO_MEASUREMENTS),
    }
    reject_extra_fields(row, {*result, "note"})
    return result


def load_markdown(template, data):
    require_match(
        MACHINE + r" \(load generator, server and PostgreSQL share this machine\)",
        data["machine"],
    )
    require_match(GO_VERSION, data["go_version"])
    rows, notes = [], []
    start = template.index("- **")
    end = template.index("- The load generator", start)
    allowed_notes = dict(
        line.removeprefix("- **").removesuffix(".").split("**: ", 1)
        for line in template[start:end].splitlines()
    )
    template = template[:start] + "{notes}" + template[end:]
    for row in data["scenarios"]:
        name = row["name"]  # Already validated by scenario().
        latency = "- | - | -"
        if row["p50_ms"] or row["p99_ms"]:
            latency = "{p50_ms:.1f} ms | {p95_ms:.1f} ms | {p99_ms:.1f} ms".format_map(
                row
            )
        rows.append(
            (
                "| {name} | {requests:d} | {concurrency:d} | {requests_per_second:.0f}/s | "
                + latency
                + " | {errors:d} | {server_peak_rss_mib:.0f} MiB | {server_cpu_seconds:.1f} s |\n"
            ).format_map(row)
        )
        note_key = re.sub(
            r"sustained for [0-9]+ events", "sustained for {n} events", name
        )
        note = allowed_notes.get(note_key, "")
        if row.get("note", "") != note:
            raise ValueError("unexpected scenario note")
        if note:
            notes.append(f"- **{name}**: {note}.\n")
    # The archived Docker run included an additional fixed configuration note.
    for legacy in (
        "",
        " (in Docker, 1 GiB memory limit, default settings: `shared_buffers=128MB`, `fsync=on`)",
    ):
        yield template.format(
            **data, scenario_rows="".join(rows), notes="".join(notes), legacy=legacy
        )


def count_rows(counts, label_pattern, layout):
    rows = []
    for label, count in sorted(counts.items()):
        require_match(label_pattern, label)
        if type(count) is not int or count < 0:
            raise ValueError("invalid report count")
        rows.append(layout.format(label=label, count=count) + "\n")
    return "".join(rows)


def chaos_markdown(template, data):
    require_match(
        r"(?:[0-9]{1,10}(?:\.[0-9]{1,9})?(?:ns|µs|ms|s|m|h)){1,3}",
        data["load_duration"],
    )
    require_match(
        r"[0-9]+ of [0-9]+ events sent after the faults were accepted and delivered",
        data["recovery_probe"],
    )
    kinds = {}
    fault_names = {
        r"SIGKILL postgres": "SIGKILL of PostgreSQL",
        r"SIGKILL api": "SIGKILL of the API process",
        r"SIGKILL worker-[1-9][0-9]*": "SIGKILL of a worker process",
        r"SIGSTOP worker-[1-9][0-9]* for 4s \(longer than the lease\)": "SIGSTOP of a worker process for 4 s, then SIGCONT",
    }
    for key, count in data["faults_injected"].items():
        label = next(
            (
                label
                for pattern, label in fault_names.items()
                if re.fullmatch(pattern, key)
            ),
            None,
        )
        if label is None or type(count) is not int or count < 0:
            raise ValueError("unexpected fault")
        kinds[label] = kinds.get(label, 0) + count
    counts = "| `{label}` | {count:d} |"
    sink = count_rows(
        data["destination_behaviour"],
        r"ok|ok_slow|http_500|answer_after_timeout|process_then_drop_connection|drop_connection_before_processing|"
        r"scripted_(?:500|500_slow|ok|ok_slow|slow_ok|extra_attempt)",
        counts,
    )
    deliveries = count_rows(
        data["deliveries_by_final_status"],
        r"cancelled|dead|pending|running|succeeded",
        "| Deliveries with final status `{label}` | {count:d} |",
    )
    attempts = count_rows(
        data["attempts_by_final_status"],
        r"running|failed|lost|succeeded",
        "| Attempts with final status `{label}` | {count:d} |",
    )
    checks = {row["id"]: row for row in data["invariants"]}
    if data["pass"] is not True or len(checks) != 16 or len(data["invariants"]) != 16:
        raise ValueError("incomplete passing report")
    statements = {
        line.split(" | ")[0][2:]: line.split(" | ")[1]
        for line in template.splitlines()
        if line.startswith("| I")
    }
    for key, row in checks.items():
        # Statements are fixed product text. Only the number checked varies.
        if row["violations"] != 0 or row["statement"] != statements[key]:
            raise ValueError("unexpected invariant output")
    yield template.format_map(
        {
            **data,
            "events_per_second": data.get("events_per_second", 120),
            "fault_rows": "".join(f"| {k} | {v} |\n" for k, v in sorted(kinds.items())),
            "sink_rows": sink,
            "status_rows": deliveries + attempts,
            "restart_rows": count_rows(
                data["process_starts"],
                r"api|worker-[1-9][0-9]*",
                "| Starts of process `{label}` | {count:d} |",
            ),
            "checks": checks,
        }
    )


def read_report(path, limit=256 * 1024):
    with path.open("rb") as report:
        contents = report.read(limit + 1)
    if len(contents) > limit:
        raise ValueError("oversized benchmark output")
    return contents


def validate_markdown(path, mode, data):
    require_match(DATE, data["date"])
    require_match(POSTGRES_VERSION, data["postgres"])
    template = (
        Path(__file__).with_name(mode + "-report.md.tmpl").read_text(encoding="utf-8")
    )
    expected = (load_markdown if mode == "load" else chaos_markdown)(template, data)
    contents = read_report(path)
    if not any(contents == text.encode("utf-8") for text in expected):
        raise ValueError("unrecognized benchmark Markdown")


def validate_accounting(account):
    observations = ("pg_witnessed_refusals", "sink_fault_draws", "receiver_arrivals_after_intervals")
    timelines = {"boundary_timing", "pg_refusal_timing", "pg_probe_timing"}
    additional_timelines = {"pg_crash_timing": 6, "pg_refusal_details": 2}
    timed = bool((timelines | additional_timelines.keys()) & account.keys())
    reject_extra_fields(account, {
        "binary_sha256", "harness_sha256", "allocation_sha256", "machine",
        "durability", "intervals", "api_transport", *observations, *timelines, *additional_timelines,
    })
    for key in observations:
        if key in account and (type(account[key]) is not int or account[key] < 0):
            raise ValueError("invalid control observation")
    if account.get("api_transport", "inherited") not in ("inherited", "peer-checked"):
        raise ValueError("unexpected API transport")
    for key in ("binary_sha256", "harness_sha256", "allocation_sha256"):
        require_match(r"[0-9a-f]{64}", account[key])
    require_match(MACHINE, account["machine"])
    names = ("fault", "transition", "drain", "healthy") if timed else ("fault", "drain", "healthy")
    if account["durability"] != ["on", "on", "on"] or len(account["intervals"]) != len(names):
        raise ValueError("invalid control configuration")
    if timed:
        timing = account["boundary_timing"]
        boundary_fields = {"live_drain_origin_ns", "sink_transition_ns", "first_database_snapshot_ns"}
        reject_extra_fields(timing, boundary_fields)
        measurements(timing, boundary_fields)
        traces = {"pg_refusal_timing": 3, "pg_probe_timing": 4}
        if additional_timelines.keys() & account.keys():
            traces.update(additional_timelines)
        for name, width in traces.items():
            trace = account[name]
            if not isinstance(trace, list) or any(
                not isinstance(row, list) or len(row) != width or
                any(type(value) is not int or not 0 <= value < 2**63 for value in row)
                for row in trace
            ):
                raise ValueError("invalid outage timeline")
    fields = {
        "seconds", "boundary_read_seconds", "admitted_per_second",
        "offered", "acknowledged",
        "unknown_transport", "committed", "accepted", "admitted_deliveries",
        "receiver_arrivals", "completed_receiver_service_ns", "repeated_ack_ids",
    }
    queue_fields = {"terminals", "due_at_end", "delayed_at_end", "running_at_end"}
    for name, row in zip(names, account["intervals"]):
        numeric = set(fields)
        allowed = {"name", "refused", "occupied_sink_slot_ns"}
        if timed:
            if name != "fault":
                allowed.add("queue")
                reject_extra_fields(row["queue"], queue_fields)
                measurements(row["queue"], queue_fields)
            if name in ("drain", "healthy"):
                numeric.add("terminals_per_second")
        else:
            numeric.update(queue_fields | {"terminals_per_second"})
        reject_extra_fields(row, numeric | allowed)
        if "occupied_sink_slot_ns" in row:
            numeric.add("occupied_sink_slot_ns")
        measurements(row, numeric)
        if row["name"] != name:
            raise ValueError("unexpected control interval")
        if row["refused"] is not None:
            for key in row["refused"]:
                require_match(
                    r"[1-5][0-9]{2}/(?:unavailable|rate_limited|quota_exceeded|endpoint_paused|"
                    r"workspace_expired|endpoint_archived|endpoint_not_found|ip_not_allowed|"
                    r"payload_too_large|bad_request|other)", key,
                )
            measurements(row["refused"], row["refused"])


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
        not root.is_absolute()
        or not re.fullmatch(r"[A-Za-z0-9_-]{1,96}", os.environ["WE_FIXTURE_OWNER"])
        or root.is_symlink()
        or {p.name for p in root.iterdir()} != expected
        or any(p.is_symlink() or not p.is_file() for p in root.iterdir())
        or read_report(root / ".we-fixture-owner", 97)
        != (os.environ["WE_FIXTURE_OWNER"] + "\n").encode("ascii")
    ):
        raise ValueError("unexpected fixture output")
    # Chaos reports can include bounded numeric per-offer and probe timelines.
    raw = read_report(root / report, 16 * 1024 * 1024) if mode == "chaos" else read_report(root / report)
    data = json.loads(raw, object_pairs_hook=unique_object)
    result = measurements(data, fields)
    if mode == "load":
        reject_extra_fields(
            data, {*fields, "date", "go_version", "postgres", "machine", "scenarios"}
        )
        result["scenarios"] = [scenario(row) for row in data["scenarios"]]
    else:
        additional_counts = (
            "seed",
            "worker_processes",
            "requests_sent",
            "requests_not_acknowledged",
            "events_stored_without_acknowledgement",
            "deliveries_accepted_more_than_once",
            "max_acceptances_of_one_delivery",
            "dead_deliveries_the_destination_had_accepted",
            "open_deliveries_at_drain_start",
        )
        measurements(data, additional_counts)
        if "events_per_second" in data:
            measurements(data, ["events_per_second"])
        reject_extra_fields(
            data,
            {
                *fields,
                *additional_counts,
                "date",
                "load_duration",
                "events_per_second",
                "postgres",
                "faults_injected",
                "destination_behaviour",
                "deliveries_by_final_status",
                "attempts_by_final_status",
                "recovery_probe",
                "process_starts",
                "destination_concurrency",
                "recovery_accounting",
                "invariants",
                "pass",
            },
        )
        if "recovery_accounting" in data:
            validate_accounting(data["recovery_accounting"])
        result["invariants"] = {}
        for row in data["invariants"]:
            reject_extra_fields(row, ("id", "statement", "checked", "violations"))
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
        concurrency = result["destination_concurrency"]
        reject_extra_fields(data["destination_concurrency"], concurrency)
        for path, counts in concurrency.items():
            reject_extra_fields(data["destination_concurrency"][path], counts)
    validate_markdown(root / markdown, mode, data)
    with (root / "summary.json").open("x") as out:
        json.dump(result, out, allow_nan=False)
        out.write("\n")


if __name__ == "__main__":
    try:
        main(sys.argv[1])
    except (
        OSError,
        ValueError,
        KeyError,
        OverflowError,
        TypeError,
        AttributeError,
        RecursionError,
    ):
        sys.exit("Refusing benchmark output")
