import io
import hashlib
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import db
import objects
import transfer


class Store:
    def __init__(self, data):
        self.data = data
        self.writes = []

    def get_paginator(self, operation):
        assert operation == "list_objects_v2"
        return self

    def paginate(self, Bucket):
        for bucket, key in self.data:
            if bucket == Bucket:
                yield {"Contents": [{"Key": key}]}

    def get_object(self, Bucket, Key):
        payload, metadata = self.data[Bucket, Key]
        return dict(Body=io.BytesIO(payload), ContentLength=len(payload), **metadata)

    def put_object(self, Bucket, Key, Body, ContentLength, IfNoneMatch, **headers):
        assert IfNoneMatch == "*" and (Bucket, Key) not in self.data
        payload = Body.read()
        assert len(payload) == ContentLength
        self.writes.append((Bucket, Key))
        self.data[Bucket, Key] = (payload, headers)


def ref(key, i=1, bucket="images"):
    return {"id": i, "origin": "mediafile", "key": key, "bucket": bucket}


class TransferTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.report = Path(tmp.name) / "report.json"
        self.key = "Путь/$2a$10$ им я+%#?.png"
        self.payload = (b"\x00\x01" * 800000, {"ContentType": "image/png", "Metadata": {"x": "v"}})
        self.src = Store({("images", self.key): self.payload})
        self.rows = [ref(self.key), ref(self.key, 2)]

    def check(self, dst, copy=False):
        return objects.reconcile(self.rows, {"images"}, self.src, dst, self.report, copy=copy)

    def test_resume_and_duplicates(self):
        dst = Store({})
        self.assertFalse(objects.passed(self.check(dst)))
        self.assertFalse(dst.writes)
        stats = self.check(dst, copy=True)
        self.assertTrue(objects.passed(stats))
        self.assertEqual((stats["copied"], stats["verified"], stats["repeated"]), (1, 1, 1))
        self.assertEqual(self.check(dst, copy=True)["copied"], 0)
        self.assertEqual(self.src.data, dst.data)
        self.assertFalse(self.src.writes)
        self.assertFalse(self.report.stat().st_mode & 0o077)

    def test_existing_bytes_or_headers_never_overwritten(self):
        for bad in [(b"\x00\x00" * 800000, self.payload[1]), (self.payload[0], {"ContentType": "video/mp4"})]:
            dst = Store({("images", self.key): bad})
            self.assertEqual(self.check(dst, copy=True)["mismatches"], 1)
            self.assertFalse(dst.writes)

    def test_missing_and_extra(self):
        self.src.data = {("images", "old"): self.payload}
        dst = Store({("images", "other"): self.payload})
        stats = self.check(dst)
        self.assertFalse(objects.passed(stats))
        for field in ("missing_source", "target_extra", "source_extra"):
            self.assertEqual(stats[field], 1)
        with self.assertRaises(db.CheckFailed):
            self.check(dst, copy=True)
        self.assertFalse(dst.writes)

    def test_ambiguous_keys(self):
        bad = [None, "", "..", "/a", "a/", "a//b", "a/../b", "a/./b", "a\\b", "a\nb", "ю"*513]
        pairs, stats, errors, conflicts = objects.index([ref(k) for k in bad + ["x", "x/y/z"]])
        self.assertEqual(len(errors), len(bad))
        self.assertEqual(len(conflicts), 1)
        self.assertEqual(objects.index([ref("x"), ref("x", bucket="docs")])[1]["unique"], 2)

    def test_ingress_path(self):
        self.assertEqual(objects.public_path("images", "a/%2F +?#я"), "/images/a/%252F%20%2B%3F%23%D1%8F")

    @patch.dict(os.environ, {"MEDIA_PUBLIC_URL":"https://media.test", "INGRESS_CA":"ca.pem",
                             "IMAGE_BUCKET":"images", "VIDEO_BUCKET":"videos", "PUBLIC_DOCUMENTS":"no"})
    @patch("objects.ssl.create_default_context")
    @patch("objects.http.client.HTTPSConnection")
    def test_ingress_range_and_private_docs(self, connection, ssl):
        class Reply(io.BytesIO):
            def __init__(self, data, status=200):
                super().__init__(data)
                self.status = status
            def getheader(self, header):
                return {"Content-Length":"3", "Content-Range":"bytes 0-0/3"}[header]
        verified = [("videos","v.mp4",3,hashlib.sha256(b"123").hexdigest()), ("documents","private.pdf",1,"")]
        client = connection.return_value
        client.getresponse.side_effect = [Reply(b""),Reply(b"123"),Reply(b"1",206)]
        self.assertEqual(objects.check_public({"verified": verified}), 1)
        self.assertEqual(client.request.call_count, 3)
        client.getresponse.side_effect = [Reply(b""),Reply(b"123"),Reply(b"1",200)]
        with self.assertRaises(db.CheckFailed):
            objects.check_public({"verified": verified})

    @patch.dict(os.environ, {"SOURCE_S3_URL": "https://SOURCE", "TARGET_S3_URL": "http://host"})
    def test_endpoint_rules(self):
        self.assertEqual(objects.endpoint("SOURCE"), "https://source:443")
        with self.assertRaises(db.CheckFailed):
            objects.endpoint("TARGET")

    @patch.dict(os.environ, {"ALLOWED_TARGET": "new:5432/db"})
    def test_write_guard(self):
        from types import SimpleNamespace
        args = SimpleNamespace(confirm="new:5432/db", frozen=False, dry_run=False)
        with self.assertRaises(db.CheckFailed):
            transfer.confirm(args, "new:5432/db")
        args.frozen = True
        with self.assertRaises(db.CheckFailed):
            transfer.confirm(args, "old:5432/db")
        transfer.confirm(args, "new:5432/db")

    def test_sql_identifiers(self):
        self.assertEqual(db.identifier("club_2"), '"club_2"')
        with self.assertRaises(db.CheckFailed):
            db.identifier('unsafe";')

    def test_sql_manifest_all_videos(self):
        class Source:
            def rows(self, sql):
                assert "WHERE" not in sql and "main_video" in sql and "UNION ALL" in sql
                return [dict(origin=k, id=1, key="same") for k in objects.MAPPING]
        with patch.dict(os.environ, {k: k.lower() for k in objects.MAPPING.values()}):
            self.assertEqual(len(objects.index(objects.manifest(Source()))[0]), 3)
