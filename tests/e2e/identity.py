#!/usr/bin/env python3
"""K6/K7 live probe. Uses only disposable identity-k6-* / tenant-identity-k7-* objects.
Credentials are read from files; evidence contains no tokens or personal data.
"""
import argparse
import base64
import json
import os
import ssl
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path


def request(base, path, token, method="GET", data=None, expected=(200,), context=None):
    req = urllib.request.Request(base.rstrip("/") + path, method=method)
    req.add_header("Authorization", "Bearer " + token)
    if data is not None:
        req.data = json.dumps(data).encode()
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, context=context, timeout=15) as resp:
            code, body = resp.status, resp.read()
    except urllib.error.HTTPError as exc:
        code, body = exc.code, exc.read()
    if code not in expected:
        raise AssertionError(f"{method} {path}: expected {expected}, received {code}")
    return json.loads(body) if body and code < 400 else None


def scim(base, token):
    start = time.monotonic()
    name = "identity-k6-" + uuid.uuid4().hex
    users, groups = [], []
    user_schema = "urn:ietf:params:scim:schemas:core:2.0:User"
    group_schema = "urn:ietf:params:scim:schemas:core:2.0:Group"
    patch_schema = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
    try:
        request(base, "/ServiceProviderConfig", "invalid", expected=(401,))
        request(base, "/ServiceProviderConfig", token)
        u = request(base, "/Users", token, "POST", {"schemas": [user_schema], "userName": name, "active": True}, (201,))
        users.append(u["id"])
        g = request(base, "/Groups", token, "POST", {"schemas": [group_schema], "displayName": name}, (201,))
        groups.append(g["id"])
        request(base, "/Groups/" + g["id"], token, "PATCH", {"schemas": [patch_schema], "Operations": [{"op": "add", "path": "members", "value": u["id"]}]}, (200, 204))
        actual = request(base, "/Groups/" + g["id"] + "?attributes=members", token)
        assert any(m["value"] == u["id"] for m in actual["members"])
        request(base, "/Users/" + u["id"], token, "PATCH", {"schemas": [patch_schema], "Operations": [{"op": "replace", "path": "active", "value": False}]}, (200, 204))
        assert request(base, "/Users/" + u["id"], token)["active"] is False
        elapsed = time.monotonic() - start
        assert elapsed <= 30, f"SCIM provisioning took {elapsed:.2f}s"
        return {"scenario": "K6-SCIM", "seconds": round(elapsed, 3), "result": "pass"}
    finally:
        for ident in groups:
            request(base, "/Groups/" + ident, token, "DELETE", expected=(204,))
        for ident in users:
            request(base, "/Users/" + ident, token, "DELETE", expected=(204,))


def shredding(base, token):
    # Use the mounted transit engine; never modify the seal or another tenant key.
    name = "tenant-identity-k7-" + uuid.uuid4().hex
    prefix = "/v1/cozyai-transit/"
    # OpenBao uses X-Vault-Token. Keep it scoped to this probe's opener.
    class BaoAuth(urllib.request.BaseHandler):
        def http_request(self, req):
            req.add_header("X-Vault-Token", token)
            req.remove_header("Authorization")
            return req
        https_request = http_request
    opener = urllib.request.build_opener(BaoAuth())
    old = urllib.request._opener
    urllib.request.install_opener(opener)
    try:
        request(base, prefix + "keys/" + name, token, "POST", {"type": "aes256-gcm96", "exportable": False, "allow_plaintext_backup": False}, (200, 204))
        plain = base64.b64encode(os.urandom(32)).decode()
        encrypted = request(base, prefix + "encrypt/" + name, token, "POST", {"plaintext": plain})["data"]["ciphertext"]
        decoded = request(base, prefix + "decrypt/" + name, token, "POST", {"ciphertext": encrypted})
        assert decoded["data"]["plaintext"] == plain
        request(base, prefix + "keys/" + name + "/rotate", token, "POST", {}, (200, 204))
        assert request(base, prefix + "decrypt/" + name, token, "POST", {"ciphertext": encrypted})["data"]["plaintext"] == plain
        start = time.monotonic()
        request(base, prefix + "keys/" + name + "/config", token, "POST", {"deletion_allowed": True}, (200, 204))
        request(base, prefix + "keys/" + name, token, "DELETE", expected=(200, 204))
        for _ in range(10):
            request(base, prefix + "decrypt/" + name, token, "POST", {"ciphertext": encrypted}, (400, 404))
        elapsed = time.monotonic() - start
        assert elapsed <= 10
        return {"scenario": "K7-transit", "seconds": round(elapsed, 3), "denials": 10, "result": "pass"}
    finally:
        urllib.request.install_opener(old)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("scenario", choices=["scim", "shredding"])
    parser.add_argument("--url", required=True)
    parser.add_argument("--token-file", type=Path, required=True)
    args = parser.parse_args()
    if not args.url.startswith("https://") and os.environ.get("IDENTITY_CI_LOOPBACK") != "1":
        parser.error("HTTPS required outside isolated CI")
    result = {"scim": scim, "shredding": shredding}[args.scenario](args.url, args.token_file.read_text().strip())
    print(json.dumps(result))
