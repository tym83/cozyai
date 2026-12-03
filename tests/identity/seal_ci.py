#!/usr/bin/env python3
"""CI-only external transit seal recovery test; never targets the workshop cluster."""
import json
import os
import subprocess
import time
import urllib.error
import urllib.request
from pathlib import Path

BANK = "http://127.0.0.1:8200"
PLATFORM = "http://127.0.0.1:8300"
ROOT = "/tmp/identity-ci"


def api(base, path, data=None, token=None, method=None, timeout=5):
    req = urllib.request.Request(base + "/v1/" + path, method=method, data=json.dumps(data).encode() if data is not None else None)
    if token:
        req.add_header("X-Vault-Token", token)
    req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            body = response.read()
            return response.status, json.loads(body) if body else {}
    except urllib.error.HTTPError as exc:
        return exc.code, json.loads(exc.read())


def require(base, path, data=None, token=None, method=None, timeout=5):
    code, result = api(base, path, data, token, method, timeout)
    assert code in (200, 204), f"API {path}: {code}"
    return result


def wait_state(sealed, seconds=120):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        try:
            _, status = api(PLATFORM, "sys/seal-status")
            if status.get("sealed") is sealed:
                return
        except (OSError, urllib.error.URLError):
            pass
        time.sleep(1)
    raise AssertionError("seal state deadline exceeded")


if __name__ == "__main__":
    assert os.environ.get("GITHUB_ACTIONS") == "true", "Docker seal fixture runs only in CI"
    bank_token = Path(ROOT + "/bao-token").read_text().strip()
    require(BANK, "cozyai-transit/keys/identity-seal", {}, bank_token)
    policy = '\n'.join(f'path "cozyai-transit/{op}/identity-seal" {{ capabilities = ["update"] }}' for op in ["encrypt", "decrypt"])
    require(BANK, "sys/policies/acl/identity-seal", {"policy": policy}, bank_token, "PUT")
    credential = require(BANK, "auth/token/create", {"policies": ["identity-seal"], "no_default_policy": True, "ttl": "30m"}, bank_token)["auth"]["client_token"]
    data = Path(ROOT + "/sealed-data")
    data.mkdir(exist_ok=True)
    data.chmod(0o777)
    config = Path(ROOT + "/sealed.hcl")
    config.write_text('''disable_mlock = true
listener "tcp" {
 address = "127.0.0.1:8300"
 tls_disable = true
}
storage "file" { path = "/openbao/data" }
seal "transit" {
 address = "http://127.0.0.1:8200"
 key_name = "identity-seal"
 mount_path = "cozyai-transit/"
 disable_renewal = true
 token = "''' + credential + '''"
}
''')
    config.chmod(0o644)
    subprocess.run(["docker", "run", "-d", "--name", "identity-sealed", "--network", "host", "-v", str(config) + ":/config/sealed.hcl:ro", "-v", str(data) + ":/openbao/data", "openbao/openbao:2.6.6", "server", "-config=/config/sealed.hcl"], check=True, stdout=subprocess.DEVNULL)
    wait_state(True)
    initialized = require(PLATFORM, "sys/init", {"recovery_shares": 1, "recovery_threshold": 1}, method="PUT")
    platform_token = initialized["root_token"]
    wait_state(False)
    require(PLATFORM, "sys/mounts/tenant-transit", {"type": "transit"}, platform_token)
    encrypted = require(PLATFORM, "tenant-transit/encrypt/probe", {"plaintext": "YmFuaw=="}, platform_token)["data"]["ciphertext"]
    subprocess.run(["docker", "restart", "identity-sealed"], check=True, stdout=subprocess.DEVNULL)
    wait_state(False)
    assert require(PLATFORM, "tenant-transit/decrypt/probe", {"ciphertext": encrypted}, platform_token)["data"]["plaintext"] == "YmFuaw=="
    require(BANK, "sys/policies/acl/identity-seal", {"policy": 'path "*" { capabilities = ["deny"] }'}, bank_token, "PUT")
    subprocess.run(["docker", "restart", "identity-sealed"], check=True, stdout=subprocess.DEVNULL)
    for _ in range(10):
        try:
            code, status = api(PLATFORM, "sys/seal-status")
            assert code == 200 and status["sealed"] is True
        except (OSError, urllib.error.URLError):
            pass  # A process refusing startup without its KMS also fails closed.
        time.sleep(1)
    require(BANK, "sys/policies/acl/identity-seal", {"policy": policy}, bank_token, "PUT")
    start = time.monotonic()
    subprocess.run(["docker", "restart", "identity-sealed"], check=True, stdout=subprocess.DEVNULL)
    wait_state(False)
    assert require(PLATFORM, "tenant-transit/decrypt/probe", {"ciphertext": encrypted}, platform_token)["data"]["plaintext"] == "YmFuaw=="
    print(json.dumps({"scenario": "K7-external-seal", "revokedChecks": 10, "recoverySeconds": round(time.monotonic()-start, 3), "result": "pass"}))
