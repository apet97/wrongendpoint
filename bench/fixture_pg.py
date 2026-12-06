"""libpq environment for a URL already verified by fixture-check."""

import os
from urllib.parse import unquote, urlsplit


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
