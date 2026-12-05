"""Pinned upstream handler/scope tests; no live Hub, IdP or customer data."""
import importlib.util
import io
import json
import pathlib
import types
import unittest
from unittest.mock import AsyncMock, Mock, patch

from jupyterhub.scopes import define_custom_scopes, parse_scopes
from jupyterhub.user import User
from tornado.testing import AsyncHTTPTestCase
from tornado.web import Application

ROOT = pathlib.Path(__file__).resolve().parents[2]


def load(name):
    path = ROOT / "internal/controller/workbench/notebook" / (name + ".py")
    spec = importlib.util.spec_from_file_location("notebook_" + name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


hub = load("hub")
client = load("client")
define_custom_scopes({hub.SCOPE: {"description": "Obtain only your gateway access token"}})


class GatewayTests(AsyncHTTPTestCase):
    def get_app(self):
        self.user = Mock(spec=User)
        self.user.name = "alice"
        self.user.get_auth_state = AsyncMock(return_value={
            "access_token": "fresh-access", "refresh_token": "never-export",
            "oauth_user": {"sub": "alice", "groups": ["research"]}})
        self.refresh = AsyncMock(return_value=self.user)
        self.token = types.SimpleNamespace(user=types.SimpleNamespace(name="alice"))
        self.scopes = {hub.SCOPE + "!user=alice"}
        test = self
        base = hub.gateway_handler("tenant-bank", "https://gateway.example/v1", ["research"])

        class Handler(base):
            # Supply authenticated identity while exercising upstream needs_scope
            # and Tornado routing/response handling. Authentication is not mocked
            # as a permission grant: the real scoped decorator still runs.
            async def prepare(self):
                self._jupyterhub_user = test.user
                self.expanded_scopes = test.scopes
                self.parsed_scopes = parse_scopes(test.scopes)

            def get_token(self):
                return test.token

            async def refresh_auth(self, user, force=False):
                test.assertTrue(force)
                return await test.refresh(user)

            def on_finish(self):
                pass

            def finish(self, *args, **kwargs):
                # BaseHandler's SQLAlchemy transaction management belongs to Hub.
                from tornado.web import RequestHandler
                return RequestHandler.finish(self, *args, **kwargs)

        return Application([(r"/token/([^/]+)", Handler)], hub=types.SimpleNamespace(base_url="/hub/"), db=None)

    def post(self, user="alice", body="", headers=None):
        return self.fetch("/token/" + user, method="POST", body=body, headers=headers or {})

    def test_access_only(self):
        response = self.post()
        self.assertEqual(response.code, 200)
        self.assertEqual(json.loads(response.body), {"access_token": "fresh-access", "tenant": "tenant-bank", "gateway": "https://gateway.example/v1"})
        self.assertEqual(response.headers["Cache-Control"], "no-store")
        self.assertNotIn(b"never-export", response.body)

    def test_foreign_user_and_scope(self):
        self.assertEqual(self.post("bob").code, 404)
        self.scopes = set()
        self.assertIn(self.post().code, (403, 404))
        self.refresh.assert_not_awaited()

    def test_no_cookie_or_service_or_browser(self):
        self.token = None
        self.assertEqual(self.post().code, 403)
        self.token = types.SimpleNamespace(user=None)
        self.assertEqual(self.post().code, 403)
        self.token = types.SimpleNamespace(user=types.SimpleNamespace(name="alice"))
        self.assertEqual(self.post(headers={"Origin": "https://evil.example"}).code, 403)
        self.assertEqual(self.post(body="{}").code, 403)
        self.refresh.assert_not_awaited()

    def test_withdrawn_group_and_subject(self):
        for identity in (None, [], {"sub": "alice", "groups": []}, {"sub": "bob", "groups": ["research"]}):
            self.user.get_auth_state.return_value = {"access_token": "access", "oauth_user": identity}
            self.assertEqual(self.post().code, 403)

    def test_refresh_failure(self):
        self.refresh.return_value = None
        self.assertEqual(self.post().code, 403)
        self.refresh.side_effect = RuntimeError("private refresh token")
        response = self.post()
        self.assertEqual(response.code, 503)
        self.assertNotIn(b"private refresh token", response.body)


class ClientTests(unittest.TestCase):
    def test_https_validation(self):
        for url in ("http://hub", "https://user:secret@hub", "https://hub?token=x", "https://hub/#x"):
            with self.assertRaises(client.CredentialError):
                client._https_url(url)

    def test_credential_response_is_strict_and_private(self):
        env = {"COZYAI_TOKEN_URL": "https://hub.example/token/alice", "OPENAI_BASE_URL": "https://gateway.example/v1", "COZYAI_TENANT": "tenant-bank", "JUPYTERHUB_API_TOKEN": "hub-token"}
        good = {"access_token": "fresh", "tenant": "tenant-bank", "gateway": env["OPENAI_BASE_URL"]}
        cases = [good, dict(good, refresh_token="private"), dict(good, tenant="foreign"), dict(good, access_token="bad token"), dict(good, access_token="bad\x00token")]
        for payload in cases:
            opener = Mock()
            opener.open.return_value = io.BytesIO(json.dumps(payload).encode())
            with patch.dict("os.environ", env), patch.object(client.urllib.request, "build_opener", return_value=opener):
                if payload == good:
                    self.assertEqual(client.credentials(), ("fresh", "tenant-bank"))
                else:
                    with self.assertRaises(client.CredentialError) as error:
                        client.credentials()
                    self.assertNotIn("private", str(error.exception))
            request = opener.open.call_args.args[0]
            self.assertEqual(request.get_method(), "POST")
            self.assertEqual(request.data, b"")
            self.assertEqual(request.headers["Authorization"], "Bearer hub-token")

    def test_sdk_auth_and_no_replay(self):
        import httpx
        original = httpx.Client
        for failure in ("gateway", "refresh", "destination", "path"):
            with self.subTest(failure=failure):
                calls = []
                def send(request):
                    calls.append(request)
                    return httpx.Response(401, json={"error": {"message": "denied", "type": "auth"}})
                class TransportClient(original):
                    def __init__(self, **kwargs):
                        super().__init__(transport=httpx.MockTransport(send), **kwargs)
                with patch.dict("os.environ", {"OPENAI_BASE_URL": "https://gateway.example/v1"}), patch.object(client, "credentials", return_value=("new-access", "tenant-bank")) as refresh, patch.object(httpx, "Client", TransportClient):
                    sdk = client.openai_client()
                    if failure == "refresh":
                        refresh.side_effect = client.CredentialError("refresh unavailable")
                    if failure == "path":
                        sdk.base_url = "https://gateway.example/foreign"
                    if failure == "destination":
                        sdk.base_url = "https://foreign.example/v1"
                    try:
                        with self.assertRaises(Exception):
                            sdk.chat.completions.create(model="fixture", messages=[{"role":"user", "content":"public fixture"}], extra_headers={"X-Tenant": "foreign", "Authorization": "Bearer stale"})
                    finally:
                        sdk.close()
                self.assertEqual(len(calls), 1 if failure == "gateway" else 0)
                if calls:
                    self.assertEqual(calls[0].headers["Authorization"], "Bearer new-access")
                    self.assertEqual(calls[0].headers["X-Tenant"], "tenant-bank")
                    self.assertEqual(calls[0].method, "POST")
                if failure in ("destination", "path"):
                    refresh.assert_not_called()
                else:
                    refresh.assert_called_once()


class UpstreamRefreshTests(unittest.IsolatedAsyncioTestCase):
    async def test_real_oauthenticator_refreshes_expired_access(self):
        from oauthenticator.generic import GenericOAuthenticator
        from tornado.httpclient import HTTPClientError
        authenticator = GenericOAuthenticator(
            enable_auth_state=True, client_id="fixture-client", client_secret="fixture-secret",
            userdata_url="https://id.example/userinfo", token_url="https://id.example/token",
            username_claim="sub", manage_groups=True, auth_state_groups_key="oauth_user.groups")
        user = Mock()
        user.name = "alice"
        user.get_auth_state = AsyncMock(return_value={"token_response": {
            "access_token": "expired", "refresh_token": "hub-only", "token_type": "Bearer"}, "refresh_token": "hub-only"})
        calls = []
        async def fetch(url, *args, **kwargs):
            calls.append((url, kwargs))
            if url.endswith("/token"):
                return {"access_token": "renewed", "refresh_token": "rotated", "token_type": "Bearer"}
            if "expired" in kwargs.get("headers", {}).get("Authorization", ""):
                raise HTTPClientError(401)
            return {"sub": "alice", "groups": ["research"]}
        authenticator.httpfetch = fetch
        refreshed = await authenticator.refresh_user(user)
        self.assertEqual(refreshed["auth_state"]["access_token"], "renewed")
        self.assertEqual(refreshed["auth_state"]["refresh_token"], "rotated")
        self.assertEqual(refreshed["groups"], ["research"])
        self.assertEqual(len(calls), 3)

class RefreshSerializationTests(unittest.IsolatedAsyncioTestCase):
    async def test_concurrent_rotation_is_serialized_per_user(self):
        import asyncio
        from jupyterhub.apihandlers.base import APIHandler
        handler_type = hub.gateway_handler("tenant-bank", "https://gateway.example/v1", ["research"])
        active = 0
        maximum = 0
        async def refresh(handler, user, force=False):
            nonlocal active, maximum
            active += 1
            maximum = max(maximum, active)
            await asyncio.sleep(0.001)
            active -= 1
            return user
        user = types.SimpleNamespace(name="alice")
        handlers = [handler_type.__new__(handler_type) for _ in range(10)]
        with patch.object(APIHandler, "refresh_auth", refresh):
            await asyncio.gather(*(handler.refresh_auth(user, force=True) for handler in handlers))
        self.assertEqual(maximum, 1)

class ConfigurationTests(unittest.IsolatedAsyncioTestCase):
    async def test_real_hub_role_creation(self):
        import inspect
        from jupyterhub import orm
        from jupyterhub.app import JupyterHub
        from oauthenticator.generic import GenericOAuthenticator
        from traitlets.config import Config
        config = Config()
        hub.install_gateway(config, "tenant-bank", "https://gateway.example/v1", "https://hub.example", ["research"])
        config.JupyterHub.db_url = "sqlite:///:memory:"
        app = JupyterHub(config=config)
        app.authenticator = app.authenticator_class(parent=app)
        paths = [entry[0] for entry in app.authenticator.get_handlers(app)]
        self.assertIn(r"/api/cozyai/gateway-token/([^/]+)", paths)
        self.assertIn("/oauth_callback", paths)
        app.init_db()
        try:
            pending = app.init_role_creation()
            if inspect.isawaitable(pending):
                await pending
            for name in ("user", "server"):
                role = app.db.query(orm.Role).filter_by(name=name).one()
                self.assertIn(hub.SCOPE + "!user", role.scopes)
                self.assertNotIn("admin:auth_state!user", role.scopes)
        finally:
            engine = app.db.get_bind()
            app.db.close()
            engine.dispose()


class RealTokenBoundaryTests(AsyncHTTPTestCase):
    """Exercise upstream token hashing/lookup, prepare and scopes with SQLite."""
    def get_app(self):
        from jupyterhub import orm, roles
        from jupyterhub.app import JupyterHub
        from oauthenticator.generic import GenericOAuthenticator
        from traitlets.config import Config
        config = Config()
        hub.install_gateway(config, "tenant-bank", "https://gateway.example/v1", "https://hub.example", ["research"])
        config.JupyterHub.db_url = "sqlite:///:memory:"
        self.hub_app = JupyterHub(config=config)
        self.hub_app.authenticator = self.hub_app.authenticator_class(parent=self.hub_app)
        self.hub_app.init_db()
        self.io_loop.run_sync(self.hub_app.init_role_creation)
        db = self.hub_app.db
        auth = GenericOAuthenticator(auth_refresh_age=300, enable_auth_state=True)
        auth.refresh_user = AsyncMock(return_value=True)
        users = {}
        self.tokens = {}
        for name in ("alice", "bob"):
            record = orm.User(name=name)
            db.add(record)
            db.commit()
            roles.grant_role(db, record, "user")
            user = User(record, settings={"authenticator": auth}, db=db)
            user.get_auth_state = AsyncMock(return_value={
                "access_token": "access-" + name, "refresh_token": "private-" + name,
                "oauth_user": {"sub": name, "groups": ["research"]}})
            users[record] = user
            self.tokens[name] = orm.APIToken.new(user=record, scopes=[hub.SCOPE + "!user"])
        service = orm.Service(name="fixture-service")
        db.add(service)
        db.commit()
        self.tokens["service"] = orm.APIToken.new(service=service, scopes=[])
        self.tokens["unscoped"] = orm.APIToken.new(user=next(iter(users)), scopes=["read:users:name!user"])
        handler = hub.gateway_handler("tenant-bank", "https://gateway.example/v1", ["research"])
        return Application([(r"/hub/api/cozyai/gateway-token/([^/]+)", handler)],
                           db=db, users=users, authenticator=auth,
                           hub=types.SimpleNamespace(base_url="/hub/", cookie_name="jupyterhub-hub-login"),
                           cookie_secret="public-test-fixture-only", xsrf_cookies=True)

    def tearDown(self):
        try:
            super().tearDown()
        finally:
            engine = self.hub_app.db.get_bind()
            self.hub_app.db.close()
            engine.dispose()

    def test_real_bearer_token_scope_and_owner(self):
        for token_name, target, success in (("alice", "alice", True), ("bob", "bob", True),
                                             ("alice", "bob", False), ("service", "alice", False),
                                             ("unscoped", "alice", False), ("invalid", "alice", False)):
            headers = {"Authorization": "Bearer " + self.tokens.get(token_name, "not-a-real-token")}
            response = self.fetch("/hub/api/cozyai/gateway-token/" + target, method="POST", body="", headers=headers)
            if success:
                self.assertEqual(response.code, 200)
                self.assertEqual(json.loads(response.body)["access_token"], "access-" + target)
                self.assertNotIn(b"private-", response.body)
            else:
                self.assertIn(response.code, (403, 404))
        cookie_only = self.fetch("/hub/api/cozyai/gateway-token/alice", method="POST", body="",
                                 headers={"Cookie": "jupyterhub-hub-login=fixture"})
        self.assertIn(cookie_only.code, (403, 404))
