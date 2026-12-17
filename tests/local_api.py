"""Destructive Docker-only test for the disposable stud.test stack."""
import argparse
from base64 import b64encode, b64decode
from concurrent.futures import ThreadPoolExecutor
from http.client import HTTPSConnection
import json
import os
from pathlib import Path
import secrets
import socket
import ssl
from urllib.parse import quote

PNG = b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")


class Local(HTTPSConnection):
    def connect(self):
        raw = socket.create_connection(("traefik", 8443), timeout=12)
        self.sock = self._context.wrap_socket(raw, server_hostname=self.host)


class Smoke:
    def __init__(self, origin):
        self.origin = origin
        self.ssl = ssl.create_default_context(cafile="/run/ca/ingress.pem")
        self.suffix = secrets.token_hex(6)

    def send(self, method, path, status=200, token=None, body=None, etag=None, headers=None, media=False):
        host = "media.stud.test" if media else "api.stud.test"
        client = Local(host, timeout=12, context=self.ssl)
        h = {"Host": host, **(headers or {})}
        if token:
            h["Authorization"] = token
        if etag:
            h["If-Match"] = etag
        if body is not None and not isinstance(body, bytes):
            h["Content-Type"] = "application/json"
            body = json.dumps(body).encode()
        try:
            client.request(method, path, body=body, headers=h)
            resp = client.getresponse()
            raw = resp.read()
            if status is not None and resp.status != status:
                raise AssertionError(f"{method} {path}: expected {status}, got {resp.status}, "
                                     f"request ID {resp.headers.get('X-Request-ID')}")
            if status is None:
                return resp.status
            return (raw if media or not raw else json.loads(raw)), resp.headers
        finally:
            client.close()

    def login(self, login, password):
        payload, headers = self.send("POST", "/guard/login/", body=dict(login=login, password=password),
                                     headers={"Origin": self.origin})
        assert payload == b"" and headers["Access-Control-Allow-Origin"] == self.origin
        for key in ["Authorization", "ETag"]:
            assert key in headers["Access-Control-Expose-Headers"]
        return headers["Authorization"]

    def upload(self, path, token, name, mime, data, method="POST", status=201):
        sep = secrets.token_hex(20)
        payload = (f'--{sep}\r\nContent-Disposition: form-data; name="name"\r\n\r\n{name}\r\n'
                   f'--{sep}\r\nContent-Disposition: form-data; name="data"; filename="{name}"\r\n'
                   f'Content-Type: {mime}\r\n\r\n').encode() + data + f'\r\n--{sep}--\r\n'.encode()
        return self.send(method, path, status, token, payload,
                         headers={"Content-Type": "multipart/form-data; boundary=" + sep})[0]

    def test_auth(self):
        self.send("GET", "/guard/me/", 401)
        self.send("GET", "/members/", 401)
        _, denied = self.send("OPTIONS", "/guard/login/", 200, headers={"Origin": "https://other.test",
                               "Access-Control-Request-Method": "POST"})
        assert not denied.get("Access-Control-Allow-Origin")
        _, options = self.send("OPTIONS", "/guard/login/", 200, headers={"Origin": self.origin,
                                "Access-Control-Request-Method": "POST",
                                "Access-Control-Request-Headers": "authorization,if-match"})
        assert "if-match" in options["Access-Control-Allow-Headers"].lower()
        self.admin = self.login("admin", Path("/run/secrets/admin-password").read_text().rstrip("\r\n"))
        me, _ = self.send("GET", "/guard/me/", token=self.admin)
        assert me["is_admin"]
        self.actor = me["id"]
        members, _ = self.send("GET", "/members/", token=self.admin)
        if [m["id"] for m in members["members"] if m["is_admin"]] != [self.actor]:
            raise SystemExit("Expected the sole bootstrap administrator in a disposable database")
        self.send("GET", "/guard/me/", 401, "Bearer " + self.admin)
        current, headers = self.send("GET", f"/members/{self.actor}", token=self.admin)
        demotion = {k: current[k] for k in ("name", "telegram", "login", "vk", "media_id")}
        self.send("PUT", f"/members/{self.actor}", 409, self.admin, dict(demotion, is_admin=False), headers["ETag"])
        password = secrets.token_urlsafe(24)
        form = dict(login="qa-"+self.suffix, name="Тест "+self.suffix, telegram="", vk="", password=password)
        self.send("POST", "/guard/register/", 403, body=dict(form, is_admin=True))
        created, headers = self.send("POST", "/members/", 201, self.admin, dict(form, is_admin=False))
        assert not headers.get("Authorization")
        self.member = created["id"]
        user = self.login(form["login"], password)
        self.user = user
        self.send("POST", "/members/", 403, user, dict(form, is_admin=True))
        self.send("GET", "/admin/feed/", 403, user)
        self.send("POST", "/events/", 403, user, {})
        self.send("POST", "/media/private/", 403, user)
        self.send("POST", "/documents/", 403, user, {})
        p = f"/members/{self.member}"
        row, headers = self.send("GET", p, token=self.admin)
        assert row["media"]["id"] == row["media_id"] and "hash_password" not in row
        edit = {k: row[k] for k in ("name", "telegram", "login", "vk", "media_id", "is_admin")}
        self.send("PUT", p, 428, self.admin, edit)
        self.send("PUT", p, 200, self.admin, dict(edit, is_admin=True), headers["ETag"])
        assert self.send("GET", "/guard/me/", token=user)[0]["is_admin"]
        self.send("PUT", p, 412, self.admin, edit, headers["ETag"])
        self.send("PUT", p, 200, self.admin, edit, self.send("GET", p, token=self.admin)[1]["ETag"])
        self.send("GET", "/admin/feed/", 403, user)
        print("CORS, raw session, role refresh, last admin, delegated account and versions OK")

    def test_media(self):
        self.upload("/media/private/", self.admin, "bad.png", "image/png", b"invalid image", status=415)
        result = self.upload("/media/private/", self.admin, "image.png", "image/png", PNG)
        self.image = result["id"]
        assert self.image > 0
        new = dict(name="avatar.png", data=b64encode(PNG).decode())
        avatar = self.send("POST", "/media/default/", 201, self.admin, new)[0]
        path = f'/media/default/{avatar["default_id"]}'
        stored = self.send("GET", path)[0]
        assert stored["id"] == avatar["id"] and stored["default_id"] == avatar["default_id"]
        assert stored["id"] != stored["default_id"]
        self.send("DELETE", path, 200, self.admin)
        self.send("GET", path, 404)
        # A file signature is sufficient to check transport and Range, not playback.
        video = b"\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom" + bytes(512)
        previous = None
        for i in range(2):
            payload = video + bytes([i])
            result = self.upload("/media/main/video", self.admin, "test.mp4", "video/mp4", payload, "PUT", 200)
            current = self.send("GET", "/media/main/video")[0]
            assert current["id"] == result["id"] and previous != current["key"]
            previous = current["key"]
            path = "/" + quote(current["key"], safe="/")
            assert self.send("GET", path, media=True)[0] == payload
            assert self.send("GET", path, 206, headers={"Range":"bytes=2-8"}, media=True)[0] == payload[2:9]
        print("MIME rejection, uploads, default assignments, video replacement and range OK")

    def test_documents(self):
        category = self.send("POST", "/documents/categories/", 201, self.admin, {"name": self.suffix})[0]
        payload = dict(name=self.suffix + ".pdf", category_id=category["id"], club_id=0,
                       data=b64encode(b"%PDF-1.4\n%%EOF").decode())
        saved = self.send("POST", "/documents/", 201, self.admin, payload)[0]
        path = f'/documents/{saved["id"]}'
        old = self.send("GET", path)[0]
        assert old["key"] == saved["new_key"]
        self.send("POST", "/documents/", 409, self.admin, payload)
        self.send("PUT", path, 409, self.admin, dict(payload, category_id=2147483647))
        assert self.send("GET", path)[0] == old
        change = self.send("PUT", path, 200, self.admin, payload)[0]
        assert change["new_key"] != old["key"]
        assert self.send("GET", path)[0]["key"] == change["new_key"]
        self.send("DELETE", path, 200, self.admin)
        self.send("GET", path, 404)
        self.send("DELETE", f'/documents/categories/{category["id"]}', 200, self.admin)
        print("Document identity, duplicate denial, failed foreign key write and replacement OK")

    def test_posts(self):
        shared = dict(title="Проверка "+self.suffix, description="Текст", approved=False,
                      created_by=self.member, media_id=self.image)
        for kind, body in [
            ("events", dict(shared, date="2026-12-31T23:59:59+03:00", reg_open_date=None,
                            reg_url="", feedback_url="", prompt="")),
            ("feed", dict(shared, vk_post_url="", views=1234))
        ]:
            base = f"/{kind}/"
            row, _ = self.send("POST", base, 201, self.admin, body)
            path = base + str(row["id"])
            self.send("GET", path, 404)
            assert all(item["id"] != row["id"] for item in self.send("GET", base)[0][kind])
            draft, headers = self.send("GET", "/admin" + path, token=self.admin)
            assert draft["created_by"] == self.actor and draft["media"]["id"] == self.image
            if kind == "feed":
                assert draft["views"] == 0
            else:
                assert draft["reg_open_date"] is None
            def race(title):
                return self.send("PUT", path, None, self.admin, dict(body, title=title, approved=True), headers["ETag"])
            with ThreadPoolExecutor(2) as pool:
                assert sorted(pool.map(race, ["left", "right"])) == [200, 412]
            saved, _ = self.send("GET", path)
            assert saved["approved"] and saved["created_by"] == self.actor
            key = "/" + quote(saved["media"]["key"], safe="/")
            assert self.send("GET", key, media=True)[0] == PNG
            if kind == "events":
                start, end = "2026-12-31T20:59:59Z", "2026-12-31T21:00:00Z"
                for left, right, expected in [(start, end, True), ("2026-12-31T20:00:00Z", start, False)]:
                    result = self.send("GET", base + "range/?from=" + left + "&to=" + right)[0]
                    assert any(r["id"] == row["id"] for r in result["events"]) == expected
            self.send("DELETE", path, 200, self.admin,
                      etag=self.send("GET", "/admin"+path, token=self.admin)[1]["ETag"])
            self.send("GET", path, 404)
        print("Drafts, server-owned fields, range boundaries, media bytes and concurrent If-Match OK")

    def test_clubs(self):
        fields = dict(name="Клуб "+self.suffix, short_name="К", type="test", logo_id=self.image,
                      short_description="", description="", parent_id=0, vk_url="", tg_url="",
                      orgs=[dict(member_id=self.member, role_name="Глава", role_spec="Организатор")])
        self.send("POST", "/clubs/", 403, self.user, fields)
        row, _ = self.send("POST", "/clubs/", 201, self.admin, fields)
        club, album = "/clubs/"+str(row["id"]), "/clubs/media/"+str(row["id"])
        detail, headers = self.send("GET", club)
        assert detail["main_orgs"][0]["spec"] == "Организатор"
        assert row["id"] in self.send("GET", "/guard/me/", token=self.user)[0]["club_ids"]
        self.send("PUT", club, 200, self.user, dict(fields, description="Новое"), headers["ETag"])
        self.send("DELETE", club, 403, self.user)
        original, tag = self.send("GET", album)
        assert original["media"] == []
        photo = dict(media_id=self.image, ref_number=0)
        self.send("POST", album, 200, self.user, dict(photos=[photo]), tag["ETag"])
        photos, tag = self.send("GET", album)
        assert photos["media"][0]["id"] == self.image
        self.send("PUT", album, 409, self.user, dict(photos=[photo, photo]), tag["ETag"])
        assert self.send("GET", album)[0] == photos
        self.send("DELETE", album, 200, self.user, dict(photo_id=self.image), tag["ETag"])
        assert not self.send("GET", album)[0]["media"]
        self.send("DELETE", club, 200, self.admin, etag=self.send("GET", club)[1]["ETag"])
        self.send("GET", club, 404)
        print("Leader permissions, full club update, album rollback and removal by media ID OK")

    def finish(self):
        self.send("POST", "/guard/logout/", 200, self.user)
        self.send("GET", "/guard/me/", 401, self.user)
        path = f"/members/{self.member}"
        self.send("DELETE", path, 200, self.admin, etag=self.send("GET", path, token=self.admin)[1]["ETag"])
        self.send("POST", "/guard/logout/", 200, self.admin)
        self.send("GET", "/guard/me/", 401, self.admin)
        print("Logout, session invalidation and test account removal OK")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--disposable-stud-test", required=True, action="store_true")
    args = parser.parse_args()
    if not __debug__:
        raise SystemExit("Run without -O")
    if os.environ.get("FRONTEND_PUBLIC_URL") != "https://stud.test" or os.environ.get("API_HOST") != "api.stud.test":
        raise SystemExit("Use only the disposable stud.test stack")
    smoke = Smoke(os.environ["FRONTEND_PUBLIC_URL"])
    smoke.test_auth()
    smoke.test_media()
    smoke.test_documents()
    smoke.test_posts()
    smoke.test_clubs()
    smoke.finish()
