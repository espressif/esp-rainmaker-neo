# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Integration tests for assisted claiming.

These exercise the one thing unit tests cannot: that a certificate minted by the
claiming CA is actually usable. Everything else — the certificate profile, the
entitlement checks, the re-claim semantics — is pinned by unit tests against
mocks. What only a deployed environment can prove is that a device holding the
issued certificate connects to AWS IoT and is recognised as its node.

Skipped automatically when the deployment does not have claiming enabled, so
the suite stays green wherever claiming is switched off.
"""
import calendar
import json
import tempfile
import time
import uuid

import boto3
import pytest
import requests
from botocore.exceptions import ClientError
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, rsa

from py_sdk.test_device import Device
from py_sdk.test_group import Group
from py_sdk.test_user import User
from test.itest.conftest import (
    CA_CERT,
    CREDENTIAL_PROVIDER_ENDPOINT,
    DEBUG,
    DEVICE_VIDEO_ROLE_ALIAS,
    IOT_ENDPOINT,
    REGION,
    _destroy_user,
    _init_user,
    bridge_associate_and_ready,
    bridge_child_ids,
    cleanup_bridge_children,
    connect_device_with_retry,
    publish_add_child,
    rmng_outputs,
    stored_roles,
)

# Claiming configuration the suite bootstraps with, via the admin admin API
# (§3.9). Shared by the bootstrap fixture and the tests that assert the
# configured identity reaches issued certificates. `mode` is part of this
# document now — it is what activates claiming at runtime (the claim group
# deploys inert), so the bootstrap must set it or every test skips as
# "claiming not available".
CLAIM_CONFIG = {
    "mode": "user_authenticated",
    "subject": {
        "country": "IN",
        "state": "Maharashtra",
        "locality": "Pune",
        "organization": "Espressif Systems",
        "organizational_unit": "RainMaker",
        "email": "rainmaker@espressif.com",
    },
    "ca_validity_years": 30,
    "leaf_validity_years": 10,
}
# CLAIM_CONFIG sets no max_nodes_per_claimant, so a user without an override gets the server's built-in default.
DEFAULT_MAX_NODES_PER_CLAIMANT = 20


# ---------------------------------------------------------------- helpers


def _random_mac():
    """A MAC unlikely to collide with another run's reservation.

    Reservations are never deleted — the quota is a lifetime cap — so every
    claim here permanently consumes one of the caller's slots. A pytest session
    gets a fresh user, so the budget that matters is per run, not per user
    lifetime: keep the whole file comfortably under DefaultMaxNodesPerClaimant
    (20). Current cost is roughly a dozen; adding a test that claims several
    nodes is the thing most likely to push it over.
    """
    return "AA" + uuid.uuid4().hex[:10].upper()


# The claim flow itself lives in the SDK (User.claim_initiate / claim_verify /
# generate_claim_csr / claim) so the CLI and these tests share one
# implementation. The thin wrappers below keep the tests' call sites readable.


def _initiate(user, mac_addr, skip_cors_check=False):
    return user.claim_initiate(mac_addr, skip_cors_check=skip_cors_check)


def _verify(user, mac_addr, csr_pem, services=None, roles=None, capabilities=None):
    return user.claim_verify(mac_addr, csr_pem, services=services, roles=roles, capabilities=capabilities)


def _make_csr(common_name="ignored-by-the-server"):
    """A P-256 CSR whose subject the server is required to discard."""
    return User.generate_claim_csr(common_name)


def _claim(user, mac_addr=None, key_type='ec'):
    """Run a full claim and return (node_id, cert_pem, ca_pem, key_pem)."""
    c = user.claim(mac_addr, key_type=key_type)
    return c["node_id"], c["certificate"], c["ca_certificate"], c["private_key"]


def _not_after(cert):
    """Expiry, compatible across cryptography versions.

    not_valid_after_utc arrived in cryptography 42; not_valid_after is
    deprecated in newer releases. Using the same accessor for both operands
    keeps the comparison between naive and aware datetimes consistent.
    """
    return getattr(cert, "not_valid_after_utc", None) or cert.not_valid_after


def _cleanup_node(node_id):
    """Detach, deactivate, and delete a claimed node's IoT resources.

    Claimed nodes are real Things. The reservation itself is deliberately not
    removable, so the node ID stays spent — only the IoT side is cleaned up.
    """
    iot = boto3.client("iot", region_name=REGION)
    try:
        principals = iot.list_thing_principals(thingName=node_id).get("principals", [])
    except iot.exceptions.ResourceNotFoundException:
        return
    for arn in principals:
        cert_id = arn.split("/")[-1]
        try:
            iot.detach_thing_principal(thingName=node_id, principal=arn)
            iot.update_certificate(certificateId=cert_id, newStatus="INACTIVE")
            iot.delete_certificate(certificateId=cert_id, forceDelete=True)
        except Exception:  # noqa: BLE001 - best-effort teardown
            pass
    try:
        iot.delete_thing(thingName=node_id)
    except Exception:  # noqa: BLE001
        pass


@pytest.fixture
def claimed_nodes():
    """Track claimed node IDs and tear down their IoT resources afterwards."""
    created = []
    yield created
    for node_id in created:
        _cleanup_node(node_id)


@pytest.fixture(scope="session", autouse=True)
def _bootstrap_claiming_ca():
    """Stand up the claiming CA before the suite runs.

    The CA is minted at runtime through the admin admin API (§3.9), not at
    deploy time, so the suite bootstraps it itself: set the certificate
    configuration, then mint. Idempotent — a repeat mint is a no-op — and
    tolerant of a claiming-disabled deployment, where the per-test skip below
    takes over and the mint call is simply a no-op we ignore.

    Both calls skip the CORS preflight check. When the claim group is not
    deployed the admin routes do not exist, and the preflight assertion inside
    the SDK would fail the *fixture* — turning what should be a clean skip for
    the whole file into a setup error on every test, before the per-test
    availability probe below ever runs. The preflight on these two routes is
    still asserted, on a deployment that has them, by
    test_admin_config_round_trips_and_mint_is_idempotent.
    """
    from test.itest.conftest import admin_user_pool

    admin = admin_user_pool.acquire()
    try:
        cfg = admin.claim_admin_set_config(CLAIM_CONFIG, skip_cors_check=True)
        if cfg.status_code != 200:
            print(f"[claiming] config not applied ({cfg.status_code}): {cfg.text}")
        resp = admin.claim_admin_mint_ca(skip_cors_check=True)
        if resp.status_code not in (200, 201):
            print(f"[claiming] CA bootstrap not applied ({resp.status_code}): {resp.text}")
    finally:
        admin_user_pool.release(admin)
    yield


@pytest.fixture(autouse=True)
def _skip_when_claiming_disabled(test_user1):
    """Claiming is an optional, separately-deployed stack group.

    Probes with a deliberately invalid MAC so the check costs no quota; an
    enabled deployment rejects the input with 400. Two "not available" shapes
    are skipped:
      - 404: the claim group is deployed but claiming is inactive (the handler
        fails closed on an unconfigured variant);
      - 403: the claim routes are absent entirely (the claim group is not
        deployed), so API Gateway rejects the unknown path with "Missing
        Authentication Token".
    Probing with a real MAC would mint a reservation per test, and since
    reservations are never released that would consume the caller's lifetime
    allowance just to ask whether the feature exists.

    The probe skips the CORS preflight for the same reason the CA bootstrap
    above does: the 403-means-absent case is exactly the one where the
    preflight assertion would fire first and turn the skip into an error. Every
    other call in this file keeps the check, so the claim routes' preflight
    stays covered on a deployment that has them.
    """
    probe = _initiate(test_user1, "not-a-mac", skip_cors_check=True)
    if probe.status_code in (403, 404):
        pytest.skip("assisted claiming is not available on this deployment")
    assert probe.status_code == 400, (
        f"expected 400 for a malformed MAC on an enabled deployment, got "
        f"{probe.status_code}: {probe.text}"
    )


# ---------------------------------------------------------------- tests


def test_claimed_certificate_connects_to_mqtt(test_user1, claimed_nodes):
    """The assertion no unit test can make: the issued certificate works.

    Everything upstream can be correct — profile, chain, binding — and the
    device still fail to connect if the certificate is not registered, not
    attached, or the client ID does not match the Thing.
    """
    node_id, cert_pem, _ca_pem, key_pem = _claim(test_user1)
    claimed_nodes.append(node_id)

    device = Device(node_id, key_pem, cert_pem, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert device.mqtt_connect(), "device could not connect with its claimed certificate"
    device.disconnect()


def _claimed_camera_credentials(node_id, cert_pem, key_pem):
    """Video-role credentials fetched with the claimed certificate alone.

    Unlike test_kvs_camera's helper, this never attaches rmng-node-video-policy
    itself: whether claiming attached it is part of what is under test.
    """
    with tempfile.NamedTemporaryFile(mode="w", suffix=".pem") as cert_file, \
            tempfile.NamedTemporaryFile(mode="w", suffix=".pem") as key_file:
        cert_file.write(cert_pem)
        cert_file.flush()
        key_file.write(key_pem)
        key_file.flush()
        response = requests.get(
            f"https://{CREDENTIAL_PROVIDER_ENDPOINT}/role-aliases/{DEVICE_VIDEO_ROLE_ALIAS}/credentials",
            headers={"x-amzn-iot-thingname": node_id},
            cert=(cert_file.name, key_file.name),
            timeout=30,
        )
    assert response.status_code == 200, f"credential provider: {response.status_code} {response.text}"
    return response.json()["credentials"]


def test_camera_claimed_with_kvs_can_use_its_signaling_channel(test_user1, claimed_nodes):
    """A camera onboarded by claiming, not admin registration, can stream.

    The device video role may connect to rmng-v1-{node_id} but never create it,
    so claim/verify with the "kvs" service has to both attach
    rmng-node-video-policy and create the channel. Checked from the device's own
    credentials, which is what the camera firmware does.
    """
    c = test_user1.claim(services=["kvs"])
    node_id = c["node_id"]
    claimed_nodes.append(node_id)
    channel_name = f"rmng-v1-{node_id}"
    try:
        creds = _claimed_camera_credentials(node_id, c["certificate"], c["private_key"])
        kvs = boto3.client(
            "kinesisvideo", region_name=REGION,
            aws_access_key_id=creds["accessKeyId"],
            aws_secret_access_key=creds["secretAccessKey"],
            aws_session_token=creds["sessionToken"],
        )
        info = kvs.describe_signaling_channel(ChannelName=channel_name)["ChannelInfo"]
        assert info["ChannelType"] == "SINGLE_MASTER"
        assert info["ChannelStatus"] == "ACTIVE"
    finally:
        admin_kvs = boto3.client("kinesisvideo", region_name=REGION)
        try:
            arn = admin_kvs.describe_signaling_channel(ChannelName=channel_name)["ChannelInfo"]["ChannelARN"]
            admin_kvs.delete_signaling_channel(ChannelARN=arn)
        except Exception:  # noqa: BLE001 - best-effort teardown
            pass


def test_claim_without_kvs_creates_no_channel(test_user1, claimed_nodes):
    """Ordinary devices get no signaling channel from claiming."""
    node_id, _cert, _ca, _key = _claim(test_user1)
    claimed_nodes.append(node_id)
    with pytest.raises(ClientError) as excinfo:
        boto3.client("kinesisvideo", region_name=REGION).describe_signaling_channel(
            ChannelName=f"rmng-v1-{node_id}")
    assert excinfo.value.response["Error"]["Code"] == "ResourceNotFoundException"


BRIDGE_POLICY_NAME = "rmng-bridge-policy"


def _attached_cert_policies(node_id):
    iot = boto3.client("iot", region_name=REGION)
    principals = iot.list_thing_principals(thingName=node_id)["principals"]
    assert len(principals) == 1, principals
    return {p["policyName"] for p in iot.list_attached_policies(target=principals[0])["policies"]}


def test_claim_with_bridge_attaches_the_bridge_policy(_bridge_stack_deployed, test_user1, claimed_nodes):
    c = test_user1.claim(roles=["bridge"])
    claimed_nodes.append(c["node_id"])

    assert BRIDGE_POLICY_NAME in _attached_cert_policies(c["node_id"])
    assert stored_roles(c["node_id"]) == ["bridge"]


def test_reclaim_with_bridge_upgrades_a_plain_node(_bridge_stack_deployed, test_user1, claimed_nodes):
    """Sent as firmware that predates roles sends it, in the single capabilities list, which is still accepted."""
    mac = _random_mac()
    node_id, _cert, _ca, _key = _claim(test_user1, mac)
    claimed_nodes.append(node_id)
    assert BRIDGE_POLICY_NAME not in _attached_cert_policies(node_id)

    csr_pem, _key_pem = _make_csr()
    resp = _verify(test_user1, mac, csr_pem, capabilities=["bridge"])
    assert resp.status_code == 201, resp.text

    assert BRIDGE_POLICY_NAME in _attached_cert_policies(node_id)
    assert stored_roles(node_id) == ["bridge"], "presence cascade filters on the bridge role"


def test_reclaim_without_bridge_clears_the_bridge_role_and_deletes_its_children(_bridge_stack_deployed, test_user1, claimed_nodes):
    """A bridge re-claimed as a plain node loses its role and its children (spec §5.8): nothing relays for them any more, and the presence cascade, which filters on the bridge role, would leave them showing online."""
    mac = _random_mac()
    c = test_user1.claim(mac, roles=["bridge"])
    node_id = c["node_id"]
    claimed_nodes.append(node_id)
    assert stored_roles(node_id) == ["bridge"]
    child_id = f"{node_id}--reclaim1"
    bridge = Device(node_id, c["private_key"], c["certificate"], CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    group_api = Group(test_user1)
    group_id = None
    try:
        group_id = bridge_associate_and_ready(bridge, test_user1, group_api)
        publish_add_child(bridge, "reclaim1", "0xRECLAIM001")
        deadline = time.time() + 15
        while time.time() < deadline and bridge_child_ids(node_id) != [child_id]:
            time.sleep(0.5)
        assert bridge_child_ids(node_id) == [child_id], "addChild did not create the child"
        bridge.disconnect()

        csr_pem, _key_pem = _make_csr()
        resp = _verify(test_user1, mac, csr_pem)
        assert resp.status_code == 201, resp.text
        assert stored_roles(node_id) == [], "re-claim without bridge did not clear the bridge role"

        deadline = time.time() + 30
        while time.time() < deadline and bridge_child_ids(node_id):
            time.sleep(0.5)
        assert bridge_child_ids(node_id) == [], "bridge_children rows survived the demotion"
        with pytest.raises(ClientError) as excinfo:
            boto3.client("iot", region_name=REGION).describe_thing(thingName=child_id)
        assert excinfo.value.response["Error"]["Code"] == "ResourceNotFoundException"
    finally:
        try:
            bridge.disconnect()
        except Exception:  # noqa: BLE001 - best-effort teardown
            pass
        cleanup_bridge_children(node_id)
        if group_id:
            group_api.delete_group(group_id, warn_error=True)


CONTROLLER_POLICY_NAME = "rmng-controller-policy"


def test_reclaim_with_controller_upgrades_a_plain_node(_controller_stack_deployed, test_user1, claimed_nodes):
    mac = _random_mac()
    node_id, _cert, _ca, _key = _claim(test_user1, mac)
    claimed_nodes.append(node_id)
    assert CONTROLLER_POLICY_NAME not in _attached_cert_policies(node_id)

    csr_pem, _key_pem = _make_csr()
    resp = _verify(test_user1, mac, csr_pem, roles=["controller"])
    assert resp.status_code == 201, resp.text

    assert CONTROLLER_POLICY_NAME in _attached_cert_policies(node_id)


def test_reclaim_without_controller_removes_its_policy(_controller_stack_deployed, test_user1, claimed_nodes):
    """A claim's roles decide alone, so a controller re-claimed as a plain node gets a certificate without the controller policy and can no longer assume the controller role."""
    mac = _random_mac()
    c = test_user1.claim(mac, roles=["controller"])
    node_id = c["node_id"]
    claimed_nodes.append(node_id)
    assert CONTROLLER_POLICY_NAME in _attached_cert_policies(node_id)

    csr_pem, _key_pem = _make_csr()
    resp = _verify(test_user1, mac, csr_pem)
    assert resp.status_code == 201, resp.text

    assert CONTROLLER_POLICY_NAME not in _attached_cert_policies(node_id)


def test_claim_with_bridge_is_granted_only_where_the_bridge_stack_is_deployed(test_user1, claimed_nodes):
    mac = _random_mac()
    init = _initiate(test_user1, mac)
    assert init.status_code in (200, 201), init.text

    csr_pem, _key_pem = _make_csr()
    resp = _verify(test_user1, mac, csr_pem, roles=["bridge"])
    if "rmng-bridge-core" in rmng_outputs:
        assert resp.status_code == 201, resp.text
        node_id = init.json()["node_id"]
        claimed_nodes.append(node_id)
        assert BRIDGE_POLICY_NAME in _attached_cert_policies(node_id)
        return

    assert resp.status_code == 400, resp.text
    body = resp.json()
    assert body["message"] == 'role "bridge" is not available on this deployment'
    assert "certificate" not in body


@pytest.mark.parametrize("role", ["nosuchrole", "Bad-Name"])
def test_claim_with_an_undeployed_role_is_refused(test_user1, claimed_nodes, role):
    """No stack creates rmng-nosuchrole-policy, and Bad-Name cannot name a policy at all, so unlike the bridge check above this holds on every deployment."""
    mac = _random_mac()
    init = _initiate(test_user1, mac)
    assert init.status_code in (200, 201), init.text
    claimed_nodes.append(init.json()["node_id"])

    csr_pem, _key_pem = _make_csr()
    resp = _verify(test_user1, mac, csr_pem, roles=[role])
    assert resp.status_code == 400, resp.text
    assert resp.json() == {"message": f'role "{role}" is not available on this deployment'}


def test_claim_ignores_an_unknown_old_capability(test_user1, claimed_nodes):
    """A client of an earlier release may send any capability; only the known ones are roles, so another must not fail the claim as an undeployed role does."""
    mac = _random_mac()
    init = _initiate(test_user1, mac)
    assert init.status_code in (200, 201), init.text
    node_id = init.json()["node_id"]
    claimed_nodes.append(node_id)

    csr_pem, _key_pem = _make_csr()
    resp = _verify(test_user1, mac, csr_pem, capabilities=["light"])
    assert resp.status_code == 201, resp.text
    assert stored_roles(node_id) == []


def test_claimed_certificate_authenticates_the_user_node_mapping(test_user1, claimed_nodes):
    """The same certificate, used the other way.

    MQTT exercises the key for TLS client auth. Establishing the primary
    user-node mapping exercises it for challenge-response: the device signs a
    server-issued challenge and the backend verifies the signature against the
    certificate registered for that node. Both must work off one claimed
    certificate: a claimed node that cannot complete the mapping has no owner,
    so nothing downstream that keys on ownership can reach it.
    """
    node_id, cert_pem, _ca_pem, key_pem = _claim(test_user1)
    claimed_nodes.append(node_id)

    device = Device(node_id, key_pem, cert_pem, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert connect_device_with_retry(device, max_retries=3, base_delay=2), \
        "claimed device could not connect"
    device.clear_queues()
    device.clear_callbacks()

    group_id = Group(test_user1).create_group(f"claimed-{uuid.uuid4().hex[:8]}")
    err = test_user1.do_user_node_assoc(device, group_id)
    assert err is None, f"challenge-response association failed: {err}"

    assert device.wait_for_group_info(), "device never received group info"
    assert device.group_id == group_id
    device.disconnect()


@pytest.mark.parametrize("key_type", ["ec521", "rsa3072"])
def test_a_node_with_a_stronger_key_claims_connects_and_associates(test_user1, claimed_nodes, key_type):
    """A P-521 or RSA-3072 device key works end to end: the certificate carries it, AWS IoT accepts it for TLS, and the association challenge verifies over the hash that matches the key."""
    node_id, cert_pem, _ca_pem, key_pem = _claim(test_user1, key_type=key_type)
    claimed_nodes.append(node_id)

    public_key = x509.load_pem_x509_certificate(cert_pem.encode()).public_key()
    if key_type == "ec521":
        assert public_key.curve.name == "secp521r1"
    else:
        assert isinstance(public_key, rsa.RSAPublicKey) and public_key.key_size == 3072

    device = Device(node_id, key_pem, cert_pem, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert connect_device_with_retry(device, max_retries=3, base_delay=2), \
        f"a {key_type} device could not connect"
    device.clear_queues()
    device.clear_callbacks()

    group_id = Group(test_user1).create_group(f"claimed-{uuid.uuid4().hex[:8]}")
    err = test_user1.do_user_node_assoc(device, group_id)
    assert err is None, f"challenge-response association failed for a {key_type} key: {err}"
    device.disconnect()


def test_a_claim_with_a_weak_key_is_refused(test_user1, claimed_nodes):
    """An RSA-1024 CSR is refused with 400 and binds no certificate."""
    mac = _random_mac()
    node_id = _initiate(test_user1, mac).json()["node_id"]
    claimed_nodes.append(node_id)

    weak_key = rsa.generate_private_key(public_exponent=65537, key_size=1024)
    csr = x509.CertificateSigningRequestBuilder().subject_name(
        x509.Name([x509.NameAttribute(x509.oid.NameOID.COMMON_NAME, "x")])
    ).sign(weak_key, hashes.SHA256())
    resp = _verify(test_user1, mac, csr.public_bytes(serialization.Encoding.PEM).decode())
    assert resp.status_code == 400, resp.text
    with pytest.raises(ClientError):
        boto3.client("iot", region_name=REGION).describe_thing(thingName=node_id)


def test_certificate_names_the_reserved_node_not_the_csr_subject(test_user1, claimed_nodes):
    """Identity is server-determined: the CSR subject must be discarded."""
    mac = _random_mac()
    node_id = _initiate(test_user1, mac).json()["node_id"]
    claimed_nodes.append(node_id)

    csr_pem, _ = _make_csr(common_name="attacker-chosen-name")
    resp = _verify(test_user1, mac, csr_pem)
    assert resp.status_code == 201, resp.text

    cert = x509.load_pem_x509_certificate(resp.json()["certificate"].encode())
    cn = cert.subject.get_attributes_for_oid(x509.oid.NameOID.COMMON_NAME)[0].value
    assert cn == node_id
    assert cn != "attacker-chosen-name"


def test_certificate_profile_matches_the_spec(test_user1, claimed_nodes):
    node_id, cert_pem, ca_pem, _ = _claim(test_user1)
    claimed_nodes.append(node_id)
    cert = x509.load_pem_x509_certificate(cert_pem.encode())

    assert isinstance(cert.public_key(), ec.EllipticCurvePublicKey)
    assert cert.public_key().curve.name == "secp256r1"

    bc = cert.extensions.get_extension_for_class(x509.BasicConstraints)
    assert bc.critical and bc.value.ca is False

    ku = cert.extensions.get_extension_for_class(x509.KeyUsage)
    assert ku.critical and ku.value.digital_signature

    # The omission that lets one certificate serve as both the IoT client
    # certificate and a Matter attestation certificate.
    with pytest.raises(x509.ExtensionNotFound):
        cert.extensions.get_extension_for_class(x509.ExtendedKeyUsage)

    cert.extensions.get_extension_for_class(x509.SubjectKeyIdentifier)
    cert.extensions.get_extension_for_class(x509.AuthorityKeyIdentifier)

    assert len(cert.serial_number.to_bytes((cert.serial_number.bit_length() + 7) // 8, "big")) <= 20

    # Issued by the deployment's CA, and that CA outlives the leaf.
    ca = x509.load_pem_x509_certificate(ca_pem.encode())
    assert cert.issuer == ca.subject
    assert _not_after(ca) >= _not_after(cert)


def test_initiate_is_idempotent_and_normalizes_the_mac(test_user1, claimed_nodes):
    """One physical device is one reservation, however its MAC is spelled."""
    mac = _random_mac()
    first = _initiate(test_user1, mac)
    assert first.status_code == 201, first.text
    node_id = first.json()["node_id"]
    claimed_nodes.append(node_id)

    repeat = _initiate(test_user1, mac)
    assert repeat.status_code == 200
    assert repeat.json()["node_id"] == node_id

    # Colon-separated spelling of the same address.
    spaced = ":".join(mac[i:i + 2] for i in range(0, len(mac), 2))
    other = _initiate(test_user1, spaced.lower())
    assert other.status_code == 200, other.text
    assert other.json()["node_id"] == node_id


def test_reclaim_replaces_the_certificate_and_keeps_the_node(test_user1, claimed_nodes):
    """The flash-erase path: same node, new certificate, old one retired."""
    mac = _random_mac()
    node_id, first_cert, _, _ = _claim(test_user1, mac)
    claimed_nodes.append(node_id)

    csr_pem, key_pem = _make_csr()
    resp = _verify(test_user1, mac, csr_pem)
    assert resp.status_code == 201, resp.text
    assert resp.json()["node_id"] == node_id, "re-claim must not mint a new node"
    second_cert = resp.json()["certificate"]
    assert second_cert != first_cert

    iot = boto3.client("iot", region_name=REGION)
    principals = iot.list_thing_principals(thingName=node_id)["principals"]
    assert len(principals) == 1, "exactly one certificate should remain attached"

    # The replacement is what the device must now use.
    device = Device(node_id, key_pem, second_cert, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert device.mqtt_connect(), "device could not connect with its replacement certificate"
    device.disconnect()


def test_reclaim_invalidates_the_previous_certificate(test_user1, claimed_nodes):
    """Replacement must actually revoke, not merely add.

    Re-claim detaches and deactivates the prior certificate. If deactivation
    did not take, a device flashed with a superseded certificate — or anyone
    holding a copy of it — would keep full access to the node indefinitely.
    That is the whole security value of replacing on re-claim, and it can only
    be proven against a live broker.
    """
    mac = _random_mac()
    node_id, old_cert, _, old_key = _claim(test_user1, mac)
    claimed_nodes.append(node_id)

    old_device = Device(node_id, old_key, old_cert, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert old_device.mqtt_connect(), "sanity: the first certificate should work"
    old_device.disconnect()

    csr_pem, new_key = _make_csr()
    resp = _verify(test_user1, mac, csr_pem)
    assert resp.status_code == 201, resp.text
    new_cert = resp.json()["certificate"]

    # The replacement works.
    new_device = Device(node_id, new_key, new_cert, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert new_device.mqtt_connect(), "replacement certificate should work"
    new_device.disconnect()

    # The superseded one must not. Allow a little time for deactivation to
    # propagate rather than asserting on the first attempt.
    for _attempt in range(6):
        stale = Device(node_id, old_key, old_cert, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
        if not stale.mqtt_connect():
            break
        stale.disconnect()
        time.sleep(5)
    else:
        pytest.fail("the superseded certificate still connects — replacement did not revoke it")


def test_a_user_cannot_act_as_another_users_node(test_user1, test_user2, claimed_nodes):
    """Isolation at the transport layer, not just in the claim path.

    Two users claiming the same MAC get separate nodes, so there is no way to
    ask for someone else's node ID. This checks the next move: taking a
    legitimately issued certificate and presenting it as the other user's node.
    The IoT policy binds the client ID to the Thing the certificate is attached
    to, so it must be refused.
    """
    mac = _random_mac()

    victim_id, _, _, _ = _claim(test_user1, mac)
    claimed_nodes.append(victim_id)

    # Same MAC, different caller — a distinct node, never the victim's.
    attacker_id, attacker_cert, _, attacker_key = _claim(test_user2, mac)
    claimed_nodes.append(attacker_id)
    assert attacker_id != victim_id, "a second caller must never resolve to the first caller's node"

    # The attacker's own certificate works as their own node.
    own = Device(attacker_id, attacker_key, attacker_cert, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert own.mqtt_connect(), "sanity: the attacker's certificate should work as their own node"
    own.disconnect()

    # ...but not as the victim's node.
    impostor = Device(victim_id, attacker_key, attacker_cert, CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert not impostor.mqtt_connect(), \
        "a certificate was accepted for a node it is not attached to"


def test_every_user_and_mac_pair_gets_its_own_node(test_user1, test_user2, claimed_nodes):
    """Unique {user, MAC} pairs must never share a node ID."""
    mac_a, mac_b = _random_mac(), _random_mac()
    seen = {}
    for user, label in ((test_user1, "u1"), (test_user2, "u2")):
        for mac in (mac_a, mac_b):
            resp = _initiate(user, mac)
            assert resp.status_code == 201, resp.text
            node_id = resp.json()["node_id"]
            claimed_nodes.append(node_id)
            seen[(label, mac)] = node_id

    assert len(set(seen.values())) == 4, f"node IDs collided across user/MAC pairs: {seen}"


def test_verify_without_a_claim_is_refused(test_user1):
    """No reservation, no certificate — and no IoT resources created."""
    csr_pem, _ = _make_csr()
    resp = _verify(test_user1, _random_mac(), csr_pem)
    assert resp.status_code == 403, resp.text
    assert "not claimed" in resp.json().get("message", "").lower()


def test_provenance_tags_identify_the_claim_and_the_claimant(test_user1, claimed_nodes):
    """Claimed nodes must be findable by the same fleet-index filters as
    dashboard-registered ones, and must not be able to pose as one."""
    node_id, _, _, _ = _claim(test_user1)
    claimed_nodes.append(node_id)

    me = test_user1.get_user_details("me")
    assert me.status_code == 200, me.text
    user_id = json.loads(me.text)["user_id"]

    iot_data = boto3.client(
        "iot-data", region_name=REGION, endpoint_url=f"https://{IOT_ENDPOINT}"
    )
    shadow = iot_data.get_thing_shadow(thingName=node_id, shadowName="iparams")
    payload = shadow["payload"].read().decode()

    assert "registered_from" in payload
    assert "claim" in payload
    assert "created_by" in payload
    assert user_id in payload
    assert "dashboard" not in payload


def test_admin_can_see_who_claimed_a_node_and_when(test_user1, claimed_nodes):
    """Provenance has to be visible to an administrator, not merely recorded.

    reg_ts and admin_id are written to the node row, but the console searches
    the fleet index, which reads shadows — and iot:DescribeThing carries no
    creation date at all. Only the tags make any of this reachable.
    """
    before = time.time()
    node_id, _, _, _ = _claim(test_user1)
    claimed_nodes.append(node_id)

    me = test_user1.get_user_details("me")
    user_id = json.loads(me.text)["user_id"]

    iot_data = boto3.client(
        "iot-data", region_name=REGION, endpoint_url=f"https://{IOT_ENDPOINT}"
    )
    shadow = json.loads(
        iot_data.get_thing_shadow(thingName=node_id, shadowName="iparams")["payload"].read()
    )
    tags = shadow["state"]["reported"]["data"]["admin"]["t"]

    assert tags["registered_from"] == "claim"
    assert tags["created_by"] == user_id

    # timegm, not mktime: the tag is UTC and mktime would read the parsed
    # struct as local time, skewing the comparison by the machine's offset.
    stamped = calendar.timegm(time.strptime(tags["registered_at"], "%Y-%m-%dT%H:%M:%SZ"))
    # Generous window: only checking it is a real, current timestamp.
    assert abs(stamped - before) < 3600, f"registered_at {tags['registered_at']} is not recent"


def test_registered_at_survives_a_reclaim(test_user1, claimed_nodes):
    """It must mean "entered the fleet", not "last claimed"."""
    mac = _random_mac()
    node_id, _, _, _ = _claim(test_user1, mac)
    claimed_nodes.append(node_id)

    iot_data = boto3.client(
        "iot-data", region_name=REGION, endpoint_url=f"https://{IOT_ENDPOINT}"
    )

    def _registered_at():
        payload = iot_data.get_thing_shadow(thingName=node_id, shadowName="iparams")["payload"].read()
        return json.loads(payload)["state"]["reported"]["data"]["admin"]["t"]["registered_at"]

    original = _registered_at()
    time.sleep(2)

    csr_pem, _ = _make_csr()
    assert _verify(test_user1, mac, csr_pem).status_code == 201
    assert _registered_at() == original, "re-claim must not overwrite the registration time"


@pytest.fixture
def unpooled_user():
    # Reservations are never deleted, so the quota this user spends is gone for good; a pooled user would carry it into later tests.
    user = _init_user()
    yield user
    _destroy_user(user)


@pytest.fixture
def test_user1(unpooled_user):
    # Overrides the pooled conftest user: a pooled user carries every earlier claim in the session against its lifetime quota of 20, and this file alone makes more than that.
    return unpooled_user


def test_quota_is_enforced_and_is_a_lifetime_cap(unpooled_user, claimed_nodes):
    """Minting is bounded per caller, and repeat claims stay exempt."""
    limit = DEFAULT_MAX_NODES_PER_CLAIMANT

    first_mac = None
    rejected_at = None
    for i in range(limit + 5):
        mac = _random_mac()
        resp = _initiate(unpooled_user, mac)
        if resp.status_code == 403:
            rejected_at = i
            assert "quota" in resp.json().get("message", "").lower()
            break
        assert resp.status_code == 201, resp.text
        claimed_nodes.append(resp.json()["node_id"])
        if first_mac is None:
            first_mac = mac

    assert rejected_at is not None, f"quota was never enforced within {limit + 5} claims"

    # An already-reserved device still resolves at the limit, so a device that
    # is factory-erased after the quota fills can still be re-provisioned.
    repeat = _initiate(unpooled_user, first_mac)
    assert repeat.status_code == 200, repeat.text


def _find_quota_override(admin, user_id):
    """The listed override for user_id, walking every page, or None."""
    start_key = None
    while True:
        resp = admin.claim_admin_list_quota_overrides(page_size=100, start_key=start_key)
        assert resp.status_code == 200, resp.text
        page = resp.json()
        for listed in page["overrides"]:
            if listed["user_id"] == user_id:
                return listed
        start_key = page.get("next_key")
        if not start_key:
            return None


@pytest.fixture
def quota_override_cleanup(admin_user):
    """Deletes every override a test created, so a failed assertion cannot leave a user held to it."""
    user_ids = []
    yield user_ids
    for user_id in user_ids:
        admin_user.claim_admin_delete_quota_override(user_id)


def test_admin_manages_a_users_quota_override(admin_user, unpooled_user, quota_override_cleanup):
    """An admin creates an override by user name, reads, lists and changes it, and removing it returns the user to the default."""
    user_id = unpooled_user.user_id

    for denied in (
        unpooled_user.claim_admin_list_quota_overrides(),
        unpooled_user.claim_admin_create_quota_override(100, user_id=user_id),
        unpooled_user.claim_admin_get_quota_override(user_id),
    ):
        assert denied.status_code == 403, denied.text

    assert admin_user.claim_admin_get_quota_override(user_id).status_code == 404

    created = admin_user.claim_admin_create_quota_override(5, user_name=unpooled_user.username)
    assert created.status_code == 201, created.text
    quota_override_cleanup.append(user_id)
    assert created.json() == {"user_id": user_id}

    got = admin_user.claim_admin_get_quota_override(user_id)
    assert got.status_code == 200, got.text
    assert got.json()["user_name"] == unpooled_user.username
    assert got.json()["max_nodes"] == 5

    listed = _find_quota_override(admin_user, user_id)
    assert listed is not None, "the new override is missing from the list"
    assert listed["user_name"] == unpooled_user.username
    assert listed["max_nodes"] == 5

    patched = admin_user.claim_admin_update_quota_override(user_id, 7)
    assert patched.status_code == 200, patched.text
    assert patched.json()["max_nodes"] == 7
    assert admin_user.claim_admin_get_quota_override(user_id).json()["max_nodes"] == 7

    deleted = admin_user.claim_admin_delete_quota_override(user_id)
    assert deleted.status_code == 204, deleted.text
    assert admin_user.claim_admin_get_quota_override(user_id).status_code == 404


def test_an_override_of_zero_blocks_new_claims_until_removed(admin_user, unpooled_user, claimed_nodes, quota_override_cleanup):
    """An override of 0 stops a user claiming at initiate and names the limit; deleting it lets them claim again."""
    user_id = unpooled_user.user_id
    created = admin_user.claim_admin_create_quota_override(0, user_id=user_id)
    assert created.status_code == 201, created.text
    quota_override_cleanup.append(user_id)

    blocked = _initiate(unpooled_user, _random_mac())
    assert blocked.status_code == 403, blocked.text
    assert "max 0" in blocked.json().get("message", ""), blocked.text

    assert admin_user.claim_admin_delete_quota_override(user_id).status_code == 204

    allowed = _initiate(unpooled_user, _random_mac())
    assert allowed.status_code == 201, allowed.text
    claimed_nodes.append(allowed.json()["node_id"])


@pytest.mark.parametrize(
    "body,expected",
    [
        ({"mac_addr": "not-a-mac", "csr": "x"}, 400),
        ({"mac_addr": "AABBCCDDEEFF"}, 400),
        ({"csr": "x"}, 400),
    ],
)
def test_verify_rejects_malformed_requests(test_user1, body, expected):
    resp = test_user1.make_api_request("POST", "/v1/claim/verify", data=json.dumps(body))
    assert resp.status_code == expected, resp.text


def _not_before(cert):
    """notBefore, compatible across cryptography versions (see _not_after)."""
    return getattr(cert, "not_valid_before_utc", None) or cert.not_valid_before


def test_admin_config_round_trips_and_mint_is_idempotent(admin_user, test_user1):
    """The admin config + mint API: a non-admin is refused, config
    round-trips with the default quota stored, and a repeat mint is a no-op against the already-bootstrapped CA."""
    # A regular authenticated user is refused at the admin gate.
    denied = test_user1.claim_admin_set_config(CLAIM_CONFIG)
    assert denied.status_code == 403, denied.text

    put = admin_user.claim_admin_set_config(CLAIM_CONFIG)
    assert put.status_code == 200, put.text

    got = admin_user.claim_admin_get_config()
    assert got.status_code == 200, got.text
    cfg = got.json()["config"]
    assert cfg["mode"] == "user_authenticated"
    assert cfg["subject"]["organization"] == "Espressif Systems"
    assert cfg["ca_validity_years"] == 30
    assert cfg["leaf_validity_years"] == 10
    # CLAIM_CONFIG omits the quota, so the stored value is the default every user without an override gets.
    assert cfg["max_nodes_per_claimant"] == DEFAULT_MAX_NODES_PER_CLAIMANT

    # A recognized-but-unimplemented mode is refused at the config API.
    bad = admin_user.claim_admin_set_config({**CLAIM_CONFIG, "mode": "device_attested"})
    assert bad.status_code == 400, bad.text

    # The session fixture already minted the CA, so this reports it unchanged.
    mint = admin_user.claim_admin_mint_ca()
    assert mint.status_code == 200, mint.text

    ca = admin_user.claim_admin_get_ca()
    assert ca.status_code == 200, ca.text
    assert "BEGIN CERTIFICATE" in ca.json()["ca_certificate"]



def test_leaf_carries_the_configured_subject_and_validity(test_user1, claimed_nodes):
    """The identity set through the admin config API reaches the issued leaf:
    CN is the node ID, the operator subject is applied, and the leaf lives for
    the configured term."""
    node_id, cert_pem, _ca, _ = _claim(test_user1)
    claimed_nodes.append(node_id)
    cert = x509.load_pem_x509_certificate(cert_pem.encode())

    def val(oid):
        attrs = cert.subject.get_attributes_for_oid(oid)
        return attrs[0].value if attrs else None

    assert val(x509.oid.NameOID.COMMON_NAME) == node_id
    assert val(x509.oid.NameOID.COUNTRY_NAME) == "IN"
    assert val(x509.oid.NameOID.ORGANIZATION_NAME) == "Espressif Systems"
    assert val(x509.oid.NameOID.ORGANIZATIONAL_UNIT_NAME) == "RainMaker"

    span_days = (_not_after(cert) - _not_before(cert)).days
    assert 10 * 365 - 3 <= span_days <= 10 * 365 + 3
