"""Copy only database-referenced S3 objects. No delete, overwrite or ACL operations."""
from collections import Counter
import hashlib
import http.client
from pathlib import Path
import ssl
import tempfile
from urllib.parse import quote, urlsplit

from db import CheckFailed, env, private, require, write_json

MAPPING = {"mediafile": "IMAGE_BUCKET", "document": "DOCUMENT_BUCKET", "main_video": "VIDEO_BUCKET"}
HEADERS = ("ContentType", "ContentEncoding", "ContentLanguage", "ContentDisposition",
           "CacheControl", "Expires", "Metadata")


def manifest(source):
    # One statement sees a consistent set of rows, including current=false/NULL videos.
    rows = source.rows(" UNION ALL ".join(
        f"SELECT '{table}' AS origin,id,key FROM public.{table}" for table in MAPPING
    ) + " ORDER BY origin,id")
    return [dict(row, bucket=env(MAPPING[row["origin"]])) for row in rows]


def index(rows):
    pairs, errors = set(), []
    for row in rows:
        key, bucket = row["key"], row["bucket"]
        if (not key or len(key.encode()) > 1024 or "\\" in key
                or any(ord(c) < 32 or ord(c) == 127 for c in key)
                or any(p in ("", ".", "..") for p in key.split("/"))):
            errors.append(row)
        else:
            pairs.add((bucket, key))
    conflicts = []
    for bucket, key in sorted(pairs):
        pieces = key.split("/")
        for i in range(1, len(pieces)):
            prefix = "/".join(pieces[:i])
            if (bucket, prefix) in pairs:
                conflicts.append((bucket, prefix, key))
    return sorted(pairs), dict(rows=dict(Counter(r["origin"] for r in rows)),
                               unique=len(pairs), repeated=len(rows)-len(errors)-len(pairs),
                               invalid=len(errors), conflicts=len(conflicts)), errors, conflicts


def endpoint(side):
    url = urlsplit(env(side + "_S3_URL"))
    require(url.scheme == "https" and url.hostname and url.username is None
            and url.path in ("", "/") and not url.fragment and not url.query, "invalid S3 endpoint")
    return f"https://{url.hostname.lower()}:{url.port or 443}"


def client(side):
    import boto3
    from botocore.config import Config
    def secret(key):
        return Path(private(env(side + "_S3_" + key + "_FILE"))).read_text().rstrip("\r\n")
    return boto3.client("s3", endpoint_url=endpoint(side), region_name=env(side + "_S3_REGION"),
                        aws_access_key_id=secret("ACCESS_KEY"), aws_secret_access_key=secret("SECRET_KEY"),
                        verify=env(side + "_S3_CA"), config=Config(
                            signature_version="s3v4", s3={"addressing_style": "path"},
                            retries={"mode": "standard", "max_attempts": 4},
                            request_checksum_calculation="when_required", connect_timeout=10,
                            read_timeout=90, proxies={}))


def list_pairs(api, buckets):
    pairs = set()
    for bucket in sorted(buckets):
        pages = api.get_paginator("list_objects_v2").paginate(Bucket=bucket)
        for page in pages:
            pairs.update((bucket, item["Key"]) for item in page.get("Contents", []))
    return pairs


def fingerprint(api, bucket, key, spool=None):
    response = api.get_object(Bucket=bucket, Key=key)
    body = response["Body"]
    length, hasher = 0, hashlib.sha256()
    try:
        for chunk in iter(lambda: body.read(1024 * 1024), b""):
            length += len(chunk)
            hasher.update(chunk)
            if spool is not None:
                spool.write(chunk)
    finally:
        body.close()
    require(length == response["ContentLength"], "truncated object")
    headers = {k: response[k] for k in HEADERS if k in response}
    return length, hasher.hexdigest(), headers


def reconcile(rows, buckets, source, target, report, *, copy=False):
    pairs, stats, errors, conflicts = index(rows)
    require(not errors and not conflicts, "ambiguous manifest")
    src, dst = list_pairs(source, buckets), list_pairs(target, buckets)
    expected = set(pairs)
    details = dict(source_extra=sorted(src-expected), target_extra=sorted(dst-expected),
                   missing_source=sorted(expected-src), missing_target=[], mismatches=[], verified=[])
    stats.update(copied=0, bytes=0)
    if copy:
        require(not details["missing_source"] and not details["target_extra"],
                "source incomplete or unexpected keys on target, run verify-objects")
    for bucket, key in pairs:
        if (bucket, key) not in src:
            continue
        absent = (bucket, key) not in dst
        if absent and not copy:
            details["missing_target"].append((bucket, key))
            continue
        if absent:
            with tempfile.TemporaryFile() as spool:
                current = fingerprint(source, bucket, key, spool)
                require(current[0] <= 5 * 1024**3, "object requires audited multipart transfer")
                spool.seek(0)
                target.put_object(Bucket=bucket, Key=key, Body=spool, ContentLength=current[0],
                                  IfNoneMatch="*", **current[2])
                stats["copied"] += 1
        else:
            current = fingerprint(source, bucket, key)
        if fingerprint(target, bucket, key) != current:
            details["mismatches"].append((bucket, key))
        else:
            details["verified"].append((bucket, key, current[0], current[1]))
            stats["bytes"] += current[0]
    stats.update({k: len(v) for k, v in details.items()})
    write_json(report, {"summary": stats, **details})
    return stats


def passed(stats):
    return not any(stats[k] for k in ("invalid", "conflicts", "target_extra", "missing_source",
                                      "missing_target", "mismatches")) and stats["unique"] == stats["verified"]


def public_path(bucket, key):
    return "/" + quote(bucket, safe="") + "/" + quote(key, safe="/")


def check_public(report):
    """Verify public bytes through the actual ingress. No redirects, no cookies or credentials."""
    origin = urlsplit(env("MEDIA_PUBLIC_URL"))
    require(origin.scheme == "https" and origin.hostname and origin.username is None
            and origin.path in ("", "/") and not origin.fragment and not origin.query, "invalid media URL")
    context = ssl.create_default_context(cafile=env("INGRESS_CA"))
    allowed = {env("IMAGE_BUCKET"), env("VIDEO_BUCKET")}
    if env("PUBLIC_DOCUMENTS") == "yes":
        allowed.add(env("DOCUMENT_BUCKET"))
    else:
        require(env("PUBLIC_DOCUMENTS") == "no", "set PUBLIC_DOCUMENTS=yes or no")
    verified = 0
    for bucket, key, size, checksum in report["verified"]:
        if bucket not in allowed:
            continue
        path = public_path(bucket, key)
        client = http.client.HTTPSConnection(origin.hostname, origin.port or 443, context=context, timeout=60)
        try:
            client.request("HEAD", path)
            response = client.getresponse()
            require(response.status == 200 and response.getheader("Content-Length") == str(size),
                    "public HEAD failed")
            response.read()
            client.request("GET", path)
            response = client.getresponse()
            require(response.status == 200, "public GET failed")
            sha = hashlib.sha256()
            first = None
            for block in iter(lambda: response.read(1024 * 1024), b""):
                if first is None:
                    first = block[:1]
                sha.update(block)
            require(sha.hexdigest() == checksum, "public bytes mismatch")
            if size and bucket == env("VIDEO_BUCKET"):
                client.request("GET", path, headers={"Range": "bytes=0-0"})
                response = client.getresponse()
                require(response.status == 206 and response.getheader("Content-Range") == f"bytes 0-0/{size}"
                        and response.read(2) == first, "public Range failed")
            verified += 1
        finally:
            client.close()
    return verified
