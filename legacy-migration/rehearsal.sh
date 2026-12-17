#!/bin/sh
# Disposable isolated PostgreSQL clusters. No host ports, source secrets or external network.
set -eu
cd "$(dirname "$0")"
image="stud-rewrite-transfer:local"
docker build -q -t "$image" .
random_hex() { docker run --rm --network none --entrypoint openssl "$image" rand -hex "$1"; }
tag="stud-transfer-$(random_hex 5)"
src="$tag-source"
dst="$tag-target"
client="$tag-client"
password=$(random_hex 24)
cleanup() {
  docker rm -fv "$client" "$src" "$dst" >/dev/null 2>&1 || true
  docker network rm "$tag" >/dev/null 2>&1 || true
}
docker network create --internal "$tag" >/dev/null
trap cleanup EXIT
trap 'exit 1' INT TERM
for side in source target; do
  server="$tag-$side"
  pg=postgres:17
  if [ "$side" = target ]; then pg=postgres:18.7-bookworm; fi
  docker run -d --name "$server" --network "$tag" --network-alias "$side" \
    -e POSTGRES_PASSWORD="$password" --entrypoint sh "$pg" -ec '
      openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=$1" -addext "subjectAltName=DNS:$1" \
        -keyout /tmp/pg.key -out /tmp/pg.crt 2>/dev/null
      chown postgres /tmp/pg.key
      chmod 600 /tmp/pg.key
      exec docker-entrypoint.sh postgres -c ssl=on -c ssl_cert_file=/tmp/pg.crt -c ssl_key_file=/tmp/pg.key
    ' sh "$side" >/dev/null
  max=60
  until docker exec "$server" pg_isready -h 127.0.0.1 -U postgres >/dev/null 2>&1; do
    max=$((max-1))
    if [ "$max" -eq 0 ]; then echo "database failed to start" >&2; exit 1; fi
    sleep 1
  done
  docker exec -i "$server" psql -Xq -v ON_ERROR_STOP=1 -U postgres <<SQL
CREATE USER fixture PASSWORD '$password';
CREATE DATABASE fixture OWNER fixture;
SQL
done
docker run --rm -i --network none --entrypoint sh -v "$PWD/../migrations:/schema:ro" \
  -v "$PWD/fixture.sql:/fixture.sql:ro" "$image" -eu <<'SQL' | docker exec -i "$src" psql -Xq -v ON_ERROR_STOP=1 -U fixture -d fixture
for file in /schema/00[1-7]_*.sql; do sed '/-- +goose Down/,$d' "$file"; echo; done
cat /fixture.sql
SQL
docker run -d --name "$client" --network "$tag" --entrypoint sleep "$image" infinity >/dev/null
for side in source target; do
  docker exec "$tag-$side" cat /tmp/pg.crt | docker exec -i "$client" sh -c "cat >/tmp/$side.crt"
done
printf '*:5432:fixture:fixture:%s\n' "$password" | docker exec -i "$client" sh -c 'umask 077; cat >/tmp/pass'
docker exec -i "$client" sh -eu <<'TEST'
export SOURCE_PGHOST=source TARGET_PGHOST=target SOURCE_PGPORT=5432 TARGET_PGPORT=5432
export SOURCE_PGUSER=fixture TARGET_PGUSER=fixture SOURCE_PGDATABASE=fixture TARGET_PGDATABASE=fixture
export SOURCE_PGSSLROOTCERT=/tmp/source.crt TARGET_PGSSLROOTCERT=/tmp/target.crt
export SOURCE_PGPASSFILE=/tmp/pass TARGET_PGPASSFILE=/tmp/pass IMAGE_BUCKET=images DOCUMENT_BUCKET=documents VIDEO_BUCKET=videos
export ALLOWED_TARGET=target:5432/fixture
step() { python transfer.py "$@" --work /tmp/run; }
expect_stop() { if step "$@"; then echo "unexpected success" >&2; exit 1; fi; }
step preflight
step manifest
step export-db --dry-run
test ! -e /tmp/run/database.dump
step export-db --frozen
step restore-db --dry-run
expect_stop restore-db --frozen --confirm source:5432/fixture
step restore-db --frozen --confirm "$ALLOWED_TARGET"
expect_stop restore-db --frozen --confirm "$ALLOWED_TARGET"
step verify-db
PGPASSFILE=/tmp/pass PGSSLROOTCERT=/tmp/target.crt PGSSLMODE=verify-full psql -Xq -v ON_ERROR_STOP=1 \
  -h target -U fixture -d fixture -c "UPDATE member SET hash_password='bad' WHERE id=1"
expect_stop verify-db
echo "PostgreSQL recovery and mismatch detection passed"
TEST
