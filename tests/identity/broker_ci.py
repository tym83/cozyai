#!/usr/bin/env python3
"""Real OIDC/SAML brokering against an isolated upstream Keycloak realm.
The upstream is a protocol fixture, not a claim of vendor certification.
"""
import base64
import hashlib
import json
import os
import ssl
import subprocess
import threading
import time
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import yaml
from playwright.sync_api import sync_playwright
from mfa_ci import BASE, REALM, REDIRECT, form, totp


class Admin:
    def __init__(self):
        self.token = form(BASE + "/realms/master/protocol/openid-connect/token", {
            "grant_type": "password", "client_id": "admin-cli",
            "username": "admin", "password": "ci-only-password"})["access_token"]

    def call(self, path, data=None, method=None):
        request = urllib.request.Request(BASE + "/admin/realms/" + path,
            data=json.dumps(data).encode() if data is not None else None,
            method=method, headers={"Authorization": "Bearer " + self.token,
                                    "Content-Type": "application/json"})
        with urllib.request.urlopen(request, timeout=15) as response:
            body = response.read()
            return json.loads(body) if body else response.headers.get("Location", "")

    def certificate(self, realm):
        keys = self.call(realm + "/keys")["keys"]
        return next(k["certificate"] for k in keys if k.get("algorithm") == "RS256" and k["status"] == "ACTIVE")


def provision(admin):
    upstream = BASE + "/realms/identity-upstream"
    admin.call("", {"realm": "identity-upstream", "enabled": True, "sslRequired": "all",
                    "registrationAllowed": False})
    password = "ci-only-upstream-password"
    user_url = admin.call("identity-upstream/users", {
        "username": "bank-user", "enabled": True, "email": "bank@example.invalid",
        "emailVerified": True, "firstName": "Bank", "lastName": "Fixture",
        "credentials": [{"type": "password", "value": password, "temporary": False}]})
    upstream_id = user_url.rsplit("/", 1)[1]
    providers, mappers, credentials, links = [], [], {}, []
    for protocol in ["oidc", "saml"]:
        alias = "bank-" + protocol
        callback = REALM + "/broker/" + alias + "/endpoint"
        if protocol == "oidc":
            admin.call("identity-upstream/clients", {
                "clientId": "broker-oidc", "enabled": True, "protocol": "openid-connect",
                "secret": "ci-only-broker-secret", "publicClient": False,
                "standardFlowEnabled": True, "directAccessGrantsEnabled": False,
                "redirectUris": [callback], "protocolMappers": [{
                    "name": "bank-groups", "protocol": "openid-connect",
                    "protocolMapper": "oidc-hardcoded-claim-mapper",
                    "config": {"claim.name": "bank_groups", "claim.value": "bank-developers",
                               "jsonType.label": "String", "id.token.claim": "true",
                               "access.token.claim": "true"}}]})
            config = {"clientId": "broker-oidc", "clientSecret": "ci-only-broker-secret",
                      "authorizationUrl": upstream + "/protocol/openid-connect/auth",
                      "tokenUrl": upstream + "/protocol/openid-connect/token",
                      "jwksUrl": upstream + "/protocol/openid-connect/certs",
                      "issuer": upstream, "defaultScope": "openid profile email"}
            mapper_id, selector = "oidc-advanced-group-idp-mapper", "claims"
            external_id = upstream_id
        else:
            admin.call("identity-upstream/clients", {
                "clientId": REALM, "enabled": True, "protocol": "saml",
                "redirectUris": [callback], "attributes": {
                    "saml.assertion.signature": "true", "saml.server.signature": "true",
                    "saml.client.signature": "true", "saml.signature.algorithm": "RSA_SHA256",
                    "saml.signing.certificate": admin.certificate("cozyai"),
                    "saml.force.post.binding": "true", "saml_name_id_format": "username",
                    "saml_force_name_id_format": "true"},
                "protocolMappers": [{"name": "bank-groups", "protocol": "saml",
                    "protocolMapper": "saml-hardcode-attribute-mapper",
                    "config": {"attribute.name": "bank_groups", "attribute.value": "bank-developers",
                               "attribute.nameformat": "Basic"}}]})
            config = {"singleSignOnServiceUrl": upstream + "/protocol/saml",
                      "singleLogoutServiceUrl": upstream + "/protocol/saml",
                      "signingCertificate": admin.certificate("identity-upstream"),
                      "postBindingResponse": "true", "postBindingAuthnRequest": "true",
                      "signatureAlgorithm": "RSA_SHA256",
                      "nameIDPolicyFormat": "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified"}
            mapper_id, selector = "saml-advanced-group-idp-mapper", "attributes"
            external_id = "bank-user"
        providers.append({"alias": alias, "protocol": protocol, "config": config})
        mappers.append({"name": alias + "-groups", "identityProviderAlias": alias,
                        "identityProviderMapper": mapper_id, "config": {
                            "syncMode": "FORCE", "group": "/identity-ci",
                            selector: json.dumps([{"key": "bank_groups", "value": "bank-developers"}])}})
        secret = base64.b32encode(os.urandom(20)).decode()
        credentials[alias] = secret
        user = admin.call("cozyai/users", {
            "username": alias + "-user", "enabled": True, "email": alias + "@example.invalid",
            "emailVerified": True, "firstName": "Broker", "lastName": "Fixture",
            "credentials": [{"type": "otp", "secretData": json.dumps({"value": secret}),
                "credentialData": json.dumps({"subType": "totp", "secretEncoding": "BASE32",
                    "digits": 6, "counter": 0, "period": 30, "algorithm": "HmacSHA1"})}]})
        links.append((user.rsplit("/", 1)[1], alias, external_id))
        # Set the link after providers are installed below, on an already enrolled user.
        admin.call("cozyai/users/" + user.rsplit("/", 1)[1], {"requiredActions": []}, "PUT")
    values = {"identity": {"keycloak": {"enabled": True, "url": BASE,
        "providers": providers, "identityProviderMappers": mappers,
        "redirectURIs": [REDIRECT], "groups": [{"name": "identity-ci"}]}}}
    path = Path("/tmp/identity-ci/broker-values.json")
    path.write_text(json.dumps(values))
    rendered = subprocess.check_output(["helm", "template", "bank", "charts/cozyai-platform",
                                        "-f", str(path)], text=True)
    realm = next(json.loads(r["data"]["realm.json"]) for r in yaml.safe_load_all(rendered)
                 if r and r.get("metadata", {}).get("name") == "cozyai-keycloak-realm")
    for provider in realm["identityProviders"]:
        admin.call("cozyai/identity-provider/instances", provider)
    for user_id, alias, external_id in links:
        admin.call("cozyai/users/" + user_id + "/federated-identity/" + alias,
                   {"identityProvider": alias, "userId": external_id, "userName": "bank-user"})
    for mapper in realm["identityProviderMappers"]:
        admin.call("cozyai/identity-provider/instances/" + mapper["identityProviderAlias"] + "/mappers", mapper)
    return credentials, password


class Callback(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"callback")
    def log_message(self, *_):
        pass


def login(browser, alias, secret, password):
    # A fresh context prevents a previous broker/OTP session masking a bypass.
    context = browser.new_context(ignore_https_errors=True)
    page = context.new_page()
    verifier = base64.urlsafe_b64encode(os.urandom(48)).decode().rstrip("=")
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
    state = os.urandom(16).hex()
    query = urllib.parse.urlencode({"client_id": "cozyai", "redirect_uri": REDIRECT,
        "response_type": "code", "scope": "openid", "code_challenge": challenge,
        "code_challenge_method": "S256", "state": state})
    page.goto(REALM + "/protocol/openid-connect/auth?" + query)
    page.locator("#social-" + alias).click()
    page.locator("#username").fill("bank-user")
    page.locator("#password").fill(password)
    page.locator("#kc-login").click()
    page.locator("#otp").wait_for(timeout=15000)
    assert "/realms/cozyai/" in page.url and "code=" not in page.url
    page.locator("#otp").fill("not-an-otp")
    page.locator("#kc-login").click()
    page.locator("#otp").wait_for()
    assert "code=" not in page.url
    page.locator("#otp").fill(totp(secret))
    page.locator("#kc-login").click()
    page.wait_for_url(lambda url: url.startswith(REDIRECT + "?"), timeout=15000)
    callback = urllib.parse.parse_qs(urllib.parse.urlparse(page.url).query)
    assert callback["state"] == [state]
    token = form(REALM + "/protocol/openid-connect/token", {"grant_type": "authorization_code",
        "client_id": "cozyai", "redirect_uri": REDIRECT, "code": callback["code"][0],
        "code_verifier": verifier})["access_token"]
    claims = json.loads(base64.urlsafe_b64decode(token.split(".")[1] + "=="))
    assert claims["acr"] == "urn:cozyai:mfa"
    assert "/identity-ci" in claims["groups"], "upstream group not mapped"
    assert claims["exp"] - claims["iat"] <= 300
    context.close()


if __name__ == "__main__":
    assert os.environ.get("GITHUB_ACTIONS") == "true", "CI-only fixture"
    admin = Admin()
    credentials, password = provision(admin)
    server = ThreadingHTTPServer(("127.0.0.1", 9443), Callback)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain("/tmp/identity-ci/tls.crt", "/tmp/identity-ci/tls.key")
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        with sync_playwright() as p:
            browser = p.chromium.launch()
            for alias, secret in credentials.items():
                start = time.monotonic()
                login(browser, alias, secret, password)
                elapsed = time.monotonic() - start
                assert elapsed < 60
                print(json.dumps({"scenario": "K6-broker", "protocol": alias,
                    "groupMapped": True, "passwordOnlyDenied": True, "badOTPDenied": True,
                    "seconds": round(elapsed, 3), "result": "pass"}))
            browser.close()
    finally:
        server.shutdown()
        server.server_close()
