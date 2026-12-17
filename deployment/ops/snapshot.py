"""Offline-only backup of the three SeaweedFS volumes, including LevelDB and mappings."""
import os
from pathlib import Path
import sys
import tarfile

root = Path("/snapshot")
roles = ("master", "volume", "filer")


def dump():
    with tarfile.open(fileobj=sys.stdout.buffer, mode="w|") as archive:
        for role in roles:
            path = root / role
            if not any(path.iterdir()):
                raise SystemExit(f"Empty {role} volume")
            archive.add(path, arcname=role)


def restore():
    for role in roles:
        if any((root / role).iterdir()):
            raise SystemExit(f"Refusing to overwrite {role}")
    with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as archive:
        for member in archive:
            parts = Path(member.name).parts
            if not parts or parts[0] not in roles or not (member.isdir() or member.isfile()):
                raise SystemExit("Unexpected archive member")
            archive.extract(member, root, filter="data")
    for role in roles:
        path = root / role
        if not any(path.iterdir()):
            raise SystemExit(f"Archive missing {role}")
        for item in [path, *path.rglob("*")]:
            os.chown(item, 1000, 1000)


if __name__ == "__main__":
    if sys.argv[1:] == ["dump"]:
        dump()
    elif sys.argv[1:] == ["restore-empty"]:
        restore()
    else:
        raise SystemExit("Choose dump or restore-empty")
