# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Clients named by their metadata document, as MCP clients connect.

An MCP client needs no registration: it uses the https URL of its Client ID Metadata Document as its
client_id (draft-ietf-oauth-client-id-metadata-document), finds ESP User through the MCP server's
protected-resource metadata (RFC 9728), and signs in there. Each test hosts its own document on the
test webhook (`make itest-setup`), so a test can serve exactly the document it needs, a broken one
included. Spec: src/espuser/docs/specs/metadata-document-clients.md.
"""
import asyncio
import uuid
from urllib.parse import parse_qs, urljoin, urlparse

import pytest
import requests

from py_sdk.espuser_oauth import (
    Browser,
    WebClient,
    allow_consent,
    deny_consent,
    held_for_consent,
    page_data,
    submit_password,
)
from py_sdk.test_mcp import Mcp, assert_matches_catalogue
from src.espuser.stacks.base_res_constants import CIMD_CLIENT_SETTINGS_ID
from test.itest.conftest import (
    API_GATEWAY_URL,
    MCP_API_URL,
    MCP_RESOURCE,
    NEO_RESOURCE,
    USER_API_GATEWAY_URL,
    decode_jwt_claims,
    esp_user_base_outputs,
    requires_espuser,
)

pytestmark = [pytest.mark.espuser, requires_espuser]

ESPUSER_ISSUER = (esp_user_base_outputs.get("EspUserDiscoveryIssuer") or "").rstrip("/")
# The document lists the loopback callback without a port; a desktop client listens on whatever port is free (RFC 8252 s7.3).
LOOPBACK_CALLBACK = "http://127.0.0.1/callback"
CALLBACK_ON_A_PORT = "http://127.0.0.1:53127/callback"


@pytest.fixture(scope="module")
def serve_metadata_document(webhook_mock):
    """Factory that stores a metadata document on the test webhook and returns its URL, the client's id; fields override the valid default."""
    base_url, api_key = webhook_mock
    base_url = base_url.rstrip("/")
    issued = requests.post(f"{base_url}/v1/token", headers={"x-api-key": api_key}, json={"refresh_token": "itest"}, timeout=30)
    assert issued.status_code == 200, f"webhook token: {issued.status_code} {issued.text}"
    headers = {"x-api-key": api_key, "Authorization": f"Bearer {issued.json()['access_token']}"}

    def _host(**fields):
        document_id = f"client-metadata-{uuid.uuid4().hex}"
        url = f"{base_url}/v1/client-metadata/{document_id}"
        document = {"client_id": url, "client_name": "espuser itest connector", "redirect_uris": [LOOPBACK_CALLBACK], **fields}
        stored = requests.post(f"{base_url}/v1/data", headers=headers, json={"uuid": document_id, **document}, timeout=30)
        assert stored.status_code == 200, f"storing the document: {stored.status_code} {stored.text}"
        return url

    return _host


@pytest.fixture(scope="module")
def account_app(register_module_espuser_client):
    """A first-party client that may read the person's connected apps."""
    callback = "https://example.com/espuser-itest/metadata-documents/callback"
    client = register_module_espuser_client(redirect_uris=[callback])
    return WebClient(client.client_id, callback)


def test_the_mcp_server_names_esp_user_as_its_authorization_server():
    """RFC 9728: the root form the 401 challenge names and the path-inserted form both name ESP User, and the resource is the URL the client used."""
    for path in ("/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/v1/mcp"):
        resp = requests.get(f"{MCP_API_URL}{path}", timeout=30)
        assert resp.status_code == 200, f"{path}: {resp.status_code} {resp.text}"
        metadata = resp.json()
        assert metadata["authorization_servers"] == [ESPUSER_ISSUER]
        assert metadata["resource"] == f"{MCP_API_URL}/v1/mcp"
        assert "offline_access" in metadata["scopes_supported"]


def test_esp_user_tells_a_client_it_may_name_itself_by_its_document():
    """Draft s8 and RFC 9207 s3, in both discovery documents an MCP client may read."""
    for path in ("/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"):
        metadata = requests.get(f"{ESPUSER_ISSUER}{path}", timeout=30).json()
        assert metadata["client_id_metadata_document_supported"] is True, path
        assert metadata["authorization_response_iss_parameter_supported"] is True, path
        assert "none" in metadata["token_endpoint_auth_methods_supported"], path
        assert "none" in metadata["revocation_endpoint_auth_methods_supported"], path


def test_a_connector_signs_in_holds_an_offline_mcp_grant_and_revokes_it(serve_metadata_document, account_app, espuser_person):
    """The whole connection: sign-in with consent, a token for the MCP server, refresh, the person's connected apps, and revocation."""
    connector = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, scope="openid email account:sessions", resource=MCP_RESOURCE)
    browser = Browser()

    authz = connector.sign_in_allowing(browser, espuser_person)
    assert authz.code, f"expected a code on the loopback port, got {authz!r}"
    assert parse_qs(urlparse(authz.location).query)["iss"] == [ESPUSER_ISSUER], "RFC 9207"
    tokens = connector.tokens(authz)
    assert set(tokens["scope"].split()) == {"openid", "email", "offline_access", "smarthome"}, "account:sessions is dropped; offline_access and smarthome added"
    claims = decode_jwt_claims(tokens["access_token"])
    assert (claims["aud"], claims["client_id"]) == (MCP_RESOURCE, connector.client_id)
    assert "sid" not in claims, "an offline grant outlives every sign-out"

    assert_matches_catalogue(Mcp(MCP_API_URL, tokens["access_token"]).list_tools())

    refreshed = connector.refresh(tokens["refresh_token"])
    assert refreshed.status_code == 200, refreshed.text
    refresh_token = refreshed.json()["refresh_token"]

    account = account_app.tokens(account_app.sign_in(browser, espuser_person))
    listed = WebClient.connected_apps(account["access_token"])
    assert listed.status_code == 200, listed.text
    entry = next(app for app in listed.json()["connected_apps"] if app["client_id"] == connector.client_id)
    assert entry["client_name"] == urlparse(connector.client_id).netloc, "named by the host that serves its document"

    assert connector.revoke(refresh_token).status_code == 200
    after = connector.refresh(refresh_token)
    assert (after.status_code, after.json().get("error")) == (400, "invalid_grant")


def test_disconnecting_a_connector_from_connected_apps_ends_its_grant(serve_metadata_document, account_app, espuser_person):
    """The person disconnects an agent as esp-account does: its URL id percent-encoded as one path segment, through API Gateway to the handler."""
    connector = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)
    browser = Browser()
    refresh_token = connector.tokens(connector.sign_in_allowing(browser, espuser_person))["refresh_token"]
    account = account_app.tokens(account_app.sign_in(browser, espuser_person))

    def listed():
        resp = WebClient.connected_apps(account["access_token"])
        assert resp.status_code == 200, resp.text
        return {app["client_id"] for app in resp.json()["connected_apps"]}

    assert connector.client_id in listed()

    gone = WebClient.disconnect_app(account["access_token"], connector.client_id)
    assert gone.status_code == 204, f"the encoded URL id must reach the handler whole: {gone.status_code} {gone.text}"
    assert connector.client_id not in listed(), "the agent leaves connected apps"
    after = connector.refresh(refresh_token)
    assert (after.status_code, after.json().get("error")) == (400, "invalid_grant"), "its grant is over, so it must sign in again"

    again = WebClient.disconnect_app(account["access_token"], connector.client_id)
    assert again.status_code == 404, "negative: nothing is left to disconnect"


def test_disconnecting_one_connector_leaves_another_connected(serve_metadata_document, account_app, espuser_person):
    """Negative: each agent is its own client, so ending one grant never ends another's."""
    browser = Browser()
    first = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)
    second = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)
    first.tokens(first.sign_in_allowing(browser, espuser_person))
    kept = second.tokens(second.sign_in_allowing(browser, espuser_person))["refresh_token"]
    account = account_app.tokens(account_app.sign_in(browser, espuser_person))

    assert WebClient.disconnect_app(account["access_token"], first.client_id).status_code == 204
    still = second.refresh(kept)
    assert still.status_code == 200, f"the other agent stays connected: {still.status_code} {still.text}"


def _held_for_consent(connector, browser, person):
    """Signs the person in for connector and stops at the consent screen, returning the Authorization."""
    authz = connector.authorize(browser)
    if authz.needs_login and not held_for_consent(authz):
        signed_in, location = submit_password(browser.session, person.email, person.password)
        authz = type(authz)(connector, signed_in, authz.verifier, authz.state, location)
    assert held_for_consent(authz), f"an agent's sign-in always stops at consent, got {authz!r}"
    return authz


def test_consent_shows_the_full_client_id_the_exact_redirect_and_device_control(serve_metadata_document, espuser_person):
    """What the person approves: the document URL, where Allow sends the browser (port included), and smarthome, so the screen says the agent controls devices; never the name its document claims."""
    connector = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)
    browser = Browser()
    authz = _held_for_consent(connector, browser, espuser_person)
    page = page_data(browser.session.get(urljoin(USER_API_GATEWAY_URL, authz.location), timeout=30).text)
    assert page["client"]["client_id"] == connector.client_id
    assert page["client"]["document_host"] == urlparse(connector.client_id).netloc
    assert "document_name" not in page["client"], "a document's own client_name is never shown"
    assert page["consent"]["redirect_uri"] == CALLBACK_ON_A_PORT
    assert {"offline_access", "smarthome"} <= set(page["consent"]["scopes"])


def test_cancel_at_consent_sends_access_denied_with_iss_and_no_code(serve_metadata_document, espuser_person):
    """Negative: Cancel returns the person to the agent with access_denied, its state and ESP User's iss (RFC 9207), and nothing to redeem."""
    connector = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)
    browser = Browser()
    _held_for_consent(connector, browser, espuser_person)
    query = parse_qs(urlparse(deny_consent(browser.session)).query)
    assert query["error"] == ["access_denied"] and query["iss"] == [ESPUSER_ISSUER] and query["state"] == ["itest-state"]
    assert "code" not in query


def test_prompt_none_answers_consent_required_with_iss(serve_metadata_document, account_app, espuser_person):
    """Negative: even with a live session an agent never skips consent, so prompt=none goes back to it with consent_required and iss."""
    browser = Browser()
    account_app.tokens(account_app.sign_in(browser, espuser_person))
    connector = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)
    authz = connector.authorize(browser, prompt="none")
    assert authz.error == "consent_required", authz
    assert parse_qs(urlparse(authz.location).query)["iss"] == [ESPUSER_ISSUER]


def test_a_code_is_redeemed_once_only_with_its_verifier_by_its_own_client(serve_metadata_document, espuser_person):
    """Negative: PKCE binds the code to the sign-in that started it, the code to its client, and a code works once."""
    browser = Browser()
    connector = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)
    other = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)

    stolen = connector.sign_in_allowing(browser, espuser_person)
    wrong_verifier = connector.exchange_code(stolen.code, "x" * 64)
    assert (wrong_verifier.status_code, wrong_verifier.json().get("error")) == (400, "invalid_grant")

    authz = connector.sign_in_allowing(browser, espuser_person)
    by_another_client = other.exchange_code(authz.code, authz.verifier)
    assert by_another_client.status_code in (400, 401) and by_another_client.json().get("error") in ("invalid_grant", "invalid_client")

    authz = connector.sign_in_allowing(browser, espuser_person)
    assert connector.exchange(authz).status_code == 200
    replayed = connector.exchange(authz)
    assert (replayed.status_code, replayed.json().get("error")) == (400, "invalid_grant"), "a code is single-use"


def test_an_agent_cannot_ask_for_a_token_to_another_api(serve_metadata_document, espuser_person):
    """Negative: the shared settings allow only the MCP server, so asking for the device API is invalid_target, back at the agent with iss."""
    connector = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=NEO_RESOURCE)
    authz = connector.authorize(Browser())
    assert authz.error == "invalid_target", authz
    assert parse_qs(urlparse(authz.location).query)["iss"] == [ESPUSER_ISSUER]


def test_an_agents_token_opens_only_the_mcp_server(serve_metadata_document, espuser_person):
    """Negative: the token's aud is the MCP server, so the device API refuses it even though it names the same person."""
    connector = WebClient(serve_metadata_document(), CALLBACK_ON_A_PORT, resource=MCP_RESOURCE)
    tokens = connector.tokens(connector.sign_in_allowing(Browser(), espuser_person))
    refused = requests.get(f"{API_GATEWAY_URL}/v1/user/nodes", headers={"Authorization": f"Bearer {tokens['access_token']}"}, timeout=30)
    assert refused.status_code in (401, 403), f"the device API must refuse an MCP token: {refused.status_code} {refused.text[:200]}"


@pytest.mark.parametrize("document, redirect_uri", [
    pytest.param({}, "https://attacker.example.com/callback", id="a redirect the document does not list"),
    pytest.param({}, "http://127.0.0.1:53127/other", id="a loopback redirect on another path"),
    pytest.param({"client_secret": "s"}, LOOPBACK_CALLBACK, id="a document carrying a secret"),
    pytest.param({"token_endpoint_auth_method": "client_secret_basic"}, LOOPBACK_CALLBACK, id="a confidential client"),
])
def test_authorize_refuses_on_the_error_page_never_by_redirect(serve_metadata_document, document, redirect_uri):
    """Negative: none of these can be trusted with a redirect, so the person sees our error page."""
    authz = WebClient(serve_metadata_document(**document), redirect_uri).authorize(Browser())
    assert authz.response.status_code == 400, authz
    assert not authz.returned_to_client


@pytest.mark.parametrize("client_id", [
    pytest.param("https://169.254.169.254/latest/client.json", id="cloud metadata, which the fetch never dials"),
    pytest.param("https://10.0.0.1/client.json", id="a private address"),
    pytest.param(CIMD_CLIENT_SETTINGS_ID, id="the shared settings row, which is never a client"),
])
def test_authorize_refuses_a_client_it_cannot_resolve(client_id):
    """Negative: SSRF (draft s10.7) and the shared settings row both answer invalid_client on the error page."""
    authz = WebClient(client_id, LOOPBACK_CALLBACK).authorize(Browser())
    assert authz.response.status_code == 400
    assert page_data(authz.response.text)["error"]["code"] == "invalid_client"


def test_a_connector_must_use_pkce(serve_metadata_document):
    """Negative: a public client without a code_challenge is refused (RFC 9700 s2.1.1)."""
    authz = WebClient(serve_metadata_document(), LOOPBACK_CALLBACK).authorize(Browser(), omit=("code_challenge", "code_challenge_method"))
    assert authz.response.status_code == 400
    assert not authz.returned_to_client


# Its own asyncio loop cannot share a worker with the sync Playwright suites, which run in the browser group.
@pytest.mark.xdist_group("asyncio")
def test_fastmcp_signs_in_at_esp_user_through_discovery(serve_metadata_document, espuser_person):
    """Interoperability: the official MCP SDK's OAuthClientProvider, inside a FastMCP client, finds ESP User from the MCP server's 401, uses its document URL as its client_id, and lists the tools.

    ESP User's sign-in is a page, so the SDK's redirect_handler stands in for the browser: it signs in with the password, answers the consent screen, and hands the code back through callback_handler.
    """
    from fastmcp import Client
    from mcp.client.auth import OAuthClientProvider
    from mcp.shared.auth import OAuthClientMetadata

    callback = "http://localhost:3000/callback"
    document_url = serve_metadata_document(redirect_uris=[callback])
    browser = Browser()
    captured = {}

    async def redirect_handler(authorization_url):
        assert authorization_url.startswith(f"{USER_API_GATEWAY_URL.rstrip('/')}/oauth2/authorize"), \
            f"the SDK should authorize at ESP User, got {authorization_url}"
        sent = parse_qs(urlparse(authorization_url).query)
        assert sent["client_id"] == [document_url], "the SDK uses its document URL, not dynamic registration"
        started = browser.session.get(authorization_url, allow_redirects=False, timeout=30)
        assert started.status_code == 302, started.text
        submit_password(browser.session, espuser_person.email, espuser_person.password)
        returned = parse_qs(urlparse(allow_consent(browser.session)).query)
        captured["code"], captured["state"] = returned["code"][0], returned["state"][0]

    async def callback_handler():
        return captured["code"], captured["state"]

    class InMemoryTokenStorage:
        tokens = None
        client_info = None

        async def get_tokens(self):
            return self.tokens

        async def set_tokens(self, tokens):
            self.tokens = tokens

        async def get_client_info(self):
            return self.client_info

        async def set_client_info(self, client_info):
            self.client_info = client_info

    provider = OAuthClientProvider(
        server_url=f"{MCP_API_URL}/v1/mcp",
        client_metadata=OAuthClientMetadata(
            client_name="espuser itest connector", redirect_uris=[callback], grant_types=["authorization_code", "refresh_token"],
            response_types=["code"], token_endpoint_auth_method="none", scope="openid email",
        ),
        storage=InMemoryTokenStorage(),
        redirect_handler=redirect_handler,
        callback_handler=callback_handler,
        client_metadata_url=document_url,
    )

    async def list_tools():
        async with Client(f"{MCP_API_URL}/v1/mcp", auth=provider) as mcp_client:
            return [tool.name for tool in await mcp_client.list_tools()]

    assert_matches_catalogue(asyncio.run(list_tools()))
