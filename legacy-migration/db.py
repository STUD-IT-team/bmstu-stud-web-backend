"""PostgreSQL transfer. All queries except pg_restore run in read-only sessions."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile


class CheckFailed(Exception):
    pass


def require(condition, reason):
    if not condition:
        raise CheckFailed(reason)


def env(key):
    value = os.environ.get(key)
    require(value, f"set {key}")
    return value


def private(path):
    path = Path(path)
    require(path.is_file() and not path.stat().st_mode & 0o077, "secret file must be private")
    return str(path.resolve())


def digest(path):
    with open(path, "rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def write_json(path, value):
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as f:
        json.dump(value, f, sort_keys=True, ensure_ascii=False, indent=2)
        f.write("\n")
    os.replace(f.name, path)


def identifier(name):
    require(re.fullmatch(r"[a-zA-Z_][a-zA-Z0-9_]*", name), "unexpected SQL identifier")
    return '"' + name + '"'


def check_process(proc, tool):
    require(proc.returncode == 0, f"{tool} failed ({proc.returncode}), inspect private server logs")


class Database:
    def __init__(self, side):
        def setting(name):
            return env(f"{side}_PG{name}")
        host, port, db = setting("HOST"), setting("PORT"), setting("DATABASE")
        require(re.fullmatch(r"[a-zA-Z0-9_.-]+", host) and port.isdecimal()
                and re.fullmatch(r"[a-zA-Z0-9_-]+", db), f"invalid {side} database identity")
        self.side = side
        self.identity = f"{host.lower()}:{int(port)}/{db}"
        self.params = dict(PATH=os.environ["PATH"], PGHOST=host, PGPORT=port, PGDATABASE=db,
                           PGUSER=setting("USER"), PGPASSFILE=private(setting("PASSFILE")),
                           PGSSLROOTCERT=setting("SSLROOTCERT"), PGSSLMODE="verify-full",
                           PGCONNECT_TIMEOUT="10", PGCLIENTENCODING="UTF8", PGTZ="UTC",
                           PGOPTIONS="-c default_transaction_read_only=on -c bytea_output=hex "
                                     "-c DateStyle=ISO,MDY -c extra_float_digits=3",
                           LC_ALL="C")

    def query(self, sql, *, hashed=False):
        args = ["psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-c", sql]
        with subprocess.Popen(args, env=self.params, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL) as proc:
            if hashed:
                result = hashlib.file_digest(proc.stdout, "sha256").hexdigest()
            else:
                result = proc.stdout.read().decode("utf-8").split("\n")
            proc.wait()
            check_process(proc, f"{self.side} psql")
        return result if hashed else [json.loads(row) for row in result if row]

    def rows(self, sql):
        return self.query(f"SELECT row_to_json(r) FROM ({sql}) r")

    def tables(self):
        unsupported = self.rows("""
            SELECT nspname, relkind FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
            WHERE nspname NOT LIKE 'pg_%' AND nspname <> 'information_schema'
            AND (nspname <> 'public' OR relkind IN ('m','p','f') OR relrowsecurity) LIMIT 1
        """)
        require(not unsupported, "nonstandard schema, partition, RLS or foreign table needs review")
        return [r["name"] for r in self.rows("""
            SELECT relname AS name FROM pg_class WHERE relnamespace='public'::regnamespace
            AND relkind='r' ORDER BY relname COLLATE "C"
        """)]

    def snapshot(self):
        tables = self.tables()
        required = {"member", "mediafile", "club", "club_org", "default_media", "event",
                    "feed", "document", "main_video", "goose_db_version", "category",
                    "encounter", "club_role", "club_photo", "event_member", "event_member_role"}
        require(required <= set(tables), "missing tables or Goose history")
        versions = self.rows("""SELECT DISTINCT ON (version_id) version_id,is_applied
                                FROM public.goose_db_version ORDER BY version_id,id DESC""")
        applied = {v["version_id"] for v in versions if v["is_applied"] and v["version_id"] > 0}
        require(applied in (set(range(1,8)), set(range(1,9))), "expected Goose 001-007 or 001-008")
        for table in ("app_session", "upload_reservation"):
            require((table in tables) == (8 in applied), "incomplete application schema")
        schema = self.rows("""
            SELECT table_name,column_name,ordinal_position,udt_name,is_nullable,column_default
            FROM information_schema.columns WHERE table_schema='public'
            ORDER BY table_name COLLATE "C", ordinal_position
        """)
        # PG18 records NOT NULL in pg_constraint too. Compare it once through is_nullable.
        constraints = self.rows("""
            SELECT conrelid::regclass::text AS relation,conname,contype,convalidated,
                   pg_get_constraintdef(oid) AS definition FROM pg_constraint
            WHERE connamespace='public'::regnamespace AND contype <> 'n' ORDER BY 1,2
        """)
        require(all(c["convalidated"] for c in constraints), "unvalidated constraint")
        fks = self.rows("""
            SELECT a.relname AS child,b.relname AS parent,x.attname AS src,y.attname AS dst,
                   cardinality(c.conkey) AS width
            FROM pg_constraint c JOIN pg_class a ON a.oid=c.conrelid
            JOIN pg_class b ON b.oid=c.confrelid
            JOIN pg_attribute x ON x.attrelid=a.oid AND x.attnum=c.conkey[1]
            JOIN pg_attribute y ON y.attrelid=b.oid AND y.attnum=c.confkey[1]
            WHERE c.contype='f' AND c.connamespace='public'::regnamespace
        """)
        for fk in fks:
            require(fk["width"] == 1, "composite FK needs review")
            a, b, x, y = [identifier(fk[k]) for k in ("child", "parent", "src", "dst")]
            require(not self.rows(f"""SELECT 1 FROM public.{a} c LEFT JOIN public.{b} p
                    ON c.{x}=p.{y} WHERE c.{x} IS NOT NULL AND p.{y} IS NULL LIMIT 1"""),
                    "orphan reference")
        data = {}
        for table in tables:
            relation = "public." + identifier(table)
            # Sorting by the serialized row also covers tables without an integer id.
            data[table] = {
                "count": self.query(f"SELECT count(*) FROM {relation}")[0],
                "sha256": self.query(f"""SELECT to_jsonb(t)::text FROM {relation} t
                                      ORDER BY to_jsonb(t)::text COLLATE "C" """,
                                     hashed=True)}
        sequences = {}
        for s in self.rows("""
            SELECT c.relname AS name, p.seqincrement AS inc, t.relname AS owner,
                   a.attname AS col FROM pg_class c JOIN pg_sequence p ON p.seqrelid=c.oid
            LEFT JOIN pg_depend d ON d.objid=c.oid AND d.classid='pg_class'::regclass
                AND d.deptype IN ('a','i')
            LEFT JOIN pg_class t ON t.oid=d.refobjid
            LEFT JOIN pg_attribute a ON a.attrelid=t.oid AND a.attnum=d.refobjsubid
            WHERE c.relnamespace='public'::regnamespace
        """):
            name = identifier(s["name"])
            state = self.rows(f"SELECT last_value,is_called FROM public.{name}")[0]
            if s["owner"]:
                col, owner = identifier(s["col"]), identifier(s["owner"])
                maximum = self.query(f"SELECT max({col}) FROM public.{owner} HAVING count({col})>0")
                nxt = state["last_value"] + s["inc"] * state["is_called"]
                require(s["inc"] > 0 and (not maximum or nxt > maximum[0]), "sequence behind IDs")
            sequences[s["name"]] = {**s, **state}
        stats = self.rows("""
            SELECT (SELECT count(*) FROM public.club WHERE id=0) AS root,
             (SELECT count(*) FROM public.club WHERE parent_id IS NULL) AS parent_null,
             (SELECT count(*) FROM public.club WHERE parent_id=0) AS parent_zero,
             (SELECT count(*) FROM public.event WHERE club_id<>0 OR main_org<>created_by) AS linked_events,
             (SELECT count(*) FROM public.member WHERE is_admin AND id>0) AS admins,
             (SELECT count(*) FROM public.default_media d JOIN public.mediafile i ON d.media_id=i.id
              WHERE i.id>0 AND i.key<>'') AS valid_defaults,
             (SELECT count(*)-count(DISTINCT login) FROM public.member) AS duplicate_logins,
             (SELECT count(*) FROM public.member WHERE octet_length(hash_password)<>60) AS unusual_hashes,
             (SELECT count(*) FROM public.main_video WHERE current IS NULL) AS null_current
        """)[0]
        require(not stats["duplicate_logins"], "duplicate login")
        stats["pending_uploads"] = data.get("upload_reservation", {}).get("count", 0)
        stats["sessions"] = data.get("app_session", {}).get("count", 0)
        return dict(tables=data, sequences=sequences, columns=schema, constraints=constraints,
                    indexes=self.rows("""SELECT indexname,indexdef FROM pg_indexes
                            WHERE schemaname='public' ORDER BY indexname COLLATE "C" """),
                    stats=stats, goose=self.rows("""SELECT version_id,is_applied
                            FROM public.goose_db_version ORDER BY id"""))

    def inventory(self):
        return dict(identity=self.identity, database=self.rows("""
            SELECT current_setting('server_version') AS version, pg_database_size(datname) AS bytes,
                   pg_encoding_to_char(encoding) AS encoding, datcollate,datctype
            FROM pg_database WHERE datname=current_database()""")[0],
            extensions=self.rows("SELECT extname,extversion FROM pg_extension ORDER BY extname"),
            owners=self.rows("""SELECT DISTINCT tableowner FROM pg_tables
                                  WHERE schemaname='public' ORDER BY tableowner"""))

    def export(self, path):
        require(self.side == "SOURCE" and not path.exists(), "dump already exists or wrong source")
        with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as out:
            try:
                proc = subprocess.run(["pg_dump", "-Fc", "--no-acl", "--no-owner"],
                                      env=self.params, stdout=out, stderr=subprocess.DEVNULL)
                check_process(proc, "pg_dump")
                out.flush()
                os.link(out.name, path)
            finally:
                Path(out.name).unlink()

    def check_empty(self):
        require(self.side == "TARGET", "wrong destination")
        require(not self.tables() and not self.rows("""
            SELECT 1 FROM pg_class WHERE relnamespace='public'::regnamespace
            UNION ALL SELECT 1 FROM pg_proc WHERE pronamespace='public'::regnamespace
            UNION ALL SELECT 1 FROM pg_type WHERE typnamespace='public'::regnamespace
            UNION ALL SELECT 1 FROM pg_roles WHERE rolname=current_user AND rolsuper
        """), "target must be fresh and role must not be superuser")

    def restore(self, path):
        self.check_empty()
        args = ["pg_restore", "--single-transaction", "--exit-on-error", "--no-owner",
                "--no-acl", "--dbname", self.params["PGDATABASE"], str(path)]
        params = dict(self.params, PGOPTIONS="-c default_transaction_read_only=off")
        proc = subprocess.run(args, env=params, stderr=subprocess.DEVNULL)
        check_process(proc, "pg_restore")
