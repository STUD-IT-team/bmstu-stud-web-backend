#!/usr/bin/env python3
"""Independent, one-way PostgreSQL and S3 transfer windows."""
import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

from db import CheckFailed, Database, digest, env, require, write_json
import objects


def confirm(args, destination):
    if args.dry_run:
        return
    require(args.confirm == destination == env("ALLOWED_TARGET"),
            "confirm exact destination and set ALLOWED_TARGET")
    require(args.frozen, "confirm no writers using --frozen")


def database(args, source, work):
    dump, receipt = work / "database.dump", work / "export.json"
    info = source.inventory()
    summary = {"source": info["identity"], "version": info["database"]["version"],
               "free_local_bytes": shutil.disk_usage(work).free,
               "pg_dump": subprocess.check_output(["pg_dump", "--version"], text=True).strip()}
    if args.step == "preflight":
        snap = source.snapshot()
        write_json(work / "inventory.json", {"inventory": info, "snapshot": snap})
        return dict(summary, bytes=info["database"]["bytes"], tables=len(snap["tables"]), **snap["stats"])
    if args.step == "export-db":
        require(not receipt.exists() and not dump.exists(), "use a fresh directory")
        snap = source.snapshot()
        if not args.dry_run:
            require(args.frozen, "confirm no writers using --frozen")
            source.export(dump)
            require(snap == source.snapshot(), "source changed during export, discard run")
            summary["sha256"] = digest(dump)
            write_json(receipt, dict(summary, inventory=info, snapshot=snap))
        return summary
    target = Database("TARGET")
    require(target.identity != source.identity, "same database")
    target_info = target.inventory()
    summary["target"] = target.identity
    for field in ("encoding", "datcollate", "datctype"):
        require(info["database"][field] == target_info["database"][field], "different " + field)
    require([e["extname"] for e in info["extensions"]] == ["plpgsql"],
            "review nonstandard extensions before restore")
    record = json.loads(receipt.read_text())
    require(record["source"] == source.identity and digest(dump) == record["sha256"],
            "wrong source or invalid dump hash")
    require(record["snapshot"] == source.snapshot(), "source drift, repeat export")
    if args.step == "restore-db":
        confirm(args, target.identity)
        target.check_empty()
        if args.dry_run:
            return summary
        target.restore(dump)
    actual = target.snapshot()
    write_json(work / "restored.json", dict(inventory=target.inventory(), snapshot=actual))
    changed = [key for key, value in actual.items() if record["snapshot"].get(key) != value]
    require(not changed, "database mismatch in " + ", ".join(changed) + ", compare private snapshots")
    return dict(summary, verified_tables=len(actual["tables"]), sha256=record["sha256"])


def storage(args, source, work):
    pending = 0
    if "upload_reservation" in source.tables():
        pending = source.query("SELECT count(*) FROM public.upload_reservation")[0]
    rows = objects.manifest(source)
    _, stats, errors, conflicts = objects.index(rows)
    path = work / "manifest.json"
    write_json(path, dict(source=source.identity, rows=rows, invalid=errors, conflicts=conflicts))
    summary = dict(stats, manifest_sha256=digest(path), pending_uploads=pending)
    if pending and args.step == "copy-objects" and not args.dry_run:
        require(args.reviewed_pending == pending, "review outstanding upload reservations before copy")
    if args.step == "manifest" or errors or conflicts:
        return summary, not errors and not conflicts
    src, dst = objects.endpoint("SOURCE"), objects.endpoint("TARGET")
    require(src != dst, "same S3 endpoint")
    copy = args.step == "copy-objects"
    if copy:
        confirm(args, dst)
    buckets = {env(key) for key in objects.MAPPING.values()}
    require(len(buckets) == 3, "expected three separate buckets")
    summary.update(source=src, target=dst)
    summary.update(objects.reconcile(rows, buckets, objects.client("SOURCE"), objects.client("TARGET"),
                                     work / "objects.json", copy=copy and not args.dry_run))
    require(rows == objects.manifest(source), "manifest changed, repeat verification")
    ok = objects.passed(summary) and (not pending or args.reviewed_pending == pending)
    if args.step == "cutover-check" and ok:
        require(args.frozen, "confirm no writers using --frozen")
        summary["public_verified"] = objects.check_public(json.loads((work / "objects.json").read_text()))
        require(rows == objects.manifest(source), "manifest changed during ingress checks")
    return summary, ok


def run():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("step", choices=("preflight", "export-db", "restore-db", "verify-db",
                                         "manifest", "copy-objects", "verify-objects", "cutover-check"))
    parser.add_argument("--work", type=Path, required=True)
    parser.add_argument("--confirm")
    parser.add_argument("--reviewed-pending", type=int, help="number of outstanding reservations reviewed under freeze")
    parser.add_argument("--frozen", action="store_true")
    parser.add_argument("--dry-run", action="store_true", help="no dump or target writes, still creates reports")
    args = parser.parse_args()
    os.umask(0o077)
    work = args.work
    work.mkdir(parents=True, exist_ok=True, mode=0o700)
    require(not work.is_symlink() and not work.stat().st_mode & 0o077, "work directory must be private")
    source = Database("SOURCE")
    if args.step in ("preflight", "export-db", "restore-db", "verify-db"):
        summary, ok = database(args, source, work), True
    else:
        summary, ok = storage(args, source, work)
    entry = dict(time=datetime.now(timezone.utc).isoformat(), step=args.step, dry_run=args.dry_run,
                 frozen=args.frozen, ok=ok, **summary)
    with (work / "steps.jsonl").open("a") as out:
        print(json.dumps(entry), file=out)
    print(json.dumps(entry))
    return 0 if ok else 1


if __name__ == "__main__":
    try:
        sys.exit(run())
    except Exception as exc:
        # SDK and OS exceptions may include raw keys, SQL, paths or credentials.
        reason = str(exc) if isinstance(exc, CheckFailed) else type(exc).__name__
        print(f"Stopped: {reason}", file=sys.stderr)
        sys.exit(2)
