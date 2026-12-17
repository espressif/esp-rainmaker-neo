# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Integration tests for nodes and groups created before the node identity fields were renamed.

A node registered, claimed or associated by an earlier release carries the old attribute names:
node_type and reg_capabilities on its record, capabilities and capability_data on its group row.
These tests write items in that shape straight into DynamoDB, then check that:
  - GET /v1/groups lists them under the new names (cloud_transport, transports, roles, transport_details);
  - placing the node again rewrites its row under the new names and drops the old ones;
  - a bridge whose row has no roles still cascades its disconnect from the record's node_type;
  - a bridge leaving its group, or re-claimed without the bridge role, still removes children whose rows have no roles;
  - claiming the node again rewrites its record under the new names and drops the old ones.

See docs/en/specs/node_reg.md (3.9 Node identity) and docs/en/specs/node_assoc.md (Group-node row).
"""

import json
import time
import uuid

import boto3
import pytest

from py_sdk.test_device import Device
from py_sdk.test_group import Group
from src.rmneo.stacks.base_res_constants import TABLE_NAMES
from test.itest.conftest import (
    CA_CERT,
    DEBUG,
    IOT_ENDPOINT,
    REGION,
    _new_test_device,
    assert_node_listed,
    bridge_associate_and_ready,
    cleanup_bridge_children,
    connect_device_with_retry,
    iot_data_client,
    publish_add_child,
    wait_for_reported_online,
)

# A 16-hex node id is a pure Matter node's: its Matter node id is the node id itself.
PURE_MATTER_NODE_ID = "0123456789ABCDEF"

NEW_ROW_NAMES = ("cloud_transport", "transports", "transport_details")
OLD_ROW_NAMES = ("capabilities", "capability_data")
# What else a row written before the rename never had.
LATER_ROW_NAMES = ("roles",)


def _table(name):
    return boto3.resource("dynamodb", region_name=REGION).Table(TABLE_NAMES[name])


def _row(group_id, node_id):
    return _table("GROUP_DEVICE_MAPPING").get_item(Key={"group_id": group_id, "node_id": node_id}, ConsistentRead=True).get("Item", {})


def _write_legacy_row(group_id, node_id, capabilities, capability_data=None):
    """Turn the node's group row into what an earlier release wrote: new names removed, old names set."""
    names = {"#c": "capabilities"}
    values = {":c": capabilities}
    update = "SET #c = :c"
    if capability_data is not None:
        names["#d"] = "capability_data"
        values[":d"] = capability_data
        update += ", #d = :d"
    removed = NEW_ROW_NAMES + LATER_ROW_NAMES
    for i, attr in enumerate(removed):
        names[f"#n{i}"] = attr
    update += " REMOVE " + ", ".join(f"#n{i}" for i in range(len(removed)))
    _table("GROUP_DEVICE_MAPPING").update_item(
        Key={"group_id": group_id, "node_id": node_id},
        UpdateExpression=update, ExpressionAttributeNames=names, ExpressionAttributeValues=values)


def _write_legacy_record(node_id, node_type, reg_capabilities):
    """Turn the node's record into what an earlier release wrote: node_type and reg_capabilities, no cloud_transport, roles or services."""
    _table("NODE_DETAILS").update_item(
        Key={"node_id": node_id},
        UpdateExpression="SET node_type = :t, reg_capabilities = :r REMOVE cloud_transport, #roles, services",
        ExpressionAttributeNames={"#roles": "roles"},
        ExpressionAttributeValues={":t": node_type, ":r": reg_capabilities})


def _wait_until(condition, timeout_s=30):
    deadline = time.time() + timeout_s
    while time.time() < deadline:
        if condition():
            return True
        time.sleep(0.5)
    return bool(condition())


def _listed(group_api, group_id, node_id):
    group = next(g for g in group_api.list_groups()["groups"] if g["group_id"] == group_id)
    return group.get("node_details", {}).get(node_id, {})


@pytest.fixture
def legacy_node_in_group(test_user1):
    """A plain node associated with a fresh group: (device, group_id, group_api). The test rewrites its items into the old shape."""
    group_api = Group(test_user1)
    group_id = group_api.create_group("Backward Compatibility Group")
    device = _new_test_device("test-compat")
    try:
        assert connect_device_with_retry(device), f"Failed to connect device {device.node_thing_name}"
        assert test_user1.do_user_node_assoc(device, group_id) is None, f"Association failed for {device.node_thing_name}"
        yield device, group_id, group_api
    finally:
        group_api.delete_group(group_id, warn_error=True)
        try:
            device.disconnect()
            device.destroy_test_node()
        except Exception:
            pass


def test_legacy_node_is_listed_under_the_new_names_and_the_old_ones(test_user1, legacy_node_in_group):
    device, group_id, group_api = legacy_node_in_group
    node_id = device.node_thing_name
    _write_legacy_record(node_id, "bridge", ["s3", "controller"])
    _write_legacy_row(group_id, node_id, ["rmng", "bridge"])

    assert_node_listed(group_api, group_id, node_id, "mqtt", ["mqtt"], roles=["bridge", "controller"])
    listed = _listed(group_api, group_id, node_id)
    # An app of the previous release reads capabilities, with mqtt named rmng.
    assert listed.get("capabilities") == ["rmng"], listed
    # The first listing copied the roles onto the row, so the next ones read no record.
    assert sorted(_row(group_id, node_id).get("roles", [])) == ["bridge", "controller"]


def test_legacy_pure_matter_row_is_listed_under_the_new_names(test_user1, legacy_node_in_group):
    _device, group_id, group_api = legacy_node_in_group
    _table("GROUP_DEVICE_MAPPING").put_item(Item={"group_id": group_id, "node_id": PURE_MATTER_NODE_ID, "capabilities": ["matter"]})

    assert_node_listed(group_api, group_id, PURE_MATTER_NODE_ID, "matter_bridge", ["matter_bridge", "matter"])
    assert _listed(group_api, group_id, PURE_MATTER_NODE_ID).get("capabilities") == ["matter"]


def test_legacy_row_with_rmng_and_matter_is_on_mqtt_and_the_fabric(test_user1, legacy_node_in_group):
    device, group_id, group_api = legacy_node_in_group
    _write_legacy_row(group_id, device.node_thing_name, ["rmng", "matter"])

    assert_node_listed(group_api, group_id, device.node_thing_name, "mqtt", ["mqtt", "matter"])
    assert _listed(group_api, group_id, device.node_thing_name).get("capabilities") == ["rmng", "matter"]


def test_placing_a_legacy_node_again_rewrites_its_row(test_user1, legacy_node_in_group):
    device, group_id, group_api = legacy_node_in_group
    node_id = device.node_thing_name
    _write_legacy_row(group_id, node_id, ["rmng"], {"custom": {"endpoint_id": "e1"}})

    assert test_user1.do_user_node_assoc(device, group_id) is None, "re-association into the same group failed"

    row = _row(group_id, node_id)
    assert row.get("cloud_transport") == "mqtt", f"row not rewritten: {row}"
    assert row.get("transports") == ["mqtt"], f"row not rewritten: {row}"
    assert row.get("transport_details") == {"custom": {"endpoint_id": "e1"}}, f"capability_data not kept as transport_details: {row}"
    assert not set(row) & set(OLD_ROW_NAMES), f"old names left on the row: {row}"
    assert_node_listed(group_api, group_id, node_id, "mqtt", ["mqtt"])


def test_legacy_bridge_row_without_roles_still_cascades(bridge_in_group, seed_child):
    """A bridge row written before roles were copied sends the disconnect to the record, which names the bridge only under node_type."""
    bridge = bridge_in_group["bridge"]
    node_id = bridge.node_thing_name
    group_id = bridge_in_group["group_id"]
    shadows = ("iparams", f"params-{group_id}")
    child = seed_child("legacy1", "0xLEGACY001")
    assert child is not None, "failed to seed the child"
    for shadow in shadows:
        iot_data_client().update_thing_shadow(thingName=child, shadowName=shadow,
                                              payload=json.dumps({"state": {"reported": {"online": True}}}))

    try:
        _write_legacy_record(node_id, "bridge", [])
        _table("GROUP_DEVICE_MAPPING").update_item(
            Key={"group_id": group_id, "node_id": node_id},
            UpdateExpression="REMOVE #roles", ExpressionAttributeNames={"#roles": "roles"})
        bridge.disconnect()

        for shadow in shadows:
            assert wait_for_reported_online(child, shadow, expected=False) is False, f"{child} still online in {shadow}"
    finally:
        # The pooled bridge is reused by later tests, so its record goes back to the new names.
        _table("NODE_DETAILS").update_item(
            Key={"node_id": node_id},
            UpdateExpression="SET cloud_transport = :t, #roles = :r REMOVE node_type, reg_capabilities",
            ExpressionAttributeNames={"#roles": "roles"},
            ExpressionAttributeValues={":t": "mqtt", ":r": ["bridge"]})


def test_legacy_child_row_is_removed_when_its_bridge_leaves_the_group(bridge_in_group, seed_child):
    """The bridge's node-left-group hook reads a roleless child row's roles from the child's record; a failed read is only logged and the Thing is deleted anyway, so the surviving row is what shows it."""
    group_id = bridge_in_group["group_id"]
    child = seed_child("legacyleft1", "0xLEGLEFT001")
    assert child is not None, "failed to seed the child"
    _write_legacy_row(group_id, child, ["rmng"])

    bridge_in_group["group_api"].remove_node_from_group(group_id, bridge_in_group["bridge"].node_thing_name)

    assert _wait_until(lambda: not _row(group_id, child)), f"{child}'s group row survived its bridge leaving the group"


def test_legacy_child_row_is_removed_when_its_bridge_is_demoted(_bridge_stack_deployed, test_user1):
    """The bridge's node-roles-changed hook, fired by a re-claim without the bridge role, removes a child whose row has no roles as the node-left-group hook does."""
    if test_user1.claim_initiate("not-a-mac", skip_cors_check=True).status_code in (403, 404):
        pytest.skip("assisted claiming is not available on this deployment")
    mac = "AA" + uuid.uuid4().hex[:10].upper()
    claim = test_user1.claim(mac, roles=["bridge"])
    node_id = claim["node_id"]
    child = f"{node_id}--demoted1"
    bridge = Device(node_id, claim["private_key"], claim["certificate"], CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    group_api = Group(test_user1)
    group_id = None
    try:
        group_id = bridge_associate_and_ready(bridge, test_user1, group_api)
        publish_add_child(bridge, "demoted1", "0xDEMOTED001")
        assert _wait_until(lambda: _row(group_id, child)), "addChild did not place the child in the bridge's group"
        _write_legacy_row(group_id, child, ["rmng"])
        bridge.disconnect()

        claim = test_user1.claim(mac)
        bridge = Device(node_id, claim["private_key"], claim["certificate"], CA_CERT, IOT_ENDPOINT, REGION, DEBUG)

        assert _wait_until(lambda: not _row(group_id, child)), f"{child}'s group row survived its bridge's demotion"
    finally:
        cleanup_bridge_children(node_id)
        if group_id:
            group_api.delete_group(group_id, warn_error=True)
        bridge.destroy_test_node()


def test_reregistering_a_legacy_record_rewrites_it(_bridge_stack_deployed, test_user1):
    """A claim of a node already registered is the one path that registers it again, as POST /v1/admin/nodes answers 409, so a re-claim rewrites a legacy record under the new names."""
    if test_user1.claim_initiate("not-a-mac", skip_cors_check=True).status_code in (403, 404):
        pytest.skip("assisted claiming is not available on this deployment")
    mac = "AA" + uuid.uuid4().hex[:10].upper()
    claim = test_user1.claim(mac, services=["s3"], roles=["bridge"])
    node_id = claim["node_id"]
    device = Device(node_id, claim["private_key"], claim["certificate"], CA_CERT, IOT_ENDPOINT, REGION, DEBUG)
    try:
        _write_legacy_record(node_id, "bridge", ["s3"])
        claim = test_user1.claim(mac, services=["s3"], roles=["bridge"])
        device = Device(node_id, claim["private_key"], claim["certificate"], CA_CERT, IOT_ENDPOINT, REGION, DEBUG)

        record = _table("NODE_DETAILS").get_item(Key={"node_id": node_id}, ConsistentRead=True)["Item"]
        identity = {name: record.get(name) for name in ("cloud_transport", "roles", "services", "node_type", "reg_capabilities")}
        assert identity == {"cloud_transport": "mqtt", "roles": ["bridge"], "services": ["s3"],
                            "node_type": None, "reg_capabilities": None}
    finally:
        device.destroy_test_node()
