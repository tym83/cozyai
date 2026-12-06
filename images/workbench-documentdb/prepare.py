#!/usr/bin/env python3
"""Prepare pinned DocumentDB source without PostGIS and with primary-only gateway startup.

This excludes geospatial indexes and delays gateway startup until recovery finishes.
License notices remain intact; startup ordering does not provide live fencing. It is source
preparation, not a complete database image or runtime qualification claim.
"""
import argparse
import hashlib
import io
import json
import os
import pathlib
import stat
import tarfile
import tempfile

REVISION = "965b6e7ad1c49aefb983a412a3fea0ff637cd7f1"
ARCHIVE_SHA256 = "5257602e6f98043c099c5226a082ab502ed78b6c275410848e7795d6668a28ab"
CONTROL = "pg_documentdb/documentdb.control"
SQL = "pg_documentdb/sql/operators/"
GATEWAY = "pg_documentdb_gw_host/src/bgworker.rs"
GATEWAY_START = ".set_start_time(BgWorkerStartTime::ConsistentState)"
HASHES = {
    "LICENSE": "4a5022bc08cb0fec6eeba740883d56ee41e0a3ae4018925c5afc8b1c4d82216f",
    GATEWAY: "fd45a14c5f0de490731905175b14a578a698d6c1f705e038007afea1f461c467",
    CONTROL: "42184ed2c6a943b70078e8d1a8892862f0a929c763dd6aa0eced0ef70524ad62",
    SQL + "bson_gist_geospatial_op_classes--0.16-0.sql": "e01c0d2f48fafc104c5af2568b45f1fb6474308d7c9bc79ac1068485e224a06d",
    SQL + "bson_gist_geospatial_op_classes_members--0.16-0.sql": "80dca0a2c18ced9c027f7dfdb8a9156adefb0b08f5e75217748ba155fa34085d",
    SQL + "bson_gist_geospatial_op_classes_members--0.18-0.sql": "232e41a56e871b5237d33eda8d63038d5e569608d263b9b725b249db7a71d022",
}
REQUIRES = "requires = 'documentdb_core, pg_cron, tsm_system_rows, vector, postgis'"
EXCLUDED = b"-- Geospatial indexes are excluded from the CozyAI DocumentDB build.\n"


def bounded_regular(path, limit):
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(descriptor, "rb") as handle:
        if not stat.S_ISREG(os.fstat(handle.fileno()).st_mode):
            raise ValueError("regular source file required")
        data = handle.read(limit + 1)
    if not data or len(data) > limit:
        raise ValueError("invalid source size")
    return data


def patch_source(root):
    contents = {}
    # Validate the entire edit set before changing any file.
    for name, expected in HASHES.items():
        data = bounded_regular(root / name, 1024 * 1024)
        if hashlib.sha256(data).hexdigest() != expected:
            raise ValueError("source drift requires review")
        contents[name] = data
    control = contents[CONTROL].decode()
    if control.count(REQUIRES) != 1:
        raise ValueError("unexpected extension dependency declaration")
    gateway = contents[GATEWAY].decode()
    if gateway.count(GATEWAY_START) != 1:
        raise ValueError("unexpected gateway worker startup declaration")
    gateway = gateway.replace(GATEWAY_START, GATEWAY_START.replace("ConsistentState", "RecoveryFinished"))
    control = control.replace(REQUIRES, REQUIRES.replace(", postgis", ""))
    (root / CONTROL).write_text(control, encoding="utf-8")
    (root / GATEWAY).write_text(gateway, encoding="utf-8")
    for name in HASHES:
        if name.startswith(SQL):
            (root / name).write_bytes(EXCLUDED)
    receipt = {"component": "documentdb", "version": "1.2-0", "revision": REVISION,
               "archive_sha256": ARCHIVE_SHA256, "reviewed_files": HASHES,
               "scope": "no-postgis-source-preparation", "geospatial_indexes": "excluded",
               "gateway_worker_start": "RecoveryFinished", "live_demotion_fencing": "separately_required",
               "license_notices": "retained", "runtime_and_image_qualification": "required"}
    (root / "cozyai-source-receipt.json").write_text(json.dumps(receipt, sort_keys=True) + "\n", encoding="utf-8")


def prepare(archive, destination):
    archive, destination = pathlib.Path(archive), pathlib.Path(destination)
    if destination.exists() or destination.is_symlink():
        raise ValueError("destination must not exist")
    data = bounded_regular(archive, 128 * 1024 * 1024)
    if hashlib.sha256(data).hexdigest() != ARCHIVE_SHA256:
        raise ValueError("archive digest mismatch")
    destination.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".documentdb-prepare-", dir=destination.parent) as stage:
        with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as source:
            source.extractall(stage, filter="data")
        children = list(pathlib.Path(stage).iterdir())
        if len(children) != 1 or not children[0].is_dir() or children[0].is_symlink():
            raise ValueError("unexpected archive layout")
        patch_source(children[0])
        children[0].rename(destination)


if __name__ == "__main__":
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument("--archive", required=True)
    flags.add_argument("--destination", required=True)
    args = flags.parse_args()
    prepare(args.archive, args.destination)
