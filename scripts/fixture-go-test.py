"""Run Go fixture tests in CI without publishing test output or dynamic subtest names."""

import json
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
MODULE = (ROOT / "go.mod").read_text().splitlines()[0].split()[1]


def failure_location(event):
    # Print only package paths and test declarations present in the checkout.
    package = event.get("Package", "").removeprefix(MODULE + "/")
    if not re.fullmatch(r"[\w-]+(?:/[\w-]+)*", package):
        return None
    files = list((ROOT / package).glob("*_test.go"))
    if not files:
        return None
    test = event.get("Test", "").partition("/")[0]
    if re.fullmatch(r"Test\w+", test):
        declaration = re.compile(r"^func\s+" + re.escape(test) + r"\(", re.MULTILINE)
        if any(declaration.search(file.read_text(encoding="utf-8")) for file in files):
            return f"{package}/{test}"
    return package


def main():
    passed = 0
    locations = set()
    invalid = False
    with subprocess.Popen(
        ["go", "test", "-json", *sys.argv[1:]],
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
    ) as proc:
        for line in proc.stdout:
            try:
                event = json.loads(line)
                action = event["Action"]
            except (ValueError, KeyError, TypeError):
                invalid = True
                continue
            if action == "pass" and "Test" not in event:
                passed += 1
            if action in ("fail", "build-fail"):
                invalid = True
                location = failure_location(event)
                if location:
                    locations.add(location)
        code = proc.wait()
    for location in sorted(locations):
        print(f"Failed {location}")
    print(f"Go test packages passed: {passed}")
    return code or int(invalid)


if __name__ == "__main__":
    sys.exit(main())
