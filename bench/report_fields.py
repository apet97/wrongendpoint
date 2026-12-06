"""Allowlisted metadata and measurements shared by benchmark report readers."""

import math
import re

DATE = r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z"
GO_VERSION = r"go[0-9]+\.[0-9]+(?:\.[0-9]+|(?:rc|beta)[0-9]+)?"
MACHINE = (
    r"(?:darwin|linux|windows|freebsd|openbsd|netbsd|dragonfly|solaris|illumos|aix)/"
    r"(?:386|amd64|arm|arm64|ppc64le|ppc64|riscv64|s390x|loong64|mips(?:64)?(?:le)?), "
    r"[0-9]{1,6} logical CPUs"
)
POSTGRES_VERSION = (
    r"[0-9]{1,2}\.[0-9]{1,3}(?: \(Homebrew\)| \((?:Debian|Ubuntu) "
    r"[0-9]{1,2}\.[0-9]{1,3}-[0-9]{1,3}(?:\.pgdg[0-9.]{1,8}\+[0-9]{1,3}|"
    r"ubuntu[0-9.]{1,15}|[+~]deb[0-9]{1,2}u[0-9]{1,2})?\))?"
)

SCENARIO_MEASUREMENTS = (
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
)


def reject_extra_fields(row, allowed):
    if not isinstance(row, dict) or row.keys() - set(allowed):
        raise ValueError("unexpected report fields")


def unique_object(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("duplicate report field")
    return fields


def measurements(row, fields):
    result = {key: row[key] for key in fields}
    if any(
        type(n) not in (int, float) or not math.isfinite(n) or n < 0
        for n in result.values()
    ):
        raise ValueError("invalid measurement")
    return result


def require_match(pattern, text):
    if not isinstance(text, str) or not re.fullmatch(pattern, text):
        raise ValueError("unexpected report field")
