#!/usr/bin/env bash
# Run only on the dedicated, newly provisioned CI allocation.
set -euo pipefail
: "${WE_FIXTURE_CONTAINER_ID:?}"
guard=(go run ./internal/testutil/fixture/cmd/fixture-check container)
"${guard[@]}"
admin=(docker exec "$WE_FIXTURE_CONTAINER_ID" psql -XqAtw -v ON_ERROR_STOP=1 -U wrongendpoint -d postgres)
"${admin[@]}" -c 'CREATE TABLE public.unrelated_fixture_guard_work (id integer)'
cleanup() { "${admin[@]}" -c 'DROP TABLE public.unrelated_fixture_guard_work'; }
trap cleanup EXIT
before=$("${admin[@]}" -c "SELECT pg_postmaster_start_time(),md5(pg_read_file('postgresql.auto.conf'))")
refused() {
  local output
  if output=$("$@" 2>&1); then
    echo 'Cluster fault accepted an unrelated table' >&2
    return 1
  fi
  [[ "$output" == *'fixture container must serve a dedicated database cluster'* ]]
}
refused go run ./bench/cmd/chaos
# The primary must reject the operation before even looking for a standby.
WE_FIXTURE_REPLICA_CONTAINER_ID=unreached WE_FIXTURE_REPLICA_URL="$WE_TEST_DATABASE_URL" \
  refused python3 bench/failover.py sync bin/wrongendpoint-server "$WE_FIXTURE_OUTPUT_DIR"
after=$("${admin[@]}" -c "SELECT pg_postmaster_start_time(),md5(pg_read_file('postgresql.auto.conf'))")
[[ "$before" == "$after" ]]
