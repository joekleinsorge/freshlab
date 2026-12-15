#!/usr/bin/env sh
set -eu
export PGDATA=/restore/pgdata
export PGHOST=/tmp
export PGUSER=immich
export PGDATABASE=immich
[ ! -L "$PGDATA" ] || { echo 'Expected a real data directory on the clone.' >&2; exit 1; }
[ "$(cat "$PGDATA/PG_VERSION")" = 18 ] || { echo 'Expected a restored PostgreSQL 18 database.' >&2; exit 1; }
# Match the live StatefulSet. CSI fsGroup can leave a group-writable directory,
# which PostgreSQL refuses to start from. Never change the source PVC.
chmod 0700 "$PGDATA"
# The restored PID belongs to the source instance. Only this clone is mounted.
rm -f "$PGDATA/postmaster.pid"
printf 'local all all trust\n' > /tmp/drill-pg_hba.conf
postgres -D "$PGDATA" -c listen_addresses='' -c unix_socket_directories=/tmp \
  -c hba_file=/tmp/drill-pg_hba.conf -c shared_preload_libraries=vchord.so \
  -c shared_buffers=128MB -c max_connections=10 &
postgres_pid=$!
trap 'kill -TERM "$postgres_pid" 2>/dev/null || true; wait "$postgres_pid" || true' EXIT
ready=false
for _ in $(seq 1 240); do
  kill -0 "$postgres_pid" || exit 1
  if pg_isready -q; then ready=true; break; fi
  sleep 1
done
[ "$ready" = true ] || { echo 'Restored PostgreSQL did not become ready.' >&2; exit 1; }
psql -X -v ON_ERROR_STOP=1 <<'SQL'
DO $$
BEGIN
  IF coalesce(to_regclass('public.asset'), to_regclass('public.assets')) IS NULL
     OR coalesce(to_regclass('public."user"'), to_regclass('public.users')) IS NULL THEN
    RAISE EXCEPTION 'Restored database is missing Immich application tables';
  END IF;
END $$;
SQL
# Read every table and large object after crash recovery. No dump leaves this Job.
# Stream to stdout. An explicit output filename makes pg_dump fsync the
# target, which fails with EINVAL on /dev/null even after a successful read.
pg_dump --format=custom >/dev/null
echo 'Immich: isolated PostgreSQL startup, application schema, and full logical dump passed.'
