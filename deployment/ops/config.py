"""Offline deployment configuration. Called in a disposable, disconnected container."""
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import time

env = os.environ
runtime = Path("/runtime")
private = Path("/private")
buckets = [env[key + "_BUCKET"] for key in ("IMAGE", "VIDEO", "DOCUMENT")]
public = buckets if env["DOCUMENTS_PUBLIC_URL"] else buckets[:2]
hosts = {name: env[name.upper() + "_HOST"] for name in ("frontend", "api", "media")}
names = {name: env[name.upper() + "_TLS_SERVER_NAME"] for name in ("frontend", "backend", "postgres", "s3")}
identities = {role: [host] for role, host in names.items()}
identities.update({role: [role + ".stud.internal"] for role in ("master", "filer", "volume")})
identities["ingress"] = list(hosts.values())
ca = runtime / "ca/ca-bundle.pem"
secret_files = (
    "postgres-password", "db-app-password", "db-owner-password", "admin-password",
    "s3-admin-access-key", "s3-admin-secret-key", "s3-app-access-key", "s3-app-secret-key",
)


def require(condition, message):
    if not condition:
        raise SystemExit(message)


def validate():
    for key, host in hosts.items():
        require(env[key.upper() + "_PUBLIC_URL"] == "https://" + host, "Public URL mismatch")
    require(len(set(hosts.values())) == 3, "Use three separate public hosts")
    for host in list(hosts.values()) + list(names.values()):
        require(re.fullmatch(r"[a-z0-9-]+(?:\.[a-z0-9-]+)+", host), "Invalid host")
    require(env["BASE_PATH"] == "/", "This release uses separate hosts and BASE_PATH=/")
    require(env["DB_HOST"] == names["postgres"] and env["DB_PORT"] == "5432", "PostgreSQL endpoint mismatch")
    require(env["S3_ENDPOINT"] == names["s3"] + ":8333", "S3 endpoint mismatch")
    require(len(set(buckets)) == 3, "Buckets must be distinct")
    for b in buckets:
        require(re.fullmatch("[a-z0-9][a-z0-9-]{1,61}[a-z0-9]", b), "Invalid bucket")
    require(env["DOCUMENTS_PUBLIC_URL"] in ("", env["MEDIA_PUBLIC_URL"] + "/" + buckets[2]),
            "Invalid documents URL")
    for var in ("DB_NAME", "DB_APP_USER", "DB_OWNER"):
        require(re.fullmatch("[a-z_][a-z0-9_]{0,62}", env[var]), "Invalid database identifier")
    require(len({env["DB_APP_USER"], env["DB_OWNER"], "postgres"}) == 3, "Separate DB roles required")


def save(path, data, mode=0o640):
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + "." + secrets.token_hex(8))
    with os.fdopen(os.open(tmp, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as out:
        out.write(data)
    os.chown(tmp, 0, 999)
    os.chmod(tmp, mode)
    tmp.replace(path)


def new_secrets():
    require(not any((private / key).exists() for key in secret_files), "Refusing to replace secrets")
    for key in secret_files:
        save(private / key, secrets.token_hex(10 if "access-key" in key else 24))


def s3_config():
    values = {}
    for key in secret_files:
        values[key] = (private / key).read_text().strip()
        require(len(values[key]) >= 16, f"Secret too short: {key}")
    ids = []
    for name in ("admin", "app"):
        creds = {"accessKey": values[f"s3-{name}-access-key"], "secretKey": values[f"s3-{name}-secret-key"]}
        actions = ["Admin"] if name == "admin" else [f"{act}:{b}" for b in buckets for act in ("Read", "Write", "List")]
        ids.append({"name": name, "credentials": [creds], "actions": actions})
    return {"identities": ids}


def routes():
    routers, services, transports = {}, {}, {}
    tls = {"options": {"default": {"minVersion": "VersionTLS12", "sniStrict": True}},
           "certificates": [{"certFile": "/run/tls/current/tls.crt", "keyFile": "/run/tls/current/tls.key"}]}
    for route, role, port, health in [("frontend", "frontend", 8080, "/health"),
                                      ("api", "backend", 5000, "/readyz"), ("media", "s3", 8333, None)]:
        rule = f'Host(`{hosts[route]}`)'
        if route == "media":
            pattern = "^/(" + "|".join(public) + ")/[^/].*$"
            rule += f' && (Method(`GET`) || Method(`HEAD`) || Method(`OPTIONS`)) && PathRegexp(`{pattern}`)'
        routers[route] = {"entryPoints": ["websecure"], "rule": rule, "tls": {}, "service": route,
                          "priority": 10 if route == "frontend" else 100}
        if route != "frontend":
            routers[route]["middlewares"] = [route]
        lb = {"serversTransport": route, "servers": [{"url": f"https://{names[role]}:{port}"}]}
        if health:
            lb["healthCheck"] = {"path": health, "interval": "10s", "timeout": "3s", "scheme": "https"}
        services[route] = {"loadBalancer": lb}
        transports[route] = {"serverName": names[role], "rootCAs": ["/run/ca/ca-bundle.pem"]}
    cors = {"accessControlAllowOriginList": [env["FRONTEND_PUBLIC_URL"]], "addVaryHeader": True,
            "accessControlAllowMethods": ["GET", "HEAD", "POST", "PUT", "DELETE", "OPTIONS"],
            "accessControlAllowHeaders": ["Authorization", "Content-Type", "If-Match", "withCredentials"],
            "accessControlExposeHeaders": ["Authorization", "ETag", "X-Request-ID"]}
    media = {"contentTypeNosniff": True, "contentSecurityPolicy": "default-src 'none'; sandbox",
             "customRequestHeaders": {"Authorization": "", "Cookie": ""}}
    return {"tls": tls, "http": {"serversTransports": transports, "routers": routers, "services": services,
            "middlewares": {"api": {"headers": cors}, "media": {"headers": media}}}}


def pg_hba():
    roles = ",".join(["postgres", env["DB_OWNER"], env["DB_APP_USER"]])
    return f"""local all postgres peer
hostnossl all all all reject
hostssl {env['DB_NAME']} {roles} all scram-sha-256
host all all all reject
"""


def config(write=False):
    for path, text in [(private / "s3.json", json.dumps(s3_config())),
                       (runtime / "pg_hba.conf", pg_hba()),
                       (runtime / "routes/stud.yml", json.dumps(routes(), indent=2))]:
        if write:
            save(path, text)
        else:
            require(path.read_text() == text, f"Stale configuration {path}, run render")


def openssl(*args):
    return subprocess.check_output(["openssl", *args], stderr=subprocess.STDOUT)


def verify(role, leaf):
    cert, key = leaf / "tls.crt", leaf / "tls.key"
    trust = runtime / "ca/ingress.pem" if role == "ingress" else ca
    require(openssl("x509", "-in", cert, "-noout", "-pubkey") == openssl("pkey", "-in", key, "-pubout"),
            f"Mismatched key: {role}")
    openssl("x509", "-in", cert, "-noout", "-checkend", str(14 * 86400))
    for host in identities[role]:
        openssl("verify", "-purpose", "sslserver", "-verify_hostname", host, "-CAfile", trust,
                "-untrusted", cert, cert)
    if role in ("master", "volume", "filer", "s3"):
        openssl("verify", "-purpose", "sslclient", "-CAfile", ca, "-untrusted", cert, cert)
        require(openssl("x509", "-in", cert, "-noout", "-subject", "-nameopt", "RFC2253").strip()
                == f"subject=CN={role}".encode(), f"Wrong role CN: {role}")


def require_local():
    require(all(host.endswith(".test") for host in hosts.values()) and env["HTTPS_BIND"].startswith("127.0.0.1:"),
            "Local certificates require .test and loopback")


def local_certificates(create):
    issuer = private / "local-ca.key"
    if create:
        require(not issuer.exists() and not ca.exists(), "Local CA already exists")
        ca.parent.mkdir(exist_ok=True)
        openssl("req", "-x509", "-newkey", "rsa:3072", "-nodes", "-days", "365", "-subj", "/CN=Stud local only",
                "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign,cRLSign", "-keyout", issuer, "-out", ca)
        save(ca, ca.read_text(), 0o644)
        save(runtime / "ca/ingress.pem", ca.read_text(), 0o644)
    for role, dns in identities.items():
        parent = runtime / role
        leaf = parent / str(time.time_ns())
        leaf.mkdir(parents=True)
        key = leaf / "tls.key"
        openssl("req", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-subj", f"/CN={role}",
                "-out", "/tmp/request", "-addext", "subjectAltName=" + ",".join("DNS:" + d for d in dns),
                "-addext", "extendedKeyUsage=serverAuth,clientAuth")
        openssl("x509", "-req", "-in", "/tmp/request", "-CA", ca, "-CAkey", issuer,
                "-copy_extensions", "copy", "-days", "60", "-out", leaf / "tls.crt")
        save(key, key.read_text())
        save(leaf / "tls.crt", (leaf / "tls.crt").read_text(), 0o644)
        verify(role, leaf)
        link = parent / ".next"
        link.symlink_to(leaf.name)
        link.replace(parent / "current")


def main():
    validate()
    action = sys.argv[1]
    if action in ("local-init", "local-renew"):
        require_local()
    if action in ("secrets", "local-init"):
        new_secrets()
    if action in ("local-init", "local-renew"):
        local_certificates(action == "local-init")
    if action in ("local-init", "render", "check"):
        config(action != "check")
    if action in ("local-init", "cert-check", "check", "local-renew"):
        for role in identities:
            verify(role, runtime / role / "current")
    print(action, "OK")


if __name__ == "__main__":
    os.umask(0o022)
    try:
        main()
    except subprocess.CalledProcessError:
        raise SystemExit("OpenSSL check failed, check expiry, CA, SAN and key permissions")
