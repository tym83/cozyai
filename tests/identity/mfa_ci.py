#!/usr/bin/env python3
"""Real Keycloak browser MFA and PKCE test, isolated CI fixture only."""
import base64
import hashlib
import hmac
import json
import os
import ssl
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import struct
import time
import urllib.parse
import urllib.request
import uuid
from playwright.sync_api import sync_playwright

BASE = "https://localhost:8443"
REALM = BASE + "/realms/cozyai"
REDIRECT = "https://localhost:9443/callback"


def form(url, values):
    with urllib.request.urlopen(url, urllib.parse.urlencode(values).encode(), timeout=10) as response:
        return json.load(response)


def totp(secret):
    digest = hmac.new(base64.b32decode(secret), struct.pack(">Q", int(time.time()) // 30), hashlib.sha1).digest()
    offset = digest[-1] & 15
    return f"{(struct.unpack('>I', digest[offset:offset+4])[0] & 0x7fffffff) % 1000000:06d}"


if __name__ == "__main__":
    assert os.environ.get("GITHUB_ACTIONS") == "true"
    admin = form(BASE + "/realms/master/protocol/openid-connect/token", {"grant_type": "password", "client_id": "admin-cli", "username": "admin", "password": "ci-only-password"})["access_token"]
    secret = base64.b32encode(os.urandom(20)).decode()
    name = "identity-mfa-" + uuid.uuid4().hex
    body = {"username": name, "enabled": True, "firstName": "Fixture", "lastName": "Identity", "email": name + "@example.invalid", "emailVerified": True, "requiredActions": [], "groups": ["/identity-ci"], "credentials": [
        {"type": "password", "value": "ci-only-operator-password", "temporary": False},
        {"type": "otp", "secretData": json.dumps({"value": secret}), "credentialData": json.dumps({"subType": "totp", "secretEncoding": "BASE32", "digits": 6, "counter": 0, "period": 30, "algorithm": "HmacSHA1"})}
    ]}
    req = urllib.request.Request(BASE + "/admin/realms/cozyai/users", data=json.dumps(body).encode(), headers={"Authorization": "Bearer " + admin, "Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=10) as response:
        assert response.status == 201
        location = response.headers["Location"]
    # The realm's default enrollment action is assigned on creation, even when
    # a fixture already imports a valid OTP credential. Explicitly mark it enrolled.
    req = urllib.request.Request(location, method="PUT", data=json.dumps({"requiredActions": []}).encode(), headers={"Authorization": "Bearer " + admin, "Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=10) as response:
        assert response.status == 204
    class Callback(BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.end_headers()
            self.wfile.write(b"callback")
        def log_message(self, *_):
            pass  # Do not log authorization codes in callback query strings.
    callback_server = ThreadingHTTPServer(("127.0.0.1", 9443), Callback)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain("/tmp/identity-ci/tls.crt", "/tmp/identity-ci/tls.key")
    callback_server.socket = tls.wrap_socket(callback_server.socket, server_side=True)
    threading.Thread(target=callback_server.serve_forever, daemon=True).start()
    try:
        verifier = base64.urlsafe_b64encode(os.urandom(48)).decode().rstrip("=")
        challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
        query = urllib.parse.urlencode({"client_id": "cozyai", "redirect_uri": REDIRECT, "response_type": "code", "scope": "openid", "code_challenge": challenge, "code_challenge_method": "S256", "state": "ci-mfa"})
        with sync_playwright() as p:
            browser = p.chromium.launch()
            page = browser.new_page(ignore_https_errors=True)
            page.goto(REALM + "/protocol/openid-connect/auth?" + query)
            page.locator("#username").fill(name)
            page.locator("#password").fill("ci-only-operator-password")
            page.locator("#kc-login").click()
            page.locator("#otp").wait_for()
            assert "code=" not in page.url, "password alone issued an authorization code"
            page.locator("#otp").fill("not-an-otp")
            page.locator("#kc-login").click()
            page.locator("#otp").wait_for()
            assert "code=" not in page.url, "invalid OTP accepted"
            page.locator("#otp").fill(totp(secret))
            page.locator("#kc-login").click()
            try:
                page.wait_for_url(lambda url: url.startswith(REDIRECT + "?"), timeout=10000)
            except Exception:
                print(json.dumps({"diagnostic": "MFA navigation", "path": urllib.parse.urlparse(page.url).path, "title": page.title(), "headings": page.locator("h1").all_text_contents(), "inputNames": page.locator("input").evaluate_all("xs => xs.map(x => x.name)"), "errors": page.locator("#input-error-otp, #input-error, .pf-v5-c-alert__title").all_text_contents()}))
                raise
            callback = urllib.parse.parse_qs(urllib.parse.urlparse(page.url).query)
            assert callback["state"] == ["ci-mfa"]
            token = form(REALM + "/protocol/openid-connect/token", {"grant_type": "authorization_code", "client_id": "cozyai", "redirect_uri": REDIRECT, "code": callback["code"][0], "code_verifier": verifier})["access_token"]
            claims = json.loads(base64.urlsafe_b64decode(token.split(".")[1] + "=="))
            assert claims["acr"] == "urn:cozyai:mfa", "unexpected assurance: " + str(claims.get("acr"))
            assert "/identity-ci" in claims["groups"], "fixture group absent"
            assert claims["exp"] - claims["iat"] <= 300
            browser.close()
        print(json.dumps({"scenario": "K6-browser-MFA", "passwordOnlyDenied": True, "badOTPDenied": True, "pkce": True, "result": "pass"}))
    finally:
        callback_server.shutdown()
        callback_server.server_close()
        req = urllib.request.Request(location, method="DELETE", headers={"Authorization": "Bearer " + admin})
        with urllib.request.urlopen(req, timeout=10) as response:
            assert response.status == 204
