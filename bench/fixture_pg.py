"""Use the same checked connection for pgx, libpq and the failover server."""

import os
import subprocess
from pathlib import Path
from urllib.parse import quote, unquote, urlsplit

ROOT = Path(__file__).resolve().parents[1]


def check_fixture(mode, raw, **environment):
    env = {**os.environ, **environment, "WE_TEST_DATABASE_URL": raw}
    # Have the Go guard compare this consumer's decoded connection to pgx's
    # effective connection. Pass credentials only through the subprocess environment.
    if mode != "output":
        try:
            u = urlsplit(raw)
            user = quote(unquote(u.username or "", errors="strict"), safe="")
            if u.password is not None:
                user += ":" + quote(unquote(u.password, errors="strict"), safe="")
            normalized = f"{u.scheme}://{user}@{u.hostname}:{u.port}{u.path}?{u.query}"
        except (UnicodeError, ValueError):
            raise ValueError("invalid fixture database URL") from None
        env["WE_FIXTURE_CONSUMER_URL"] = normalized
    subprocess.run(
        ["go", "run", "./internal/testutil/fixture/cmd/fixture-check", mode],
        cwd=ROOT,
        env=env,
        check=True,
    )
    return raw if mode == "output" else normalized


def psql_env(raw):
    u = urlsplit(raw)
    return {
        **os.environ,
        "PGHOST": u.hostname,
        "PGPORT": str(u.port),
        "PGDATABASE": u.path[1:],
        "PGUSER": unquote(u.username),
        "PGPASSWORD": unquote(u.password or ""),
        "PGSSLMODE": "disable",
    }
