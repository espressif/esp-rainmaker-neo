# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""
Common utility functions for testing.
"""

import calendar
import json
import time

import boto3

TZ_PARAM_TYPE = "esp.param.tz"


def service_param(config, param_type):
    """Where a config keeps the first service param of param_type: (service id, param id), or None when it has none."""
    return next(((svc["id"], param["id"]) for svc in config.get("services", [])
                 for param in svc.get("params", []) if param.get("type") == param_type), None)


def timezone_param(config):
    """Where a config keeps the timezone: (service id, param id) of its esp.param.tz, or None when it has none."""
    return service_param(config, TZ_PARAM_TYPE)


def write_timezone(user, node_id, shadow_name, config, timezone, transport=None):
    """Writes timezone to the node's params as any user write of the param; False with no timezone param or a failed publish."""
    found = timezone_param(config)
    if not found:
        return False
    service, param = found
    return user.mqtt_publish_to_topic(node_id, f"{shadow_name}/params", {service: {param: timezone}}, transport=transport)


def shadow_to_unstructured(shadow):
    """
    Restructures shadow state by moving params content one level up.
    Assumes shadow structure defined in shadow_node.go.
    """
    if isinstance(shadow, dict) and "state" in shadow:
        state = shadow["state"]
        if "reported" in state and state["reported"] and "params" in state["reported"]:
            # Move params content one level up while preserving other fields
            params = state["reported"].pop("params")
            state["reported"].update(params)
        if "desired" in state and state["desired"] and "params" in state["desired"]:
            # Do the same for desired state
            params = state["desired"].pop("params")
            state["desired"].update(params)
    return shadow


def describe_thing_attributes(thing_name: str, region: str) -> dict:
    """Return the attribute dict of an IoT Thing via boto3."""
    iot = boto3.client('iot', region_name=region)
    return iot.describe_thing(thingName=thing_name).get('attributes', {})


def wait_until(predicate, description, retries=10, interval=2):
    """Poll *predicate* up to *retries* times, sleeping *interval* seconds between attempts.
    Asserts with *description* if *predicate* never returns True.
    """
    for _ in range(retries):
        if predicate():
            return
        time.sleep(interval)
    raise AssertionError(f"Timed out waiting for: {description}")


def seed_node_data(user, group_id, device):
    """Seed schedule, trigger, user tag, timeseries, and two automations (trigger-ref and action-ref) for a node in a group.

    The device must be connected, and must have connected after its association: see _seed_node_timeseries.

    Both a condition trigger node and an action target node MUST be members of
    the automation's group: creation rejects either outside the group (the
    cross-tenant device-control guard). Both seeded automations therefore
    reference `node_id` only. On removal of `node_id` both are cleaned up:
    - trigger-ref: `node_id` is in its trigger conditions -> whole automation deleted.
    - action-ref: `node_id` is its sole action target (and it carries no
      conditions, so it does not also match via the trigger path) -> deleted
      once its last target is pruned.
    The "prune-but-keep" path (node removed from an automation that has another
    remaining member target) needs a second member node and is covered by the
    Go unit test in automation_test.go.

    Returns (trigger_auto_id, action_auto_id).
    """
    node_id = device.node_thing_name
    schedule_data = {"schedules": [{"id": "s1", "name": "Morning", "enabled": True}]}
    assert user.set_node_schedule(group_id, "", node_id, schedule_data), "Failed to set schedule"

    trigger_data = json.dumps({"triggers": [{"id": "t1", "name": "TempHigh"}]})
    assert user.set_node_trigger(group_id, node_id, trigger_data), "Failed to set trigger"

    assert user.put_node_tags(group_id, node_id, {"env": "test"}) is not None, "Failed to set user tag"

    # node_id appears in the trigger conditions -> whole automation deleted on removal.
    trigger_auto = user.create_automation(group_id, {
        "name": "Trigger auto",
        "conditions": {"and": [f"{node_id}~placeholder~0"]},
        "actions": {"targets": [{"node": node_id, "path": "L.P", "value": True}]},
    })
    assert trigger_auto is not None, "Failed to create trigger automation"

    # node_id is the sole action target and appears in no trigger conditions
    # -> deleted on removal via the action-ref (pruned-to-empty) path. Conditions
    # are omitted: any trigger node would itself have to be a group member, and
    # referencing node_id there would instead exercise the trigger-ref path above.
    action_auto = user.create_automation(group_id, {
        "name": "Action auto",
        "actions": {"targets": [
            {"node": node_id, "path": "Fan.Speed", "value": 2},
        ]},
    })
    assert action_auto is not None, "Failed to create action automation"

    _seed_node_timeseries(user, group_id, device)

    return trigger_auto["automation_id"], action_auto["automation_id"]


def assert_node_data_deleted(user, group_id, node_id, trigger_auto_id, action_auto_id):
    """Assert that seeded node data (schedule, trigger, automations) was cleaned up asynchronously.

    Expects:
      - Schedule deleted
      - Trigger deleted
      - Automation with node in trigger: deleted
      - Automation with node as sole action target: deleted
    """
    wait_until(
        lambda: user.get_node_schedule(group_id, "", node_id) is None,
        "Schedule should be deleted",
    )

    wait_until(
        lambda: user.get_node_trigger(group_id, node_id) is None,
        "Trigger should be deleted",
    )

    wait_until(
        lambda: all(
            a.get("id") != trigger_auto_id
            for a in (user.get_automations(group_id) or [])
        ),
        f"Automation '{trigger_auto_id}' (trigger ref) should be deleted",
    )

    wait_until(
        lambda: all(
            a.get("id") != action_auto_id
            for a in (user.get_automations(group_id) or [])
        ),
        f"Automation '{action_auto_id}' (sole action target) should be deleted",
    )


def assert_user_tags_cleared(device):
    """Assert the iparams shadow survived leaving the group but lost its user tags.

    Read from the shadow rather than the tags API: through the group the node left, that read is denied.
    """
    def cleared():
        iparams = device.get_shadow("iparams")
        assert iparams is not None, "iparams shadow should still exist"
        return not iparams.get("state", {}).get("reported", {}).get("data", {}).get("user", {}).get("t")

    wait_until(cleared, f"iparams user tags of node {device.node_thing_name} to be cleared")


TIMESERIES_PARAM = "resetparam"
TIMESERIES_DEVICE = "sensor"
TIMESERIES_KEY = f"{TIMESERIES_DEVICE}.{TIMESERIES_PARAM}"
TIMESERIES_DT = "float"
# Backdated midday samples, oldest first: each later sample archives the previous day's window, so the open current row and archived rows both exist.
TIMESERIES_DAYS = ["2024-05-10", "2024-05-11", "2024-05-12"]
TIMESERIES_WINDOWS = ("hourly", "daily", "weekly", "monthly")


def _seed_node_timeseries(user, group_id, device):
    """Give the node a time_series param with samples on three backdated days, then wait until the API serves its raw points, open window and archived windows.

    The device must have connected after its association: IoT policy variables, including the group in the ts topic, resolve at connect time. Aggregation can take up to 180s.
    """
    node_id = device.node_thing_name
    # The purge finds parameters through the node config, so without the time_series property it deletes nothing.
    assert device.set_node_config({
        "node_id": node_id,
        "info": {"fw_version": "1.0", "type": "test.reset"},
        "devices": [{
            "id": TIMESERIES_DEVICE,
            "type": "esp.device.sensor",
            "params": [{
                # NodeCfgDeviceParam.ID is json "id"; "name" leaves it empty and the purge then targets an empty partition key.
                "id": TIMESERIES_PARAM,
                "type": "esp.param.temperature",
                "data_type": TIMESERIES_DT,
                "properties": ["read", "time_series"],
            }],
        }],
    }), "Failed to set a node config declaring a time_series param"

    for date_str in TIMESERIES_DAYS:
        y, m, d = (int(p) for p in date_str.split("-"))
        assert device.publish_timeseries_data(
            k=TIMESERIES_KEY, data_type=TIMESERIES_DT, value=1.0,
            timestamp=calendar.timegm((y, m, d, 12, 0, 0, 0, 0, 0)), timezone="UTC",
        ), f"Failed to publish the {date_str} timeseries sample"
        time.sleep(1)

    def seeded():
        ts = read_node_timeseries(user, group_id, node_id)
        return ts is not None and bool(ts["raw"]) and ts["current"] and bool(ts["archived"]["daily"])

    wait_until(seeded, f"timeseries for node {node_id} to reach the raw and processed tables", retries=18, interval=10)


def read_node_timeseries(user, group_id, node_id):
    """Read the seeded param through the API: {"raw": [...], "current": bool, "archived": {window: [...]}}.

    Returns None when any read fails, which is what a user without access to the node gets.
    """
    args = (group_id, node_id, TIMESERIES_KEY, TIMESERIES_DT)
    raw = user.get_node_timeseries_raw(*args, start_time=0)
    current = user.get_node_timeseries_current_aggregates(*args, window="daily")
    archived = {
        window: user.get_node_timeseries_historical_aggregates_range(
            *args, window=window, start_date=TIMESERIES_DAYS[0], end_date=TIMESERIES_DAYS[-1])
        for window in TIMESERIES_WINDOWS
    }
    if raw is None or current is None or None in archived.values():
        return None
    return {
        "raw": raw["data"],
        # An absent current row comes back as {"message": ...} with no aggregate fields.
        "current": "count" in current["aggregates"][0],
        "archived": {window: resp["aggregates"] for window, resp in archived.items()},
    }


def assert_node_timeseries_deleted(user, group_id, node_id):
    """Assert the node reset purged the seeded param from both timeseries tables, read through the API.

    `user` must be able to read the node through `group_id` now, as its new owner or after re-associating it: through the group it left every read is denied, which would pass with no purge at all.
    """
    def purged():
        ts = read_node_timeseries(user, group_id, node_id)
        return ts is not None and not ts["raw"] and not ts["current"] and not any(ts["archived"].values())

    wait_until(purged, f"node reset to purge node {node_id}'s raw points and aggregates")
