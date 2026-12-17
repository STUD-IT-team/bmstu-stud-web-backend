"""Smoke through the actual ingress, using SNI and the original Host without changing DNS."""
from http.client import HTTPSConnection
import os
import re
import socket
import ssl
import sys

env = os.environ


class Ingress(HTTPSConnection):
    def connect(self):
        raw = socket.create_connection(("traefik", 8443), timeout=5)
        self.sock = self._context.wrap_socket(raw, server_hostname=self.host)


def probe(host, path, status, method="GET", headers=None):
    client = Ingress(host, timeout=5, context=ssl.create_default_context(cafile="/run/ca/ingress.pem"))
    try:
        client.request(method, path, headers=headers or {})
        response = client.getresponse()
        data = response.read()
        if response.status != status:
            raise SystemExit(f"{host} {method} {path}: HTTP {response.status}, expected {status}")
        return response.headers, data
    finally:
        client.close()


def frontend():
    host = env["FRONTEND_HOST"]
    probe(host, "/health", 200)
    _, index = probe(host, "/", 200)
    for path in ["/", "/index.html", "/Auth", "/auth/", "/admin/users", "/events/24", "/organizations/3/"]:
        headers, page = probe(host, path, 200)
        if index != page or "no-cache" not in headers.get("Cache-Control", ""):
            raise SystemExit("Incorrect SPA content or cache: " + path)
    for path in ["/api/foo", "/media/key", "/events/1.js", "/assets/missing.js", "/missing.css"]:
        headers, _ = probe(host, path, 404)
        if "immutable" in headers.get("Cache-Control", ""):
            raise SystemExit("Unexpected 404 cache: " + path)
    assets = re.findall(r'["\'](/assets/[^"\']+\.(?:js|css))["\']', index.decode())
    if not assets:
        raise SystemExit("No assets")
    for path in assets:
        headers, _ = probe(host, path, 200)
        if "immutable" not in headers.get("Cache-Control", ""):
            raise SystemExit("Missing immutable cache: " + path)
    print("SWS TLS, SPA, cache and 404 OK")


def backend():
    host = env["API_HOST"]
    for path in ("/healthz", "/readyz"):
        probe(host, path, 200)
    for origin in [env["FRONTEND_PUBLIC_URL"], "https://denied.test"]:
        headers, _ = probe(host, "/guard/login/", 200, "OPTIONS", {
            "Origin": origin, "Access-Control-Request-Method": "POST",
            "Access-Control-Request-Headers": "content-type,authorization,if-match"})
        allowed = headers.get("Access-Control-Allow-Origin")
        expected = origin if origin == env["FRONTEND_PUBLIC_URL"] else None
        if allowed != expected:
            raise SystemExit("Incorrect CORS origin")
        if expected and "if-match" not in headers.get("Access-Control-Allow-Headers", "").lower():
            raise SystemExit("If-Match unavailable")
    print("API TLS, readiness and CORS OK")


if __name__ == "__main__":
    if sys.argv[1:] not in (["frontend"], ["backend"], []):
        raise SystemExit("Use frontend, backend or no args for both")
    if "backend" not in sys.argv:
        frontend()
    if "frontend" not in sys.argv:
        backend()
