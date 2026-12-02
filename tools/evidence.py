#!/usr/bin/env python3
"""Create a deterministic, signed evidence archive from an actual scenario run.

Only paths explicitly referenced by run.json are copied. No recursive collection
of cluster dumps (which might contain credentials) is performed.
"""
import argparse
import gzip
import hashlib
import io
import json
import pathlib
import re
import subprocess
import tarfile
import time

CONTROLS = {
    "K5": ("DORA / OCC 2023-17", "Release SBOM, VEX, provenance and scan inventory"),
    "K8": ("Private network and corporate trust", "Private ingress, namespace isolation, CA and proxy injection"),
    "K9": ("FIPS 140-3 and CIS profile", "Frozen Go module, startup self-check, TLS policy, object audit"),
    "K20": ("Pilot release evidence", "Reproducible control matrix and signed archive"),
}


def load_run(root):
    root = pathlib.Path(root).resolve(strict=True)
    data = json.loads((root / "run.json").read_text())
    if data.get("schema") != "cozyai.evidence/v1":
        raise ValueError("unsupported evidence schema")
    if not re.fullmatch(r"[a-f0-9]{40}", data.get("commit", "")):
        raise ValueError("full source commit is required")
    if not data.get("runID") or not data.get("environment") or not data.get("startedAt"):
        raise ValueError("run identity, environment and timestamp are required")
    scenarios = data.get("scenarios", [])
    ids = [s["id"] for s in scenarios]
    if len(ids) != len(set(ids)) or not set(CONTROLS).issubset(ids):
        raise ValueError("duplicate or missing hardening scenarios")
    blobs = {}
    matrix = []
    for s in scenarios:
        if s.get("status") != "passed" or not s.get("artifacts"):
            raise ValueError("every scenario must pass and reference artifacts: " + s["id"])
        for name in s["artifacts"]:
            p = pathlib.PurePosixPath(name)
            if p.is_absolute() or ".." in p.parts or str(p) != name or not p.parts:
                raise ValueError("unsafe artifact path")
            candidate = root.joinpath(*p.parts)
            if any(root.joinpath(*p.parts[:n]).is_symlink() for n in range(1, len(p.parts) + 1)):
                raise ValueError("symlink artifact forbidden")
            candidate.resolve(strict=True).relative_to(root)
            if not candidate.is_file() or candidate.stat().st_size > 128 * 1024 * 1024:
                raise ValueError("artifact is not a bounded regular file")
            payload = candidate.read_bytes()
            if not payload:
                raise ValueError("empty artifact: " + name)
            blobs["artifacts/" + name] = payload
        requirement, mechanism = CONTROLS.get(s["id"], (s.get("requirement"), s.get("mechanism")))
        if not requirement or not mechanism:
            raise ValueError("control mapping required: " + s["id"])
        matrix.append({"requirement": requirement, "mechanism": mechanism,
                       "scenario": s["id"], "artifacts": ["artifacts/" + p for p in s["artifacts"]]})
    blobs["run.json"] = (json.dumps(data, sort_keys=True, indent=2) + "\n").encode()
    blobs["control-matrix.json"] = (json.dumps(matrix, sort_keys=True, indent=2) + "\n").encode()
    return blobs


def pack(root, output, threat_model):
    started = time.monotonic()
    blobs = load_run(root)
    blobs["threat-model.md"] = pathlib.Path(threat_model).read_bytes()
    blobs["SHA256SUMS"] = "".join(hashlib.sha256(v).hexdigest() + "  " + k + "\n"
                                  for k, v in sorted(blobs.items())).encode()
    output = pathlib.Path(output)
    output.parent.mkdir(parents=True, exist_ok=True)
    # Exclusive create prevents accidentally overwriting a reviewed evidence pack.
    with output.open("xb") as raw:
        with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode="w") as archive:
                for name, payload in sorted(blobs.items()):
                    info = tarfile.TarInfo(name)
                    info.size, info.mode, info.mtime = len(payload), 0o644, 0
                    archive.addfile(info, io.BytesIO(payload))
    if time.monotonic() - started > 60:
        raise ValueError("evidence archive generation exceeded 60 seconds")
    return output


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--run-dir", required=True)
    p.add_argument("--output", required=True)
    p.add_argument("--threat-model", default="docs/threat-model.md")
    p.add_argument("--key", help="cosign key URI; omit for workload OIDC identity")
    p.add_argument("--offline", action="store_true", help="key-based signing without public transparency upload")
    a = p.parse_args()
    if a.offline and not a.key:
        p.error("--offline requires --key")
    out = pack(a.run_dir, a.output, a.threat_model)
    command = ["cosign", "sign-blob", "--yes", "--bundle", str(out) + ".sigstore.json"]
    if a.key:
        command += ["--key", a.key]
    if a.offline:
        command += ["--tlog-upload=false"]
    # No success is reported unless signing succeeds. An unsigned archive left
    # after failure is not a release artifact and must not be published.
    subprocess.run(command + [str(out)], check=True)
    print(out)


if __name__ == "__main__":
    main()
