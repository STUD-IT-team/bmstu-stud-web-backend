"""S3 bootstrap and read-after-write rehearsal. All requests use verified TLS."""
import datetime
import hashlib
import hmac
from http.client import HTTPSConnection
import json
import os
from pathlib import Path
import secrets
import ssl
import sys
import time

from probe import probe

env = os.environ
endpoint = env["S3_ENDPOINT"]
ctx = ssl.create_default_context(cafile="/run/ca/ca-bundle.pem")
identities = json.loads(Path("/run/secrets/s3.json").read_text())["identities"]
buckets = [env[key + "_BUCKET"] for key in ("IMAGE", "VIDEO", "DOCUMENT")]


def mac(key, value):
    return hmac.digest(key, value.encode(), "sha256")


def request(method, uri, data=b"", user="admin", headers=None):
    headers = dict(headers or {})
    if user:
        credentials = next(i["credentials"][0] for i in identities if i["name"] == user)
        date = datetime.datetime.now(datetime.UTC).strftime("%Y%m%dT%H%M%SZ")
        digest = hashlib.sha256(data).hexdigest()
        path, _, query = uri.partition("?")
        signed = "host;x-amz-content-sha256;x-amz-date"
        canonical = "\n".join([method, path, query, f"host:{endpoint}",
                               f"x-amz-content-sha256:{digest}", f"x-amz-date:{date}", "", signed, digest])
        scope = f"{date[:8]}/us-east-1/s3/aws4_request"
        message = "\n".join(["AWS4-HMAC-SHA256", date, scope, hashlib.sha256(canonical.encode()).hexdigest()])
        key = ("AWS4" + credentials["secretKey"]).encode()
        for item in scope.split("/"):
            key = mac(key, item)
        headers.update({"x-amz-date": date, "x-amz-content-sha256": digest,
                        "Authorization": f"AWS4-HMAC-SHA256 Credential={credentials['accessKey']}/{scope}, "
                                         f"SignedHeaders={signed}, Signature={mac(key, message).hex()}"})
    client = HTTPSConnection(endpoint, context=ctx, timeout=45)
    try:
        client.request(method, uri, body=data, headers=headers)
        response = client.getresponse()
        return response.status, response.read()
    finally:
        client.close()


def expect(status, *args, **kwargs):
    code, body = request(*args, **kwargs)
    if code not in status:
        raise SystemExit(f"{args[0]} {args[1]} expected {status}, received HTTP {code}")
    return body


def bootstrap():
    for bucket in buckets:
        path = "/" + bucket
        status, _ = request("HEAD", path)
        if status == 404:
            expect([200], "PUT", path)
        else:
            expect([200], "HEAD", path)
        url = path + "?policy="
        if bucket == buckets[-1] and not env["DOCUMENTS_PUBLIC_URL"]:
            expect([204, 404], "DELETE", url)
        else:
            policy = {"Version": "2012-10-17", "Statement": [
                {"Sid": "PublicReadOnly", "Effect": "Allow", "Principal": "*", "Action": ["s3:GetObject"],
                 "Resource": [f"arn:aws:s3:::{bucket}/*"]}]}
            expect([204, 200], "PUT", url, json.dumps(policy).encode(), headers={"Content-Type": "application/json"})
            expect([200], "GET", url)
        expect([403], "GET", path, user=None)
        expect([200], "HEAD", path, user="app")
        print(bucket, "OK")


def smoke():
    key = "/probe-" + secrets.token_hex(16) + ".txt"
    data = b"stand-only"
    for bucket in buckets:
        path = "/" + bucket + key
        host = env["MEDIA_HOST"]
        probe(host, "/" + bucket + "/", 404)
        probe(host, path, 404, "PUT")
        expect([403], "GET", "/" + bucket, user=None)
        expect([403], "PUT", path, data=data, user=None)
        expect([200], "PUT", path, data=data, user="app", headers={"Content-Type": "text/plain"})
        try:
            expect([403], "DELETE", path, user=None)
            if bucket == buckets[-1] and not env["DOCUMENTS_PUBLIC_URL"]:
                expect([403], "GET", path, user=None)
                probe(host, path, 404)
            else:
                expect([200], "HEAD", path, user=None)
                probe(host, path, 200, "HEAD")
                _, content = probe(host, path, 206, headers={"Range": "bytes=0-4"})
                if content != data[:5]:
                    raise SystemExit("Public range mismatch")
                if expect([206], "GET", path, user=None, headers={"Range": "bytes=0-4"}) != data[:5]:
                    raise SystemExit("Range mismatch")
            if expect([200], "GET", path, user="app") != data:
                raise SystemExit("Data mismatch")
        finally:
            expect([204], "DELETE", path, user="app")
        print(bucket, "smoke OK")


if __name__ == "__main__":
    if sys.argv[1:] not in (["bootstrap"], ["smoke-local"]):
        raise SystemExit("Choose bootstrap or smoke-local")
    for attempt in range(30):
        try:
            if request("GET", "/")[0] == 200:
                break
        except ssl.SSLError:
            raise
        except OSError:
            pass
        time.sleep(2)
    else:
        raise SystemExit("S3 did not become ready")
    if sys.argv[1] == "bootstrap":
        bootstrap()
    elif env["FRONTEND_HOST"].endswith(".test"):
        smoke()
    else:
        raise SystemExit("Storage smoke only on an isolated .test installation")
