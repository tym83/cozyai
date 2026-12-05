"""Notebook OpenAI-compatible client with per-request Hub credentials."""
import json
import os
import ssl
import urllib.error
import urllib.parse
import urllib.request


class CredentialError(RuntimeError):
    """No request is sent to the gateway when credential refresh fails."""


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _https_url(value):
    parsed = urllib.parse.urlsplit(value)
    if (parsed.scheme != "https" or not parsed.hostname or parsed.username is not None
            or parsed.password is not None or parsed.query or parsed.fragment):
        raise CredentialError("Invalid notebook HTTPS configuration")
    return parsed


def credentials():
    """Read only the access token; never request JupyterHub auth_state."""
    try:
        token_url = os.environ["COZYAI_TOKEN_URL"]
        gateway = os.environ["OPENAI_BASE_URL"]
        tenant = os.environ["COZYAI_TENANT"]
        hub_token = os.environ["JUPYTERHUB_API_TOKEN"]
        _https_url(token_url)
        _https_url(gateway)
        if not tenant or not hub_token or len(hub_token) > 8192 or any(ord(c) < 33 or ord(c) > 126 for c in hub_token):
            raise CredentialError("Invalid notebook credentials")
        opener = urllib.request.build_opener(
            urllib.request.ProxyHandler({}), _NoRedirect(),
            urllib.request.HTTPSHandler(context=ssl.create_default_context()))
        req = urllib.request.Request(token_url, data=b"", method="POST",
                                     headers={"Authorization": "Bearer " + hub_token})
        with opener.open(req, timeout=30) as response:
            raw = response.read(16385)
            if len(raw) > 16384:
                raise CredentialError("Invalid credential response")
        payload = json.loads(raw)
        if (set(payload) != {"access_token", "tenant", "gateway"}
                or payload["tenant"] != tenant or payload["gateway"] != gateway):
            raise CredentialError("Invalid credential response")
        access = payload["access_token"]
        if not isinstance(access, str) or not access or len(access) > 8192 or any(ord(c) < 33 or ord(c) > 126 for c in access):
            raise CredentialError("Invalid access token")
        return access, tenant
    except Exception:
        raise CredentialError("Notebook credentials unavailable; authenticate with the Hub") from None


def openai_client():
    """Construct a client bound to the configured gateway, without request replay."""
    import httpx
    from openai import OpenAI

    gateway = os.environ["OPENAI_BASE_URL"]
    target = _https_url(gateway)

    class GatewayAuth(httpx.Auth):
        def auth_flow(self, request):
            url = urllib.parse.urlsplit(str(request.url))
            path = urllib.parse.unquote(url.path)
            if (url.username is not None or url.password is not None
                    or (url.scheme, url.hostname, url.port or 443) != (target.scheme, target.hostname, target.port or 443)
                    or not path.startswith(target.path.rstrip("/") + "/")
                    or any(segment in (".", "..") for segment in path.split("/"))):
                raise CredentialError("Gateway destination changed")
            access, tenant = credentials()
            request.headers["Authorization"] = "Bearer " + access
            request.headers["X-Tenant"] = tenant
            yield request

    return OpenAI(base_url=gateway, api_key="hub-managed", max_retries=0,
                  http_client=httpx.Client(auth=GatewayAuth(), follow_redirects=False,
                                           trust_env=False, verify=ssl.create_default_context()))
