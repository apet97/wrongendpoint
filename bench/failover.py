"""Exercise an isolated PostgreSQL primary and standby with one running API process."""

import argparse
import base64
import http.cookiejar
import json
import os
import secrets
import socket
import subprocess
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path
from urllib.parse import unquote, urlsplit

from fixture_pg import psql_env

ROOT = Path(__file__).resolve().parents[1]


def wait(reason, check, timeout=45):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if check():
            return
        time.sleep(0.2)
    raise TimeoutError(reason)


def run(mode, binary, out):
    # The caller owns both servers and their lifecycle after promotion.
    urls = {
        "primary": os.environ["WE_TEST_DATABASE_URL"],
        "replica": os.environ["WE_FIXTURE_REPLICA_URL"],
    }
    ids = {
        "primary": os.environ["WE_FIXTURE_CONTAINER_ID"],
        "replica": os.environ["WE_FIXTURE_REPLICA_CONTAINER_ID"],
    }
    if ids["primary"] == ids["replica"] or out != Path(
        os.environ["WE_FIXTURE_OUTPUT_DIR"]
    ):
        raise ValueError("distinct containers and allocated output directory required")

    def guard(mode, service="primary"):
        subprocess.run(
            ["go", "run", "./internal/testutil/fixture/cmd/fixture-check", mode],
            cwd=ROOT,
            check=True,
            env={
                **os.environ,
                "WE_TEST_DATABASE_URL": urls[service],
                "WE_FIXTURE_CONTAINER_ID": ids[service],
            },
        )

    guard("output")
    for service in ids:
        guard("container", service)
        guard("fresh", service)
    primary, replica = (urlsplit(urls[key]) for key in ids)
    if (
        primary.port == replica.port
        or primary.username != replica.username
        or primary.password != replica.password
    ):
        raise ValueError(
            "expected distinct primary and standby with matching credentials"
        )
    port = int(os.environ["WE_FIXTURE_API_PORT"])
    if not 1 <= port <= 65535:
        raise ValueError("invalid allocated API port")
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", port))
    addr = f"127.0.0.1:{port}"
    base = "http://" + addr
    proc = None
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
        return subprocess.check_output(
            ["psql", "-XqAtw", "-v", "ON_ERROR_STOP=1", "-c", query],
            env=psql_env(urls[service]),
            text=True,
            timeout=45,
            stderr=subprocess.DEVNULL,
        ).strip()

    try:
        if (
            sql("primary", "select pg_is_in_recovery()") != "f"
            or sql("replica", "select pg_is_in_recovery()") != "t"
            or sql("primary", "select system_identifier from pg_control_system()")
            != sql("replica", "select system_identifier from pg_control_system()")
        ):
            raise RuntimeError("expected the allocated primary and its standby")
        wait(
            "replica did not stream",
            lambda: sql(
                "primary",
                "select count(*) from pg_stat_replication where state='streaming' and application_name='we_replica'",
            )
            == "1",
        )

        if mode == "sync":
            guard("container", "primary")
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

        def quote(value):
            return (
                "'"
                + unquote(value or "").replace("\\", "\\\\").replace("'", "\\'")
                + "'"
            )

        dsn = (
            f"host=127.0.0.1,127.0.0.1 port={primary.port},{replica.port} "
            f"user={quote(primary.username)} password={quote(primary.password)} "
            f"dbname={quote(primary.path[1:])} sslmode=disable target_session_attrs=read-write connect_timeout=2"
        )
        setup = secrets.token_urlsafe(18)
        server_env = {
            **os.environ,
            "WE_DATABASE_URL": dsn,
            "WE_LISTEN_ADDR": addr,
            "WE_BASE_URL": base,
            "WE_INGEST_BASE_URL": base,
            "WE_ROLE": "api",
            "WE_SECRET_KEY": base64.b64encode(secrets.token_bytes(32)).decode(),
            "WE_SETUP_TOKEN": setup,
            "WE_LOG_LEVEL": "warn",
        }
        proc = subprocess.Popen(
            [str(binary.resolve()), "serve"],
            env=server_env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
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
        ep = json.loads(request(base + "/api/v1/endpoints", {"name": "failover"})[1])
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
            guard("container", "replica")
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
        for service in ids:
            guard("container", service)
        start = time.monotonic()
        subprocess.run(
            ["docker", "kill", ids["primary"]], check=True, stdout=subprocess.DEVNULL
        )
        sql("replica", "select pg_promote(true, 30)")
        wait("API did not reconnect after promotion", ready)
        send(48)
        recovery = time.monotonic() - start
        rows = sql(
            "replica",
            "select id,convert_from(body,'UTF8')::jsonb->>'n' from events order by id",
        )
        actual = [(int(n), i) for i, n in (row.split("|") for row in rows.splitlines())]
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
        guard("output")
        with (out / f"failover-{mode}.json").open("x") as report:
            json.dump(result, report, indent=2)
            report.write("\n")
        print("Failover measurements written.")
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


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=["sync", "async"])
    parser.add_argument("binary", type=Path)
    parser.add_argument("out", type=Path)
    args = parser.parse_args()
    run(args.mode, args.binary, args.out)
