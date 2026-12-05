"""Walk a synthetic local e2e fixture. Save summaries, not cookies, input values or captured requests."""

import argparse
from contextlib import ExitStack
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tempfile


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--session",
        required=True,
        help="dedicated agent-browser session signed into the local e2e fixture",
    )
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument(
        "--exercise-stale-dialog",
        action="store_true",
        help="create and remove one disposable destination in the synthetic e2e workspace",
    )
    args = parser.parse_args()
    base = "http://localhost:8492"
    with tempfile.TemporaryDirectory() as directory, ExitStack() as cleanup:
        config = Path(directory) / "browser.json"
        config.write_text("{}")

        def ab(*a):
            p = subprocess.run(
                [
                    "agent-browser",
                    "--config",
                    str(config),
                    "--session",
                    args.session,
                    *a,
                ],
                text=True,
                capture_output=True,
                timeout=40,
            )
            if p.returncode and a[0] != "a11y":
                raise RuntimeError(p.stderr.strip() or p.stdout[:160])
            return p.stdout.strip()

        def js(code):
            return json.loads(ab("eval", code, "--json"))["data"]["result"]

        if not ab("get", "url").startswith(base + "/app/"):
            raise ValueError(
                "sign the dedicated session into the local e2e fixture first"
            )
        ids = js(
            """(async()=>{const h={'X-WrongEndpoint-Workspace':localStorage.getItem('we.workspace')};const o={};for(const k of ['endpoints','events','destinations','deliveries','mocks','test-cases']){const r=await fetch('/api/v1/'+k,{headers:h});if(!r.ok)throw Error(k);const items=(await r.json()).items;o[k]=items.map(x=>x.id);if(k==='events'){o.endpointEvent=items.find(x=>x.endpoint_id)?.id;o.mockEvent=items.find(x=>x.mock_id)?.id}}return o})()"""
        )
        ep, mock, dest, delivery, tc = [
            ids[k][0]
            for k in ("endpoints", "mocks", "destinations", "deliveries", "test-cases")
        ]

        def api(method, path, body=None):
            return js(
                """(async()=>{const r=await fetch('/api/v1/'+%s,{method:%s,headers:{'Content-Type':'application/json','X-WrongEndpoint-Workspace':localStorage.getItem('we.workspace')},body:%s});if(!r.ok)throw Error('fixture request '+r.status);return r.status===204?true:await r.json()})()"""
                % (
                    json.dumps(path),
                    json.dumps(method),
                    "undefined"
                    if body is None
                    else "JSON.stringify(" + json.dumps(body) + ")",
                )
            )

        ev = ids["endpointEvent"]
        paths = [
            ("inbox", "/app/inbox", ["New endpoint", "Search ⌘K|Search and commands"]),
            (
                "inspector",
                "/app/events/" + ev,
                [
                    "Replay",
                    "More actions > Compare with…",
                    "More actions > Delete event",
                ],
            ),
            ("inbox-inspector", "/app/inbox/" + ep + "/" + ev, []),
            (
                "mock-inspector",
                "/app/mocks/" + mock + "/requests/" + ids["mockEvent"],
                [],
            ),
            (
                "compare",
                "/app/compare/" + ev + "/" + next(i for i in ids["events"] if i != ev),
                [],
            ),
            ("deliveries", "/app/deliveries", []),
            ("delivery", "/app/deliveries/" + delivery, []),
            ("destinations", "/app/destinations", ["New destination"]),
            ("destination", "/app/destinations/" + dest, ["Edit", "Archive", "Delete"]),
            ("routes", "/app/routes", ["Edit route .+", "Delete route .+"]),
            ("replays", "/app/replays", []),
            ("mocks", "/app/mocks", ["New mock"]),
            ("test-case", "/app/tests/cases/" + tc, ["Edit", "Delete test case"]),
            ("operations", "/app/operations", []),
            ("api", "/app/api", []),
        ]
        if args.exercise_stale_dialog:
            me = api("GET", "auth/me")
            if me["user"]["email"] != "owner@example.com" or not any(
                w["name"] == "Acme"
                and w["id"] == js("localStorage.getItem('we.workspace')")
                for w in me["workspaces"]
            ):
                raise ValueError("not the expected synthetic owner and workspace")
            disposable = api(
                "POST",
                "destinations",
                {"name": "A11y conflict fixture", "url": "http://127.0.0.1:1/not-sent"},
            )["id"]
            if not re.fullmatch("[0-9a-f-]{36}", disposable):
                raise ValueError("unexpected fixture id")
            cleanup.callback(api, "DELETE", "destinations/" + disposable)
            paths.append(
                ("stale-destination", "/app/destinations/" + disposable, ["Edit"])
            )
        paths += [
            (
                "endpoint-" + tab,
                "/app/inbox/" + ep + "/settings?tab=" + tab,
                ["New route"]
                if tab == "routes"
                else ["Replace URL", "Delete endpoint"]
                if tab == "general"
                else ["Remove secret"]
                if tab == "verification"
                else [],
            )
            for tab in [
                "general",
                "routes",
                "verification",
                "response",
                "validation",
                "limits",
            ]
        ]
        paths += [
            (
                "mock-" + tab,
                "/app/mocks/" + mock + "/" + tab,
                ["New rule", "Import OpenAPI", "Edit rule .+", "Delete rule .+"]
                if tab == "rules"
                else ["Delete mock", "Clear request history"]
                if tab == "settings"
                else [],
            )
            for tab in ["rules", "requests", "verify", "settings"]
        ]
        paths += [
            ("tests-" + tab, "/app/tests/" + tab, ["New"] if tab == "cases" else [])
            for tab in ["cases", "send", "runs", "tools"]
        ]
        paths += [
            (
                "settings-" + tab,
                "/app/settings/" + tab,
                ["New token", "Rotate ci", "Revoke ci"]
                if tab == "tokens"
                else ["Delete this workspace"]
                if tab == "workspace"
                else ["Delete project Walkthrough project"]
                if tab == "projects"
                else ["Leave"]
                if tab == "members"
                else [],
            )
            for tab in [
                "workspace",
                "members",
                "tokens",
                "projects",
                "audit",
                "account",
            ]
        ]
        result = []
        args.out.parent.mkdir(parents=True, exist_ok=True)
        for width in (1440, 390):
            ab("set", "viewport", str(width), "900" if width == 1440 else "800")
            for theme in ("light", "dark"):
                js(f"localStorage.setItem('we.theme','{theme}'); true")
                for page, path, dialogs in paths:

                    def capture(label):
                        tree = json.loads(ab("snapshot", "--json"))["data"]
                        audit = json.loads(ab("a11y", "--json"))["data"]
                        row = {
                            "width": width,
                            "theme": theme,
                            "page": page,
                            "state": label,
                            "snapshot_sha256": hashlib.sha256(
                                tree["snapshot"].encode()
                            ).hexdigest(),
                            "headings": [
                                int(n)
                                for n in re.findall(
                                    r"heading .*?\[level=(\d+)", tree["snapshot"]
                                )
                            ],
                            "unnamed_controls": [
                                i["role"]
                                for i in tree["refs"].values()
                                if i["role"]
                                in (
                                    "button",
                                    "link",
                                    "textbox",
                                    "checkbox",
                                    "combobox",
                                    "tab",
                                    "switch",
                                )
                                and not i.get("name")
                            ],
                            "violations": {
                                v["id"]: [n["target"] for n in v["nodes"]]
                                for v in audit["violations"]
                            },
                        }
                        result.append(row)
                        return tree, row

                    try:
                        ab("open", base + path)
                        ab(
                            "wait",
                            "--fn",
                            f"document.documentElement.dataset.theme==='{theme}' && !!document.querySelector('main') && !!document.querySelector('main h1, main h2, main [role=tablist]') && !document.querySelector('main [aria-busy=true]')",
                        )
                        tree, _ = capture("page")
                        if page in ("inspector", "mock-inspector"):
                            pane = "Event details"
                            for tab in (
                                "Headers",
                                "Query",
                                "Verification",
                                "Deliveries",
                                "Timeline",
                                "Payload",
                            ):
                                if page == "mock-inspector" and tab in (
                                    "Verification",
                                    "Deliveries",
                                ):
                                    continue
                                scope = json.loads(
                                    ab(
                                        "snapshot",
                                        "-s",
                                        f'[role="tablist"][aria-label="{pane}"]',
                                        "--json",
                                    )
                                )["data"]
                                ref = next(
                                    r
                                    for r, i in scope["refs"].items()
                                    if i["role"] == "tab" and i["name"].startswith(tab)
                                )
                                ab("click", "@" + ref)
                                tree, _ = capture("tab: " + tab)
                        for name in dialogs + (
                            ["Open navigation"]
                            if width == 390 and page == "inbox"
                            else []
                        ):
                            opener, _, menuitem = name.partition(" > ")
                            ref = next(
                                (
                                    r
                                    for r, i in tree["refs"].items()
                                    if i["role"] == "button"
                                    and re.fullmatch(opener, i.get("name", ""))
                                ),
                                None,
                            )
                            if not ref:
                                result.append(
                                    {
                                        "width": width,
                                        "theme": theme,
                                        "page": page,
                                        "state": name,
                                        "unreached": "no opener in snapshot",
                                    }
                                )
                                continue
                            ab("focus", "@" + ref)
                            js("window.__weWalkOpener=document.activeElement;true")
                            ab("click", "@" + ref)
                            if menuitem:
                                ab(
                                    "find",
                                    "role",
                                    "menuitem",
                                    "click",
                                    "--name",
                                    menuitem,
                                )
                            ab("wait", "dialog[open]")
                            _, row = capture(name)
                            row["focus_inside"] = js(
                                'document.querySelector("dialog[open]").contains(document.activeElement)'
                            )
                            if page == "stale-destination":
                                api(
                                    "PATCH",
                                    "destinations/" + disposable,
                                    {"description": f"{width}-{theme}"},
                                )
                                ab(
                                    "find",
                                    "role",
                                    "button",
                                    "click",
                                    "--name",
                                    "Save",
                                    "--exact",
                                )
                                ab(
                                    "wait",
                                    "--fn",
                                    'document.querySelectorAll("dialog[open]").length===2',
                                )
                                _, inner = capture("Changed by someone else")
                                inner["focus_inside"] = js(
                                    'Array.from(document.querySelectorAll("dialog[open]")).at(-1).contains(document.activeElement)'
                                )
                                ab("press", "Escape")
                                ab(
                                    "wait",
                                    "--fn",
                                    'document.querySelectorAll("dialog[open]").length===1',
                                )
                                inner["focus_returned"] = js(
                                    'document.activeElement?.textContent.trim()==="Save"'
                                )
                            ab("press", "Escape")
                            ab(
                                "wait",
                                "--fn",
                                '!document.querySelector("dialog[open]")',
                            )
                            row["focus_returned"] = js(
                                "document.activeElement===window.__weWalkOpener"
                            )
                            tree = json.loads(ab("snapshot", "--json"))["data"]
                    except (
                        ValueError,
                        KeyError,
                        StopIteration,
                        RuntimeError,
                        subprocess.TimeoutExpired,
                    ) as e:
                        result.append(
                            {
                                "width": width,
                                "theme": theme,
                                "page": page,
                                "error": str(e)[:200],
                            }
                        )
                    args.out.write_text(json.dumps(result, indent=2) + "\n")
        failures = [
            r
            for r in result
            if "error" in r
            or "unreached" in r
            or r.get("violations")
            or r.get("unnamed_controls")
            or r.get("focus_inside") is False
            or r.get("focus_returned") is False
        ]
        print(
            f"{len(result)} state records in {args.out}; {len(failures)} failing states"
        )
        if failures:
            raise SystemExit(1)


if __name__ == "__main__":
    main()
