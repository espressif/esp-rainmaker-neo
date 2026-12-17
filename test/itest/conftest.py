# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""
Shared fixtures, helpers, and configuration for integration tests.

Run all tests: pytest test/itest/ -v -s
Trace every API request and response: add --request-log
Run a specific test: pytest test/itest/ -v -s -k "test_name"
If some tests start failing due to mqtt connections, try running: pytest test/itest/ -v -s -m "not unsafe"
"""
import csv
import datetime
import json
import os
import re
import threading
import time
import uuid
from queue import Empty
from types import SimpleNamespace

import boto3
import pytest
import requests
from boto3.dynamodb.conditions import Key
from botocore.exceptions import ClientError
from cryptography import x509
from cryptography.hazmat.primitives.asymmetric import ec

from py_sdk import espuser_oauth, test_user as user_sdk
from py_sdk.espuser_oauth import cognito_hosted_login, pkce_pair
from py_sdk.test_device import Device, generate_key_and_cert, split_combined_cert_pem
from py_sdk.test_group import Group
from py_sdk.test_user import User, user_log
from scripts.rmng_outputs import find_outputs, load as load_rmng_outputs
from test.itest.config_sources import describe_sources, load_json_config, repo_path
from test.itest.email_utils import (
    ITEST_CONFIG_ENV_VAR,
    ITEST_CONFIG_REL_PATH,
    generate_random_email,
    generate_test_password,
)

# Read configuration from rmng-outputs.json (merged CDK outputs)
rmng_outputs = load_rmng_outputs()

# The Alexa stack is deployed once per Alexa smart-home region; each publishes its own
# AlexaSkillFunctionArn. Order here is the fixture's parameter order.
ALEXA_STACK_REGIONS = ['us-east-1', 'eu-west-1', 'us-west-2']

# Extract ESP User stack outputs from merged file
esp_user_base_outputs = rmng_outputs.get('espuser-base', {})
esp_user_core_outputs = rmng_outputs.get('espuser-core', {})
rmng_base_outputs = rmng_outputs.get('rmng-base', {})
rmng_core_outputs = rmng_outputs.get('rmng-core', {})
# The controller is its own optional stack group, so a deployment may legitimately not have it.
rmng_controller_base_outputs = rmng_outputs.get('rmng-controller-base', {})

# Read RMNG stack outputs
IDENTITY_POOL_ID = rmng_base_outputs['IdentityPoolId']
API_GATEWAY_URL = rmng_base_outputs['ApiGatewayUrl']
IOT_ENDPOINT = rmng_base_outputs['IoTEndpointUrl']
REGION = rmng_base_outputs['StackRegion']
boto3.setup_default_session(region_name=REGION)

IOT_USER_ROLE_ARN = rmng_base_outputs['IoTUserRoleArn']
CREDENTIAL_PROVIDER_ENDPOINT = rmng_base_outputs['CredentialProviderEndpoint']
# The stack emits the aliases as a comma-separated list (newest last); the
# credential-provider tests authenticate with the current alias, i.e. the last.
DEVICE_FILE_ROLE_ALIAS = rmng_base_outputs['NodeFileRoleAliases'].split(',')[-1]
DEVICE_VIDEO_ROLE_ALIAS = rmng_base_outputs['NodeVideoRoleAliases'].split(',')[-1]
# Absent unless the optional controller stack group is deployed; the controller suite skips itself.
CONTROLLER_ROLE_ALIAS = (rmng_controller_base_outputs.get('ControllerRoleAliases') or '').split(',')[-1]
FILES_BUCKET_NAME = rmng_base_outputs['FilesBucketName']
# The RFC 8707 resources clients request for neo and for the ESP User API.
NEO_RESOURCE = rmng_base_outputs['RmngApiResource']
ESPUSER_RESOURCE = esp_user_base_outputs['EspUserApiResource']


# pkce_pair and cognito_hosted_login live in py_sdk.espuser_oauth (imported above) and are re-exported here for the suites that import them from conftest.


def flow_id_from_cookie(response):
    """Extract the flow id the authorize 302 set in a cookie.

    __Host- prefixed, and that is a security property rather than a spelling: the browser
    honours the prefix only for a Secure, Path=/, Domain-less cookie, so a page on a sibling
    host cannot plant a flow id and have a victim's login complete into it.
    """
    return response.cookies.get("__Host-esp_flow_id")


def _get_alexa_region_arns():
    """Return list of (aws_region, arn) for the Alexa skill lambdas.

    Keyed off the region inside each ARN rather than the outputs layout, so this reads both the
    flat and the per-region-nested shapes and does not assume the Alexa stacks are published under
    RMNG's own region."""
    # One account can host several RMNG homes, each with its own rmng-alexa-core-<home>; read this home's, as test_smartthings does, or another home's skill rejects our tokens.
    home_outputs = rmng_outputs.get(f"rmng-alexa-core-{REGION}", rmng_outputs)
    by_region = {}
    for arn in find_outputs(home_outputs, "AlexaSkillFunctionArn"):
        parts = arn.split(":")
        if len(parts) > 3:
            by_region[parts[3]] = arn
    return [(r, by_region[r]) for r in ALEXA_STACK_REGIONS if r in by_region]


ALEXA_REGION_ARNS = _get_alexa_region_arns()


@pytest.fixture(
    params=ALEXA_REGION_ARNS if ALEXA_REGION_ARNS else [
        pytest.param((None, None), marks=pytest.mark.skip(reason="No rmng-alexa-core regions in rmng-outputs.json"))
    ],
    ids=[r for r, _ in ALEXA_REGION_ARNS] if ALEXA_REGION_ARNS else ["no-alexa"],
)
def alexa_region_arn(request):
    """Parametrized fixture: yields (region, arn) for each Alexa skill Lambda region."""
    return request.param


# The MCP server's HTTP API (no /prod stage prefix), and the RFC 8707 resource a token for it names.
MCP_API_URL = rmng_core_outputs.get('McpHttpApiUrl', API_GATEWAY_URL).rstrip('/')
MCP_RESOURCE = rmng_core_outputs.get('McpResource') or f"{MCP_API_URL}/v1/mcp"

# End users are passwordless (OIDC + email OTP) and have no Cognito pool, so there is
# End users are passwordless OIDC (no Cognito pool/client). Admin auth still uses the admin Cognito pool.
END_USER_POOL_ID = esp_user_base_outputs.get('EspEndUserPoolId', '')
ADMIN_USER_POOL_ID = esp_user_base_outputs.get('EspAdminUserPoolId') or rmng_base_outputs.get('AdminUserPoolId', '')
ADMIN_CLIENT_ID = esp_user_base_outputs.get('EspAdminUserPoolClientId') or rmng_base_outputs.get('AdminUserPoolClientId', '')
USER_API_GATEWAY_URL = esp_user_base_outputs.get('EspUserApiUrl', '')
# The client the password API issues to, which the identity pool and /v1/user/credentials trust.
HOME_APP_CLIENT_ID = esp_user_base_outputs.get('HomeAppClientId', '')
# The OAuth test client (py_sdk.espuser_oauth) is deployment-agnostic; give it this run's base URLs.
espuser_oauth.API_BASE = USER_API_GATEWAY_URL
espuser_oauth.NEO_API_BASE = API_GATEWAY_URL

# ── ESP User browser sessions ──────────────────────────────────────────────────────
# The __Host- prefix on these cookie names is a security property, not a spelling: a browser
# honours the prefix only for a Secure, Path=/, Domain-less cookie, so a page on a sibling host
# cannot plant one and have a victim's login complete into it.
SESSION_COOKIE = "__Host-esp_session"          # the browser credential single sign-on runs on
LOGOUT_MEMO_COOKIE = "__Host-esp_logout_to"    # carries the post-logout URL across the provider hop
FLOW_COOKIE = "__Host-esp_flow_id"             # binds an authorize request to its federation callback

# The scope that gates reading and ending one's own browser sessions.
SESSIONS_SCOPE = "account:sessions"

# The identity-provider registry. A row that sorts after `cognito` and takes no password, or a uniquely named `itest-` row, changes nothing another test relies on; a row that changes the default pool or disables `cognito` changes every concurrent login, so its test must carry @pytest.mark.xdist_group("env_mut").
PROVIDER_TABLE = "espuser-identity-providers"

# The lambda re-reads the registry per request, but the Scan behind it is eventually consistent, so
# a write needs a moment to become visible before a test drives the API.
PROVIDER_SETTLE = 2.0


def providers_table():
    """The identity-provider registry table, shared by the suites that add to or flip rows in it."""
    return boto3.resource("dynamodb", region_name=REGION).Table(PROVIDER_TABLE)


# The built-in pool's row names password_verifier cognito, so its password is typed on our page and federation start refuses it.
INBUILT_PROVIDER = "cognito"

@pytest.fixture
def hosted_cognito_provider():
    """The built-in pool as a button to its own hosted page, for the tests that are about the redirect to a
    provider's own page and back; yields the row's name.

    A copy of the built-in row without its password_verifier: the pool's app client already registers our federation
    callback, so its hosted UI returns to us. A row naming no password_verifier never answers a password and the built-in row
    stays first by name, so other logins on the deployment resolve as before. Each use gets its own row,
    because its users run in different xdist groups and one teardown must not delete another's row.
    """
    name = f"itest-cognito-hosted-{uuid.uuid4().hex[:8]}"
    table = providers_table()
    inbuilt = table.get_item(Key={"provider_name": INBUILT_PROVIDER}, ConsistentRead=True).get("Item")
    assert inbuilt, f"the deployment has no {INBUILT_PROVIDER!r} provider row to copy"
    redirecting = {k: v for k, v in inbuilt.items() if k != "password_verifier"}
    table.put_item(Item={**redirecting, "provider_name": name, "type": "oidc",
                         "display_name": "itest hosted page", "enabled": True})
    time.sleep(PROVIDER_SETTLE)
    try:
        yield name
    finally:
        table.delete_item(Key={"provider_name": name})


# Skips the ESP User suites when no stack is deployed, so a checkout with no espuser outputs still
# runs the rest of the itests instead of erroring.
requires_espuser = pytest.mark.skipif(
    not USER_API_GATEWAY_URL,
    reason="EspUserApiUrl not in rmng-outputs.json; deploy the espuser stacks")

# Hardcoded values (previously from test_config.json)
CA_CERT = """-----BEGIN CERTIFICATE-----
MIIDQTCCAimgAwIBAgITBmyfz5m/jAo54vB4ikPmljZbyjANBgkqhkiG9w0BAQsF
ADA5MQswCQYDVQQGEwJVUzEPMA0GA1UEChMGQW1hem9uMRkwFwYDVQQDExBBbWF6
b24gUm9vdCBDQSAxMB4XDTE1MDUyNjAwMDAwMFoXDTM4MDExNzAwMDAwMFowOTEL
MAkGA1UEBhMCVVMxDzANBgNVBAoTBkFtYXpvbjEZMBcGA1UEAxMQQW1hem9uIFJv
b3QgQ0EgMTCCASIwDQYJKoZIhvcNAQEBBQADggEPADCCAQoCggEBALJ4gHHKeNXj
ca9HgFB0fW7Y14h29Jlo91ghYPl0hAEvrAIthtOgQ3pOsqTQNroBvo3bSMgHFzZM
9O6II8c+6zf1tRn4SWiw3te5djgdYZ6k/oI2peVKVuRF4fn9tBb6dNqcmzU5L/qw
IFAGbHrQgLKm+a/sRxmPUDgH3KKHOVj4utWp+UhnMJbulHheb4mjUcAwhmahRWa6
VOujw5H5SNz/0egwLX0tdHA114gk957EWW67c4cX8jJGKLhD+rcdqsq08p8kDi1L
93FcXmn/6pUCyziKrlA4b9v7LWIbxcceVOF34GfID5yHI9Y/QCB/IIDEgEw+OyQm
jgSubJrIqg0CAwEAAaNCMEAwDwYDVR0TAQH/BAUwAwEB/zAOBgNVHQ8BAf8EBAMC
AYYwHQYDVR0OBBYEFIQYzIU07LwMlJQuCFmcx7IQTgoIMA0GCSqGSIb3DQEBCwUA
A4IBAQCY8jdaQZChGsV2USggNiMOruYou6r4lK5IpDB/G/wkjUu0yKGX9rbxenDI
U5PMCCjjmCXPI6T53iHTfIUJrU6adTrCC2qJeHZERxhlbI1Bjjt/msv0tadQ1wUs
N+gDS63pYaACbvXy8MWy7Vu33PqUXHeeE6V/Uq2V8viTO96LXFvKWlJbYK8U90vv
o/ufQJVtMVT8QtPHRh8jrdkPSHCa2XV4cdFyQzR1bldZwgJcJmApzyMZFo6IQ6XU
5MsI+yMRQ+hDKXJioaldXgjUkK642M4UwtBV8ob2xJNDd2ZhwLnoQdeXeGADbkpy
rqXRfboQnoZsG4q5WTP468SQvvG5
-----END CERTIFICATE-----"""
DEBUG = False


# ============================================================================
# Graceful-skip guards for tests that need external credentials.
#
# Each guard turns "creds not configured" into a pytest.skip (not an error), so
# the suite runs cleanly on a fresh checkout. Depend on the fixture from a test
# (or from another fixture, e.g. the user-pool fixtures below) to gate it.
# ============================================================================

# ============================================================================
# Push-notification credentials (APNs / Firebase) for the itest suite.
#
# Resolved by config_sources: this repo's test/test_data/notify_data.json, else the
# RMNG_NOTIFY_DATA_JSON env blob (CI — one masked variable instead of many), else the
# superproject's copy at ../test/test_data/. Each fixture below SKIPS the test when its
# creds are absent AND returns the value, so a test just declares the fixture it needs
# and uses its value directly.
# ============================================================================

NOTIFY_DATA_REL_PATH = "test_data/notify_data.json"
NOTIFY_DATA_ENV_VAR = "RMNG_NOTIFY_DATA_JSON"


def pytest_addoption(parser):
    parser.addoption(
        "--request-log", action="store_true",
        help="Print every API request and response the SDK makes. Off by default: the trace "
             "carries bearer tokens and STS session credentials.")


def pytest_configure(config):
    """Materialize the JSON-blob env vars to their gitignored files if the files don't exist.

    CI supplies creds as one masked variable each (RMNG_NOTIFY_DATA_JSON / RMNG_ITEST_CONFIG_JSON); this writes
    them to disk once at startup so every xdist worker (and email_utils) reads a single source of truth.
    An existing local file is never overwritten — fill the file directly to override the env blob. Nothing is
    written when only the superproject supplies the blob; the loaders read that copy in place.

    Also applies --request-log here, so every xdist worker sets the SDK flag for itself.
    """
    for env_var, rel_path in (
        (NOTIFY_DATA_ENV_VAR, NOTIFY_DATA_REL_PATH),
        (ITEST_CONFIG_ENV_VAR, ITEST_CONFIG_REL_PATH),
    ):
        path = repo_path(rel_path)
        blob = os.environ.get(env_var)
        if blob and not os.path.exists(path):
            try:
                parsed = json.loads(blob)
            except json.JSONDecodeError:
                continue
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path, "w") as f:
                json.dump(parsed, f, indent=2)

    user_sdk.request_logging = config.getoption("--request-log")


def _selects_by_name(markexpr, marker):
    """Whether a -m expression names marker other than as `not marker`: "sidewalk_mint" -> True, "not cognito and not sidewalk_mint" -> False."""
    return re.search(rf"\b{marker}\b", re.sub(rf"\bnot\s+{marker}\b", "", markexpr)) is not None


def pytest_collection_modifyitems(config, items):
    # A sidewalk_mint test spends a device-profile signature AWS never returns, and CI's -m replaces the Makefile's, so only an -m that names it runs it.
    if _selects_by_name(config.getoption("markexpr") or "", "sidewalk_mint"):
        return
    skip = pytest.mark.skip(reason="mints a real Sidewalk device, spending a device-profile signature; run with -m sidewalk_mint")
    for item in items:
        if item.get_closest_marker("sidewalk_mint"):
            item.add_marker(skip)


def _notify_data() -> dict:
    return load_json_config(NOTIFY_DATA_REL_PATH, NOTIFY_DATA_ENV_VAR)


def _apns_credentials():
    apns = _notify_data().get("apns") or {}
    if all(apns.get(k) for k in ("key", "key_id", "team_id", "bundle_id")):
        return {k: apns[k] for k in ("key", "key_id", "team_id", "bundle_id")}
    return None


def _firebase_service_account():
    sa = (_notify_data().get("firebase") or {}).get("service_account")
    if isinstance(sa, dict) and sa.get("private_key") and sa.get("client_email"):
        return sa
    return None


_ITEST_CONFIG_SOURCES = describe_sources(ITEST_CONFIG_REL_PATH, ITEST_CONFIG_ENV_VAR)
_NOTIFY_DATA_SOURCES = describe_sources(NOTIFY_DATA_REL_PATH, NOTIFY_DATA_ENV_VAR)


@pytest.fixture
def require_mailosaur():
    """Skip when Mailosaur email credentials are not configured."""
    from test.itest.email_utils import _get_mailosaur_credentials
    if _get_mailosaur_credentials() is None:
        pytest.skip(f"Mailosaur credentials not configured ({_ITEST_CONFIG_SOURCES})")


@pytest.fixture
def apns_credentials() -> dict:
    """APNs platform creds {key, key_id, team_id, bundle_id}; skips the test if not fully configured."""
    creds = _apns_credentials()
    if creds is None:
        pytest.skip(f"APNs credentials not configured (apns in {_NOTIFY_DATA_SOURCES})")
    return creds


@pytest.fixture
def apns_device_token() -> str:
    """APNs device token for end-to-end push; skips the test if absent."""
    token = (_notify_data().get("apns") or {}).get("device_token")
    if not token:
        pytest.skip(f"APNs device token not configured (apns.device_token in {_NOTIFY_DATA_SOURCES})")
    return token


@pytest.fixture
def firebase_service_account() -> dict:
    """Firebase (FCM) service-account dict; skips the test if absent."""
    sa = _firebase_service_account()
    if sa is None:
        pytest.skip(f"Firebase service account not configured (firebase.service_account in {_NOTIFY_DATA_SOURCES})")
    return sa


@pytest.fixture
def firebase_device_token() -> str:
    """Firebase (FCM) device token for end-to-end push; skips the test if absent."""
    token = (_notify_data().get("firebase") or {}).get("device_token")
    if not token:
        pytest.skip(f"Firebase device token not configured (firebase.device_token in {_NOTIFY_DATA_SOURCES})")
    return token


# ============================================================================
# Thread-safe resource pools for users and devices
# ============================================================================

class ResourcePool:
    def __init__(self, initializer, resetter=None, deinitializer=None):
        self._initializer = initializer
        self._resetter = resetter
        self._deinitializer = deinitializer
        self._lock = threading.Lock()
        self._free = []

    def acquire(self):
        with self._lock:
            if self._free:
                return self._free.pop()
        # Initialize outside lock to avoid long holds
        resource = self._initializer()
        return resource

    def release(self, resource):
        if self._resetter:
            try:
                self._resetter(resource)
            except Exception as e:
                print(f"Warning resetting pooled resource: {e}")
                return  # Don't return corrupted resource to pool
        with self._lock:
            self._free.append(resource)

    def drain_free(self):
        items = []
        try:
            with self._lock:
                while self._free:
                    items.append(self._free.pop())
        except Exception:
            items = []
        for item in items:
            try:
                if self._deinitializer:
                    self._deinitializer(item)
                elif self._resetter:
                    self._resetter(item)
            except Exception as e:
                print(f"Warning deinitializing pooled resource: {e}")


def _init_user(email=None, password=None):
    """Initialize a regular end user, provisioned via Cognito (AdminCreateUser) and signed in
    through the Native /v1/user/auth/token converting API. This needs no SES/OTP —
    a unique non-Mailosaur email suffices. OTP-specific tests use their own SES-verified fixture.
    Tries to authenticate an existing user first, only provisioning a new one if that fails.

    A fixed `email` keeps one identity across runs; provisioning an existing user resets its password, so pass the
    current `password` to sign in as it without invalidating other holders.
    """
    email = email or generate_random_email()

    user = User(email, password or generate_test_password(), REGION, IDENTITY_POOL_ID, API_GATEWAY_URL, USER_API_GATEWAY_URL, IOT_ENDPOINT, end_user_pool_id=END_USER_POOL_ID,
                user_api_resource=ESPUSER_RESOURCE)
    user.mailosaur_email = email

    # Try to authenticate first - if successful, user already exists and we can reuse it
    try:
        response = user.signin()
        if response.status_code == 200:
            # Verify that tokens were actually set - if not, the user might exist but be in a bad state
            if user.token:
                # User exists and authentication succeeded - reuse it
                print(f"[User] Reusing existing user: {email}")
                # Still need to register client and get credentials
                try:
                    user.register_client("ios-dummy", "ios-user-device-token")
                except Exception as e:
                    # Client might already be registered, that's okay
                    print(f"[User] Note: Client registration: {e}")
                # Get credentials - if this fails, we'll fall through to create a new user
                creds = user.get_aws_credentials()
                if creds:
                    return user
                else:
                    print("[User] Failed to get credentials for existing user, will create new user")
            else:
                print("[User] Signin succeeded but no token received, will create new user")
    except Exception as e:
        print(f"[User] Authentication failed (user may not exist): {e}")

    # User doesn't exist yet - provision via the passwordless email OTP login, which
    # JIT-creates the user on first verify. register_user_via_lambda reads the OTP code
    # from this user's Mailosaur inbox (user.mailosaur_email set above).
    print(f"[User] Creating new user: {email}")
    user.register_user_via_lambda(email=user.username, password=user.password)
    creds = user.get_aws_credentials()
    if not creds:
        raise Exception("Failed to obtain AWS credentials after registration. User may need to authenticate first.")
    user.register_client("ios-dummy", "ios-user-device-token")
    return user



def _reset_user(user):
    # Clean up groups created by this user between tests
    try:
        delete_user_groups(user)
    except Exception as e:
        print(f"Warning cleaning user groups: {e}")
    # These users come from a pool, so anything left set here lands on whichever test borrows next.
    try:
        # First: a set flag makes the interrupt callback tear down mid-disconnect.
        user.disable_reconnect = False
        user.mqtt_disconnect_and_wait()
    except Exception:
        pass
    finally:
        # After the disconnect, not before: mqtt_disconnect() re-arms this, and the SDK clears it
        # only when .result() returns, so a failed disconnect leaves the next borrower unable to connect.
        user.disconnect_future = None
        # Nothing else drains this one -- mqtt_connect() drains shadow_queue but not connection_queue.
        while not user.connection_queue.empty():
            try:
                user.connection_queue.get_nowait()
            except Exception:
                break

    # Delete Mailosaur messages for this user
    try:
        from test.itest.email_utils import delete_mailosaur_messages_for_email
        deleted_count = delete_mailosaur_messages_for_email(
            user.mailosaur_email
        )
        if deleted_count > 0:
            print(f"Cleaned up {deleted_count} Mailosaur message(s) for {user.mailosaur_email}")
    except Exception as e:
        print(f"Warning: Could not clean up Mailosaur messages for {user.mailosaur_email}: {e}")


def _init_admin_user():
    """Initialize an admin user with a unique email address.
    Tries to authenticate with existing admin user first, only creates new user if authentication fails.

    The backend lambda force-creates and confirms the user in Cognito, so no emailed
    verification code is read here — a unique (non-Mailosaur) email is all that is needed.
    """
    email = generate_random_email()

    password = generate_test_password()
    user = User(email, password, REGION, IDENTITY_POOL_ID, API_GATEWAY_URL, USER_API_GATEWAY_URL, IOT_ENDPOINT, admin_user_pool_id=ADMIN_USER_POOL_ID, admin_client_id=ADMIN_CLIENT_ID, is_admin=True)
    user.mailosaur_email = email

    # Try to authenticate first - if successful, admin user already exists and we can reuse it
    try:
        response = user.signin(is_admin=True)
        if response.status_code == 200:
            # Verify that tokens were actually set - if not, the user might exist but be in a bad state
            if user.token:
                # Admin user exists and authentication succeeded - reuse it
                print(f"[User] Reusing existing admin user: {email}")
                # Still need to register client and get credentials
                try:
                    user.register_client("ios-dummy", "ios-user-device-token")
                except Exception as e:
                    # Client might already be registered, that's okay
                    print(f"[User] Note: Client registration: {e}")
                # Get credentials - if this fails, we'll fall through to create a new user
                creds = user.get_aws_credentials()
                if creds:
                    return user
                else:
                    print("[User] Failed to get credentials for existing admin user, will create new user")
            else:
                print("[User] Admin signin succeeded but no token received, will create new user")
    except Exception as e:
        print(f"[User] Admin authentication failed (user may not exist): {e}")

    # Admin user doesn't exist or authentication failed - create new admin user.
    # Admins are provisioned directly in the admin Cognito pool (no admin-auth API, no DB record).
    print(f"[User] Creating new admin user: {email}")
    user.create_admin_via_cognito(email=email, password=password)
    user.register_client("ios-dummy", "ios-user-device-token")
    user.get_aws_credentials()
    return user


_node_registrar_provider = None


def node_registrar_identity():
    """CognitoAuthenticationProvider string of a real admin, for direct-invoke node
    registration. The admin-node-reg handler resolves its caller from this identity and enforces
    the admin gate (the main-era "unknown-user" backdoor — any identity-less direct invoke
    became a admin — is gone). Provisions a fixed admin in the admin pool once per
    session (idempotent across sessions: creation tolerates UsernameExists) and caches the string.
    """
    global _node_registrar_provider
    if _node_registrar_provider:
        return _node_registrar_provider

    email = "node-registrar-itest@example.com"
    # password=False: this identity is only ever a provider string for a direct invoke, so it must not
    # have a password that could be used to sign in. Its user_id is pinned rather than derived, so
    # nodes registered by earlier runs keep resolving to the same caller.
    provisioner = User(email, "", REGION, IDENTITY_POOL_ID, API_GATEWAY_URL, USER_API_GATEWAY_URL,
                       IOT_ENDPOINT, admin_user_pool_id=ADMIN_USER_POOL_ID, admin_client_id=ADMIN_CLIENT_ID)
    cognito = boto3.client("cognito-idp", region_name=REGION)

    def _registrar_already_provisioned():
        """True when the pinned registrar admin already carries the attribute the admin gate reads.

        Every xdist worker initialises its own device pool, so without this read-first check all of
        them re-stamp the same fixed Cognito user at once and Cognito throttles the write
        (TooManyRequestsException is per-user, and the retry below alone is not enough at 10+ workers).

        custom:user_id is the whole condition: it is the tenant key the admin gate resolves on
        """
        try:
            attrs = {a["Name"]: a["Value"] for a in cognito.admin_get_user(
                UserPoolId=ADMIN_USER_POOL_ID, Username=email)["UserAttributes"]}
        except Exception:  # noqa: BLE001 - absent user, or a throttled read: fall through and provision
            return False
        return attrs.get("custom:user_id") == "node-registrar-itest"

    if not _registrar_already_provisioned():
        # Cognito throttles writes to a single user hard, and every worker races here on a cold
        # account, so back off and re-check rather than failing the whole worker's device pool.
        for attempt in range(5):
            if provisioner.create_admin_via_cognito(
                    email=email, password=False, user_id="node-registrar-itest"):
                break
            if _registrar_already_provisioned():
                break
            time.sleep(2 ** attempt)
        else:
            assert _registrar_already_provisioned(), "failed to provision the node-registrar identity"

    # Retried for the same reason as the write above: this read hits the same pinned user that
    # every worker is reading at once, and an unguarded throttle here kills the whole worker's
    # device pool -- the failure this function exists to prevent.
    username = None
    for attempt in range(5):
        try:
            username = cognito.admin_get_user(
                UserPoolId=ADMIN_USER_POOL_ID, Username=email)["Username"]
            break
        except ClientError as e:
            if e.response.get("Error", {}).get("Code") != "TooManyRequestsException" or attempt == 4:
                raise
            time.sleep(2 ** attempt)
    pool = f"cognito-idp.{REGION}.amazonaws.com/{ADMIN_USER_POOL_ID}"
    _node_registrar_provider = f"{pool},{pool}:CognitoSignIn:{username}"
    return _node_registrar_provider


def _init_device(key_type):
    thing_name = f"test-{key_type}-device-{uuid.uuid4()}"
    private_key_pem, cert_pem = generate_key_and_cert(thing_name, key_type)
    device = Device(thing_name, private_key_pem, cert_pem, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    device.register_test_node(caller_identity=node_registrar_identity())
    return device


@pytest.fixture
def bare_device():
    """Register bare, un-associated test device(s) with guaranteed teardown.

    A "bare" device is registered but NOT associated with any user/group and
    has no services or roles by default — the opposite of `associated_device`. This
    is exactly what the negative/isolation tests need: a node whose group_id
    IoT attribute is absent and whose cert has no service or role policies attached.

    Returns a callable so a single test can make several bare devices (e.g. the
    multi-group shadow-access test needs three). Every device it creates is
    destroyed in post-yield teardown — which pytest runs on pass, failure, AND
    error — so an inline-registered node can never leak into the node count.
    """
    created = []

    def _make(thing_name=None, key_type="rsa", services=None, roles=None, admin_group_names=None):
        if thing_name is None:
            thing_name = f"test-{key_type}-device-{uuid.uuid4()}"
        private_key_pem, cert_pem = generate_key_and_cert(thing_name, key_type)
        device = Device(thing_name, private_key_pem, cert_pem, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
        device.register_test_node(admin_group_names=admin_group_names, services=services, roles=roles, caller_identity=node_registrar_identity())
        created.append(device)
        return device

    yield _make

    for device in created:
        _destroy_device(device)


def _reset_device(device):
    # Ensure disconnected and clear transient state
    try:
        device.disconnect()
    except Exception:
        pass
    try:
        device.group_id = None
        device.subgroup_ids = None
    except Exception:
        pass

    # Drain message queues
    device.clear_queues()

    # Clear callbacks
    device.clear_callbacks()

def _destroy_device(device):
    try:
        device.disconnect()
    except Exception:
        pass
    try:
        device.destroy_test_node()
    except Exception:
        pass

def associate_device_with_group(device, user, user1_group_api,
                                group_name="Test Associated Group", node_config=None):
    """
    Connect a device, associate it with a group, and configure it.

    Uses retry logic to handle policy propagation delays after device registration.
    Pass `group_name` when the caller needs a unique group (e.g. two isolated
    tenants in one test) and `node_config` when the test drives specific params.
    Returns the created group_id.
    """

    # Use retry mechanism to handle policy propagation delays after device registration
    assert connect_device_with_retry(device), "Failed to connect the device after retries"

    # Clear queues and callbacks (to ensure clear state)
    device.clear_queues()
    device.clear_callbacks()

    # Create group and associate device
    group_id = user1_group_api.create_group(group_name)
    result = user.do_user_node_assoc(device, group_id)
    assert result is None, f"Association failed with error: {result}"
    # Validate group info propagation
    assert device.wait_for_group_info(), "Device failed to receive group info"
    assert device.group_id == group_id, f"Expected group ID {group_id}, but got {device.group_id}"
    device.set_node_config(node_config if node_config is not None else {
        "device_type": "light_bulb",
        "firmware_version": "1.0"
    })
    return group_id

def _init_associated_device():
    device = device_rsa_pool.acquire()
    user = user_pool.acquire()
    user1_group_api = Group(user)
    group_id = associate_device_with_group(device, user, user1_group_api)
    return [device, group_id, user, user1_group_api]


def _reset_associated_device(resource):
    try:
        device, group_id, user, user1_group_api = resource
    except Exception:
        return
    try:
        device.disconnect()
    except Exception:
        pass
    try:
        user.mqtt_disconnect_and_wait()
    except Exception:
        pass

    # Delete the old group
    # We do this to delete the dirty state of associated group from previous tests
    # TODO: In future implementations,we should keep the same group and perform deletion on granular level (like delete subgroups, delete other users, delete triggers, etc)
    try:
        user1_group_api.delete_group(group_id, warn_error=True)
    except Exception as e:
        print(f"Warning: failed to delete group {group_id} during reset: {e}")

    # Rebuild the environment
    try:
        new_group_id = associate_device_with_group(device, user, user1_group_api)
        resource[1] = new_group_id
    except Exception as e:
        raise RuntimeError(f"Reset failed: could not rebuild associated device environment: {e}") from e

    # We never return the user and device to their original device/user pools

def _destroy_associated(resource):
    try:
        device, group_id, user, user1_group_api = resource
    except Exception:
        return
    try:
        device.disconnect()
    except Exception:
        pass
    try:
        device.destroy_test_node()
    except Exception:
        pass
    try:
        user1_group_api.delete_group(group_id, warn_error=True)
    except Exception:
        pass
    try:
        _reset_user(user)
    except Exception:
        pass


def _destroy_user(user):
    """Session-end destructor: reset first, then remove the account itself.

    Distinct from _reset_user, which runs between tests and must leave the user usable. Without this
    every run leaves its provisioned users behind in Cognito and in espuser-user-details.
    """
    _reset_user(user)
    try:
        user.delete_user_by_email(user.username)
    except Exception as e:  # noqa: BLE001
        print(f"Warning destroying pooled user: {e}")


user_pool = ResourcePool(_init_user, _reset_user, _destroy_user)
admin_user_pool = ResourcePool(_init_admin_user, _reset_user, _destroy_user)
device_ec_pool = ResourcePool(lambda: _init_device('ec'), _reset_device, _destroy_device)
device_rsa_pool = ResourcePool(lambda: _init_device('rsa'), _reset_device, _destroy_device)
associated_device_pool = ResourcePool(_init_associated_device, _reset_associated_device, _destroy_associated)


@pytest.fixture(scope="session", autouse=True)
def _drain_pools_at_session_end():
    """
    Session-end destructor that drains each ResourcePool's free list and performs
    a stronger cleanup for pooled objects.
    - Users: run reset cleanup (disconnect MQTT, delete created groups)
    - Devices: disconnect and destroy the IoT thing/certs
    - Associated tuples: destroy device, delete the created group, reset the user
    """
    yield

    try:
        user_pool.drain_free()
    except Exception:
        pass
    try:
        admin_user_pool.drain_free()
    except Exception:
        pass
    try:
        device_ec_pool.drain_free()
    except Exception:
        pass
    try:
        device_rsa_pool.drain_free()
    except Exception:
        pass
    try:
        associated_device_pool.drain_free()
    except Exception:
        pass

def delete_user_groups(user):
    # Ensure fresh credentials before listing groups
    user.get_aws_credentials()

    group_api = Group(user)
    groups = group_api.list_groups()
    for group in groups.get('groups', []):
        print("Deleting group", group['group_id'])
        group_api.delete_group(group['group_id'], warn_error=True)

@pytest.fixture
def session_valid_device_ec():
    device = device_ec_pool.acquire()
    print("[Device] Acquired device:", device.node_thing_name)
    try:
        yield device
    finally:
        device_ec_pool.release(device)


@pytest.fixture
def unregistered_device_ec():
    """Lightweight device with key-certificates only (no AWS IoT registration).

    Use this for tests that only need device.generate_csr() and device.node_thing_name,
    such as pure Matter node association tests where use_device_key=False.

    This is fast enough, so no need to use a pool.
    """
    thing_name = f"test-ec-device-{uuid.uuid4()}"
    private_key_pem, cert_pem = generate_key_and_cert(thing_name, 'ec')
    device = Device(thing_name, private_key_pem, cert_pem, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    yield device


@pytest.fixture
def matter_group(test_user1):
    """Fixture that creates a Matter group.

    Yields a dict with:
        - user: The test user
        - group_id: The Matter group ID
        - root_ca: The group's root CA certificate
        - group_api: The Group API helper
    """
    user = test_user1
    group_api = Group(user)
    group_id = None

    try:
        # Create Matter group
        response_data = group_api.create_matter_group("Test Matter Group Fixture")
        group_id = response_data["group_id"]
        matter = response_data["matter"]
        root_ca = matter["root_ca"]

        yield {
            "user": user,
            "group_id": group_id,
            "root_ca": root_ca,
            "group_api": group_api,
        }

    finally:
        if group_id:
            group_api.delete_group(group_id)


# A minimal Light so the Light.Power/Brightness paths the cross-tenant tests
# reference resolve to a real param on the target node.
_TENANT_NODE_CONFIG = {
    "devices": [{
        "id": "Light",
        "type": "esp.device.lightbulb",
        "params": [
            {"id": "Power", "type": "esp.param.power", "properties": ["read", "write"]},
            {"id": "Brightness", "type": "esp.param.brightness", "properties": ["read", "write"]},
        ],
    }]
}


def _make_isolated_tenant(user, device, group_name):
    """Associate a (pooled) node into a new group owned by `user`.

    The device is supplied by the caller so it can be drawn from device_rsa_pool;
    associate_device_with_group overwrites its node config with _TENANT_NODE_CONFIG.

    Returns a dict: {user, group_api, group_id, device, node_id}.
    """
    group_api = Group(user)
    group_id = associate_device_with_group(
        device, user, group_api,
        group_name=group_name, node_config=_TENANT_NODE_CONFIG)
    return {
        "user": user,
        "group_api": group_api,
        "group_id": group_id,
        "device": device,
        "node_id": device.node_thing_name,
    }


@pytest.fixture
def two_tenants(test_user1, test_user2, session_valid_device_rsa, session_valid_device_rsa_2):
    """Two fully isolated tenants A and B, each with their own group + node.

    A == test_user1, B == test_user2. Neither shares anything with the other.
    This is the substrate for the cross-tenant / privilege-escalation tests
    spread across the feature test modules: tenant A attempts to reach tenant
    B's node/group/resource and must always be denied.

    Users and both nodes are pooled; only the per-tenant groups are created and
    torn down here (group deletion also removes the node associations, returning
    the pooled devices to a clean state).

    Yields (tenant_a, tenant_b). Guaranteed teardown of both groups.
    """
    tenant_a = _make_isolated_tenant(test_user1, session_valid_device_rsa, f"PEsc Tenant A {uuid.uuid4()}")
    tenant_b = _make_isolated_tenant(test_user2, session_valid_device_rsa_2, f"PEsc Tenant B {uuid.uuid4()}")
    try:
        yield tenant_a, tenant_b
    finally:
        for t in (tenant_a, tenant_b):
            try:
                t["group_api"].delete_group(t["group_id"], warn_error=True)
            except Exception:
                pass


@pytest.fixture
def session_valid_device_rsa():
    device = device_rsa_pool.acquire()
    print("[Device] Acquired device:", device.node_thing_name)
    try:
        yield device
    finally:
        device_rsa_pool.release(device)



@pytest.fixture
def session_valid_device_rsa_2():
    # A second, distinct rsa device from the SAME pool. pytest caches fixtures
    # by name, so a test needing two live pooled devices must ask for two
    # differently-named fixtures; both acquire()/release() the shared free-list.
    device = device_rsa_pool.acquire()
    print("[Device] Acquired device:", device.node_thing_name)
    try:
        yield device
    finally:
        device_rsa_pool.release(device)

@pytest.fixture
def test_user1():
    user = user_pool.acquire()
    print("[User] Acquired user:", user.sub)
    try:
        yield user
    finally:
        user_pool.release(user)

@pytest.fixture
def test_user2():
    user = user_pool.acquire()
    print("[User] Acquired user:", user.sub)
    try:
        yield user
    finally:
        user_pool.release(user)

@pytest.fixture
def test_user3():
    user = user_pool.acquire()
    print("[User] Acquired user:", user.sub)
    try:
        yield user
    finally:
        user_pool.release(user)

@pytest.fixture
def test_user4():
    user = user_pool.acquire()
    print("[User] Acquired user:", user.sub)
    try:
        yield user
    finally:
        user_pool.release(user)


@pytest.fixture
def test_user5():
    user = user_pool.acquire()
    print("[User] Acquired user:", user.sub)
    try:
        yield user
    finally:
        user_pool.release(user)


@pytest.fixture
def admin_user():
    user = admin_user_pool.acquire()
    print("[User] Acquired admin user:", user.sub)
    try:
        yield user
    finally:
        admin_user_pool.release(user)


_EMAIL_SENDER_CONFIG = {"config_name": "email-sender", "subtype": "global"}


@pytest.fixture
def verified_email_sender():
    """Pin a SES-verified global email sender for the test's duration.

    SES rejects a send whose FROM address is not verified, so any flow that mails via SES (OTP
    login, and Cognito signup once it routes through SES) needs a verified sender selected in the
    espuser-admin-config table (config_name=email-sender, subtype=global). The auto-fallback the
    code uses when the row is absent only fires when exactly one SES identity is verified; a shared
    test account carries many, so it never fires and dispatch fails. This selects a dedicated
    verified Mailosaur sender, then restores the prior row (or deletes it) on teardown. Mutates
    shared account config, so callers must carry @pytest.mark.xdist_group("env_mut").
    """
    from test.itest.email_utils import ensure_ses_verified, generate_mailosaur_email
    sender = generate_mailosaur_email(user_index="sender")
    if not sender or not ensure_ses_verified(sender):
        pytest.skip("no SES-verifiable Mailosaur sender available")

    table = boto3.resource("dynamodb", region_name=REGION).Table("espuser-admin-config")
    prior = table.get_item(Key=_EMAIL_SENDER_CONFIG).get("Item")
    table.put_item(Item={**_EMAIL_SENDER_CONFIG, "value": sender})
    try:
        yield sender
    finally:
        if prior is not None:
            table.put_item(Item=prior)
        else:
            table.delete_item(Key=_EMAIL_SENDER_CONFIG)


@pytest.fixture
def valid_device(session_valid_device_ec):
    return session_valid_device_ec

@pytest.fixture
def valid_device_rsa(session_valid_device_rsa):
    return session_valid_device_rsa


@pytest.fixture
def associated_device():
    # Use pooled associated device-resource for faster, parallel-safe reuse
    resource = associated_device_pool.acquire()
    device, group_id, pooled_user, user1_group_api = resource
    print("associated_device is ", device.node_thing_name, " and its group is ", group_id)
    print("associated device's user:", pooled_user.sub)

    assert device.connect()
    try:
        yield device, group_id, pooled_user, user1_group_api
    finally:
        associated_device_pool.release(resource)

@pytest.fixture
def two_devices_same_group(test_user1, session_valid_device_rsa, session_valid_device_rsa_2):
    """Two pooled devices associated with the same group.

    Yields:
        (device1, device2, group_id, user, group_api)

    Both devices are connected and associated with group_id before yielding.
    Useful for group-control broadcast tests. Devices are pooled (their fixtures
    reset+release them); only the group is torn down here, which also removes the
    associations.
    """
    user = test_user1
    group_api = Group(user)
    group_id = group_api.create_group("Group Control Broadcast Test Group")

    devices = [session_valid_device_rsa, session_valid_device_rsa_2]
    try:
        for device in devices:
            assert connect_device_with_retry(device), \
                f"Failed to connect device {device.node_thing_name}"
            result = user.do_user_node_assoc(device, group_id)
            assert result is None, f"Association failed for {device.node_thing_name}: {result}"
            assert device.wait_for_group_info(), \
                f"Device {device.node_thing_name} did not receive group info after association"

        # Reconnect both devices so the IoT policy re-evaluates with the
        # newly-set group_id thing attribute (policy variables are resolved
        # at connection time, not subscribe time).
        for device in devices:
            device.disconnect()
            device.clear_queues()
            assert device.connect(), \
                f"Failed to reconnect device {device.node_thing_name} after association"

        yield devices[0], devices[1], group_id, user, group_api
    finally:
        group_api.delete_group(group_id, warn_error=True)


@pytest.fixture
def shared_group(test_user2, associated_device):
    """
    Flow controller for group sharing phases with subtest-friendly API.

    Provides methods to move between ordered phases while keeping a stable
    test context, so parallel tests don't depend on execution order.
    """
    device, group_id, test_user1, user1_group_api = associated_device

    class SharedGroupFlow:
        def __init__(self):
            self._state = "begin"
            self._group_id = group_id
            self._device = device
            self._test_user1 = test_user1
            self._user1_group_api = user1_group_api
            self._test_user2 = test_user2
            self._user2_group_api = Group(test_user2)

        def details(self):
            return {
                'state': self._state,
                'group_id': self._group_id,
                'user2_group_api': self._user2_group_api,
                'user1_group_api': self._user1_group_api,
                'device': self._device,
                'test_user2': self._test_user2,
                'test_user1': self._test_user1,
            }

        def begin(self):
            # Ensure unshared state if previously shared
            if self._state == "shared":
                try:
                    self._user1_group_api.unshare_group(self._group_id, self._test_user2.user_id)
                except Exception:
                    pass
            self._state = "begin"
            return self.details()

        def share_primary(self):
            if self._state != "shared":
                self._user1_group_api.share_group(self._group_id, self._test_user2.username, "primary")
                accept_sharing_request_for(self._test_user2, self._group_id, "")
                groups = self._user2_group_api.list_groups()
                assert any(group['group_id'] == self._group_id for group in groups['groups']), "Shared group not found in test_user2's groups"
                self._state = "shared"
            return self.details()

        def unshare_primary(self):
            if self._state == "shared":
                self._user1_group_api.unshare_group(self._group_id, self._test_user2.user_id)
            self._state = "unshared"
            return self.details()

    flow = SharedGroupFlow()
    yield flow

def run_shared_group_stages(shared_group, subtests, body, stages=None):
    """
    Helper to iterate shared-group stages with subtests and correct sequencing managed internally.
    body(stage, data) will be invoked inside the subtest context for each stage.
    """
    if stages is None:
        stages = ["share_begin", "primary_share", "primary_unshare"]

    for stage in stages:
        if stage == "share_begin":
            data = shared_group.begin()
        elif stage == "primary_share":
            data = shared_group.share_primary()
        elif stage == "primary_unshare":
            data = shared_group.unshare_primary()
        else:
            raise ValueError(f"Unknown stage: {stage}")

        with subtests.test(msg=stage):
            body(stage, data)

def run_device_with_2_subgroups_stages(flow, subtests, body, stages=None):
    """
    Helper to iterate subgroup add/remove stages for device_with_2_subgroups with subtests.
    body(stage, data) will be invoked inside the subtest context for each stage.
    """
    if stages is None:
        stages = [
            "subgroup_add_begin",
            "subgroup_add_1",
            "subgroup_add_2",
            "subgroup_remove_1",
            "subgroup_remove_2",
        ]

    for stage in stages:
        if stage == "subgroup_add_begin":
            data = flow.subgroup_add_begin()
        elif stage == "subgroup_add_1":
            data = flow.subgroup_add_1()
        elif stage == "subgroup_add_2":
            data = flow.subgroup_add_2()
        elif stage == "subgroup_remove_1":
            data = flow.subgroup_remove_1()
        elif stage == "subgroup_remove_2":
            data = flow.subgroup_remove_2()
        else:
            raise ValueError(f"Unknown stage: {stage}")

        with subtests.test(msg=stage):
            body(stage, data)

@pytest.fixture
def shared_subgroup(test_user2, associated_device):
    """
    Session-scoped flow controller for subgroup sharing phases.

    Provides methods to move between ordered phases with stable test context,
    enabling parallel-safe execution while preserving per-stage subtest reporting.
    """
    device, group_id, test_user1, user1_group_api = associated_device

    class SharedSubgroupFlow:
        def __init__(self):
            self._state = "begin"
            self._group_id = group_id
            self._device = device
            self._test_user1 = test_user1
            self._user1_group_api = user1_group_api
            self._test_user2 = test_user2
            self._user2_group_api = Group(test_user2)
            self._subgroup_id = None

        def _ensure_subgroup(self):
            if self._subgroup_id is None:
                subgroup_name = f"Test Subgroup {uuid.uuid4()}"
                subgroup_id = self._user1_group_api.create_subgroup(self._group_id, subgroup_name)
                assert subgroup_id is not None, "Failed to create subgroup"
                self._user1_group_api.add_node_to_subgroup(self._group_id, subgroup_id, self._device.node_thing_name)
                self._subgroup_id = subgroup_id

        def details(self):
            return {
                'state': self._state,
                'group_id': self._group_id,
                'subgroup_id': self._subgroup_id,
                'user2_group_api': self._user2_group_api,
                'user1_group_api': self._user1_group_api,
                'device': self._device,
                'test_user2': self._test_user2,
                'test_user1': self._test_user1,
            }

        def begin(self):
            # If previously shared, bring back to base state by unsharing
            if self._state == "shared" and self._subgroup_id is not None:
                try:
                    self._user1_group_api.unshare_subgroup(self._group_id, self._subgroup_id, self._test_user2.user_id)
                except Exception:
                    pass
            self._ensure_subgroup()
            self._state = "begin"
            return self.details()

        def share_subgroup(self):
            self._ensure_subgroup()
            if self._state != "shared":
                self._user1_group_api.share_subgroup(self._group_id, self._subgroup_id, self._test_user2.username)
                accept_sharing_request_for(self._test_user2, self._group_id, self._subgroup_id)
                groups = self._user2_group_api.list_groups()
                shared_group = next((group for group in groups['groups'] if group['group_id'] == self._group_id), None)
                assert shared_group is not None, "Shared group not found in test_user2's groups"
                assert any(subgroup['subgroup_id'] == self._subgroup_id for subgroup in shared_group.get('subgroups', [])), "Shared subgroup not found in test_user2's groups"
                self._state = "shared"
            return self.details()

        def unshare_subgroup(self):
            self._ensure_subgroup()
            if self._state == "shared":
                self._user1_group_api.unshare_subgroup(self._group_id, self._subgroup_id, self._test_user2.user_id)
            self._state = "unshared"
            # Verify access removed
            groups = self._user2_group_api.list_groups()
            shared_group = next((group for group in groups['groups'] if group['group_id'] == self._group_id), None)
            assert shared_group is None or not any(subgroup['subgroup_id'] == self._subgroup_id for subgroup in shared_group.get('subgroups', [])), "Unshared subgroup still found in test_user2's groups"
            return self.details()

    flow = SharedSubgroupFlow()
    yield flow

def run_shared_subgroup_stages(shared_subgroup, subtests, body, stages=None):
    """
    Helper to iterate subgroup-sharing stages with subtests and correct sequencing managed internally.
    body(stage, data) will be invoked inside the subtest context for each stage.
    """
    if stages is None:
        stages = ["share_begin", "subgroup_share", "subgroup_unshare"]

    for stage in stages:
        if stage == "share_begin":
            data = shared_subgroup.begin()
        elif stage == "subgroup_share":
            data = shared_subgroup.share_subgroup()
        elif stage == "subgroup_unshare":
            data = shared_subgroup.unshare_subgroup()
        else:
            raise ValueError(f"Unknown stage: {stage}")

        with subtests.test(msg=stage):
            body(stage, data)


@pytest.fixture
def device_with_2_subgroups(associated_device):
    """
    Flow controller for subgroup add/remove sequence used by multiple tests.
    Provides staged methods and stable details for each stage.
    """
    device, main_group_id, test_user1, user1_group_api = associated_device

    class DeviceWith2SubgroupsFlow:
        def __init__(self):
            self._state = "begin"
            self._group_id = main_group_id
            self._device = device
            self._user1_group_api = user1_group_api
            self._test_user1 = test_user1
            self._subgroups = []
            self._removed_subgroup = None

        def details(self):
            return {
                'state': self._state,
                'group_id': self._group_id,
                'device': self._device,
                'user1_group_api': self._user1_group_api,
                'test_user1': self._test_user1,
                'subgroups': list(self._subgroups),
                'removed_subgroup': self._removed_subgroup
            }

        def subgroup_add_begin(self):
            self._state = "begin"
            return self.details()

        def subgroup_add_1(self):
            subgroup_id = self._user1_group_api.create_subgroup(self._group_id, "Test Subgroup")
            self._user1_group_api.add_node_to_subgroup(self._group_id, subgroup_id, self._device.node_thing_name)
            self._subgroups = [subgroup_id]
            self._state = "subgroup_add_1"
            return self.details()

        def subgroup_add_2(self):
            # If first subgroup not present, ensure it
            if not self._subgroups:
                self.subgroup_add_1()
            subgroup_id = self._user1_group_api.create_subgroup(self._group_id, "Test Subgroup 2")
            self._user1_group_api.add_node_to_subgroup(self._group_id, subgroup_id, self._device.node_thing_name)
            self._subgroups = [self._subgroups[0], subgroup_id]
            self._state = "subgroup_add_2"
            return self.details()

        def subgroup_remove_1(self):
            if not self._subgroups:
                self.subgroup_add_1()
            self._user1_group_api.remove_node_from_subgroup(self._group_id, self._subgroups[0], self._device.node_thing_name)
            self._removed_subgroup = self._subgroups[0]
            self._subgroups = self._subgroups[1:]
            self._state = "subgroup_remove_1"
            return self.details()

        def subgroup_remove_2(self):
            if len(self._subgroups) < 1:
                # Ensure at least one subgroup exists (and device added) before removal
                self.subgroup_add_2()
            self._user1_group_api.remove_node_from_subgroup(self._group_id, self._subgroups[0], self._device.node_thing_name)
            self._removed_subgroup = self._subgroups[0]
            self._subgroups = []
            self._state = "subgroup_remove_2"
            return self.details()

    return DeviceWith2SubgroupsFlow()


# Device 1's config in user_with_1_dev_each_in_2_groups, which config-change tests edit and set back.
DEVICE1_BASE_CONFIG = {
    "devices": [{
        "id": "Light1",
        "type": "esp.device.lightbulb",
        "params": [
            {"id": "Power", "type": "esp.param.power"},
            {"id": "Brightness", "type": "esp.param.brightness"},
            {"id": "Name", "type": "esp.param.name", "data_type": "string"},
        ],
    }, {
        "id": "Light2",
        "type": "esp.device.lightbulb",
        "params": [
            {"id": "Power", "type": "esp.param.power"},
            {"id": "Name", "type": "esp.param.name", "data_type": "string"},
        ],
    }],
}

# DEVICE1_BASE_CONFIG plus Light3, which a config-change test adds and then removes again.
DEVICE1_WITH_LIGHT3_CONFIG = {
    "devices": DEVICE1_BASE_CONFIG["devices"] + [{
        "id": "Light3",
        "type": "esp.device.lightbulb",
        "params": [{"id": "Power", "type": "esp.param.power"}],
    }],
}


def set_node_config_checked(device, config):
    """set_node_config with retries. The 5s ack window is sometimes missed on a cold node-config lambda; the call is idempotent, so retry rather than let a device silently proceed unconfigured (discovery then sees fewer endpoints)."""
    for _ in range(3):
        if device.set_node_config(config):
            return
    pytest.fail(f"set_node_config never acknowledged for {device.node_thing_name}")


@pytest.fixture
def user_with_1_dev_each_in_2_groups(test_user1, session_valid_device_rsa, session_valid_device_rsa_2):
    # Create two groups
    user1_group_api = Group(test_user1)
    group1_id = user1_group_api.create_group("Test Group 1")
    group2_id = user1_group_api.create_group("Test Group 2")

    # Two pooled rsa devices with different configs. set_node_config below
    # overwrites whatever config a reused device carried from a prior test.
    device1 = session_valid_device_rsa
    assert device1.connect(), "Failed to connect the device"
    set_node_config_checked(device1, DEVICE1_BASE_CONFIG)

    device2 = session_valid_device_rsa_2
    assert device2.connect(), "Failed to connect the device"
    set_node_config_checked(device2, {
        "devices": [{
            "id": "Switch1",
            "type": "esp.device.switch",
            "params": [
                {"id": "Power", "type": "esp.param.power"}
            ]
        }],
        "info": {
            "fw_version": "1.1.0"
        }
    })

    # Associate devices with groups
    result = test_user1.do_user_node_assoc(device1, group1_id)
    assert result is None, f"Association failed with error: {result}"
    result = test_user1.do_user_node_assoc(device2, group2_id)
    assert result is None, f"Association failed with error: {result}"
    yield device1, device2, group1_id, group2_id, test_user1
    # Cleanup. Both devices are pooled — their fixtures reset+release them, so
    # only the groups are torn down here (which also removes the associations).
    user1_group_api.delete_group(group1_id)
    user1_group_api.delete_group(group2_id)


@pytest.fixture
def user_with_multi_capability_device(test_user1, session_valid_device_rsa):
    """One device declaring every param type the SmartThings mapping supports.

    Kept separate from user_with_1_dev_each_in_2_groups because adding these params
    to Light1 would change its deviceHandlerType and break the discovery assertions
    that fixture's tests make.

    Yields (device, group_id, test_user1). Device ids and their handler types:
      RGBLight   power+brightness+hue+saturation -> c2c-rgb-color-bulb
      CCTLight   power+brightness+cct            -> c2c-color-temperature-bulb
      Fan        power+speed                     -> c2c-fan
      Thermostat setpoint-temperature            -> c2c-thermostat
    """
    user1_group_api = Group(test_user1)
    group_id = user1_group_api.create_group("Test Capability Group")

    device = session_valid_device_rsa
    assert device.connect(), "Failed to connect the device"

    config = {
        "devices": [{
            "id": "RGBLight",
            "type": "esp.device.lightbulb",
            "params": [
                {"id": "Power", "type": "esp.param.power"},
                {"id": "Brightness", "type": "esp.param.brightness"},
                {"id": "Hue", "type": "esp.param.hue"},
                {"id": "Saturation", "type": "esp.param.saturation"},
            ]
        }, {
            "id": "CCTLight",
            "type": "esp.device.lightbulb",
            "params": [
                {"id": "Power", "type": "esp.param.power"},
                {"id": "Brightness", "type": "esp.param.brightness"},
                {"id": "CCT", "type": "esp.param.cct"},
            ]
        }, {
            "id": "Fan",
            "type": "esp.device.fan",
            "params": [
                {"id": "Power", "type": "esp.param.power"},
                {"id": "Speed", "type": "esp.param.speed"},
            ]
        }, {
            "id": "Thermostat",
            "type": "esp.device.thermostat",
            "params": [
                {"id": "Setpoint", "type": "esp.param.setpoint-temperature"},
            ]
        }]
    }
    # Same retry rationale as user_with_1_dev_each_in_2_groups: the 5s ack window is
    # sometimes missed on a cold node-config lambda and the call is idempotent.
    for _attempt in range(3):
        if device.set_node_config(config):
            break
    else:
        pytest.fail(f"set_node_config never acknowledged for {device.node_thing_name}")

    result = test_user1.do_user_node_assoc(device, group_id)
    assert result is None, f"Association failed with error: {result}"

    yield device, group_id, test_user1

    # The device is pooled and reset by its own fixture; dropping the group also
    # removes the association.
    user1_group_api.delete_group(group_id)


@pytest.fixture(scope="function")
def test_device_new():
    """
    Fixture that creates a fresh test device for each test.
    Using function scope to ensure each test gets a clean device.
    """
    # Create a unique device name using UUID
    device_name = f"test-device-{uuid.uuid4()}"

    # Create the device with RSA key pair
    device = Device(device_name, *generate_key_and_cert(device_name, 'rsa'),
                   CA_CERT, IOT_ENDPOINT, REGION, DEBUG)

    yield device  # Provide the device to the test

    # Cleanup after the test
    try:
        device.disconnect()
    except Exception:
        pass  # Ignore disconnect errors
    try:
        device.destroy_test_node()
    except Exception:
        pass  # Ignore cleanup errors


@pytest.fixture
def node_csv_uploader(request):
    """
    Fixture that generates and uploads node registration CSV, then cleans up the S3 file.
    Usage:
        s3_path = node_csv_uploader(user, nodes)
        # or
        s3_path, certs = node_csv_uploader(user, nodes, return_certs=True)
    """
    uploaded_files = []

    def _upload(user, nodes, return_certs=False):
        result = generate_and_upload_node_csv(user, nodes, return_certs)
        # Track S3 path for cleanup
        if return_certs:
            s3_path, certs = result
            uploaded_files.append(s3_path)
            return s3_path, certs
        else:
            s3_path = result
            uploaded_files.append(s3_path)
            return s3_path

    yield _upload

    # Cleanup: Delete all uploaded S3 files
    for s3_path in uploaded_files:
        try:
            s3_parts = s3_path.replace("s3://", "").split("/", 1)
            if len(s3_parts) == 2:
                bucket, key = s3_parts
                s3 = boto3.client('s3', region_name=REGION)
                s3.delete_object(Bucket=bucket, Key=key)
                print(f"Fixture cleanup: Deleted S3 file: {s3_path}")
        except Exception as e:
            print(f"Fixture cleanup warning: Failed to delete S3 file {s3_path}: {e}")


# ============================================================================
# Helper functions
# ============================================================================

def accept_sharing_request_for(user, group_id, subgroup_id):
    # Try up to 3 times with 2 second delays
    max_retries = 3
    retry_delay = 2

    # Ensure user has valid credentials
    if not user.token:
        user_log(f"Getting new token for user {user.username}")
        user.get_cognito_token()
    if not user.credentials:
        user_log(f"Getting new credentials for user {user.username}")
        user.get_aws_credentials()

    for attempt in range(max_retries):
        user_log(f"Attempt {attempt + 1}/{max_retries} to find sharing request for group {group_id}")
        sharing_requests = user.get_sharing_requests()
        if sharing_requests is None:
            user_log("Failed to retrieve sharing requests")
            if attempt < max_retries - 1:
                time.sleep(retry_delay)
                continue
            raise AssertionError("Failed to retrieve sharing requests")

        user_log(f"Retrieved sharing requests: {sharing_requests}")

        # Find the correct sharing request for the group we just shared
        sharing_request_id = None
        for request in sharing_requests:
            user_log(f"Checking request: {request}")
            # Handle both None and empty string for subgroup_id
            request_subgroup = request['subgroup_id']
            if request['group_id'] == group_id and (request_subgroup == subgroup_id or (subgroup_id is None and request_subgroup == '')):
                sharing_request_id = request['sharing_request_id']
                user_log(f"Found matching sharing request: {sharing_request_id}")
                break

        if sharing_request_id is not None:
            # Found the request, process it
            user_log(f"Processing sharing request {sharing_request_id}")
            assert user.process_sharing_request(sharing_request_id, 'accept')
            return True

        # If we didn't find the request and this isn't the last attempt, wait and retry
        if attempt < max_retries - 1:
            user_log(f"Sharing request not found, waiting {retry_delay} seconds before retry")
            time.sleep(retry_delay)

    raise AssertionError(f"Sharing request for group {group_id} and subgroup {subgroup_id} not found after {max_retries} attempts")


def assert_subgroup_in_group(groups, group_id, subgroup_id):
    for group in groups['groups']:
        if group['group_id'] == group_id:
            assert any(subgroup['subgroup_id'] == subgroup_id for subgroup in group['subgroups']), f"Shared subgroup {subgroup_id} not found in group {group_id}"
            return
    raise AssertionError(f"Group {group_id} not found in user's groups")


def validate_user_group_dynamodb_entry(user_id, group_id, expected_item):
    # Use boto3 to verify DynamoDB entry
    dynamodb = boto3.resource('dynamodb', region_name=REGION)
    user_group_table = dynamodb.Table('rmng-user-group-assoc')

    # Get the entry for test_user2
    response = user_group_table.get_item(
        Key={
            'user_id': user_id,
            'group_id': group_id
        }
    )
    response['Item']['sub_entity_ids'] = sorted(response['Item']['sub_entity_ids'])
    assert response['Item'] == expected_item


def connect_device_with_retry(device, max_retries=5, base_delay=2):
    """Connect a device over MQTT, retrying past transient IoT Core contention.

    Defaults are deliberately patient (5 attempts, 2s base -> 2/4/8/16s backoff, ~30s total).
    Under `--dist=loadgroup` every worker holds its own MQTT connections, and the TLS handshake
    to IoT Core gets starved: runs showed AWS_IO_TLS_NEGOTIATION_TIMEOUT followed by socket
    timeouts, exhausting the previous 3-attempt/2s budget (~6s) and failing fixture setup for
    tests that were otherwise fine. Connecting is setup, not the assertion under test, so it is
    worth waiting out rather than turning into a spurious error.
    """
    for attempt in range(max_retries):
        try:
            if device.connect():
                return True
            _drop_stale_mqtt_connection(device)
            if attempt < max_retries - 1:
                time.sleep(base_delay * (2 ** attempt))  # Exponential backoff
        except Exception as e:
            print(f"Connection attempt {attempt + 1} failed: {str(e)}")
            _drop_stale_mqtt_connection(device)
            if attempt < max_retries - 1:
                time.sleep(base_delay * (2 ** attempt))
    return False


def _drop_stale_mqtt_connection(device):
    """Tear down a half-open connection so the next attempt is a real one.

    Device.connect() returns True whenever mqtt_connection is set, but it sets that before
    subscribing and returns False if the subscribe fails -- so without this the next attempt
    short-circuits to success and the caller gets a device that never subscribed to from_cloud.
    Raising the retry count makes that false success more reachable, not less.
    """
    try:
        device.disconnect()
    except Exception:
        pass
    device.mqtt_connection = None


def device_s3_client_with_retry(device, role_alias=None, max_retries=5, base_delay=2):
    """S3 client from the IoT Credential Provider, retried past registry propagation.

    Pooled test devices are registered with no services or roles (see `_init_device`), so
    `rmng-node-file-policy` is not on their certificate; `Device.get_s3_client` attaches it
    just-in-time and immediately asks the credential provider for credentials. Both
    `ListThingPrincipals` and `AttachPolicy` are eventually consistent, so that first call can
    see an empty principal list (nothing gets attached) or hit a provider that has not yet seen
    the attachment — either way the mTLS request comes back 403. Serially the window is short
    enough to miss; under `--dist=loadgroup` the extra registry load widens it and the test
    flakes. Retrying the whole attach+fetch closes it.
    """
    alias = role_alias or DEVICE_FILE_ROLE_ALIAS
    last_error = None
    for attempt in range(max_retries):
        try:
            return device.get_s3_client(CREDENTIAL_PROVIDER_ENDPOINT, alias, REGION)
        except requests.exceptions.HTTPError as e:
            status = e.response.status_code if e.response is not None else None
            if status not in (403, 400):
                raise
            last_error = e
            print(f"[S3 Cred Provider] attempt {attempt + 1}/{max_retries} got {status}; "
                  f"retrying after IoT policy propagation")
            if attempt < max_retries - 1:
                time.sleep(base_delay * (2 ** attempt))
        except ClientError as e:
            # get_s3_client calls list_thing_principals and attach_policy before the mTLS fetch,
            # and those throttle under loadgroup contention -- the very contention this retries
            # for. Catching only HTTPError let that escape and fail the test outright.
            code = e.response.get("Error", {}).get("Code", "")
            if code not in ("ThrottlingException", "TooManyRequestsException",
                            "LimitExceededException", "InternalFailure", "ServiceUnavailable"):
                raise
            last_error = e
            print(f"[S3 Cred Provider] attempt {attempt + 1}/{max_retries} got {code} from the IoT "
                  f"registry; retrying")
            if attempt < max_retries - 1:
                time.sleep(base_delay * (2 ** attempt))
    raise AssertionError(
        f"credential provider kept denying {device.node_thing_name} after {max_retries} "
        f"attempts: {last_error}"
    )


# ---------------------------------------------------------------------------
# Shadow / presence helpers
#
# Shared by the device-status, association and event-pipeline suites, which all
# need to read a named shadow or wait for the presence lambda to write one.
# ---------------------------------------------------------------------------

def iot_data_client():
    """boto3 iot-data client bound to this deployment's IoT endpoint."""
    return boto3.client("iot-data", region_name=REGION, endpoint_url=f"https://{IOT_ENDPOINT}")


def get_shadow(thing_name, shadow_name):
    """Shadow document, or None when the shadow does not exist."""
    iot_data = iot_data_client()
    try:
        response = iot_data.get_thing_shadow(thingName=thing_name, shadowName=shadow_name)
    except iot_data.exceptions.ResourceNotFoundException:
        return None
    return json.loads(response["payload"].read())


def reported_state(thing_name, shadow_name):
    """The shadow's reported state, or {} when the shadow does not exist."""
    return (get_shadow(thing_name, shadow_name) or {}).get("state", {}).get("reported", {})


def wait_for_reported_online(thing_name, shadow_name, expected, timeout=60):
    """Poll a shadow until reported.online is `expected`.

    Returns the last value seen, so a failing caller can report what the shadow
    was stuck at rather than just that it timed out. The default timeout clears
    the presence lambda's 10s offline delay plus the round-trip through
    nodes-online and the shadow write, which runs ~25s in practice.
    """
    deadline = time.time() + timeout
    while True:
        online = reported_state(thing_name, shadow_name).get("online")
        if online is expected or time.time() >= deadline:
            return online
        time.sleep(2)


def wait_for_shadow_absent(thing_name, shadow_name, timeout=30):
    """Poll until the named shadow no longer exists."""
    deadline = time.time() + timeout
    while time.time() < deadline:
        if get_shadow(thing_name, shadow_name) is None:
            return True
        time.sleep(2)
    return False


def request_from_cloud(device, event_name, attempts=3, timeout=20):
    """Publish a to_cloud event and return the matching from_cloud answer.

    Re-asks like firmware does: the reply crosses the IoT rule, the lambda (via
    SQS when the deployment is in that mode) and back, which exceeds 20s under
    load — the SDK's own setNodeConfig ack waits 30s for the same reason.
    """
    for _ in range(attempts):
        while not device.from_cloud_queue.empty():
            device.from_cloud_queue.get_nowait()
        if not device.publish_to_cloud({"event": [event_name]}):
            continue
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                message = device.from_cloud_queue.get(timeout=2)
            except Empty:
                continue
            if event_name in message:
                return message[event_name]
    return None


def wait_for_node_session(thing_name, timeout=30):
    """Wait for node_connected_rule to record the broker session in rmng-nodes-online.

    Returns (sessionIdentifier, versionNumber), or (None, None) on timeout, so a
    caller can build an exactly-matching disconnect event. Presence disconnects
    are dropped outright when there is no row, so the disconnect path is only
    reachable once this lands.
    """
    table = boto3.resource("dynamodb", region_name=REGION).Table("rmng-nodes-online")
    deadline = time.time() + timeout
    while time.time() < deadline:
        item = table.get_item(Key={"clientId": thing_name}).get("Item")
        if item and item.get("sessionIdentifier"):
            return item["sessionIdentifier"], int(item.get("versionNumber", 0))
        time.sleep(2)
    return None, None


def invoke_node_disconnected(thing_name, reason):
    """Invoke rmng-node-conn, as the presence rule would, with a disconnect of the node's current session for reason, fail on a function error, and return the event sent."""
    session_id, version_number = wait_for_node_session(thing_name)
    assert session_id, f"node_connected_rule did not populate rmng-nodes-online for {thing_name}"
    event = {
        "clientId": thing_name,
        "eventType": "disconnected",
        "sessionIdentifier": session_id,
        "versionNumber": version_number,
        "timestamp": int(time.time() * 1000),
        "disconnectReason": reason,
    }
    response = boto3.client("lambda", region_name=REGION).invoke(
        FunctionName="rmng-node-conn", InvocationType="RequestResponse", Payload=json.dumps(event).encode())
    assert response["StatusCode"] == 200 and "FunctionError" not in response, response["Payload"].read()
    return event


def generate_and_upload_node_csv(user, nodes, return_certs=False):
    """
    Generate node registration CSV with real certificates and upload it to the API.
    Args:
        user (User): User object to use for upload
        nodes (list): List of node dicts with keys: node_id, city, type, model, subtype, key_type
        return_certs (bool): If True, return generated certificates along with S3 path
    Returns:
        str or tuple: S3 path of the uploaded CSV file, or (s3_path, certs_dict) if return_certs=True
    """
    print("Generating and uploading node registration CSV with real certificates...")

    # Create test/test_data directory if it doesn't exist
    test_data_dir = os.path.join('build', 'test')
    os.makedirs(test_data_dir, exist_ok=True)

    # Generate certificates and create CSV content
    csv_data = []
    csv_data.append(["node_id", "certs", "city", "type", "model", "subtype"])
    generated_certs = {}  # Store generated certificates

    for node in nodes:
        print(f"Generating {node['key_type'].upper()} certificate for {node['node_id']}...")

        # Generate key and certificate using the function from test_device
        private_key_pem, cert_pem = generate_key_and_cert(
            thing_name=node['node_id'],
            key_type=node['key_type']
        )
        node_cert, _ = split_combined_cert_pem(cert_pem)

        # Store certificates if requested
        if return_certs:
            generated_certs[node['node_id']] = {
                'private_key': private_key_pem,
                'cert': cert_pem
            }

        # Add row data
        csv_data.append([
            node['node_id'],
            node_cert,
            node['city'],
            node['type'],
            node['model'],
            node['subtype']
        ])

        print(f"Certificate generated for {node['node_id']} ({len(cert_pem)} characters)")

    # Unique because the API derives the S3 key from this basename alone, so concurrent workers
    # otherwise overwrite each other's upload; <=50 chars or file_name validation 500s the request.
    timestamp = datetime.datetime.now().strftime("%H%M%S")
    csv_filename = os.path.join(test_data_dir, f"node_registration_upload_{timestamp}_{os.urandom(4).hex()}.csv")
    try:
        # Write to CSV file
        with open(csv_filename, 'w', newline='', encoding='utf-8') as csvfile:
            writer = csv.writer(csvfile)
            writer.writerows(csv_data)

        file_size = os.path.getsize(csv_filename)
        print(f"\nGenerated CSV file: {csv_filename} ({file_size} bytes)")

        # Upload the file using the new upload_file method
        print("Uploading CSV file to S3...")
        success, result = user.upload_file(csv_filename, 'node_cert')
        assert success, f"File upload failed: {result}"
        s3_path = result
        print(f"CSV file uploaded successfully to {s3_path}!")

        if return_certs:
            return s3_path, generated_certs
        else:
            return s3_path
    finally:
        # Clean up temporary file
        try:
            if os.path.exists(csv_filename):
                os.remove(csv_filename)
                print(f"Cleaned up temporary file: {csv_filename}")
        except Exception as e:
            print(f"Warning: Could not clean up {csv_filename}: {e}")


# ============================================================================
# Matter Certificate Helper Functions
# ============================================================================

# Matter OIDs from spec
MATTER_FABRIC_ID_OID = "1.3.6.1.4.1.37244.1.5"
MATTER_NODE_ID_OID = "1.3.6.1.4.1.37244.1.1"
MATTER_CAT_ID_OID = "1.3.6.1.4.1.37244.1.6"
MATTER_RCAC_ID_OID = "1.3.6.1.4.1.37244.1.4"


def parse_certificate_pem(cert_pem):
    """Parse a PEM-encoded certificate."""
    return x509.load_pem_x509_certificate(cert_pem.encode())


def verify_certificate_signed_by(cert_pem, root_ca_pem):
    """Verify that a certificate was signed by the given Root CA."""
    cert = parse_certificate_pem(cert_pem)
    root_ca = parse_certificate_pem(root_ca_pem)

    try:
        root_ca.public_key().verify(
            cert.signature,
            cert.tbs_certificate_bytes,
            ec.ECDSA(cert.signature_hash_algorithm)
        )
        return True
    except Exception:
        return False


def extract_matter_oids(cert_pem):
    """Extract Matter-specific OIDs from certificate subject."""
    cert = parse_certificate_pem(cert_pem)
    result = {'fabric_id': None, 'node_id': None, 'cat_id': None, 'rcac_id': None}

    for attr in cert.subject:
        oid = attr.oid.dotted_string
        if oid == MATTER_FABRIC_ID_OID:
            result['fabric_id'] = attr.value
        elif oid == MATTER_NODE_ID_OID:
            result['node_id'] = attr.value
        elif oid == MATTER_CAT_ID_OID:
            result['cat_id'] = attr.value
        elif oid == MATTER_RCAC_ID_OID:
            result['rcac_id'] = attr.value

    return result


def launch_chromium(playwright):
    """Launch a headless Chromium, installing the browser binary on first use so a browser test needs no manual `playwright install`. Skips when neither the existing binary nor a fresh install can launch, so suites that only need HTTP-level coverage are unaffected.

    Every browser test goes through here rather than calling `playwright.chromium.launch()` itself: a direct call in one helper is a hard failure on any runner whose image ships no browser binary.
    """
    import subprocess
    import sys

    try:
        return playwright.chromium.launch(headless=True)
    except Exception:  # noqa: BLE001
        pass

    try:
        subprocess.run([sys.executable, "-m", "playwright", "install", "chromium"], check=True)
        return playwright.chromium.launch(headless=True)
    except Exception as e:  # noqa: BLE001
        pytest.skip(f"chromium unavailable ({e})")


@pytest.fixture(scope="session")
def chromium_browser():
    """Session-scoped headless Chromium for browser-level tests."""
    playwright_sync = pytest.importorskip("playwright.sync_api")

    with playwright_sync.sync_playwright() as p:
        browser = launch_chromium(p)
        yield browser
        browser.close()


def allow_if_asked(session, location):
    """Where a sign-in lands for the client: a client without first_party is held for consent, so answer Allow as the person would."""
    from urllib.parse import urlparse
    if not urlparse(location).path.endswith("/user/login/consent"):
        return location
    return espuser_oauth.allow_consent(session)


def sign_in_on_our_page(session, username, password, provider=None):
    """Type the password on our sign-in page for the sign-in the session's flow cookie holds, and return where the browser goes next, past any consent screen."""
    _, location = espuser_oauth.submit_password(session, username, password, provider)
    return allow_if_asked(session, location)


def complete_federation_login(client_id, redirect_uri, username, password, scope,
                              provider=None, follow_final=False,
                              client_secret=None, secret_via="basic", before_callback=None,
                              code_only=False):
    """Drive a full login and return the token response JSON.

    authorize -> the password on our sign-in page -> code exchange. provider names an oidc row to sign
    in through instead: federation start -> the provider's hosted UI -> our callback.
    Raises AssertionError with the failing step's status, so a caller sees where it broke. Set
    follow_final to get the callback response instead of exchanging, for tests that expect no code, or
    code_only to get the issued code, past any consent screen, without exchanging it.
    A confidential client passes client_secret; secret_via picks how it authenticates at the token
    endpoint — "basic" (HTTP Basic, what Alexa sends) or "post" (form-body credentials, what Google
    account linking sends). before_callback(callback_url) runs between the provider's login and our
    callback, for tests that need a pause there or a probe of the callback from another browser.
    """
    from urllib.parse import parse_qs as _parse_qs, urlparse as _urlparse

    import requests as _requests

    verifier, challenge = pkce_pair()
    session = _requests.Session()

    authz = session.get(f"{USER_API_GATEWAY_URL}/oauth2/authorize", params={
        "response_type": "code",
        "client_id": client_id,
        "redirect_uri": redirect_uri,
        "scope": scope,
        "state": "fed-state",
        "code_challenge": challenge,
        "code_challenge_method": "S256",
    }, allow_redirects=False)
    assert authz.status_code == 302, f"authorize: {authz.status_code} {authz.text[:200]}"
    assert flow_id_from_cookie(authz), "authorize must set the __Host-esp_flow_id cookie"

    if provider is None:
        assert not (follow_final or before_callback), "follow_final and before_callback are about our callback, so they need provider"
        landed = sign_in_on_our_page(session, username, password)
    else:
        fed = session.get(f"{USER_API_GATEWAY_URL}/user/login/federation/start",
                          params={"provider": provider, "flow_id": flow_id_from_cookie(authz)}, allow_redirects=False)
        assert fed.status_code == 302, f"federation start: {fed.status_code} {fed.text[:200]}"

        our_callback = cognito_hosted_login(session, fed.headers["Location"], username, password)
        if before_callback:
            before_callback(our_callback)
        cb = session.get(our_callback, allow_redirects=False)
        if follow_final:
            return cb

        assert cb.status_code == 302, f"federation callback: {cb.status_code} {cb.text[:300]}"
        landed = allow_if_asked(session, cb.headers["Location"])
    code = _parse_qs(_urlparse(landed).query).get("code", [None])[0]
    assert code, f"callback carried no code: {landed}"
    if code_only:
        return code

    data = {
        "grant_type": "authorization_code",
        "code": code,
        "code_verifier": verifier,
        "client_id": client_id,
        "redirect_uri": redirect_uri,
    }
    auth = None
    if client_secret is not None:
        if secret_via == "basic":
            auth = (client_id, client_secret)
        else:
            data["client_secret"] = client_secret
    token = _requests.post(f"{USER_API_GATEWAY_URL}/oauth2/token", data=data, auth=auth)
    assert token.status_code == 200, f"token exchange: {token.status_code} {token.text[:300]}"
    return token.json()


def decode_jwt_claims(token):
    """Decode a JWT payload without verifying; signature coverage lives in test_oidc_discovery."""
    import base64 as _b64
    import json as _json
    payload = token.split(".")[1]
    payload += "=" * (-len(payload) % 4)
    return _json.loads(_b64.urlsafe_b64decode(payload))


@pytest.fixture
def provision_end_user():
    """Factory for provider accounts whose contacts are already verified, so no email or SMS delivery
    is involved. A factory rather than a plain fixture because a test may need several, with different
    attributes; everything made through it is removed afterwards, including the user rows the logins
    created.
    """
    made = []

    def _make(username, attributes, password):
        cognito = boto3.client('cognito-idp', region_name=REGION)
        cognito.admin_create_user(
            UserPoolId=END_USER_POOL_ID, Username=username, MessageAction='SUPPRESS',
            UserAttributes=[{"Name": k, "Value": v} for k, v in attributes.items()],
        )
        cognito.admin_set_user_password(
            UserPoolId=END_USER_POOL_ID, Username=username, Password=password, Permanent=True,
        )
        made.append((username, attributes.get("email"), attributes.get("phone_number")))
        return username

    yield _make
    remove_end_users(END_USER_POOL_ID, made)


def remove_end_users(pool_id, people):
    """Delete each (username, email, phone) from the Cognito pool and the account rows their sign-ins created."""
    cognito = boto3.client('cognito-idp', region_name=REGION)
    table = boto3.resource('dynamodb', region_name=REGION).Table('espuser-user-details')
    user_ids = set()
    for username, email, phone in people:
        try:
            cognito.admin_delete_user(UserPoolId=pool_id, Username=username)
        except Exception:  # noqa: BLE001
            pass
        # Ids are opaque, so the row is found through the contact indexes rather than computed.
        for index, attribute, value in (
            ('espuser-user-details-by-email', 'email', (email or "").lower()),
            ('espuser-user-details-by-phone', 'phone', phone or ""),
        ):
            if not value:
                continue
            try:
                items = table.query(IndexName=index,
                                    KeyConditionExpression=Key(attribute).eq(value)).get('Items', [])
                user_ids.update(i['user_id'] for i in items)
            except Exception:  # noqa: BLE001
                pass
    for user_id in user_ids:
        try:
            table.delete_item(Key={'user_id': user_id})
        except Exception:  # noqa: BLE001
            pass
# ============================================================================
# Webhook mock (test-infra deployed by `make itest-setup`)
# ============================================================================

# Path to the test-infra outputs written by `make itest-setup`.
_TEST_INFRA_OUTPUTS = "build/cdk/cdk-outputs-test.json"
_USER_ENDPOINTS_TABLE = "rmng-user-endpoints"


def _load_mock_infra():
    """Return (base_url, api_key) for the test webhook mock, or None if not deployed."""
    try:
        with open(_TEST_INFRA_OUTPUTS) as f:
            outputs = json.load(f).get("rmng-test-infra-base", {})
    except (FileNotFoundError, json.JSONDecodeError):
        return None
    base_url = outputs.get("ApiGatewayUrl")
    secret_arn = outputs.get("MockApiKeySecretArn")
    if not base_url or not secret_arn:
        return None
    api_key = boto3.client("secretsmanager").get_secret_value(
        SecretId=secret_arn
    )["SecretString"]
    return base_url, api_key


@pytest.fixture(scope="session")
def webhook_mock():
    """Yield (base_url, api_key) for the webhook mock `make itest-setup` deploys.

    Nothing on a Lambda changes: the backend delivers only endpoints a test marked
    with mark_itest_endpoints to the mock, and every other endpoint in the account,
    QA's and real users' included, keeps going to the real service. Skips the
    requesting test(s) when the infra isn't deployed. Tests send the api_key on their
    own validate GETs.
    """
    infra = _load_mock_infra()
    if infra is None:
        pytest.skip(
            "test webhook mock not deployed; run `make itest-setup` first"
        )
    return infra


def _endpoint_rows(user, integration_id):
    """Return the endpoints table and the user's rows on integration_id."""
    table = boto3.resource("dynamodb", region_name=REGION).Table(_USER_ENDPOINTS_TABLE)
    rows = table.query(
        KeyConditionExpression=Key("user_id").eq(user.sub)
        & Key("integration_endpoint").begins_with(f"{integration_id}#"),
    )["Items"]
    return table, rows


def _row_key(row):
    return {"user_id": row["user_id"], "integration_endpoint": row["integration_endpoint"]}


def mark_itest_endpoints(user, integration_id):
    """Route every endpoint the user has on integration_id to the webhook mock.

    Call it after the test creates the endpoint and after anything that re-links it
    (a Google SYNC, a SmartThings grant): those rewrite the row and drop the mark,
    which is also what keeps a real re-link of the same login off the mock.
    """
    table, rows = _endpoint_rows(user, integration_id)
    assert rows, f"no {integration_id} endpoint to mark for user {user.sub}"
    for row in rows:
        table.update_item(
            Key=_row_key(row),
            UpdateExpression="SET test_mock = :on",
            ExpressionAttributeValues={":on": True},
        )


def delete_endpoints(user, integration_id):
    """Drop every endpoint the user has on integration_id. Pooled users keep rows, marks included, from earlier tests."""
    table, rows = _endpoint_rows(user, integration_id)
    for row in rows:
        table.delete_item(Key=_row_key(row))


# ---------------------------------------------------------------------------
# Bridge fixtures. A bridge is a node that fronts non-IP children (see
# docs/en/specs/bridge.md); these build one, park it in a group, and seed
# children against it. The pool mirrors the device pool above: acquired
# bridges are reset between tests and drained at session end.
# ---------------------------------------------------------------------------


@pytest.fixture(scope="session")
def _bridge_stack_deployed():
    """Skip this directory when the bridge stacks are not deployed.

    `bridge` is an optional stack group, so a deployment may not have it. The
    bridge fixtures depend on this, which skips those tests instead of failing
    them on a missing rmng-bridge-children table. Tests needing no bridge
    resources (the pure dispatch-rule test) do not depend on it and still run.
    """
    if "rmng-bridge-core" not in rmng_outputs:
        pytest.skip("bridge stacks not deployed (optional stack group 'bridge')")


@pytest.fixture
def drain():
    """Return the queue-drain helper for use in test bodies."""
    def _do(q):
        while True:
            try:
                q.get_nowait()
            except Empty:
                break
    return _do


def stored_roles(node_id):
    """The roles on the node's rmng-nodes row, read from node_type on a row written before roles existed; [] when it has none."""
    item = boto3.resource("dynamodb", region_name=REGION).Table("rmng-nodes").get_item(
        Key={"node_id": node_id}).get("Item", {})
    if "roles" in item:
        return list(item["roles"])
    return [item["node_type"]] if item.get("node_type") else []


def bridge_child_ids(bridge_thing_name):
    """Child node IDs in rmng-bridge-children for this bridge."""
    resp = boto3.client("dynamodb", region_name=REGION).query(
        TableName="rmng-bridge-children",
        KeyConditionExpression="parent_node_id = :p",
        ExpressionAttributeValues={":p": {"S": bridge_thing_name}},
    )
    return [item["child_node_id"]["S"] for item in resp.get("Items", [])]


def cleanup_bridge_children(bridge_thing_name):
    ddb = boto3.client("dynamodb")
    iot = boto3.client("iot", region_name=REGION)
    try:
        children = bridge_child_ids(bridge_thing_name)
    except Exception:
        return
    for child in children:
        try:
            iot.delete_thing(thingName=child)
        except Exception:
            pass
        try:
            ddb.delete_item(
                TableName="rmng-bridge-children",
                Key={"parent_node_id": {"S": bridge_thing_name}, "child_node_id": {"S": child}},
            )
        except Exception:
            pass


def bridge_associate_and_ready(bridge, user, group_api):
    assert connect_device_with_retry(bridge), \
        f"Failed to connect bridge {bridge.node_thing_name}"
    group_id = group_api.create_group("Bridge Test Group")
    assoc_err = user.do_user_node_assoc(bridge, group_id)
    assert assoc_err is None, f"Bridge association failed: {assoc_err}"
    assert bridge.wait_for_group_info(), \
        f"Bridge {bridge.node_thing_name} did not receive group info"
    # Reconnect so IoT policy re-evaluates with the new group_id Thing attribute
    bridge.disconnect()
    bridge.clear_queues()
    assert bridge.connect(), f"Failed to reconnect bridge {bridge.node_thing_name}"
    return group_id


def _init_bridge_in_group():
    user = user_pool.acquire()
    group_api = Group(user)
    thing_name = f"test-bridge-{uuid.uuid4()}"
    private_key_pem, cert_pem = generate_key_and_cert(thing_name, 'rsa')
    bridge = Device(thing_name, private_key_pem, cert_pem, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    bridge.register_test_node(roles=['bridge'], caller_identity=node_registrar_identity())
    group_id = bridge_associate_and_ready(bridge, user, group_api)
    return [bridge, group_id, user, group_api]


def _reset_bridge_in_group(resource):
    try:
        bridge, group_id, user, group_api = resource
    except Exception:
        return
    try:
        bridge.disconnect()
    except Exception:
        pass
    cleanup_bridge_children(bridge.node_thing_name)
    try:
        group_api.delete_group(group_id, warn_error=True)
    except Exception as e:
        print(f"Warning: failed to delete bridge group {group_id}: {e}")
    try:
        new_group_id = bridge_associate_and_ready(bridge, user, group_api)
        resource[1] = new_group_id
    except Exception as e:
        raise RuntimeError(f"Reset failed: could not rebuild bridge environment: {e}") from e


def _destroy_bridge_in_group(resource):
    try:
        bridge, group_id, user, group_api = resource
    except Exception:
        return
    try:
        bridge.disconnect()
    except Exception:
        pass
    cleanup_bridge_children(bridge.node_thing_name)
    try:
        bridge.destroy_test_node()
    except Exception:
        pass
    try:
        group_api.delete_group(group_id, warn_error=True)
    except Exception:
        pass
    try:
        _reset_user(user)
    except Exception:
        pass


bridge_in_group_pool = ResourcePool(_init_bridge_in_group, _reset_bridge_in_group, _destroy_bridge_in_group)


@pytest.fixture(scope="session", autouse=True)
def _drain_bridge_pool_at_session_end():
    """Session-end destructor that drains the bridge ResourcePool's free list.

    Mirrors core's _drain_pools_at_session_end, but for the bridge pool that
    now lives in the enterprise module. Runs the strong deinitializer for each
    pooled bridge (disconnect, clean up children, destroy the IoT thing/certs,
    delete the group, reset the user).
    """
    yield

    try:
        bridge_in_group_pool.drain_free()
    except Exception:
        pass


@pytest.fixture
def bridge_in_group(_bridge_stack_deployed):
    """Function-scoped: a bridge node associated to a group, MQTT connected,
    and subscribed to the three spec §3.3.1 inbound filters tested here
    (own from_cloud + children-namespace from_cloud + children-namespace unicast).

    Backed by bridge_in_group_pool — the bridge IoT Thing is reused across
    tests; only the group is recreated on each reset. Children seeded during a
    test are cleaned up by _reset_bridge_in_group before the next acquire.

    Yields a dict:
        {
          "bridge":       Device,            # the bridge cert MQTT client
          "group_id":     str,
          "user":         User,
          "group_api":    Group(user),
          "bridges_fc":   queue.Queue,       # inbound msgs on children/+/from_cloud
          "bridges_uc":   queue.Queue,       # inbound msgs on children/+/user/+/params
          "from_cloud":   queue.Queue,       # inbound msgs on bridge's own from_cloud
        }
    """
    from queue import Queue

    from awscrt import mqtt as awscrt_mqtt

    resource = bridge_in_group_pool.acquire()
    bridge, group_id, user, group_api = resource
    assert bridge.connect(), f"Failed to connect bridge {bridge.node_thing_name}"

    from_cloud = Queue()
    bridges_fc = Queue()
    bridges_uc = Queue()

    def _enq(q):
        def cb(topic, payload, **_):
            try:
                msg = json.loads(payload.decode())
            except (json.JSONDecodeError, UnicodeDecodeError):
                msg = {"_raw": payload.decode(errors="replace")}
            q.put({"topic": topic, "payload": msg})
        return cb

    thing_name = bridge.node_thing_name
    bridge.mqtt_connection.subscribe(
        topic=f"rainmaker/nodes/{thing_name}/from_cloud",
        qos=awscrt_mqtt.QoS.AT_LEAST_ONCE, callback=_enq(from_cloud),
    )[0].result(timeout=10)
    bridge.mqtt_connection.subscribe(
        topic=f"rainmaker/bridges/{thing_name}/children/+/from_cloud",
        qos=awscrt_mqtt.QoS.AT_LEAST_ONCE, callback=_enq(bridges_fc),
    )[0].result(timeout=10)
    bridge.mqtt_connection.subscribe(
        topic=f"rainmaker/bridges/{thing_name}/children/+/user/+/params",
        qos=awscrt_mqtt.QoS.AT_LEAST_ONCE, callback=_enq(bridges_uc),
    )[0].result(timeout=10)

    try:
        yield {
            "bridge": bridge,
            "group_id": group_id,
            "user": user,
            "group_api": group_api,
            "from_cloud": from_cloud,
            "bridges_fc": bridges_fc,
            "bridges_uc": bridges_uc,
        }
    finally:
        bridge_in_group_pool.release(resource)


@pytest.fixture
def _controller_stack_deployed():
    """Skip when the optional `controller` stack group is not deployed: without its role alias output there is no controller to test."""
    if not CONTROLLER_ROLE_ALIAS:
        pytest.skip("controller stacks not deployed (optional stack group 'controller')")


def assert_node_listed(group_api, group_id, node_id, cloud_transport, transports, roles=()):
    """GET /v1/groups lists node_id in group_id with this cloud transport, these transports in order, and these roles in any order."""
    group = next((g for g in group_api.list_groups()["groups"] if g["group_id"] == group_id), None)
    assert group is not None, f"group {group_id} not listed"
    listed = group.get("node_details", {}).get(node_id, {})
    assert listed.get("cloud_transport") == cloud_transport, f"{node_id}: expected cloud_transport {cloud_transport!r}, got {listed}"
    assert listed.get("transports") == list(transports), f"{node_id}: expected transports {transports}, got {listed}"
    assert sorted(listed.get("roles", [])) == sorted(roles), f"{node_id}: expected roles {roles}, got {listed}"


def associate_and_reconnect(device, user, group_id):
    """Associate a device with a group, then reconnect it: IoT policy variables resolve at connection time, so the group_id thing attribute only takes effect on the next connection."""
    assert connect_device_with_retry(device, max_retries=3, base_delay=2), \
        f"Failed to connect device {device.node_thing_name}"
    assert user.do_user_node_assoc(device, group_id) is None, \
        f"Association failed for {device.node_thing_name}"
    assert device.wait_for_group_info(), \
        f"Device {device.node_thing_name} never received group info"
    device.disconnect()
    device.clear_queues()
    assert connect_device_with_retry(device), \
        f"Failed to reconnect device {device.node_thing_name} after association"


def _controller_group_ready(devices, user, group_api):
    group_id = group_api.create_group("Controller Test Group")
    for device in devices:
        associate_and_reconnect(device, user, group_id)
    return group_id


def _new_test_device(prefix, roles=None):
    thing_name = f"{prefix}-{uuid.uuid4()}"
    private_key_pem, cert_pem = generate_key_and_cert(thing_name, 'rsa')
    device = Device(thing_name, private_key_pem, cert_pem, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    device.register_test_node(roles=roles, caller_identity=node_registrar_identity())
    return device


def _init_controller_group():
    user = user_pool.acquire()
    group_api = Group(user)
    devices = [
        _new_test_device("test-controller", roles=["controller"]),
        _new_test_device("test-controller-node-a"),
        _new_test_device("test-controller-node-b"),
    ]
    group_id = _controller_group_ready(devices, user, group_api)
    return [devices, group_id, user, group_api]


def _reset_controller_group(resource):
    devices, group_id, user, group_api = resource
    for device in devices:
        try:
            device.disconnect()
        except Exception:
            pass
    group_api.delete_group(group_id, warn_error=True)
    resource[1] = _controller_group_ready(devices, user, group_api)


def _destroy_controller_group(resource):
    devices, group_id, user, group_api = resource
    for device in devices:
        try:
            device.disconnect()
            device.destroy_test_node()
        except Exception:
            pass
    try:
        group_api.delete_group(group_id, warn_error=True)
        _reset_user(user)
    except Exception:
        pass


controller_group_pool = ResourcePool(_init_controller_group, _reset_controller_group, _destroy_controller_group)


@pytest.fixture(scope="session", autouse=True)
def _drain_controller_pool_at_session_end():
    yield
    try:
        controller_group_pool.drain_free()
    except Exception:
        pass


@pytest.fixture
def controller_group(_controller_stack_deployed):
    """A group holding a controller plus two plain nodes, all associated and connected: (controller, node_a, node_b, group_id, user).

    Backed by controller_group_pool, like bridge_in_group: the three things are registered once per worker and only the group is recreated between tests.
    """
    resource = controller_group_pool.acquire()
    (controller, node_a, node_b), group_id, user, _group_api = resource
    try:
        yield controller, node_a, node_b, group_id, user
    finally:
        controller_group_pool.release(resource)


def publish_add_child(bridge, suffix, local_id):
    """Publish an addChild event on the bridge-to-cloud rule topic and return its request_id; the bridgeAck arrives on the bridge's from_cloud."""
    req_id = str(uuid.uuid4())[:8]
    topic = (
        f"$aws/rules/bridge_to_cloud_rule/"
        f"rainmaker/bridges/{bridge.node_thing_name}/to_cloud"
    )
    bridge._publish_to_topic(topic, {
        "event": ["addChild"],
        "addChild": {
            "request_id": req_id, "child_suffix": suffix,
            "child_local_id": local_id,
        },
    }, "bridge_to_cloud")
    return req_id


@pytest.fixture
def seed_child(bridge_in_group):
    """Factory fixture: returns a callable(suffix, local_id) -> child_node_id.

    Sends an addChild event via MQTT on the bridge-to-cloud rule topic and
    waits for the bridgeAck. Callers should drain bridges_fc after calling
    because the addChild handler pushes a proactive getGroupInfo into the
    bridge namespace which would otherwise be mistaken for the test sentinel.
    """
    from queue import Empty

    bridge = bridge_in_group["bridge"]
    from_cloud_q = bridge_in_group["from_cloud"]

    def _do(suffix, local_id):
        while True:
            try:
                from_cloud_q.get_nowait()
            except Empty:
                break
        req_id = publish_add_child(bridge, suffix, local_id)
        deadline = time.time() + 8.0
        while time.time() < deadline:
            try:
                msg = from_cloud_q.get(timeout=max(0.05, deadline - time.time()))
            except Empty:
                return None
            events = msg["payload"].get("event") or []
            if isinstance(events, list) and "bridgeAck" in events:
                ack = msg["payload"].get("bridgeAck", {})
                if ack.get("request_id") == req_id and ack.get("status") == "success":
                    return ack.get("child_node_id")
        return None

    return _do

# ============================================================================
# ESP User
# ============================================================================


def _espuser_clients(admin):
    """Yield a factory that registers OAuth clients through admin, then remove every client it made."""
    made = []

    def _make(**overrides):
        client_id = overrides.pop("client_id", None) or "itest_eu_" + uuid.uuid4().hex[:10]
        body = {
            "client_id": client_id,
            "client_name": "espuser itest",
            "client_type": "public",
            "grant_types": ["authorization_code", "refresh_token"],
            "scopes": ["openid", "email", "profile", SESSIONS_SCOPE],
            "require_pkce": True,
            "first_party": True,
            "allowed_resources": [ESPUSER_RESOURCE, NEO_RESOURCE],
            "default_resource": ESPUSER_RESOURCE,
        }
        body.update(overrides)
        created = admin.create_oauth_client(body)
        assert created.status_code == 201, f"registering {client_id}: {created.text}"
        made.append(client_id)
        return SimpleNamespace(
            client_id=client_id,
            client_secret=created.json().get("client_secret"),
            redirect_uri=(body.get("redirect_uris") or [None])[0],
        )

    yield _make
    for client_id in made:
        admin.delete_oauth_client(client_id)


@pytest.fixture
def register_espuser_client(admin_user):
    """Factory for throwaway OAuth clients, all removed afterwards.

    A factory rather than a fixture per shape because these tests need several clients at once --
    two products open in one browser, say -- and each needs its own redirect_uri. This is also the only place an itest client is granted the account:sessions
    scope, without which the sessions API refuses its tokens.
    """
    yield from _espuser_clients(admin_user)


@pytest.fixture(scope="module")
def register_module_espuser_client():
    """register_espuser_client for clients every test in a module shares, removed when the module ends: a client is only configuration, and each test signs in a person of its own."""
    admin = admin_user_pool.acquire()
    try:
        yield from _espuser_clients(admin)
    finally:
        admin_user_pool.release(admin)


@pytest.fixture
def espuser_person(provision_end_user):
    """One provider account with a password, both contacts pre-verified so no email or SMS is ever
    sent. A thin convenience over provision_end_user that names the person and returns their
    credentials; removed afterwards, account row included."""
    email = f"espuser-{uuid.uuid4().hex[:12]}@example.com"
    password = generate_test_password()
    provision_end_user(email, {"email": email, "email_verified": "true"}, password)
    return SimpleNamespace(email=email, password=password)


@pytest.fixture
def second_espuser_person(provision_end_user):
    """A second, unrelated person. Cross-user isolation cannot be asserted with one."""
    email = f"espuser-other-{uuid.uuid4().hex[:12]}@example.com"
    password = generate_test_password()
    provision_end_user(email, {"email": email, "email_verified": "true"}, password)
    return SimpleNamespace(email=email, password=password)
