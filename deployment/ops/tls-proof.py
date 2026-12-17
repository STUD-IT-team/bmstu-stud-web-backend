"""Negative transport checks for a local .test rehearsal. Run inside a single chosen network."""
import os
import socket
import ssl
import struct
import sys

targets = {
    "edge": [(os.environ["FRONTEND"], 8080), (os.environ["BACKEND"], 5000)],
    "db": [(os.environ["PGHOST"], 5432)],
    "storage": [(os.environ["S3"], 8333)],
    "core": [("master.stud.internal", 9333), ("volume.stud.internal", 8080), ("filer.stud.internal", 8888)],
}


def connect(host, port):
    raw = socket.create_connection((host, port), timeout=5)
    if port == 5432:
        raw.sendall(struct.pack("!II", 8, 80877103))
        if raw.recv(1) != b"S":
            raise SystemExit("PostgreSQL SSLRequest rejected")
    return raw


def check(host, port):
    trusted = ssl.create_default_context(cafile="/run/ca/ca-bundle.pem")
    for trust, server_name in [(ssl.create_default_context(), host), (trusted, "wrong.invalid")]:
        with connect(host, port) as raw:
            try:
                trust.wrap_socket(raw, server_hostname=server_name).close()
            except ssl.SSLCertVerificationError:
                continue
            raise SystemExit("Unexpected TLS success")
    with connect(host, port) as raw, trusted.wrap_socket(raw, server_hostname=host) as sock:
        if port != 5432:
            sock.sendall(f"GET / HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\n\r\n".encode())
            try:
                response = sock.recv(256)
            except (ssl.SSLError, ConnectionResetError):
                response = b""
            if sys.argv[1] == "core" and b"HTTP/" in response:
                raise SystemExit(f"{host} accepted a client without a certificate")
    with socket.create_connection((host, port), timeout=5) as raw:
        try:
            if port == 5432:
                params = b"user\x00" + os.environ["PGUSER"].encode() + b"\x00database\x00" + os.environ["PGDATABASE"].encode() + b"\x00\x00"
                raw.sendall(struct.pack("!II", len(params) + 8, 196608) + params)
                if raw.recv(1) != b"E":
                    raise SystemExit("PG accepted plaintext")
            else:
                raw.sendall(f"GET / HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\n\r\n".encode())
                reply = raw.recv(512)
                if b"HTTP/" in reply and b" 400 " not in reply:
                    raise SystemExit(f"{host} accepted plaintext")
        except ConnectionResetError:
            pass
    print(host, "verified TLS, rejected wrong CA, wrong SAN and plaintext")


if __name__ == "__main__":
    if not os.environ["SITE_DOMAIN"].endswith(".test"):
        raise SystemExit("Local test stack only")
    for target in targets[sys.argv[1]]:
        check(*target)
