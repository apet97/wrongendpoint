"""Measure the real slot-count query against expired history in temporary PostgreSQL tables."""

import argparse
import json
import os
import re
import subprocess
from pathlib import Path

from fixture_pg import check_fixture, psql_env

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--plan", action="store_true", help="include the executed slot-count plan and buffers")
args = parser.parse_args()

root = Path(__file__).resolve().parents[1]
code = (root / "internal/store/deliveries.go").read_text()
query = (
    re.search(
        r"var inFlight int\s+if err := tx.QueryRow\(ctx, `([^`]+)`, destinationID\)\.Scan\(&inFlight\)",
        code,
    )
    .group(1)
    .replace("$1", "'00000000-0000-0000-0000-000000000001'")
)
indexes = "".join(
    p.read_text()
    for p in sorted((root / "internal/db/migrations").glob("*_claim_expiry_index.sql"))
)
sql = (
    """
BEGIN;
CREATE TEMP TABLE deliveries(id uuid primary key,destination_id uuid not null, status text,lease_expires_at timestamptz);
SET LOCAL search_path TO pg_temp;
CREATE TEMP TABLE delivery_attempts(delivery_id uuid,attempt int,status text,lease_expires_at timestamptz,primary key(delivery_id,attempt));
CREATE INDEX deliveries_running_idx ON deliveries(destination_id,lease_expires_at) WHERE status='running';
CREATE INDEX delivery_attempts_inflight_idx ON delivery_attempts(delivery_id,lease_expires_at) WHERE status IN ('running','lost');
INSERT INTO deliveries SELECT md5(i::text)::uuid, CASE WHEN i % 2=0 THEN '00000000-0000-0000-0000-000000000001' ELSE '00000000-0000-0000-0000-000000000002' END::uuid, CASE WHEN i<=4 THEN 'running' ELSE 'pending' END, CASE WHEN i<=4 THEN now()+interval '1 hour' END FROM generate_series(1,50000)i;
INSERT INTO delivery_attempts SELECT id,1,'lost',now()-interval '1 hour' FROM deliveries;
INSERT INTO delivery_attempts SELECT id,2,'running',CASE WHEN id=md5('2')::uuid THEN NULL ELSE lease_expires_at END FROM deliveries WHERE status='running';
INSERT INTO delivery_attempts SELECT md5('10')::uuid,2,'lost',now()+interval '1 minute';
INSERT INTO delivery_attempts SELECT md5('12')::uuid,2,'succeeded',now()+interval '1 minute';
"""
    + indexes
    + "\nANALYZE deliveries; ANALYZE delivery_attempts;\n"
    + query
    + ";\nEXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "
    + query
    + ";\nROLLBACK;"
)
database = check_fixture("database", os.environ["WE_TEST_DATABASE_URL"])
# Keep database credentials out of subprocess arguments and exceptions.
p = subprocess.run(
    ["psql", "-XqAtw", "-v", "ON_ERROR_STOP=1"],
    env=psql_env(database),
    input=sql,
    text=True,
    capture_output=True,
    check=True,
)
count, raw = p.stdout.strip().split("\n", 1)
plan = json.loads(raw)[0]
node = plan["Plan"]
buffers = sum(
    node[k]
    for k in (
        "Local Hit Blocks",
        "Local Read Blocks",
        "Shared Hit Blocks",
        "Shared Read Blocks",
    )
)
print(
    json.dumps(
        {
            "active": int(count),
            "expired": 50000,
            "buffer_visits": buffers,
            "execution_ms": plan["Execution Time"],
            **({"plan": plan} if args.plan else {}),
        }
    )
)
if int(count) != 3 or buffers > 100:
    raise SystemExit("expected three occupied slots with at most 100 buffer visits")
