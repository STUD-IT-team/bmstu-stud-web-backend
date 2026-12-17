#!/bin/sh
# Two disposable TLS S3 endpoints, no host ports or real credentials.
set -eu
cd "$(dirname "$0")"
image="stud-rewrite-transfer:local"
docker build -q -t "$image" .
random_hex() { docker run --rm --network none --entrypoint openssl "$image" rand -hex "$1"; }
tag="stud-objects-$(random_hex 5)"
src="$tag-source"
dst="$tag-target"
client="$tag-client"
key=$(random_hex 10)
secret=$(random_hex 24)
cleanup() {
  if [ "$?" -ne 0 ]; then
    for name in "$src" "$dst"; do
      docker logs --tail 60 "$name" 2>&1 | grep -Ei 'error|fail|warning|volume.*unavail' | tail -8 || true
    done
  fi
  docker rm -fv "$client" "$src" "$dst" >/dev/null 2>&1 || true
  docker network rm "$tag" >/dev/null 2>&1 || true
}
docker network create --internal "$tag" >/dev/null
trap cleanup EXIT
trap 'exit 1' INT TERM
docker run -d --name "$client" --network "$tag" --entrypoint sleep "$image" infinity >/dev/null
docker exec "$client" mkdir -m 700 /tmp/certs
docker exec "$client" openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=source' \
  -addext 'subjectAltName=DNS:source,DNS:target' -keyout /tmp/certs/private.key -out /tmp/certs/public.crt 2>/dev/null
printf '{"identities":[{"name":"test","credentials":[{"accessKey":"%s","secretKey":"%s"}],"actions":["Admin","Read","Write","List"]}]}' \
  "$key" "$secret" | docker exec -i "$client" sh -c 'umask 077; cat >/tmp/certs/s3.json'
start_s3() {
  docker create --name "$tag-$1" --network "$tag" --network-alias "$1" \
    --entrypoint weed chrislusf/seaweedfs:4.57 server -ip="$1" -ip.bind=0.0.0.0 \
    -dir=/tmp -volume.max=16 -master.volumeSizeLimitMB=128 -s3 -s3.port=0 -s3.port.https="$2" \
    -s3.cert.file=/certs/public.crt -s3.key.file=/certs/private.key -s3.config=/certs/s3.json >/dev/null
}
if [ -n "${MINIO_TEST_IMAGE:-}" ]; then
  docker create --name "$src" --network "$tag" --network-alias source \
    -e MINIO_ROOT_USER="$key" -e MINIO_ROOT_PASSWORD="$secret" \
    "$MINIO_TEST_IMAGE" server --certs-dir /certs /data >/dev/null
else
  start_s3 source 9000
fi
start_s3 target 8333
for server in "$src" "$dst"; do
  docker cp "$client:/tmp/certs" - | docker cp - "$server:/"
  docker start "$server" >/dev/null
done
docker exec "$client" cp /tmp/certs/public.crt /tmp/root.crt
printf '%s' "$key" | docker exec -i "$client" sh -c 'umask 077; cat >/tmp/key'
printf '%s' "$secret" | docker exec -i "$client" sh -c 'umask 077; cat >/tmp/secret'
docker exec -i "$client" python - <<'PY'
import os
from pathlib import Path
import time
import objects

for side, host in [("SOURCE", "source:9000"), ("TARGET", "target:8333")]:
    for k, v in dict(URL="https://"+host, CA="/tmp/root.crt", REGION="us-east-1",
                     ACCESS_KEY_FILE="/tmp/key", SECRET_KEY_FILE="/tmp/secret").items():
        os.environ[side+"_S3_"+k] = v
src, dst = objects.client("SOURCE"), objects.client("TARGET")
buckets = {"images", "videos", "documents"}
for api in (src, dst):
    for attempt in range(10):
        try:
            api.list_buckets()
            break
        except Exception:
            if attempt == 9:
                raise
            time.sleep(1)
    for bucket in sorted(buckets):
        api.create_bucket(Bucket=bucket)
time.sleep(4)
rows = []
for i,(bucket,key) in enumerate([("images","файлы/$2a$10$ raw +?#%.png"), ("images","unused"),
                                 ("documents","a b.pdf"), ("videos","v.mp4"), ("videos","old.mp4")]):
    rows.append(dict(id=i, origin=bucket, bucket=bucket, key=key))
    src.put_object(Bucket=bucket, Key=key, ContentType="application/octet-stream",
                   Metadata={"fixture":"ok"}, Body=bytes([i])*1048577)
rows.append(dict(rows[3], id=5))
def run(copy):
    stats = objects.reconcile(rows, buckets, src, dst, Path("/tmp/objects.json"), copy=copy)
    print(stats, flush=True)
    return stats
assert run(False)["missing_target"] == 5
assert run(True)["copied"] == 5
assert objects.passed(run(False))
assert run(True)["copied"] == 0
dst.put_object(Bucket="videos", Key="v.mp4", Body=b"changed")
assert run(True)["mismatches"] == 1
print("S3 transfer, resume and corruption detection passed")
PY
