"""Exercise an isolated PostgreSQL primary and standby with one running API process."""

import argparse
import base64
import http.cookiejar
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
import uuid

ROOT = Path(__file__).resolve().parents[1]


def wait(reason, check, timeout=45):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if check():
            return
        time.sleep(0.2)
    raise TimeoutError(reason)


def run(mode, binary, out):
    project = "wrongendpoint-failover-" + secrets.token_hex(10)
    password = secrets.token_hex(24)
    env = {**os.environ, "WE_REPLICA_PASSWORD": password}
    compose = [
        "docker",
        "compose",
        "-p",
        project,
        "-f",
        str(ROOT / "deploy/compose.replica.yml"),
    ]

    def cmd(*args):
        return subprocess.check_output(args, env=env, text=True, timeout=90).strip()

    def owns(cid, service):
        labels = json.loads(
            cmd("docker", "inspect", "--format", "{{json .Config.Labels}}", cid)
        )
        name = cmd("docker", "inspect", "--format", "{{.Name}}", cid)
        return (
            name == f"/{project}-{service}-1"
            and labels.get("com.docker.compose.project") == project
            and labels.get("com.docker.compose.service") == service
        )

    if cmd(*compose, "ps", "-aq") or cmd(
        "docker", "network", "ls", "--filter", f"name=^{project}_default$", "-q"
    ):
        raise RuntimeError("generated project name already in use")
    proc = None
    ids = {}
    network = None
    opener = urllib.request.build_opener(
        urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()),
        urllib.request.ProxyHandler({}),
    )
    ws = ""

    def request(url, data=None):
        headers = {"Content-Type": "application/json", "X-WrongEndpoint-Workspace": ws}
        req = urllib.request.Request(
            url,
            headers=headers,
            data=json.dumps(data).encode() if data is not None else None,
        )
        with opener.open(req, timeout=5) as response:
            return response.headers, response.read()

    def sql(service, query):
        return cmd(
            "docker",
            "exec",
            ids[service],
            "psql",
            "-XqAt",
            "-v",
            "ON_ERROR_STOP=1",
            "-U",
            "wrongendpoint",
            "-d",
            "wrongendpoint",
            "-c",
            query,
        )

    try:
        cmd(*compose, "create")
        for service in ["primary", "replica"]:
            cid = cmd(*compose, "ps", "-aq", service)
            if not owns(cid, service):
                raise RuntimeError("refusing a container not created for this run")
            ids[service] = cid
        network = cmd(
            "docker", "network", "inspect", "--format", "{{.Id}}", project + "_default"
        )
        cmd(*compose, "start")
        wait(
            "replica did not stream",
            lambda: sql(
                "primary",
                "select count(*) from pg_stat_replication where state='streaming' and application_name='we_replica'",
            )
            == "1",
        )

        def standby_accepts_connections():
            check = subprocess.run(
                [
                    "docker",
                    "exec",
                    ids["replica"],
                    "pg_isready",
                    "-q",
                    "-U",
                    "wrongendpoint",
                    "-d",
                    "wrongendpoint",
                ],
                env=env,
                timeout=5,
            )
            if check.returncode in (1, 2):
                return False
            check.check_returncode()
            return True

        wait("standby did not accept read connections", standby_accepts_connections)
        if mode == "sync":
            sql(
                "primary",
                "alter system set synchronous_standby_names='FIRST 1 (we_replica)'",
            )
            sql("primary", "select pg_reload_conf()")
            wait(
                "standby not synchronous",
                lambda: sql(
                    "primary",
                    "select count(*) from pg_stat_replication where sync_state='sync'",
                )
                == "1",
            )
        ports = [
            cmd(*compose, "port", service, "5432").rsplit(":", 1)[1] for service in ids
        ]
        dsn = f"host=127.0.0.1,127.0.0.1 port={','.join(ports)} user=wrongendpoint dbname=wrongendpoint password={password} sslmode=disable target_session_attrs=read-write connect_timeout=2"
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            addr = "127.0.0.1:" + str(sock.getsockname()[1])
        base = "http://" + addr
        setup = secrets.token_urlsafe(18)
        server_env = {
            **os.environ,
            "WE_DATABASE_URL": dsn,
            "WE_LISTEN_ADDR": addr,
            "WE_BASE_URL": base,
            "WE_ROLE": "api",
            "WE_SECRET_KEY": base64.b64encode(secrets.token_bytes(32)).decode(),
            "WE_SETUP_TOKEN": setup,
            "WE_LOG_LEVEL": "warn",
        }
        with tempfile.TemporaryFile() as log:
            proc = subprocess.Popen(
                [str(binary.resolve()), "serve"], env=server_env, stdout=log, stderr=log
            )

            def ready():
                if proc.poll() is not None:
                    raise RuntimeError("server exited")
                try:
                    request(base + "/readyz")
                    return True
                except (OSError, urllib.error.URLError):
                    return False

            wait("server failed to start", ready)
            me = json.loads(
                request(
                    base + "/api/v1/auth/setup",
                    {
                        "setup_token": setup,
                        "name": "Failover",
                        "email": "failover@example.test",
                        "password": secrets.token_urlsafe(24),
                    },
                )[1]
            )
            ws = me["workspaces"][0]["id"]
            ep = json.loads(
                request(base + "/api/v1/endpoints", {"name": "failover"})[1]
            )
            acked = {}

            def send(n):
                headers, _ = request(ep["url"], {"n": n})
                acked[n] = str(uuid.UUID(headers["X-Wrongendpoint-Event-Id"]))

            for n in range(16):
                send(n)
            lsn = sql("primary", "select pg_current_wal_flush_lsn()")
            wait(
                "baseline WAL not replayed",
                lambda: sql(
                    "replica", f"select pg_last_wal_replay_lsn() >= '{lsn}'::pg_lsn"
                )
                == "t",
            )
            if mode == "async":
                sql(
                    "replica",
                    "alter system set primary_conninfo='host=127.0.0.1 port=1 connect_timeout=1'",
                )
                sql("replica", "select pg_reload_conf()")
                wait(
                    "receiver still connected",
                    lambda: sql("primary", "select count(*) from pg_stat_replication")
                    == "0",
                )
            for n in range(16, 48):
                send(n)
            if not owns(ids["primary"], "primary"):
                raise RuntimeError("refusing to kill an unowned primary")
            start = time.monotonic()
            cmd("docker", "kill", ids["primary"])
            sql("replica", "select pg_promote(true, 30)")
            wait("API did not reconnect after promotion", ready)
            send(48)
            recovery = time.monotonic() - start
            rows = sql(
                "replica",
                "select id,convert_from(body,'UTF8')::jsonb->>'n' from events order by id",
            )
            actual = [
                (int(n), i) for i, n in (row.split("|") for row in rows.splitlines())
            ]
            lost = [n for n, i in acked.items() if (n, i) not in actual]
            if (
                len(actual) != len(set(actual))
                or any(acked.get(n) != i for n, i in actual)
                or 48 in lost
                or any(n < 16 for n in lost)
            ):
                raise RuntimeError(
                    "recovery probe, row identity, uniqueness or replayed baseline failed"
                )
            result = {
                "mode": mode,
                "date_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                "postgres": sql("replica", "show server_version"),
                "acknowledged_before_kill": 48,
                "stored_before_kill_after_promotion": len(actual) - 1,
                "acknowledged_lost": len(lost),
                "disconnected_async_burst": 32 if mode == "async" else 0,
                "i1_holds": not lost,
                "new_acknowledgement_stored": True,
                "seconds_to_new_write": round(recovery, 3),
                "api_process_starts": 1,
            }
            out.mkdir(parents=True, exist_ok=True)
            (out / f"failover-{mode}.json").write_text(
                json.dumps(result, indent=2) + "\n"
            )
            print(json.dumps(result))
            if mode == "sync" and lost:
                raise RuntimeError("I1 failed with synchronous replication")
    finally:
        if proc is not None and proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
        for service in ["replica", "primary"]:
            cid = ids.get(service)
            if cid and owns(cid, service):
                cmd("docker", "rm", "-fv", cid)
        if (
            network
            and cmd("docker", "network", "inspect", "--format", "{{.Name}}", network)
            == project + "_default"
        ):
            cmd("docker", "network", "rm", network)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=["sync", "async"])
    parser.add_argument("binary", type=Path)
    parser.add_argument("out", type=Path)
    args = parser.parse_args()
    run(args.mode, args.binary, args.out)
