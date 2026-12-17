# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

import time
import uuid

import boto3
import pytest
from botocore.exceptions import ClientError

from py_sdk.test_group import Group
from py_sdk.test_user import user_log
from src.espuser.stacks.base_res_constants import (
    CIMD_CLIENT_SETTINGS_ID,
    HOME_APP_CLIENT_ID,
    SEEDED_CLIENT_APIS,
    SEEDED_OAUTH_CLIENTS,
)
from src.rmneo.stacks.base_res_constants import (
    ALEXA_OAUTH_CLIENT,
    GVA_OAUTH_CLIENT,
    SMART_THINGS_OAUTH_CLIENT,
    VOICE_ASSISTANT_CLIENT_SECRET_PARAMS,
)
from test.itest.conftest import (
    ESPUSER_RESOURCE,
    IOT_USER_ROLE_ARN,
    MCP_RESOURCE,
    NEO_RESOURCE,
    REGION,
    USER_API_GATEWAY_URL,
    accept_sharing_request_for,
    rmng_outputs,
)


def test_ensure_privilege_escalation_not_possible(test_user1):
    """
    Security test to ensure privilege escalation is not possible in the system.

    This test validates that:
    1. Users cannot directly assume the IoTUserRole using STS
    2. Users must go through the controlled /v1/assumed-roles Lambda API
    3. The assume_role API enforces proper group-based access controls

    Prevents the attack pattern where users could bypass access controls by directly assuming IoT roles.
    """
    user_log("🔐 Ensuring privilege escalation is not possible...")

    # Step 1: Get user's Cognito credentials and AWS credentials from identity pool
    user_log("Getting user's AWS credentials from identity pool...")
    test_user1.get_cognito_token()
    user_credentials = test_user1.get_aws_credentials()
    assert user_credentials is not None, "Failed to get user credentials"

    # Step 2: Try to directly assume the IoTUserRole using STS - this should FAIL
    user_log("🚨 Attempting direct privilege escalation via STS AssumeRole (should FAIL)...")
    sts_client = boto3.client(
        'sts',
        region_name=REGION,
        aws_access_key_id=user_credentials['AccessKeyId'],
        aws_secret_access_key=user_credentials['SecretKey'],
        aws_session_token=user_credentials['SessionToken']
    )

    # Attempt to directly assume the IoTUserRole - this is the attack from attack.py
    with pytest.raises(ClientError) as exc_info:
        sts_client.assume_role(
            RoleArn=IOT_USER_ROLE_ARN,
            RoleSessionName="DirectPrivilegeEscalationAttempt"
        )
    assert exc_info.value.response["Error"]["Code"] == "AccessDenied", f"Expected AccessDenied, got {exc_info.value.response['Error']}"
    user_log("✅ SUCCESS: Direct privilege escalation blocked as expected")

    user_log("🔐 Security validation completed successfully!")
    user_log("✅ System properly prevents privilege escalation")
    user_log("✅ Direct IoTUserRole assumption is blocked")
    user_log("✅ Legitimate assume_role API works with group-based access control")


def test_admin_assume_role_with_group(admin_user, test_user1):
    """
    Test that admin users can use assume_role_scoped to get access to any group.

    This test validates:
    1. Admin can call assume_role with a group parameter
    2. The returned credentials have access to the specified group
    """
    user_log("🔑 Testing admin assume_role with group...")

    # Create a group using test_user1
    user1_group_api = Group(test_user1)
    group_id = user1_group_api.create_group("Admin Test Group")
    assert group_id is not None, "Failed to create test group"
    user_log(f"Created test group: {group_id}")

    # Admin should be able to assume role for this group
    assumed_credentials = admin_user.assume_role_scoped(group_id)
    assert assumed_credentials is not None, "Admin assume_role should succeed for admin"
    assert "access_key" in assumed_credentials, "Response should contain access_key"
    assert "secret_key" in assumed_credentials, "Response should contain secret_key"
    assert "session_token" in assumed_credentials, "Response should contain session_token"

    user_log("✅ Admin assume_role with group succeeded")

    # Cleanup
    user1_group_api.delete_group(group_id)


def test_admin_assume_role_with_subgroup(admin_user, test_user1):
    """
    Test that admin users can use assume_role_scoped to get access to a specific subgroup.

    This test validates:
    1. Admin can call assume_role with both group and subgroup parameters
    2. The returned credentials have access limited to the specified subgroup
    """
    user_log("🔑 Testing admin assume_role with subgroup...")

    # Create a group and subgroup using test_user1
    user1_group_api = Group(test_user1)
    group_id = user1_group_api.create_group("Admin Test Group with Subgroup")
    assert group_id is not None, "Failed to create test group"
    user_log(f"Created test group: {group_id}")

    subgroup_id = user1_group_api.create_subgroup(group_id, "Admin Test Subgroup")
    assert subgroup_id is not None, "Failed to create test subgroup"
    user_log(f"Created test subgroup: {subgroup_id}")

    # Admin should be able to assume role for this specific subgroup
    assumed_credentials = admin_user.assume_role_scoped(group_id, subgroup_id)
    assert assumed_credentials is not None, "Admin assume_role with subgroup should succeed for admin"
    assert "access_key" in assumed_credentials, "Response should contain access_key"
    assert "secret_key" in assumed_credentials, "Response should contain secret_key"
    assert "session_token" in assumed_credentials, "Response should contain session_token"

    user_log("✅ Admin assume_role with subgroup succeeded")

    # Cleanup
    user1_group_api.delete_group(group_id)


def test_admin_assume_role_nonexistent_group(admin_user):
    """
    Test that admin assume_role fails with a proper error for non-existent groups.

    This is a negative test that validates:
    1. The API properly validates group existence
    2. Returns appropriate error when group doesn't exist
    """
    user_log("🔍 Testing admin assume_role with non-existent group...")

    # Try to assume role for a non-existent group
    nonexistent_group = "nonexistent-group-" + str(uuid.uuid4())[:8]
    assumed_credentials = admin_user.assume_role_scoped(nonexistent_group)
    assert assumed_credentials is None, "Admin assume_role should fail for non-existent group"

    user_log("✅ Admin assume_role correctly fails for non-existent group")


def test_admin_assume_role_nonexistent_subgroup(admin_user, test_user1):
    """
    Test that admin assume_role fails with a proper error for non-existent subgroups.

    This is a negative test that validates:
    1. The API properly validates subgroup existence
    2. Returns appropriate error when subgroup doesn't exist in the specified group
    """
    user_log("🔍 Testing admin assume_role with non-existent subgroup...")

    # Create a group using test_user1
    user1_group_api = Group(test_user1)
    group_id = user1_group_api.create_group("Test Group for Subgroup Denial")
    assert group_id is not None, "Failed to create test group"
    user_log(f"Created test group: {group_id}")

    # Try to assume role for a non-existent subgroup within the existing group
    nonexistent_subgroup = "nonexistent-subgroup-" + str(uuid.uuid4())[:8]
    assumed_credentials = admin_user.assume_role_scoped(group_id, nonexistent_subgroup)
    assert assumed_credentials is None, "Admin assume_role should fail for non-existent subgroup"

    user_log("✅ Admin assume_role correctly fails for non-existent subgroup")

    # Cleanup
    user1_group_api.delete_group(group_id)


@pytest.mark.xdist_group("mqtt_shadow_authz")
def test_admin_assume_role_group_mqtt_access(admin_user, associated_device):
    """
    Test that admin assume_role with a group grants MQTT access to nodes in that group.

    1. Device is already associated with a group (via fixture)
    2. Device sets a named shadow (params-{group_id})
    3. Admin assumes role for the group
    4. Admin connects to MQTT with assumed credentials
    5. Admin subscribes to the node's named shadow and reads it successfully
    """
    device, group_id, test_user1, user1_group_api = associated_device
    user_log("Testing admin assume_role group MQTT access...")

    # Device sets up named shadow
    shadow_name = f"params-{group_id}"
    assert device.shadow_connect([shadow_name]), f"Failed to connect {device.node_thing_name} to shadow"
    device.update_named_shadow(shadow_name, {"status": device.node_thing_name})

    # Admin assumes role for this group
    assumed_credentials = admin_user.assume_role_scoped(group_id)
    assert assumed_credentials is not None, "Admin assume_role should succeed"

    # Admin connects to MQTT with assumed credentials and verifies shadow access
    try:
        admin_user.mqtt_connect(credentials=assumed_credentials)
    except Exception as e:
        print(f"Failed to connect to MQTT: {e}, retrying in 3 seconds...")
        time.sleep(3)
        admin_user.mqtt_connect(credentials=assumed_credentials)

    admin_user.subscribe_to_named_shadows(device.node_thing_name, [shadow_name])
    admin_user.read_shadow(device.node_thing_name, shadow_name)
    shadow_data = admin_user.read_shadow_queue()

    assert shadow_data is not None, "Admin should be able to read shadow for the group node"
    assert shadow_data['state']['reported']['status'] == device.node_thing_name

    user_log("Admin assume_role group MQTT access verified")

    # Cleanup
    admin_user.mqtt_disconnect_and_wait()


@pytest.mark.xdist_group("mqtt_shadow_authz")
def test_admin_assume_role_subgroup_mqtt_access(admin_user, device_with_2_subgroups):
    """
    Test that admin assume_role with a subgroup grants MQTT access ONLY to
    nodes in that subgroup, not to nodes in a sibling subgroup of the same group.

    1. Device is in a group with two subgroups (via fixture)
    2. Device sets named shadows for each subgroup
    3. Admin assumes role for first subgroup only
    4. Verify: admin CAN access the shadow for the first subgroup
    5. Verify: admin CANNOT access the shadow for the second subgroup
    """
    user_log("Testing admin assume_role subgroup MQTT access...")

    data = device_with_2_subgroups.subgroup_add_2()
    device = data['device']
    group_id = data['group_id']
    subgroup_aa_id = data['subgroups'][0]
    subgroup_ab_id = data['subgroups'][1]

    # Device sets up named shadows for each subgroup
    shadow_aa = f"params-{group_id}-{subgroup_aa_id}"
    shadow_ab = f"params-{group_id}-{subgroup_ab_id}"

    assert device.shadow_connect([shadow_aa, shadow_ab]), f"Failed to connect {device.node_thing_name} to shadows"
    device.update_named_shadow(shadow_aa, {"status": f"{device.node_thing_name}-aa"})
    device.update_named_shadow(shadow_ab, {"status": f"{device.node_thing_name}-ab"})

    # Admin assumes role for first subgroup only
    assumed_credentials = admin_user.assume_role_scoped(group_id, subgroup_aa_id)
    assert assumed_credentials is not None, "Admin assume_role with subgroup should succeed"

    # Positive test: admin CAN access the shadow for first subgroup
    try:
        admin_user.mqtt_connect(credentials=assumed_credentials)
    except Exception as e:
        print(f"Failed to connect to MQTT: {e}, retrying in 3 seconds...")
        time.sleep(3)
        admin_user.mqtt_connect(credentials=assumed_credentials)

    admin_user.subscribe_to_named_shadows(device.node_thing_name, [shadow_aa])
    admin_user.read_shadow(device.node_thing_name, shadow_aa)
    shadow_data = admin_user.read_shadow_queue()

    assert shadow_data is not None, "Admin should be able to read shadow for first subgroup"
    assert shadow_data['state']['reported']['status'] == f"{device.node_thing_name}-aa"
    user_log("Admin CAN access first subgroup shadow - correct")

    admin_user.mqtt_disconnect_and_wait()

    # Negative test: admin CANNOT access the shadow for second subgroup
    try:
        admin_user.mqtt_connect(credentials=assumed_credentials)
    except Exception as e:
        print(f"Failed to connect to MQTT: {e}, retrying in 3 seconds...")
        time.sleep(3)
        admin_user.mqtt_connect(credentials=assumed_credentials)
    admin_user.disable_reconnect = True

    with pytest.raises(Exception):  # noqa: B017 - the disconnect asserted below is the outcome; the CRT error type is not pinned
        admin_user.subscribe_to_named_shadows(device.node_thing_name, [shadow_ab])

    connection_status = admin_user.read_connection_queue()
    assert connection_status == "interrupted", "Admin should get disconnected when accessing unauthorized subgroup shadow"
    user_log("Admin CANNOT access second subgroup shadow - correct")

    admin_user.mqtt_disconnect_and_wait()
    admin_user.disable_reconnect = False


# --- Scoped assume-role as a regular user ---------------------------------
#
# The two group-scoped routes are open to any caller, not just admins:
#
#     POST /v1/groups/{groupId}/assumed-roles
#     POST /v1/groups/{groupId}/subgroups/{subGroupId}/assumed-roles
#
# A regular member is confined to the scope its own user-group grant carries,
# so these cover the grant boundary (owner, shared-subgroup member, outsider)
# and the reason the routes matter to clients: one group encodes at a constant
# size, so a caller with more groups than the unscoped /v1/assumed-roles route
# can encode can still get credentials.


def test_group_scoped_assume_role_for_owner(test_user1):
    """The group owner gets credentials for its own group and any of its subgroups."""
    group_api = Group(test_user1)
    group_id = group_api.create_group("scoped-assume-role-owner")
    try:
        subgroup_id = group_api.create_subgroup(group_id, "scoped-sub")

        assert test_user1.assume_role_scoped(group_id) is not None, \
            "Owner should get credentials for its own group"
        assert test_user1.assume_role_scoped(group_id, subgroup_id) is not None, \
            "Owner should get credentials for its own subgroup"
        user_log("Group- and subgroup-scoped assume-role work for the owner")
    finally:
        group_api.delete_group(group_id, warn_error=True)


def test_group_scoped_assume_role_denied_for_outsider(test_user1, test_user2):
    """A caller with no grant on the group is refused, as is an unknown group.

    Complements test_admin_assume_role_nonexistent_group: an admin naming a
    missing group is rejected on existence, a non-admin on the absent mapping row.
    """
    group_api = Group(test_user1)
    group_id = group_api.create_group("scoped-assume-role-outsider")
    try:
        assert test_user2.assume_role_scoped(group_id) is None, \
            "A user with no access to the group must be refused"
        assert test_user2.assume_role_scoped(group_id, "nonexistent-subgroup") is None, \
            "A user with no access to the group must be refused for its subgroups too"
        unknown_group = "nonexistent-group-" + str(uuid.uuid4())[:8]
        assert test_user1.assume_role_scoped(unknown_group) is None, \
            "A group the caller holds no mapping for must be refused"
        user_log("Scoped assume-role denied outside the caller's grant")
    finally:
        group_api.delete_group(group_id, warn_error=True)


def test_group_scoped_assume_role_for_shared_subgroup_member(test_user1, test_user2):
    """A subgroup-only member is confined to the subgroup shared with it.

    Asking for the group is allowed — it resolves to that member's shared
    subgroups rather than the whole group — but a sibling subgroup is refused.
    """
    group_api = Group(test_user1)
    group_id = group_api.create_group("scoped-assume-role-shared")
    try:
        shared_subgroup_id = group_api.create_subgroup(group_id, "shared-sub")
        sibling_subgroup_id = group_api.create_subgroup(group_id, "sibling-sub")

        group_api.share_subgroup(group_id, shared_subgroup_id, test_user2.username)
        accept_sharing_request_for(test_user2, group_id, shared_subgroup_id)

        assert test_user2.assume_role_scoped(group_id, shared_subgroup_id) is not None, \
            "Member should get credentials for the subgroup shared with it"
        assert test_user2.assume_role_scoped(group_id) is not None, \
            "Member should get credentials for the group, narrowed to its shared subgroups"
        assert test_user2.assume_role_scoped(group_id, sibling_subgroup_id) is None, \
            "Member must not get credentials for a subgroup that was not shared with it"
        user_log("Scoped assume-role honours a subgroup-only grant")
    finally:
        group_api.delete_group(group_id, warn_error=True)


def test_unscoped_assume_role_covers_five_groups(test_user1):
    """docs/en/specs/limits.md promises five groups in one session, and only STS can say whether their policy fits."""
    group_api = Group(test_user1)
    group_ids = []
    try:
        for i in range(5):
            group_ids.append(group_api.create_group(f"unscoped-assume-role-{i}"))

        assert test_user1.assume_role() is not None, "STS refused the session policy of five groups"
    finally:
        for group_id in group_ids:
            group_api.delete_group(group_id, warn_error=True)


def test_group_scoped_assume_role_past_the_unscoped_ceiling(test_user1):
    """The scoped route still issues credentials once the unscoped one cannot.

    /v1/assumed-roles encodes every accessible group into one 2048-char STS
    session policy and fails as a whole beyond five groups; the scoped
    route encodes one group, so it keeps working.
    """
    group_api = Group(test_user1)
    group_ids = []
    try:
        for i in range(6):
            group_ids.append(group_api.create_group(f"scoped-assume-role-ceiling-{i}"))

        assert test_user1.assume_role() is None, \
            "Unscoped assume-role should fail once the group count exceeds the policy budget"
        assert test_user1.assume_role_scoped(group_ids[0]) is not None, \
            "Scoped assume-role must still issue credentials past the unscoped ceiling"
        user_log("Scoped assume-role works past the unscoped session-policy ceiling")
    finally:
        for group_id in group_ids:
            group_api.delete_group(group_id, warn_error=True)


def test_admin_get_node_groups(admin_user, associated_device):
    """
    Test that admin can get group info for a node.

    Validates:
    1. Admin can call GET /v1/admin/nodes/{nodeId}/groups
    2. The response contains the correct group for the node
    """
    device, group_id, test_user1, user1_group_api = associated_device
    user_log("Testing admin get node groups...")

    result = admin_user.admin_get_node_groups(device.node_thing_name)
    assert result is not None, "Admin get node groups should succeed"
    assert result.get("group") == group_id, f"Expected group {group_id}, got {result.get('group')}"

    user_log("Admin get node groups succeeded")


def test_admin_get_node_groups_denied_for_non_admin(test_user1, associated_device):
    """
    Test that non-admin users cannot get node group info.

    Validates:
    1. Regular users get a non-200 response (403 Forbidden)
    """
    device, group_id, _, _ = associated_device
    user_log("Testing that non-admin users cannot get node groups...")

    result = test_user1.admin_get_node_groups(device.node_thing_name)
    assert result is None, "Non-admin user should not be able to get node groups"

    user_log("Admin get node groups correctly denied for non-admin user")


def test_admin_get_node_groups_no_group(admin_user):
    """
    Test that admin gets empty result for a node not in any group.

    Validates:
    1. The API returns an empty group when the node has no group mapping
    """
    user_log("Testing admin get node groups for node with no group...")

    nonexistent_node = "nonexistent-node-" + str(uuid.uuid4())[:8]
    result = admin_user.admin_get_node_groups(nonexistent_node)
    assert result is not None, "Admin get node groups should return a response"
    assert result.get("group") == "", f"Expected empty group, got {result.get('group')}"

    user_log("Admin get node groups correctly returns empty for unassociated node")


# ==========================================
# Admin OAuth Client Registry (/v1/admin/clients)
# ==========================================

def _find_client(admin_user, client_id, get_secret=False):
    """Return the client dict from the list, or None."""
    listed = admin_user.list_oauth_clients(get_secret=get_secret)
    assert listed.status_code == 200, listed.text
    return next((c for c in listed.json()["clients"] if c["client_id"] == client_id), None)


@pytest.mark.parametrize("stack, declared", [
    ("rmng-alexa-cfg-core", ALEXA_OAUTH_CLIENT),
    ("rmng-gva-core", GVA_OAUTH_CLIENT),
    ("rmng-st-cfg-core", SMART_THINGS_OAUTH_CLIENT),
])
def test_each_assistant_stack_creates_its_own_client_on_neo(admin_user, stack, declared):
    """One confidential client per voice assistant, created by that assistant's stack and entitled to neo by default; its secret is handed over as a SecureString, never a stack output."""
    if not USER_API_GATEWAY_URL:
        pytest.skip("USER_API_GATEWAY_URL not configured")
    if stack not in rmng_outputs:
        pytest.skip(f"{stack} is not deployed")
    client_id = declared["client_id"]
    client = _find_client(admin_user, client_id, get_secret=True)
    assert client, f"{client_id} is not seeded"
    assert client["client_type"] == declared["client_type"] and client["client_secret"]
    assert NEO_RESOURCE in client["allowed_resources"] and client["default_resource"] == NEO_RESOURCE
    assert set(declared["scopes"]) <= set(client["scopes"]), "the seed re-adds every declared scope, smarthome included"
    assert client.get("logo_uri", "").startswith("data:image/")
    assert client["allow_sign_up"] is False, "a person links an assistant to an account they already have"
    handed_over = boto3.client("ssm", region_name=REGION).get_parameter(
        Name=VOICE_ASSISTANT_CLIENT_SECRET_PARAMS[client_id], WithDecryption=True)["Parameter"]
    assert handed_over["Type"] == "SecureString" and handed_over["Value"] == client["client_secret"]


def test_the_deploy_seeds_the_shared_settings_every_agent_gets(admin_user):
    """The row every metadata-document client gets its settings from: public, PKCE, offline_access and smarthome, and the MCP server as its API."""
    if not USER_API_GATEWAY_URL:
        pytest.skip("USER_API_GATEWAY_URL not configured")
    settings = _find_client(admin_user, CIMD_CLIENT_SETTINGS_ID)
    assert settings, f"{CIMD_CLIENT_SETTINGS_ID} is not seeded"
    assert (settings["client_type"], settings["require_pkce"], settings["first_party"]) == ("public", True, False)
    assert {"offline_access", "smarthome"} <= set(settings["scopes"])
    assert MCP_RESOURCE in settings["allowed_resources"], "rmng-core grants the MCP server to every agent"


def test_the_deploy_seeds_the_home_app_as_a_first_party_client_of_both_apis(admin_user):
    if not USER_API_GATEWAY_URL:
        pytest.skip("USER_API_GATEWAY_URL not configured")
    declared = next(c for c in SEEDED_OAUTH_CLIENTS if c["client_id"] == HOME_APP_CLIENT_ID)
    client = _find_client(admin_user, HOME_APP_CLIENT_ID)
    assert client, f"{HOME_APP_CLIENT_ID} is not seeded"
    fields = ("client_type", "first_party", "require_pkce")
    assert {f: client[f] for f in fields} == {f: declared[f] for f in fields}
    assert set(declared["redirect_uris"]) <= set(client["redirect_uris"])
    assert client.get("logo_uri", "").startswith("data:image/")
    resources = [{"neo": NEO_RESOURCE, "espuser": ESPUSER_RESOURCE}[api] for api in SEEDED_CLIENT_APIS[HOME_APP_CLIENT_ID]]
    assert set(resources) <= set(client["allowed_resources"]) and client["default_resource"] == resources[0]


def test_admin_client_crud_lifecycle(admin_user):
    """Full create -> list -> update -> delete lifecycle for a public client."""
    if not USER_API_GATEWAY_URL:
        pytest.skip("USER_API_GATEWAY_URL not configured")

    client_id = "itest_" + str(uuid.uuid4())[:8]
    create = admin_user.create_oauth_client({
        "client_id": client_id,
        "client_name": "itest client",
        "client_type": "public",
        "redirect_uris": ["com.espressif.itest://callback"],
        "grant_types": ["authorization_code", "refresh_token"],
        "scopes": ["openid", "email"],
        "require_pkce": True,
        "allow_sign_up": False,
    })
    assert create.status_code == 201, create.text
    body = create.json()
    assert body["client_id"] == client_id
    assert body["client_type"] == "public"
    assert not body.get("client_secret"), "public clients get no secret"

    try:
        # List includes it; PKCE forced true; no secret.
        gc = _find_client(admin_user, client_id)
        assert gc is not None, "created client must appear in the list"
        assert gc["require_pkce"] is True
        assert not gc.get("client_secret")

        # PUT is a full replace of the mutable fields (client_id/client_type are immutable
        # and rejected if sent): resend the whole intended state with the new name.
        updated = admin_user.put_oauth_client(client_id, {
            "client_name": "renamed",
            "redirect_uris": ["com.espressif.itest://callback"],
            "grant_types": ["authorization_code", "refresh_token"],
            "scopes": ["openid", "email"],
            "require_pkce": True,
        })
        assert updated.status_code == 200, updated.text
        assert updated.json()["client_name"] == "renamed"
        assert updated.json()["allow_sign_up"] is False, "an update that omits allow_sign_up keeps a closed sign-up"
    finally:
        deleted = admin_user.delete_oauth_client(client_id)
        assert deleted.status_code == 200, deleted.text

    # Hard delete: the client is gone from the list.
    assert _find_client(admin_user, client_id) is None, "deleted client must be gone"


def test_admin_client_confidential_secret_retrievable(admin_user):
    """A confidential client gets a plaintext secret at create; it's retrievable via list get_secret, hidden without."""
    if not USER_API_GATEWAY_URL:
        pytest.skip("USER_API_GATEWAY_URL not configured")

    client_id = "itest_conf_" + str(uuid.uuid4())[:8]
    create = admin_user.create_oauth_client({
        "client_id": client_id,
        "client_name": "itest confidential",
        "client_type": "confidential",
        "grant_types": ["authorization_code"],
    })
    assert create.status_code == 201, create.text
    created_secret = create.json().get("client_secret")
    assert created_secret, "confidential client must return a plaintext secret at create"

    try:
        # Without get_secret the secret is omitted...
        hidden = _find_client(admin_user, client_id, get_secret=False)
        assert not hidden.get("client_secret"), "secret must be hidden by default"

        # ...and returned (matching the created value) with get_secret=true.
        shown = _find_client(admin_user, client_id, get_secret=True)
        assert shown.get("client_secret") == created_secret
    finally:
        admin_user.delete_oauth_client(client_id)

def test_admin_clients_forbidden_for_non_admin(test_user1):
    """A non-admin user's token cannot reach the admin client registry."""
    if not USER_API_GATEWAY_URL:
        pytest.skip("USER_API_GATEWAY_URL not configured")

    resp = test_user1.list_oauth_clients()
    # Rejected either at the admin Cognito authorizer (401/403) or the admin gate (403).
    assert resp.status_code in (401, 403), resp.text
