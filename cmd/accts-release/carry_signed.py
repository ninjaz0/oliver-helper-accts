#!/usr/bin/env python3
"""Keeps the signed releases that clients still have to run in a new release folder.

A deployment replaces the whole folder of releases. A signed release that the
administrator has pushed must not get lost with the old one, or nobody could
update to it any more.

    carry_signed.py <accts.db> <live releases> <new releases>          copy and check
    carry_signed.py <accts.db> <live releases> <new releases> --check  only check

Ends with an error if anything is missing or damaged. The release must then not
go live. A database that has never pushed anything passes.
"""
import base64
import contextlib
import hashlib
import json
import pathlib
import shutil
import sqlite3
import sys


def wanted(db):
    """The builds that are pushed, or were before the last one."""
    with contextlib.closing(sqlite3.connect(pathlib.Path(db).resolve().as_uri() + "?mode=ro", uri=True, timeout=5)) as c:
        if not c.execute("SELECT 1 FROM sqlite_schema WHERE type='table' AND name='meta'").fetchone():
            return []
        row = c.execute("SELECT value FROM meta WHERE key='client_updates'").fetchone()
    policy = json.loads(row[0]) if row else {}
    return sorted({int(policy.get(k) or 0) for k in ("all", "prev", "test", "held")} - {0})


def files(folder, build):
    """The files of a release, with size and digest, from its signed description."""
    raw = json.loads((folder / "signed" / f"{build}.json").read_bytes())
    release = json.loads(base64.b64decode(raw["payload"]))
    if release["build"] != build:
        raise ValueError(f"signed/{build}.json is for build {release['build']}")
    parts = [release.get("macos")] + list((release.get("windows") or {}).values())
    out = {}
    for part in filter(None, parts):
        for f in part["files"]:
            out[f["gzUrl"]] = (f["gzSize"], f["gzSha256"])
        for d in part.get("deltas") or []:
            out[d["patchUrl"]] = (d["patchSize"], d["patchSha256"])
    prefix = "/downloads/"
    for url in out:
        name = url.removeprefix(prefix)
        if not url.startswith(prefix) or ".." in name or name.startswith("/"):
            raise ValueError(f"unexpected address {url}")
    return {url.removeprefix(prefix): v for url, v in out.items()}


def whole(path, size, digest):
    return path.is_file() and path.stat().st_size == size and hashlib.sha256(path.read_bytes()).hexdigest() == digest


def main(args):
    check = "--check" in args
    args = [a for a in args if a != "--check"]
    if len(args) != 3:
        sys.exit(__doc__)
    db, live, new = args[0], pathlib.Path(args[1]), pathlib.Path(args[2])
    builds = wanted(db)
    for build in builds:
        name = pathlib.Path("signed") / f"{build}.json"
        if not check and not (new / name).exists():
            (new / name).parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(live / name, new / name)
        if not (new / name).is_file():
            sys.exit(f"MISSING signed/{build}.json: clients still have to run build {build}")
        if (live / name).exists() and (live / name).read_bytes() != (new / name).read_bytes():
            sys.exit(f"DIFFERENT signed/{build}.json: a signed build must never change")
        for f, (size, digest) in files(new, build).items():
            if not check and not (new / f).exists() and whole(live / f, size, digest):
                (new / f).parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(live / f, new / f)
            if not whole(new / f, size, digest):
                sys.exit(f"MISSING OR DAMAGED {f} of build {build}")
    print("signed releases OK:", ", ".join(map(str, builds)) or "none has been pushed")


if __name__ == "__main__":
    main(sys.argv[1:])
