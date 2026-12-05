"""Check public pages without sharing a browser session, cookie jar, or profile."""

import argparse
import hashlib
import json
from pathlib import Path
import secrets
import subprocess
import tempfile


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--port", type=int, required=True)
    args = parser.parse_args()
    url = f"http://localhost:{args.port}"
    with tempfile.TemporaryDirectory() as directory:
        cfg = Path(directory) / "browser.json"
        cfg.write_text("{}")
        prefix = [
            "agent-browser",
            "--config",
            str(cfg),
            "--session",
            "wrongendpoint-public-" + secrets.token_hex(8),
        ]

        def ab(*a):
            p = subprocess.run(
                prefix + list(a), capture_output=True, text=True, timeout=45
            )
            if p.returncode and a[0] != "a11y":
                raise RuntimeError(p.stderr[:160])
            return p.stdout.strip()

        result = []
        try:
            ab("open", url)
            for width in (390, 1440):
                ab("set", "viewport", str(width), "800" if width == 390 else "900")
                for theme in ("dark", "light"):
                    ab("eval", f"localStorage.setItem('we.theme','{theme}')")
                    for path in (
                        "/",
                        "/setup",
                        "/login",
                        "/register",
                        "/invite/invalid-local-fixture",
                        "/not-found",
                    ):
                        ab("open", url + path)
                        ab(
                            "wait",
                            "--fn",
                            "!!document.querySelector('h1') && !document.querySelector('h1').textContent.includes('Checking')",
                        )
                        tree = json.loads(ab("snapshot", "--json"))["data"]
                        audit = json.loads(ab("a11y", "--json"))["data"]
                        result.append(
                            {
                                "width": width,
                                "theme": theme,
                                "path": path,
                                "heading": next(
                                    (
                                        e["name"]
                                        for e in tree["refs"].values()
                                        if e["role"] == "heading"
                                    ),
                                    "",
                                ),
                                "snapshot_sha256": hashlib.sha256(
                                    tree["snapshot"].encode()
                                ).hexdigest(),
                                "violations": {
                                    v["id"]: [n["target"] for n in v["nodes"]]
                                    for v in audit["violations"]
                                },
                            }
                        )
        finally:
            ab("close")
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(json.dumps(result, indent=2) + "\n")
        print(
            f"{len(result)} public states; {sum(bool(x['violations']) for x in result)} with violations"
        )
        if any(x["violations"] for x in result):
            raise SystemExit(1)


if __name__ == "__main__":
    main()
