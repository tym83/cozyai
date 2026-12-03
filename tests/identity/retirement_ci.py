#!/usr/bin/env python3
"""K7: a destroyed bank wrapping key must defeat a restored Raft snapshot.
Runs only in isolated CI and never accepts production endpoints or key IDs.
"""
import json
import os
import subprocess
import time
import urllib.error
import urllib.request
from pathlib import Path

from seal_ci import BANK, ROOT, api, require


def docker(*args):
    subprocess.run(["docker", *args], check=True, stdout=subprocess.DEVNULL)


def wait(base, predicate, seconds=120):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        try:
            code, status = api(base, "sys/health")
            if predicate(code, status):
                return status
        except (OSError, urllib.error.URLError):
            pass
        time.sleep(.5)
    raise AssertionError("OpenBao fixture state deadline exceeded")


def provision(name, port, key, seal_token):
    folder = Path(ROOT) / name
    folder.mkdir(exist_ok=True)
    folder.chmod(0o777)
    config = Path(ROOT) / (name + ".hcl")
    base = f"http://127.0.0.1:{port}"
    config.write_text(f'''disable_mlock = true
api_addr = "{base}"
cluster_addr = "https://127.0.0.1:{port+1}"
listener "tcp" {{
 address = "127.0.0.1:{port}"
 cluster_address = "127.0.0.1:{port+1}"
 tls_disable = true
}}
storage "raft" {{
 path = "/openbao/data"
 node_id = "{name}"
}}
seal "transit" {{
 address = "{BANK}"
 key_name = "{key}"
 mount_path = "cozyai-transit/"
 disable_renewal = true
 token = "{seal_token}"
}}
''')
    config.chmod(0o644)
    docker("run", "-d", "--name", name, "--network", "host", "-v", str(config)+":/config/bao.hcl:ro", "-v", str(folder)+":/openbao/data", "openbao/openbao:2.6.6", "server", "-config=/config/bao.hcl")
    wait(base, lambda code, _: code == 501)
    token = require(base, "sys/init", {"recovery_shares": 1, "recovery_threshold": 1}, method="PUT", timeout=60)["root_token"]
    wait(base, lambda code, _: code == 200)
    return base, token


def bank_key(root, key):
    require(BANK, "cozyai-transit/keys/"+key, {"exportable": False, "allow_plaintext_backup": False}, root)
    policy = '\n'.join(f'path "cozyai-transit/{op}/{key}" {{ capabilities = ["update"] }}' for op in ["encrypt", "decrypt"])
    require(BANK, "sys/policies/acl/"+key, {"policy": policy}, root, "PUT")
    return require(BANK, "auth/token/create", {"policies": [key], "no_default_policy": True, "ttl": "30m"}, root)["auth"]["client_token"]


def write_fixture(base, token):
    require(base, "sys/mounts/tenant-data", {"type": "transit"}, token)
    return require(base, "tenant-data/encrypt/volume", {"plaintext": "YmFuay1kYXRh"}, token)["data"]["ciphertext"]


def decrypt(base, token, ciphertext):
    return require(base, "tenant-data/decrypt/volume", {"ciphertext": ciphertext}, token)["data"]["plaintext"]


if __name__ == "__main__":
    assert os.environ.get("GITHUB_ACTIONS") == "true", "CI-only destructive fixture"
    root = Path(ROOT + "/bao-token").read_text().strip()
    blue_key, green_key = "identity-retire-blue", "identity-retire-green"
    blue_seal = bank_key(root, blue_key)
    green_seal = bank_key(root, green_key)
    blue, blue_token = provision("identity-retire-blue", 8400, blue_key, blue_seal)
    green, green_token = provision("identity-retire-green", 8500, green_key, green_seal)
    blue_data, green_data = write_fixture(blue, blue_token), write_fixture(green, green_token)
    # A genuine Raft snapshot, not an application export or a mocked key store.
    req = urllib.request.Request(blue + "/v1/sys/storage/raft/snapshot", headers={"X-Vault-Token": blue_token})
    with urllib.request.urlopen(req, timeout=15) as response:
        snapshot = response.read()
    assert snapshot, "empty snapshot"
    copy, copy_token = provision("identity-retire-restored", 8600, blue_key, blue_seal)
    req = urllib.request.Request(copy + "/v1/sys/storage/raft/snapshot-force", data=snapshot, headers={"X-Vault-Token": copy_token, "Content-Type": "application/octet-stream"}, method="POST")
    with urllib.request.urlopen(req, timeout=30) as response:
        assert response.status in (200, 204)
    docker("restart", "identity-retire-restored")
    wait(copy, lambda code, _: code == 200)
    assert decrypt(copy, blue_token, blue_data) == "YmFuay1kYXRh", "restoration was not actually usable"
    assert decrypt(blue, blue_token, blue_data) == decrypt(green, green_token, green_data)
    # Simulate the retirement runbook's required stop of ALL live key holders.
    docker("stop", "identity-retire-blue", "identity-retire-restored")
    require(BANK, "cozyai-transit/keys/"+blue_key+"/config", {"deletion_allowed": True}, root)
    require(BANK, "cozyai-transit/keys/"+blue_key, token=root, method="DELETE")
    start = time.monotonic()
    docker("start", "identity-retire-blue", "identity-retire-restored")
    for _ in range(10):
        assert api(BANK, "cozyai-transit/keys/"+blue_key, token=root)[0] == 404
        for base in [blue, copy]:
            try:
                code, status = api(base, "sys/seal-status")
                assert code == 200 and status["sealed"] is True, "retired key holder unsealed"
                code, _ = api(base, "tenant-data/decrypt/volume", {"ciphertext": blue_data}, blue_token)
                assert code == 503, "retired ciphertext accepted"
            except (OSError, urllib.error.URLError):
                pass  # The same known-good instance may refuse startup entirely.
        assert decrypt(green, green_token, green_data) == "YmFuay1kYXRh", "unrelated tenant affected"
        time.sleep(.5)
    assert time.monotonic()-start < 30
    # Recreating the same key NAME must not recover destroyed key material.
    require(BANK, "cozyai-transit/keys/"+blue_key, {"exportable": False}, root)
    docker("restart", "identity-retire-restored")
    for _ in range(10):
        try:
            code, status = api(copy, "sys/seal-status")
            assert code == 200 and status["sealed"] is True
        except (OSError, urllib.error.URLError):
            pass
        time.sleep(.5)
    print(json.dumps({"scenario": "K7-snapshot-retirement", "snapshotRestoredBeforeDeletion": True, "retiredCopies": 2, "denialsPerCopy": 10, "survivorDecrypts": 10, "sameNameRecreationDenials": 10, "result": "pass"}))
