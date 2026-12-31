# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Integration tests for Amazon Sidewalk.

Three tiers, by what a run spends:

| Tier | Runs when | Device-profile signatures |
|---|---|---|
| default | always | 0: the claim route refusing a malformed MAC |
| resident | always | 0 per run; 1 on a deployment's first run |
| mint | -m selects sidewalk_mint by name | 1: one device, using one claim slot |

The resident tier keeps one device claimed and grouped between runs, under a fixed MAC and a fixed user. Each run claims
it again, which reuses the wireless device its node record names (alias_sidewalk) and issues a new certificate, retiring
the thing's others; associates it into a new group, a move, which keeps the device; and uploads a config with a
run-unique firmware version, then writes the timezone to the node's params as the app does. When the record names
no device, or AWS no longer has it, as on a deployment's first run, the same claim mints it.

The resident tier also removes its node and adds it back, and, last, turns it into a Wi-Fi node and back; both assert
nothing was minted. The mint tier claims one fresh device and deletes it at the end, since nothing else does: a removal
keeps the device, as a move does; it asserts the node was minted once. The itest conftest skips sidewalk_mint unless -m
names it, since CI replaces the Makefile's -m. Neither tier is rerun, since a rerun mints again.

Both tiers need the deployment's claiming CA, which only an admin mint creates (`esp-morpheus admin claiming enable`);
they fail before their first claim without it. The resident tier also uses a second fixed user, which moves the node
out of the resident's group and back.

Every test runs serially in the sidewalk_radio xdist group, and the plugin skips where Sidewalk is not deployed.
From-node messages are published to the destination topic in the radio region, standing in for IoT Wireless, so they prove
rule -> from-node function -> shadow, not AWS's own hand-off.
"""
import base64
import datetime
import functools
import json
import time
import uuid
import warnings
from types import SimpleNamespace

import boto3
import botocore.exceptions
import pytest
from awscrt import mqtt
from cryptography import x509
from cryptography.hazmat.primitives.asymmetric import ec
from esp_morpheus.sdk.sidewalk import (
    CODE_FIELD,
    MFG_TAG_SMSN,
    KeyTable,
    SidewalkRadio,
    parse_mfg_store,
    provision_sidewalk,
    sign_challenge,
)
from esp_morpheus.sdk.util import write_timezone
from esp_morpheus.sims.sidewalk_device import (
    SidewalkDeviceSim,
    normalize_mac,
    random_mac,
)

from py_sdk.test_device import Device
from py_sdk.test_group import Group
from src.rmneo.stacks.base_res_constants import SSM_PARAMETERS, TABLE_NAMES
from test.itest.conftest import (
    CA_CERT,
    DEBUG,
    IOT_ENDPOINT,
    REGION,
    _init_user,
    connect_device_with_retry,
    rmng_outputs,
)

# The MCP sign-in fixtures, shared rather than copied: mcp_client needs mcp_app in this module too.
from test.itest.test_mcp import mcp_app, mcp_client  # noqa: F401

# Presence of the enablement flag is the availability signal, the same shape
# assisted claiming uses. It is a bare "true" on purpose: every stack output is
# published to a world-readable bucket, so nothing identifying belongs in one.
SIDEWALK_ENABLED = bool(rmng_outputs.get("rmng-sidewalk-core", {}).get("Sidewalk"))

pytestmark = [
    pytest.mark.skipif(not SIDEWALK_ENABLED,
                       reason="Sidewalk is not deployed here (no rmng-sidewalk-core Sidewalk output)"),
    pytest.mark.xdist_group("sidewalk_radio"),
]

# Locally administered unicast, so it never names a real device; a reservation is per {MAC, caller} in one deployment, so a constant collides with no other deployment.
RESIDENT_MAC = "02:52:4D:53:57:01"
RESIDENT_EMAIL = "sidewalk-resident@example.com"
RESIDENT_MOVER_EMAIL = "sidewalk-resident-mover@example.com"

# The from-node function and the config hook run asynchronously off the call that triggers them.
ASYNC_TIMEOUT = 90
# The config hook retries while the node_id index lags association, and Lambda's first async retry comes a minute later.
ONLINE_TIMEOUT = ASYNC_TIMEOUT + 60
POLL_INTERVAL = 3
# How long a write that must not apply is given to apply anyway.
NEG_WINDOW = 30
# The plugin's functions find a node through DynamoDB indexes, which trail what the API shows by up to a few seconds.
INDEX_LAG = 5
# How long a message that must land is given before it is sent again.
RESEND_INTERVAL = 15

# sidewalk.Transport: the record's and the group row's cloud_transport, and the to-node topic's rainmaker_<transport>.
CLOUD_TRANSPORT = "sidewalk"
# What GET /v1/groups lists as the node's transports, and what the app picks the to-node topic from.
TRANSPORTS = [CLOUD_TRANSPORT]
# What a Wi-Fi node's record and row carry as their cloud_transport.
WIFI_TRANSPORT = "mqtt"
# The attribute naming the wireless device on the record and the group row, and Sidewalk's index of group rows on it, which the from-node function resolves a wireless device id through.
ALIAS_ATTRIBUTE = f"alias_{CLOUD_TRANSPORT}"
# Seven bytes in a frame under a two-byte key, so two of them with a float and a bool exceed the 19 bytes one long-range message holds.
BIG_INT = 2_000_000_000
# Beyond half precision's 65504, so a float param refuses it.
BIG_FLOAT = 70_000
# The timezone the resident's provisioning writes to the device, and then to the cloud, where timeseries recording reads it.
RESIDENT_TIMEZONE = "Asia/Kolkata"
# node.TransportOID: the certificate subject attribute naming the transport association reads.
TRANSPORT_OID = x509.ObjectIdentifier("2.5.4.13")

def test_claim_rejects_a_malformed_mac_addr(test_user1):
    """A malformed MAC is refused before anything is minted, so this costs no claim slot and no signature.

    It also proves the route is published: a method missing from the prod stage answers 403 at the API
    Gateway and never reaches the handler's 400.
    """
    resp = test_user1.sidewalk_claim_request("ZZ:BB:CC:DD:EE:FF")
    assert resp.status_code != 403, "route not published to the prod stage"
    assert resp.status_code == 400, resp.text


# ---------------------------------------------------------------- helpers


def _wait_for(predicate, what, timeout=ASYNC_TIMEOUT):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if predicate():
            return
        time.sleep(POLL_INTERVAL)
    pytest.fail(f"timed out after {timeout}s waiting for {what}")


def _table(name):
    return boto3.resource("dynamodb", region_name=REGION).Table(TABLE_NAMES[name])


def _alias_sidewalk(node_id):
    """The wireless device id the node record names, or None; setup and cleanup only, as no API lists it."""
    return _table("NODE_DETAILS").get_item(Key={"node_id": node_id}).get("Item", {}).get(ALIAS_ATTRIBUTE)


def _active_certificates(node_id):
    """PEMs of the active certificates on the node's thing; [] when there is no thing."""
    iot = boto3.client("iot", region_name=REGION)
    try:
        principals = iot.list_thing_principals(thingName=node_id).get("principals", [])
    except iot.exceptions.ResourceNotFoundException:
        return []
    out = []
    for arn in principals:
        desc = iot.describe_certificate(certificateId=arn.split("/")[-1])["certificateDescription"]
        if desc["status"] == "ACTIVE":
            out.append(desc["certificatePem"])
    return out


def _deactivate_certificates(node_id):
    """Best effort: a removal keeps a node's certificates, so a test that ends with a node it minted deactivates them."""
    iot = boto3.client("iot", region_name=REGION)
    try:
        principals = iot.list_thing_principals(thingName=node_id).get("principals", [])
        for arn in principals:
            iot.update_certificate(certificateId=arn.split("/")[-1], newStatus="INACTIVE")
    except Exception as e:  # noqa: BLE001
        warnings.warn(f"certificates of {node_id} not deactivated: {e}", stacklevel=2)


def _same_cert(a, b):
    """Two PEMs of one certificate, whatever their line endings."""
    return x509.load_pem_x509_certificate(a.encode()) == x509.load_pem_x509_certificate(b.encode())


def _wait_for_only_certificate(node_id, cert_pem):
    """A claim retires the thing's other certificates, and ListThingPrincipals lags that and the claim's attach."""
    def only():
        active = _active_certificates(node_id)
        return len(active) == 1 and _same_cert(active[0], cert_pem)
    _wait_for(only, "the claim's certificate as the thing's only active one")


@functools.lru_cache(maxsize=1)
def _claiming_ca_pem():
    """The deployment's claiming CA certificate, which every claim must return as ca_certificate."""
    ssm = boto3.client("ssm", region_name=REGION)
    return ssm.get_parameter(Name=SSM_PARAMETERS["CLAIMING_CA_CERT_PEM"])["Parameter"]["Value"]


@pytest.fixture(scope="module")
def claiming_ca():
    """Checked before the first claim: a claim without the CA answers 500, and a warm claim Lambda keeps that failure."""
    try:
        return _claiming_ca_pem()
    except botocore.exceptions.ClientError as e:
        if e.response["Error"]["Code"] != "ParameterNotFound":
            raise
    pytest.fail("the claiming CA is not minted here; run `esp-morpheus admin claiming enable` before any Sidewalk claim")


def _assert_node_certificate(cert_pem, ca_pem, node_id):
    """cert_pem is the claiming CA's certificate for node_id, with the sidewalk type attribute association reads."""
    assert _same_cert(ca_pem, _claiming_ca_pem()), "ca_certificate is not the deployment's claiming CA"
    cert = x509.load_pem_x509_certificate(cert_pem.encode())
    ca = x509.load_pem_x509_certificate(ca_pem.encode())
    assert cert.subject.get_attributes_for_oid(x509.NameOID.COMMON_NAME)[0].value == node_id
    assert [a.value for a in cert.subject.get_attributes_for_oid(TRANSPORT_OID)] == [CLOUD_TRANSPORT]
    cert.verify_directly_issued_by(ca)


def _reserved_node(user, mac):
    """The node id the user's claims of mac resolve to, or None before the first claim."""
    item = _table("NODE_ID_RESERVATIONS").get_item(
        Key={"claimant_id": user.user_id, "mac_addr": mac}).get("Item", {})
    return item.get("node_id")


def _ms(when):
    """Unix milliseconds, as the from-node function stamps sidewalk.sent_at."""
    return (when - datetime.datetime(1970, 1, 1, tzinfo=datetime.UTC)) // datetime.timedelta(milliseconds=1)


def _group(groups, group_id):
    return next((g for g in groups.list_groups().get("groups", []) if g["group_id"] == group_id), {})


def _listed(groups, group_id, node_id):
    """The node's entry in GET /v1/groups node_details."""
    return _group(groups, group_id).get("node_details", {}).get(node_id, {})


def _node_ids(group):
    """Nodes in a GET /v1/groups entry, its subgroups' included."""
    ids = set(group.get("node_ids", []))
    for subgroup in group.get("subgroups", []):
        ids.update(subgroup.get("node_ids", []))
    return ids


def _holding(groups, node_id):
    """The caller's groups holding node_id."""
    return [g["group_id"] for g in groups.list_groups().get("groups", []) if node_id in _node_ids(g)]


def _api_rows(groups, node_id):
    """(group, cloud transport) of each of the caller's groups GET /v1/groups lists the node in."""
    return [(g, _listed(groups, g, node_id).get("cloud_transport")) for g in _holding(groups, node_id)]


def _reported(user, node_id, shadow):
    """The shadow's reported state as the app reads it over the user's MQTT session, which must be connected after the group was created; {} when there is none."""
    return (user.get_named_shadow(node_id, shadow) or {}).get("state", {}).get("reported", {})


def _reconnect(user):
    """A session policy covers the groups that existed at connect, so reading a group created since needs a new session."""
    user.mqtt_disconnect_and_wait()
    assert user.mqtt_connect(), "user MQTT reconnect failed"


def _light(user, node_id, shadow):
    # Device params sit under reported.params; online and sidewalk are top-level siblings.
    return _reported(user, node_id, shadow).get("params", {}).get("Light", {})


def _location(user, node_id, shadow):
    return _reported(user, node_id, shadow).get("params", {}).get("Location", {})


def _link(user, node_id, shadow):
    """What the from-node function records beside the params: sent_at (ms) and link."""
    return _reported(user, node_id, shadow).get("sidewalk", {})


def _has(params, expected):
    return all(params.get(k) == v for k, v in expected.items())


def _other(value, step):
    """A brightness in 1-100 that differs from value and from every other small step's."""
    return 1 + ((value or 0) + step) % 100


def _points(resident, key, data_type, at_ms):
    """The raw timeseries points of key stamped exactly at_ms, read through the API."""
    resp = resident.user.get_timeseries_data(group_id=resident.group_id, node_id=resident.node_id, key=key,
                                             data_type=data_type, start_time=at_ms, end_time=at_ms)
    return (resp or {}).get("data", [])




@pytest.fixture(scope="module")
def sidewalk_radio():
    # Sidewalk is enabled here, so missing radio outputs are a wiring fault, not a reason to skip.
    try:
        return SidewalkRadio.from_outputs(rmng_outputs)
    except RuntimeError as e:
        pytest.fail(str(e))


# ---------------------------------------------------------------- resident (one device kept between runs)


def _delete_empty_groups(groups, keep=None):
    """Delete the caller's groups, other than keep, that hold no node in the group or a subgroup."""
    for g in groups.list_groups().get("groups", []):
        if g["group_id"] != keep and not _node_ids(g):
            groups.delete_group(g["group_id"], warn_error=True)


def _resident_config(run):
    """The sim's light plus two ints, a free-form string, which has a code and never travels, a float, an enum and a time_series float, with its latitude time_series too; the run is in fw_version.

    Codes are JSON strings, as firmware writes them, except Saturation's, an int the cloud reads the same. Hue and
    Saturation take ids above 23, two-byte keys, so a few big values overflow one long-range message.
    """
    config = SidewalkDeviceSim.default_config()
    config["devices"][0]["params"] += [
        {"id": "Hue", "type": "esp.param.hue", "data_type": "int", "properties": ["read", "write"], CODE_FIELD: "24"},
        {"id": "Saturation", "type": "esp.param.saturation", "data_type": "int", "properties": ["read", "write"],
         CODE_FIELD: 25},
        {"id": "Effect", "type": "esp.param.mode", "data_type": "string", "properties": ["read", "write"],
         CODE_FIELD: "9"},
        {"id": "Setpoint", "type": "esp.param.setpoint", "data_type": "float", "properties": ["read", "write"],
         CODE_FIELD: "6"},
        {"id": "Mode", "type": "esp.param.mode", "data_type": "string", "properties": ["read", "write"],
         "ui_type": "esp.ui.dropdown", "valid_strs": ["off", "heat", "cool", "auto"], CODE_FIELD: "7"},
        {"id": "Temperature", "type": "esp.param.temperature", "data_type": "float",
         "properties": ["read", "time_series"], CODE_FIELD: "8"},
    ]
    location = next(service for service in config["services"] if service["id"] == "Location")
    next(param for param in location["params"] if param["id"] == "Latitude")["properties"].append("time_series")
    config["info"]["fw_version"] = f"1.0.0+{run}"
    return config


# A run spends no signature: a claim of the same MAC by the same user reuses its reservation, and so its node, and the
# live wireless device the node's record names (claim.ReserveNodeID, sidewalk_claim reuse). The user is fixed because a
# reservation is per {MAC, caller}, and outside the pool, whose groups are deleted between tests; nothing here removes
# the node from its group or calls delete_group on the group holding it (delete_group removes nodes first).
@pytest.fixture(scope="module")
def resident(request, tmp_path_factory):
    mac = normalize_mac(RESIDENT_MAC)
    request.getfixturevalue("claiming_ca")
    radio = request.getfixturevalue("sidewalk_radio")
    user = _init_user(email=RESIDENT_EMAIL)
    groups = Group(user)

    node_before = _reserved_node(user, mac)
    alias_before = _alias_sidewalk(node_before) if node_before else None
    live = bool(alias_before) and radio.device_exists(alias_before)
    if not live:
        print(f"[Sidewalk] the resident's record names no live wireless device; this run mints it (alias_sidewalk was {alias_before})")
    certificates_before = _active_certificates(node_before) if node_before else []
    # A run whose setup failed skipped teardown and left its group; a session policy covers at most five groups.
    _delete_empty_groups(groups)

    run = uuid.uuid4().hex[:6]
    sim = SidewalkDeviceSim.create(tmp_path_factory.mktemp("sidewalk-resident"), _resident_config(run), mac,
                                   radio=radio)
    group_id = groups.create_group(f"Sidewalk resident {run}")
    # Claim -> credentials -> associate (moving it out of last run's group) -> timezone -> config upload; the cloud timezone write follows once the MQTT session covers the group.
    record = provision_sidewalk(user, group_id, sim, timezone=RESIDENT_TIMEZONE)
    node_id = record["node_id"]
    # Found by the SMSN in the binary the claim returned, as the network finds it.
    wireless_device_id = sim.wireless_device_id
    # After the group exists, so the session policy covers its shadow name.
    assert user.mqtt_connect(), "resident MQTT connect failed"
    assert write_timezone(user, node_id, f"params-{group_id}", record["config"], RESIDENT_TIMEZONE, transport=CLOUD_TRANSPORT), \
        "the cloud timezone write failed"
    _wait_for(lambda: _reported(user, node_id, f"params-{group_id}").get("params", {}).get("Time", {}).get("TZ")
              == RESIDENT_TIMEZONE, "the timezone in the shadow")

    yield SimpleNamespace(
        user=user, groups=groups, radio=radio, sim=sim, mac=mac, node_id=node_id,
        wireless_device_id=wireless_device_id, group_id=group_id, shadow=f"params-{group_id}", run=run,
        alias_before=alias_before,
        minted=not live, certificate=record["certificate"], certificates_before=certificates_before,
    )

    # Never touches the node.
    try:
        user.mqtt_disconnect_and_wait()
    except Exception as e:  # noqa: BLE001
        print(f"Warning disconnecting the resident user: {e}")
    # Last run's group, emptied when the node moved on.
    _delete_empty_groups(groups, keep=group_id)


def _to_node(user, node_id, shadow, params, transport=CLOUD_TRANSPORT):
    return user.mqtt_publish_to_topic(node_id, f"{shadow}/params", params, transport=transport)


def _control(resident, shadow=None):
    """An owner write on the plugin topic that must land, a name beside a power, so its name in the shadow also proves
    the frame went to IoT Wireless (see _send_until_sent)."""
    shadow = shadow or resident.shadow
    name = f"Control {uuid.uuid4().hex[:6]}"
    _send_until_sent(lambda: _to_node(resident.user, resident.node_id, shadow, {"Light": {"Name": name, "Power": True}}),
                     lambda: _light(resident.user, resident.node_id, shadow).get("Name") == name, "the control write")


def _send_until(send, landed, what, timeout=ASYNC_TIMEOUT):
    """Calls send, and again every RESEND_INTERVAL, until landed() holds, as an app retries a message sent before the indexes caught up."""
    deadline = time.time() + timeout
    while time.time() < deadline:
        assert send(), f"sending {what} failed"
        resend_at = min(time.time() + RESEND_INTERVAL, deadline)
        while time.time() < resend_at:
            if landed():
                return
            time.sleep(POLL_INTERVAL)
    pytest.fail(f"timed out after {timeout}s waiting for {what}")


def _send_until_sent(send, shadow_half_landed, what):
    """IoT Wireless lists no queued to-node message for a device that never joined the network (observed live), so a
    write carrying both halves proves its radio half by its shadow half: the to-node function sends the frame first and
    writes the shadow only once IoT Wireless has accepted it."""
    _send_until(send, shadow_half_landed, f"{what}'s shadow half, written once IoT Wireless took its frame")


def _wait_until_ungrouped(groups, node_id):
    """GET /v1/groups lists the node in none of the caller's groups, and the indexes have had time to follow."""
    _wait_for(lambda: not _holding(groups, node_id), "GET /v1/groups to drop the node")
    time.sleep(INDEX_LAG)


def _assert_dropped(resident, name, shadow=None):
    """Nothing written in the last NEG_WINDOW applied: the name is still `name`. An owner write then lands, so a dead
    pipeline cannot pass."""
    shadow = shadow or resident.shadow
    time.sleep(NEG_WINDOW)
    assert _light(resident.user, resident.node_id, shadow).get("Name") == name
    _control(resident, shadow)


def test_resident_claim_reuses_its_device_and_issues_a_new_certificate(resident):
    """One claim: the record keeps naming the same device, the type shows in the record and the listing, and the thing holds only the new certificate."""
    if not resident.minted:
        # A mint names a new device, so the claim's binary naming the device recorded before the claim is the proof none happened.
        assert resident.wireless_device_id == resident.alias_before
    assert resident.sim.wireless_device_id == resident.wireless_device_id
    listed = _listed(resident.groups, resident.group_id, resident.node_id)
    assert listed.get("transports") == TRANSPORTS
    assert listed.get("cloud_transport") == CLOUD_TRANSPORT
    _assert_node_certificate(resident.certificate, resident.sim.ca_certificate, resident.node_id)
    assert resident.sim.certificate == resident.certificate
    assert not any(_same_cert(resident.certificate, c) for c in resident.certificates_before)
    _wait_for_only_certificate(resident.node_id, resident.certificate)


def _skip_without_assisted_claiming(user):
    """The availability probe test_assisted_claiming uses: an invalid MAC costs no reservation."""
    probe = user.claim_initiate("not-a-mac", skip_cors_check=True)
    if probe.status_code in (403, 404):
        pytest.skip("assisted claiming is not available on this deployment")
    assert probe.status_code == 400, probe.text


def test_resident_wifi_claim_initiate_returns_its_node_and_changes_nothing(resident):
    _skip_without_assisted_claiming(resident.user)
    # Same MAC and caller as the Sidewalk claim, so this finds the resident's reservation and reserves nothing new. Only
    # verify changes the type, and this never calls it.
    resp = resident.user.claim_initiate(resident.mac)
    assert resp.status_code == 200, resp.text
    assert resp.json()["node_id"] == resident.node_id
    assert _api_rows(resident.groups, resident.node_id) == [(resident.group_id, CLOUD_TRANSPORT)]


def test_resident_association_refuses_another_key(resident):
    """Association loads the thing's certificates as for a Wi-Fi node, so only the certified key verifies."""
    # Into the group already holding it, so an unexpected success changes nothing.
    user = resident.user
    request_id, challenge = user.initiate_node_assoc(resident.group_id)
    assert request_id, challenge
    signature = sign_challenge(ec.generate_private_key(ec.SECP256R1()), challenge)
    result = user.verify_node_assoc(resident.group_id, request_id, signature, resident.node_id)
    assert result == "ERROR_VERIFY_FAILED_401"
    assert _holding(resident.groups, resident.node_id) == [resident.group_id]


def test_resident_config_upload_marks_it_online_and_indexes_it(resident, admin_user):
    info = resident.sim.read_config()["info"]

    def device_tags():
        return (admin_user.admin_get_node_tags(resident.node_id) or {}).get("device", {})
    _wait_for(lambda: device_tags().get("fw_version") == info["fw_version"], "the config hook's index write")
    assert device_tags() == {"type": info["type"], "model": info["model"], "fw_version": info["fw_version"]}
    _wait_for(lambda: _reported(resident.user, resident.node_id, resident.shadow).get("online") is True,
              "the config hook's online flag", timeout=ONLINE_TIMEOUT)


def test_resident_app_writes_the_params_it_cannot_report(resident):
    """Per-node params credentials let the app write the reported params the device cannot report."""
    node_id, shadow = resident.node_id, resident.shadow
    creds = resident.user.get_node_service_credentials(node_id, ["params"], group_id=resident.group_id)
    writer = _init_user(email=RESIDENT_EMAIL, password=resident.user.password)
    assert writer.mqtt_connect(credentials=creds), "MQTT connect with params credentials failed"
    try:
        brightness = _other(_light(resident.user, node_id, shadow).get("Brightness"), 1)
        update = {"state": {"reported": {"params": {"Light": {"Brightness": brightness}}}}}
        published, _ = writer.mqtt_connection.publish(topic=f"$aws/things/{node_id}/shadow/name/{shadow}/update",
                                                      payload=json.dumps(update), qos=mqtt.QoS.AT_LEAST_ONCE)
        published.result(timeout=10)
        _wait_for(lambda: _light(resident.user, node_id, shadow).get("Brightness") == brightness, "the app's write in the shadow")
    finally:
        writer.mqtt_disconnect_and_wait()


# Before the move, which deletes the shadow holding the Time.TZ the fixture wrote.
def test_resident_time_series_param_is_recorded_at_its_send_time_in_its_timezone(resident):
    """A frame's time_series param lands as a point stamped with its send time and the shadow's timezone; its plain Brightness gets none."""
    # A quarter step, exact in half precision, and new each run.
    temperature = 20 + int(resident.run, 16) % 40 / 4
    brightness = _other(_light(resident.user, resident.node_id, resident.shadow).get("Brightness"), 2)
    sent_at = datetime.datetime.now(datetime.UTC)
    resident.sim.send({"Light": {"Brightness": brightness, "Temperature": temperature}}, sent_at=sent_at)
    at = _ms(sent_at)
    _wait_for(lambda: _points(resident, "Light.Temperature", "float", at), "the Temperature point")
    point = _points(resident, "Light.Temperature", "float", at)[0]
    assert (point["value"], point["tz"]) == (temperature, RESIDENT_TIMEZONE), point
    # The frame's points are one batch, so once Temperature's lands nothing more is coming.
    assert _points(resident, "Light.Brightness", "int", at) == []


# Before the move, which starts a new shadow.
def test_resident_location_follows_the_consent(resident):
    """A position AWS resolves lands on the Location service and is recorded at its own time; the device reporting the consent withheld deletes it, and a position resolved before that is dropped."""
    user, node_id, shadow = resident.user, resident.node_id, resident.shadow
    # New each run, and nobody's place: a point in the Atlantic.
    latitude = int(resident.run, 16) % 40 / 4 + 0.25
    here = {"Latitude": latitude, "Longitude": -30.5, "Altitude": 12.25}

    # The last run left the consent withheld, and the sim sends no location then.
    if resident.sim.read_params().get("Location", {}).get("Consent") is False:
        _send_until(lambda: resident.sim.send({"Location": {"Consent": True}}),
                    lambda: _location(user, node_id, shadow).get("Consent") is True, "the consent given")
    resolved_at = datetime.datetime.now(datetime.UTC)
    resident.sim.send_location(*here.values(), resolved_at=resolved_at)
    _wait_for(lambda: _has(_location(user, node_id, shadow), here), "the position in the shadow")
    at = _ms(resolved_at)
    _wait_for(lambda: _points(resident, "Location.Latitude", "float", at), "the Latitude point")
    assert _points(resident, "Location.Latitude", "float", at)[0]["value"] == latitude

    _send_until(lambda: resident.sim.send({"Location": {"Consent": False}}),
                lambda: _location(user, node_id, shadow) == {"Consent": False}, "the position deleted")
    # Past the sim, which sends no location now: one AWS resolved just before.
    resident.radio.publish_location(resident.wireless_device_id, *here.values())
    time.sleep(NEG_WINDOW)
    assert _location(user, node_id, shadow) == {"Consent": False}, "a position landed after the consent was withheld"


@pytest.fixture(scope="module")
def resident_mover(resident):
    """A second fixed user outside the pool, so no pool reset acts on a node it is left holding; the next run's
    association moves such a node home."""
    user = _init_user(email=RESIDENT_MOVER_EMAIL)
    groups = Group(user)
    _delete_empty_groups(groups)
    yield SimpleNamespace(user=user, groups=groups)
    _delete_empty_groups(groups)


def _move_home(resident, attempts=3):
    """Associates the resident back into its own group, retrying; returns the last failure, None once it is home."""
    failure = None
    for _ in range(attempts):
        try:
            failure = resident.user.do_user_node_assoc(resident.sim, resident.group_id)
        except Exception as e:  # noqa: BLE001 - retried, then reported
            failure = e
        if failure is None:
            return None
        time.sleep(POLL_INTERVAL)
    return failure


# A move across groups deletes the old group's shadow, and the move back writes no new one (node.MoveShadow), so the
# tests of what setup wrote come before it.
def test_resident_association_moves_a_node_from_another_users_group(resident, resident_mover):
    # As for a Wi-Fi node, a valid signature moves the node, and a move keeps the radio device.
    other = resident_mover.groups
    g2 = other.create_group(f"Sidewalk other {resident.run}")
    try:
        assert resident_mover.user.do_user_node_assoc(resident.sim, g2) is None
        assert resident.node_id in _node_ids(_group(other, g2))
    finally:
        back = _move_home(resident)
    assert back is None, f"the resident is still in {g2}; the next run's association moves it home: {back}"
    assert _holding(resident.groups, resident.node_id) == [resident.group_id]
    assert resident.radio.device_exists(resident.wireless_device_id)


def test_resident_from_node_reaches_the_shadow(resident):
    node_id, shadow = resident.node_id, resident.shadow
    light = _light(resident.user, node_id, shadow)
    # A bool, an int and a half float in one frame; both setpoints are exact in half precision.
    params = {"Power": True, "Brightness": _other(light.get("Brightness"), 1),
              "Setpoint": 23.5 if light.get("Setpoint") == 22.5 else 22.5}
    sent = []

    def send():
        sent_at = datetime.datetime.now(datetime.UTC)
        event = resident.sim.send({"Light": params}, sent_at=sent_at)
        sent.append({"sent_at": _ms(sent_at), "link": event["WirelessMetadata"]["Sidewalk"]["LinkType"]})
        return event
    _send_until(send, lambda: _has(_light(resident.user, node_id, shadow), params), "the from-node message in the shadow")
    # The frame's send time and link sit beside the params.
    assert _link(resident.user, node_id, shadow) in sent
    # A Sidewalk from-node message notifies nobody, so it carries no notify map. Each run's group is new, so no older message's is here.
    assert "notify" not in _reported(resident.user, node_id, shadow).get("params", {})


def test_resident_trigger_runs_an_automation_on_a_wifi_node_and_on_itself(resident, bare_device):
    """A Sidewalk trigger that flips publishes its result to the notify rule, and the automation acts on a Wi-Fi node and on the Sidewalk node. The save publishes nothing, the first flip after it runs the automation, and a repeat reading publishes nothing. The action writes params the trigger does not watch, so it cannot fire the trigger again."""
    user, node_id, group_id = resident.user, resident.node_id, resident.group_id
    target = bare_device()
    assert connect_device_with_retry(target), "target MQTT connect"
    assert user.do_user_node_assoc(target, group_id) is None, "associating the target"
    automation_id = None
    try:
        assert target.wait_for_group_info(), "the target's group info"
        target.set_node_config({"devices": [{"id": "Light", "type": "esp.device.lightbulb", "params": [
            {"id": "Brightness", "type": "esp.param.brightness", "data_type": "int", "properties": ["read", "write"]}]}]})
        assert target.subscribe(topic=f"rainmaker/nodes/{target.node_thing_name}/user/params-{group_id}/params")
        brightness = 10 + int(resident.run, 16) % 80
        name = f"Automation {resident.run}"
        created = user.create_automation(group_id, {
            "name": f"Sidewalk trigger {resident.run}",
            "conditions": {"and": [f"{node_id}~placeholder~power-on"]},
            # The Sidewalk target's Name reaches the shadow only once IoT Wireless takes the frame carrying its Brightness (see _send_until_sent), so the action sets both.
            "actions": {"targets": [{"node": target.node_thing_name, "path": "Light.Brightness", "value": brightness},
                                    {"node": node_id, "path": "Light", "value": {"Name": name, "Brightness": brightness}}]},
        })
        assert created, "creating the automation"
        automation_id = created["automation_id"]
        trigger = {"id": f"{node_id}~{automation_id}~power-on", "path": "Light.Power", "operator": "eq", "value": True}

        def power(on):
            resident.sim.send({"Light": {"Power": on}})
            _wait_for(lambda: _light(user, node_id, resident.shadow).get("Power") is on, f"Power {on} in the shadow")

        power(False)
        assert user.set_node_trigger(group_id, node_id, json.dumps({"triggers": [trigger]}))
        assert target.wait_for_params_message(timeout=NEG_WINDOW) is None, "the save ran the automation"
        resident.sim.send({"Light": {"Power": True}})
        message = target.wait_for_params_message(timeout=ASYNC_TIMEOUT)
        assert message is not None, "the first flip after the save did not run the automation on the Wi-Fi node"
        assert message.get("Light", {}).get("Brightness") == brightness, message
        _wait_for(lambda: _light(user, node_id, resident.shadow).get("Name") == name,
                  "the automation's action on the Sidewalk node to be handed to IoT Wireless")

        hue = 10 + int(resident.run, 16) % 300
        resident.sim.send({"Light": {"Power": True, "Hue": hue}})
        _wait_for(lambda: _light(user, node_id, resident.shadow).get("Hue") == hue, "the repeat reading in the shadow")
        assert target.wait_for_params_message(timeout=NEG_WINDOW) is None, "a repeat reading ran the automation again"
        power(False)
        resident.sim.send({"Light": {"Power": True}})
        assert target.wait_for_params_message(timeout=ASYNC_TIMEOUT) is not None, "the automation did not run after its condition cleared and held again"
    finally:
        if automation_id:
            user.delete_automation(group_id, automation_id)
        user.delete_node_trigger(group_id, node_id)
        resident.groups.remove_node_from_group(group_id, target.node_thing_name)


def test_resident_to_node_on_its_plugin_topic_reaches_the_radio(resident):
    # Effect carries a code, but a string with no valid_strs never travels (codec spec), so the cloud writes it.
    assert KeyTable(resident.sim.read_config()).lookup("Light", "Effect") is None
    name, effect = f"Porch {resident.run}", f"rainbow {resident.run}"
    # Name and Effect are what the cloud writes to the shadow once IoT Wireless takes Power and Setpoint in one frame.
    _send_until_sent(lambda: _to_node(resident.user, resident.node_id, resident.shadow,
                                      {"Light": {"Name": name, "Effect": effect, "Power": False, "Setpoint": 21.5}}),
                     lambda: _has(_light(resident.user, resident.node_id, resident.shadow), {"Name": name, "Effect": effect}),
                     "the to-node message")


@pytest.fixture
def resident_mcp(resident, mcp_client):  # noqa: F811
    """MCP as the resident user, signed in through the client test_mcp uses."""
    return mcp_client(resident.user)


def test_resident_to_node_sent_by_the_cloud_reaches_the_radio(resident, resident_mcp):
    # MCP's set_params publishes through core, the path automations, Alexa, Google Home and SmartThings share, so core
    # must pick Sidewalk's topic from the cloud transport on the node's row.
    name = f"Agent {resident.run}"
    _send_until_sent(lambda: resident_mcp.set_params(resident.group_id, resident.node_id,
                                                     {"Light": {"Name": name, "Power": False}}).json()["succeeded"] == 1,
                     lambda: _light(resident.user, resident.node_id, resident.shadow).get("Name") == name, "the agent's write")


@pytest.mark.parametrize("publisher", ["owner_on_the_plain_topic", "another_user_under_their_shadow"])
def test_resident_to_node_that_must_not_land_is_dropped(resident, test_user2, publisher):
    """A write on the plain rainmaker/nodes topic reaches no Sidewalk rule; one under another user's shadow name reaches
    the to-node function, which drops it. Neither changes the node."""
    name = _light(resident.user, resident.node_id, resident.shadow).get("Name")
    if publisher == "owner_on_the_plain_topic":
        user, shadow, transport = resident.user, resident.shadow, None
    else:
        g2 = Group(test_user2).create_group(f"Sidewalk other {resident.run}")
        # After the group exists, so their session policy grants its shadow name and the broker accepts the publish.
        assert test_user2.mqtt_connect(), "test_user2 MQTT connect failed"
        user, shadow, transport = test_user2, f"params-{g2}", CLOUD_TRANSPORT
    assert _to_node(user, resident.node_id, shadow, {"Light": {"Name": f"Dropped {resident.run}", "Power": True}},
                    transport=transport)
    _assert_dropped(resident, name)


@pytest.mark.parametrize("params", [
    pytest.param({"Power": True, "Hue": BIG_INT, "Saturation": BIG_INT, "Setpoint": 21.5}, id="more_than_one_message_holds"),
    pytest.param({"Power": True, "Setpoint": BIG_FLOAT}, id="a_float_past_half_precision"),
])
def test_resident_to_node_the_radio_cannot_carry_writes_nothing(resident, params):
    """The write is refused whole, so the name beside it, which the cloud writes to the shadow, does not land either."""
    name = _light(resident.user, resident.node_id, resident.shadow).get("Name")
    assert _to_node(resident.user, resident.node_id, resident.shadow,
                    {"Light": {"Name": f"Refused {resident.run}", **params}})
    _assert_dropped(resident, name)


def test_resident_to_node_follows_it_into_a_subgroup(resident):
    groups, node_id = resident.groups, resident.node_id
    subgroup = groups.create_subgroup(resident.group_id, f"Sidewalk sub {resident.run}")
    try:
        groups.add_node_to_subgroup(resident.group_id, subgroup, node_id)
        shadow = f"{resident.shadow}-{subgroup}"
        _control(resident, shadow)

        name = _light(resident.user, node_id, shadow).get("Name")
        assert _to_node(resident.user, node_id, resident.shadow,
                        {"Light": {"Name": f"Bare {resident.run}", "Power": True}})
        _assert_dropped(resident, name, shadow)
    finally:
        # Subgroup changes fire no lifecycle hook, and the node stays in its group.
        try:
            groups.delete_subgroup(resident.group_id, subgroup)
        except Exception as e:  # noqa: BLE001
            warnings.warn(f"subgroup {subgroup} not cleaned up: {e}", stacklevel=2)


def _group_control(resident, name, subgroup=None):
    """A group (or subgroup) control message, addressed by device type, as a group toggle in the app sends."""
    payload = {"esp.device.lightbulb": {"params": {"esp.param.name": name, "esp.param.power": True}}}
    return resident.user.mqtt_publish_to_group_control(resident.group_id, payload, subgroup_id=subgroup)


def test_resident_group_and_subgroup_control_reach_it(resident):
    """rmng-group-control hands the member the control message; the to-node function derives its own write from the
    config: the name lands in the shadow and the power goes over the radio."""
    name = f"Group {resident.run}"
    _send_until_sent(lambda: _group_control(resident, name),
                     lambda: _light(resident.user, resident.node_id, resident.shadow).get("Name") == name, "the group control")

    groups, node_id = resident.groups, resident.node_id
    subgroup = groups.create_subgroup(resident.group_id, f"Sidewalk control {resident.run}")
    try:
        groups.add_node_to_subgroup(resident.group_id, subgroup, node_id)
        name = f"Room {resident.run}"
        _send_until_sent(lambda: _group_control(resident, name, subgroup),
                         lambda: _light(resident.user, node_id, f"{resident.shadow}-{subgroup}").get("Name") == name,
                         "the subgroup control")
    finally:
        try:
            groups.delete_subgroup(resident.group_id, subgroup)
        except Exception as e:  # noqa: BLE001
            warnings.warn(f"subgroup {subgroup} not cleaned up: {e}", stacklevel=2)


def test_resident_removed_and_added_back_keeps_its_device(resident):
    """A removal keeps the device, alias_sidewalk and the certificate, as for a Wi-Fi node, and deletes its timeseries
    points; its from-node messages are dropped until it is in a group again, and association adds it back with no mint."""
    groups, node_id, radio = resident.groups, resident.node_id, resident.radio
    dropped = _other(_light(resident.user, node_id, resident.shadow).get("Brightness"), 3)
    recorded_at = datetime.datetime.now(datetime.UTC)
    resident.sim.send({"Light": {"Temperature": 21.5}}, sent_at=recorded_at)
    at = _ms(recorded_at)
    _wait_for(lambda: _points(resident, "Light.Temperature", "float", at), "the Temperature point before the removal")
    groups.remove_node_from_group(resident.group_id, node_id)
    try:
        _wait_until_ungrouped(groups, node_id)
        resident.sim.send({"Light": {"Brightness": dropped}})
        time.sleep(NEG_WINDOW)
        assert _light(resident.user, node_id, resident.shadow).get("Brightness") != dropped, "an ungrouped node's from-node message landed"
        assert radio.device_exists(resident.wireless_device_id), "a removal deleted the device"
    finally:
        assert _move_home(resident) is None, "the resident could not be added back to its group"
    # The purge runs after the removal, so the points may still be there when the node is back.
    _wait_for(lambda: _points(resident, "Light.Temperature", "float", at) == [], "the removal to delete the Temperature point")
    brightness = _other(_light(resident.user, node_id, resident.shadow).get("Brightness"), 7)
    _send_until(lambda: resident.sim.send({"Light": {"Brightness": brightness}}),
                lambda: _light(resident.user, node_id, resident.shadow).get("Brightness") == brightness,
                "the from-node message after the node is added back")


# Last: it turns the resident into a Wi-Fi node and back.
def test_resident_wifi_claim_and_back_reuses_its_device(resident):
    """Wi-Fi -> Sidewalk for the resident's MAC and caller: the node id, the reservation and the group stay; the
    transport, the group row and the thing's one active certificate follow the claim, and the claim back reuses the
    device alias_sidewalk still names: no mint."""
    user, mac, node_id, groups = resident.user, resident.mac, resident.node_id, resident.groups
    _skip_without_assisted_claiming(user)
    name = _light(resident.user, node_id, resident.shadow).get("Name")

    init = user.claim_initiate(mac)
    assert init.status_code == 200, init.text
    csr_pem, key_pem = user.generate_claim_csr()
    resp = user.claim_verify(mac, csr_pem)
    assert resp.status_code == 201, resp.text
    wifi = resp.json()
    assert wifi["node_id"] == node_id
    # The claim moves the row onto MQTT, so the app can no longer write the config of a node that now publishes its own.
    _wait_for(lambda: _api_rows(groups, node_id) == [(resident.group_id, WIFI_TRANSPORT)], "GET /v1/groups to list a Wi-Fi node")
    _wait_for_only_certificate(node_id, wifi["certificate"])
    assert x509.load_pem_x509_certificate(wifi["certificate"].encode()).subject.get_attributes_for_oid(TRANSPORT_OID) == []
    assert resident.radio.device_exists(resident.wireless_device_id)
    # The plugin topic still reaches the to-node function, which must drop a write for a node now on Wi-Fi.
    time.sleep(INDEX_LAG)
    assert _to_node(user, node_id, resident.shadow, {"Light": {"Name": f"Wi-Fi {resident.run}", "Power": True}})
    time.sleep(NEG_WINDOW)
    assert _light(user, node_id, resident.shadow).get("Name") == name, "the to-node function wrote to a node now on Wi-Fi"
    wifi_device = Device(node_id, key_pem, wifi["certificate"], CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    assert user.do_user_node_assoc(wifi_device, resident.group_id) is None
    _wait_for(lambda: _api_rows(groups, node_id) == [(resident.group_id, WIFI_TRANSPORT)], "the row as a plain node")
    # A Wi-Fi node reports its own params, so the app gets no credentials to write them.
    refused = user.make_api_request("POST", f"/v1/groups/{resident.group_id}/nodes/{node_id}/assumed-roles",
                                    data=json.dumps({"services": ["params"]}))
    assert refused.status_code == 403, refused.text

    back = provision_sidewalk(user, resident.group_id, resident.sim, timezone=RESIDENT_TIMEZONE)
    assert (back["node_id"], resident.sim.wireless_device_id) == (node_id, resident.wireless_device_id)
    _wait_for_only_certificate(node_id, back["certificate"])
    _wait_for(lambda: _api_rows(groups, node_id) == [(resident.group_id, CLOUD_TRANSPORT)], "the row as Sidewalk again")
    _wait_for(lambda: _listed(groups, resident.group_id, node_id).get("transports") == TRANSPORTS,
              "GET /v1/groups to list a Sidewalk node")
    # Positive control for the dropped Wi-Fi write: the same topic reaches the radio once the node is back on Sidewalk.
    _control(resident)


# ---------------------------------------------------------------- mint (opt-in: one real device per test)


def _delete_minted(radio, user, mac):
    """Delete the device the node of {mac, user} names and deactivate the node's certificates; nothing else does."""
    node_id = _reserved_node(user, mac)
    if not node_id:
        return
    wireless_device_id = _alias_sidewalk(node_id)
    if wireless_device_id:
        radio.delete_device(wireless_device_id)
    _deactivate_certificates(node_id)


@pytest.mark.sidewalk_mint
@pytest.mark.flaky(reruns=0)
def test_sidewalk_device_end_to_end(test_user1, sidewalk_radio, claiming_ca, tmp_path):
    """Claim with positioning on -> association -> config -> from-node message -> to-node message -> a move and a removal keep the device -> added back
    through a claim that reuses it: the node is minted once."""
    user = test_user1
    groups = Group(user)
    run = uuid.uuid4().hex[:6]
    group_ids = [groups.create_group(f"Sidewalk E2E {run}")]
    group_id = group_ids[0]
    shadow = f"params-{group_id}"
    device = SidewalkDeviceSim.create(tmp_path / "device", SidewalkDeviceSim.default_config(), random_mac(), radio=sidewalk_radio)
    mac = device.read_mac()
    try:
        resp = user.sidewalk_claim_request(mac)
        assert resp.status_code not in (429, 503), f"Sidewalk not configured here, or IoT Wireless throttled: {resp.text}"
        assert resp.status_code == 200, resp.text
        minted = resp.json()
        # Only what the app writes to the device; the device is found by the SMSN in the binary, as the network finds it.
        assert set(minted) == {"node_id", "mfg_binary_b64", "certificate", "ca_certificate"}
        node_id = minted["node_id"]
        smsn = parse_mfg_store(base64.b64decode(minted["mfg_binary_b64"]))[MFG_TAG_SMSN]
        wireless_device_id = sidewalk_radio.wireless_device_id(smsn)
        _assert_node_certificate(minted["certificate"], minted["ca_certificate"], node_id)
        frames_to, positions_to = sidewalk_radio.positioning(wireless_device_id)
        # Positions go to their own destination, apart from the frames.
        assert positions_to == sidewalk_radio.location_destination_name, "minted without positioning"
        assert positions_to != frames_to
        # As for a device minted before positioning: the repeat claim below turns it back on.
        sidewalk_radio.turn_off_positioning(wireless_device_id)

        # A repeat claim is idempotent per {MAC, caller}: provisioning reuses the device and issues a new certificate.
        record = provision_sidewalk(user, group_id, device)
        assert record["node_id"] == node_id
        assert device.wireless_device_id == wireless_device_id
        assert not _same_cert(record["certificate"], minted["certificate"])
        # The sim refuses a certificate for any key but its own.
        assert device.certificate == record["certificate"]
        _assert_node_certificate(record["certificate"], device.ca_certificate, node_id)
        assert sidewalk_radio.positioning(wireless_device_id)[1] == sidewalk_radio.location_destination_name, "a reused device kept positioning off"
        _wait_for_only_certificate(node_id, record["certificate"])
        _wait_for(lambda: _api_rows(groups, node_id) == [(group_id, CLOUD_TRANSPORT)], "the node's group row")
        assert _listed(groups, group_id, node_id).get("transports") == TRANSPORTS

        assert user.mqtt_connect(), "user MQTT connect failed"

        _wait_for(lambda: _reported(user, node_id, shadow).get("online") is True, "the config hook's online flag",
                  timeout=ONLINE_TIMEOUT)

        links = []

        def send():
            event = device.send({"Light": {"Power": True, "Brightness": 60}})
            links.append(event["WirelessMetadata"]["Sidewalk"]["LinkType"])
            return event
        _send_until(send, lambda: _has(_light(user, node_id, shadow), {"Power": True, "Brightness": 60}),
                    "the from-node message in the shadow")
        assert _link(user, node_id, shadow)["link"] in links

        _send_until_sent(lambda: _to_node(user, node_id, shadow, {"Light": {"Name": "Porch", "Power": False}}),
                         lambda: _light(user, node_id, shadow).get("Name") == "Porch", "the to-node message")

        group_ids.append(groups.create_group(f"Sidewalk E2E {run} moved"))
        failure = user.do_user_node_assoc(device, group_ids[1])
        assert failure is None, failure
        _wait_for(lambda: _api_rows(groups, node_id) == [(group_ids[1], CLOUD_TRANSPORT)], "the moved row")
        assert sidewalk_radio.device_exists(wireless_device_id), "a move deleted the device"
        _reconnect(user)

        # A removal keeps the device, alias_sidewalk and the certificate, as for a Wi-Fi node; the device's from-node messages are
        # dropped until it is in a group again.
        moved_shadow = f"params-{group_ids[1]}"
        groups.remove_node_from_group(group_ids[1], node_id)
        _wait_until_ungrouped(groups, node_id)
        device.send({"Light": {"Brightness": 30}})
        time.sleep(NEG_WINDOW)
        assert _light(user, node_id, moved_shadow).get("Brightness") != 30, "an ungrouped node's from-node message landed"
        assert sidewalk_radio.device_exists(wireless_device_id), "a removal deleted the device"
        assert any(_same_cert(record["certificate"], c) for c in _active_certificates(node_id))

        # Added back: the claim reuses the device.
        group_ids.append(groups.create_group(f"Sidewalk E2E {run} back"))
        back = provision_sidewalk(user, group_ids[2], device)
        assert (back["node_id"], device.wireless_device_id) == (node_id, wireless_device_id)
        _wait_for(lambda: _api_rows(groups, node_id) == [(group_ids[2], CLOUD_TRANSPORT)], "the row back in a group")
        _reconnect(user)
        back_shadow = f"params-{group_ids[2]}"
        _send_until(lambda: device.send({"Light": {"Power": False, "Brightness": 40}}),
                    lambda: _has(_light(user, node_id, back_shadow), {"Power": False, "Brightness": 40}),
                    "the from-node message after the node is added back")
    finally:
        try:
            user.mqtt_disconnect_and_wait()
        except Exception as e:  # noqa: BLE001
            print(f"Warning disconnecting the user: {e}")
        try:
            _delete_minted(sidewalk_radio, user, mac)
        finally:
            for g in group_ids:
                try:
                    groups.delete_group(g, warn_error=True)
                except Exception as e:  # noqa: BLE001
                    warnings.warn(f"group {g} not cleaned up: {e}", stacklevel=2)
