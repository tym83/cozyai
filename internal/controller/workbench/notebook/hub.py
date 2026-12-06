"""Hub-only credential exchange; refresh tokens never leave encrypted auth state."""
import asyncio
import weakref

from jupyterhub.apihandlers.base import APIHandler
from jupyterhub.scopes import needs_scope
from jupyterhub.user import User
from tornado.web import HTTPError

SCOPE = "custom:cozyai:gateway-token"


def gateway_handler(tenant, gateway, allowed_groups):
    allowed_groups = frozenset(allowed_groups)
    locks = weakref.WeakValueDictionary()

    class GatewayTokenHandler(APIHandler):
        _accept_cookie_auth = False

        async def refresh_auth(self, user, force=False):
            # Serialize refresh-token rotation for one user across requests.
            lock = locks.setdefault(user.name, asyncio.Lock())
            async with lock:
                return await super().refresh_auth(user, force=force)

        async def prepare(self):
            try:
                await asyncio.wait_for(super().prepare(), timeout=10)
            except asyncio.TimeoutError:
                raise HTTPError(503, "Identity provider unavailable") from None

        def set_default_headers(self):
            super().set_default_headers()
            self.set_header("Cache-Control", "no-store")
            self.set_header("Pragma", "no-cache")

        @needs_scope(SCOPE)
        async def post(self, user_name):
            user = self.current_user
            token = self.get_token()
            if (not isinstance(user, User) or token is None or token.user is None
                    or token.user.name != user.name or user_name != user.name
                    or self.request.body or self.request.query
                    or self.request.headers.get("Origin")):
                raise HTTPError(403)
            try:
                refreshed = await asyncio.wait_for(
                    self.refresh_auth(user, force=True), timeout=10)
                if refreshed is None:
                    raise HTTPError(403)
                state = await asyncio.wait_for(user.get_auth_state(), timeout=5)
            except HTTPError:
                raise
            except Exception:
                raise HTTPError(503, "Identity provider unavailable") from None
            if not isinstance(state, dict):
                raise HTTPError(403)
            identity = state.get("oauth_user", {})
            if not isinstance(identity, dict):
                raise HTTPError(403)
            groups = identity.get("groups", [])
            access = state.get("access_token")
            if (not isinstance(groups, list) or not all(isinstance(g, str) for g in groups)
                    or identity.get("sub") != user.name
                    or not allowed_groups.intersection(groups)
                    or not isinstance(access, str) or not access or len(access) > 8192
                    or any(ord(c) < 33 or ord(c) > 126 for c in access)):
                raise HTTPError(403)
            self.finish({"access_token": access, "tenant": tenant, "gateway": gateway})

    return GatewayTokenHandler


def install_gateway(c, tenant, gateway, public_hub, allowed_groups):
    from urllib.parse import quote

    c.JupyterHub.custom_scopes = {SCOPE: {"description": "Obtain only your gateway access token"}}
    c.JupyterHub.load_roles = [
        {"name": "user", "scopes": ["self", SCOPE + "!user"]},
        {"name": "server", "scopes": ["users:activity!user", "access:servers!server", SCOPE + "!user"]},
    ]
    from oauthenticator.generic import GenericOAuthenticator
    handler = gateway_handler(tenant, gateway, allowed_groups)

    class GatewayOAuthenticator(GenericOAuthenticator):
        def get_handlers(self, app):
            return super().get_handlers(app) + [
                (r"/api/cozyai/gateway-token/([^/]+)", handler)]

    c.JupyterHub.authenticator_class = GatewayOAuthenticator
    c.GenericOAuthenticator.http_request_kwargs = {"request_timeout": 10, "connect_timeout": 5}

    async def gateway_credentials(spawner):
        spawner.environment.pop("OPENAI_API_KEY", None)
        spawner.environment["OPENAI_BASE_URL"] = gateway
        spawner.environment["COZYAI_TENANT"] = tenant
        spawner.environment["COZYAI_TOKEN_URL"] = public_hub + "/hub/api/cozyai/gateway-token/" + quote(spawner.user.name, safe="")
        spawner.environment["PYTHONPATH"] = "/opt/cozyai"

    c.Spawner.pre_spawn_hook = gateway_credentials
