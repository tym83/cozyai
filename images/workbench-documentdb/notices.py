#!/usr/bin/env python3
"""Retain source notices for the locked build; this is not a license approval gate."""
import argparse
import hashlib
import json
import pathlib
import re
import tempfile

from prepare import bounded_regular
from licenses import select


def collect(metadata, source, destination, supplements=None):
    source, destination = pathlib.Path(source).resolve(), pathlib.Path(destination)
    if destination.exists() or destination.is_symlink():
        raise ValueError("notice destination must not exist")
    supplements = pathlib.Path(supplements) if supplements is not None else pathlib.Path(__file__).parent / "supplemental-notices"
    manifest = json.loads(bounded_regular(supplements / "manifest.json", 1024 * 1024)) if (supplements / "manifest.json").exists() else {}
    packages = [{"name": "documentdb-source", "license": "MIT", "version": "1.2-0", "manifest_path": str(source / "Cargo.toml"), "source": None}]
    packages += metadata["packages"]
    records, identities = [], set()
    destination.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".notices-", dir=destination.parent) as temporary:
        stage = pathlib.Path(temporary) / "notices"
        stage.mkdir()
        for package in packages:
            selected_license = select(package.get("license"))
            identity = package["name"] + "-" + package["version"]
            if not re.fullmatch(r"[A-Za-z0-9_.+-]{1,200}", identity) or identity in identities:
                raise ValueError("invalid or duplicate package identity")
            identities.add(identity)
            root = pathlib.Path(package["manifest_path"]).resolve().parent
            local = package.get("source") is None and root.is_relative_to(source)
            files = [path for path in root.rglob("*") if path.is_file()
                     and (path.name.upper().startswith(("LICENSE", "LICENCE", "COPYING", "COPYRIGHT", "NOTICE", "UNLICENSE"))
                          or any(part.lower() in ("licenses", "licences") for part in path.relative_to(root).parts[:-1]))
                     and "target" not in path.relative_to(root).parts]
            if package.get("license_file"):
                files.append(root / package["license_file"])
            if not files and local:
                files = [source / "LICENSE"]
            entries, provenance = [], []
            if not files:
                supplement = manifest.get(identity)
                if not supplement or supplement["license"] != package.get("license"):
                    raise ValueError(identity + ": package notices require manual review")
                vcs = json.loads(bounded_regular(root / ".cargo_vcs_info.json", 65536))
                if vcs["git"]["sha1"] != supplement["vcs_revision"]:
                    raise ValueError("notice source revision drift")
                for item in supplement["files"]:
                    name = item["name"]
                    if not re.fullmatch(r"[A-Za-z0-9_.-]{1,150}", name) or name in (".", ".."):
                        raise ValueError("invalid supplementary notice path")
                    data = bounded_regular(supplements / name, 4 * 1024 * 1024)
                    if hashlib.sha256(data).hexdigest() != item["sha256"]:
                        raise ValueError("supplementary notice digest mismatch")
                    target = stage / identity / name
                    target.parent.mkdir(parents=True, exist_ok=True)
                    target.write_bytes(data)
                    entries.append({"path": name, "sha256": item["sha256"]})
                    provenance.append(item)
                if not entries:
                    raise ValueError("empty supplementary notice record")
            for path in sorted(set(files)):
                resolved = path.resolve()
                if not resolved.is_relative_to(root) and not (local and resolved == source / "LICENSE"):
                    raise ValueError("notice escapes package")
                if path.is_symlink():
                    raise ValueError("notice symlink requires review")
                data = bounded_regular(path, 4 * 1024 * 1024)
                relative = str(resolved.relative_to(root)) if resolved.is_relative_to(root) else "LICENSE"
                target = stage / identity / relative
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(data)
                entries.append({"path": relative, "sha256": hashlib.sha256(data).hexdigest()})
            copyrights = []
            for path in root.rglob("*.rs"):
                if "target" in path.relative_to(root).parts or path.is_symlink():
                    continue
                with path.open("rb") as handle:
                    header = handle.read(65536).decode("utf-8", "replace")
                copyrights.extend(str(path.relative_to(root)) + ": " + line
                                  for line in header.splitlines() if "SPDX-FileCopyrightText:" in line)
            if copyrights:
                data = ("\n".join(sorted(set(copyrights))) + "\n").encode()
                (stage / identity / "SPDX-copyrights.txt").write_bytes(data)
                entries.append({"path": "SPDX-copyrights.txt", "sha256": hashlib.sha256(data).hexdigest()})
            records.append({"name": package["name"], "version": package["version"], "authors": package.get("authors", []),
                            "declared_license": package.get("license"), "selected_license": selected_license,
                            "source": package.get("source"),
                            "supplementary_provenance": provenance, "notices": entries})
        (stage / "inventory.json").write_text(json.dumps({"status": "notices_not_license_approval", "packages": records}, indent=2) + "\n")
        stage.rename(destination)


if __name__ == "__main__":
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument("--metadata", required=True)
    flags.add_argument("--source", required=True)
    flags.add_argument("--output", required=True)
    args = flags.parse_args()
    collect(json.loads(pathlib.Path(args.metadata).read_text()), args.source, args.output)
