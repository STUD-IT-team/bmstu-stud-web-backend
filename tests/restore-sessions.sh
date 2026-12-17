#!/bin/sh
# Run only inside an ephemeral, offline PostgreSQL 18 container (see docs/testing.md).
set -eu
[ -f /.dockerenv ] && [ -f /tests/restore-sessions.sh ] || exit 2
umask 077
export PGDATA=/tmp/isolated-test-cluster
export POSTGRES_PASSWORD
POSTGRES_PASSWORD=$(openssl rand -hex 24)
mkdir -m 700 /run/secrets
openssl rand -hex 24 > /run/secrets/db-owner-password
docker-entrypoint.sh postgres -c listen_addresses=127.0.0.1 >/dev/null &
pid=$!
trap 'kill -TERM "$pid" 2>/dev/null || true' EXIT
attempts=60
until pg_isready -h 127.0.0.1 -U postgres >/dev/null 2>&1; do
  attempts=$((attempts-1))
  [ "$attempts" -gt 0 ] || exit 1
  sleep 1
done
# Socket access stays inside the disposable container.
export DB_OWNER=fixture
psql -qX -v ON_ERROR_STOP=1 -U postgres <<'SQL'
CREATE ROLE fixture LOGIN;
CREATE DATABASE snapshot OWNER fixture;
CREATE DATABASE recovered OWNER fixture;
SQL
for migration in /migrations/00[1-8]_*.sql; do
  sed '/-- +goose Down/,$d' "$migration" | psql -qX -U fixture -d snapshot -v ON_ERROR_STOP=1
done
psql -qX -v ON_ERROR_STOP=1 -U fixture -d snapshot <<'SQL'
INSERT INTO mediafile (name,key) VALUES ('test','fixture');
INSERT INTO member (login,hash_password,media_id,is_admin) VALUES ('admin',decode(repeat('00',60),'hex'),1,true);
INSERT INTO app_session (digest,member_id,expires_at) VALUES (decode(repeat('aa',32),'hex'),1,now()+interval '1 day');
SQL
PGDATABASE=snapshot sh /ops/db-tools dump >/tmp/offline.dump
psql -qX -U fixture -d snapshot -c 'DELETE FROM app_session' -v ON_ERROR_STOP=1
PGDATABASE=recovered sh /ops/db-tools restore-empty </tmp/offline.dump
[ "$(psql -XAt -U fixture -d recovered -c 'SELECT count(*) FROM member WHERE is_admin')" = 1 ]
[ "$(psql -XAt -U fixture -d recovered -c 'SELECT count(*) FROM app_session')" = 0 ]
if PGDATABASE=recovered sh /ops/db-tools restore-empty </tmp/offline.dump; then
  echo 'Restore unexpectedly accepted a populated database' >&2
  exit 1
fi
echo 'Restore preserved the administrator, revoked the restored token and refused a populated database'
