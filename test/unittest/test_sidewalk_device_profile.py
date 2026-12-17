# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Unit tests for the Sidewalk device-profile custom resource handler. Run with `pytest test/unittest/`; no AWS needed."""
import os
import sys
import types

import pytest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "../.."))
sys.path.insert(0, os.path.join(REPO_ROOT, "cdk/apps"))
import _bootstrap  # noqa: E402,F401  puts cdk/utils on the path

sys.path.insert(0, REPO_ROOT)

PARAMETER = "/rmng/sidewalk/device-profile-id"
PREFIX = "rmng-sidewalk-profile-ap-south-1-"


class NotFound(Exception):
    pass


class FakeWireless:
    def __init__(self, profiles):
        self.profiles = dict(profiles)  # id -> name
        self.created = []
        self.exceptions = types.SimpleNamespace(ResourceNotFoundException=NotFound)

    def get_device_profile(self, Id):
        if Id not in self.profiles:
            raise NotFound(Id)
        return {"Id": Id}

    def list_device_profiles(self, **kwargs):
        return {"DeviceProfileList": [{"Id": i, "Name": n} for i, n in self.profiles.items()]}

    def create_device_profile(self, Name, Sidewalk, ClientRequestToken):
        self.created.append((Name, ClientRequestToken))
        self.profiles["new-id"] = Name
        return {"Id": "new-id"}


class FakeSSM:
    def __init__(self, value=None):
        self.value = value
        self.exceptions = types.SimpleNamespace(ParameterNotFound=NotFound)

    def get_parameter(self, Name):
        if self.value is None:
            raise NotFound(Name)
        return {"Parameter": {"Value": self.value}}

    def put_parameter(self, Name, Value, Type, Overwrite):
        self.value = Value


@pytest.fixture
def run(monkeypatch):
    """Runs the inline handler against fakes; returns (status, profile id sent to CloudFormation, wireless, ssm)."""
    sent = []
    monkeypatch.setitem(sys.modules, "cfnresponse", types.SimpleNamespace(
        SUCCESS="SUCCESS", FAILED="FAILED", send=lambda event, ctx, status, data, physical_id: sent.append((status, data))))
    # Skipped in a checkout without the optional Sidewalk plugin.
    _DEVICE_PROFILE_CODE = pytest.importorskip("src.sidewalk.stacks.rmng_sidewalk_wireless_stack")._DEVICE_PROFILE_CODE

    def call(profiles, parameter=None, request="Create"):
        wireless, ssm = FakeWireless(profiles), FakeSSM(parameter)
        boto3 = types.ModuleType("boto3")
        boto3.client = lambda service, **kwargs: wireless if service == "iotwireless" else ssm
        monkeypatch.setitem(sys.modules, "boto3", boto3)
        namespace = {}
        exec(_DEVICE_PROFILE_CODE, namespace)
        event = {"RequestType": request, "ResourceProperties": {
            "ParameterName": PARAMETER, "ParameterRegion": "ap-south-1", "Prefix": PREFIX}}
        namespace["handler"](event, None)
        status, data = sent[-1]
        return status, data.get("ProfileId"), wireless, ssm

    return call


def test_a_parameter_naming_a_live_profile_is_kept(run):
    status, profile, wireless, ssm = run({"manual": "hand-made", "p1": PREFIX + "1"}, parameter="manual")
    assert (status, profile, ssm.value, wireless.created) == ("SUCCESS", "manual", "manual", [])


def test_the_highest_numbered_profile_wins_when_the_parameter_is_missing(run):
    status, profile, wireless, ssm = run({"p1": PREFIX + "1", "p10": PREFIX + "10", "p2": PREFIX + "2", "x": "other"})
    assert (status, profile, ssm.value, wireless.created) == ("SUCCESS", "p10", "p10", [])


def test_a_parameter_naming_a_deleted_profile_falls_back_to_the_name(run):
    status, profile, _, ssm = run({"p1": PREFIX + "1"}, parameter="gone")
    assert (status, profile, ssm.value) == ("SUCCESS", "p1", "p1")


def test_a_profile_is_created_when_none_exists(run):
    status, profile, wireless, ssm = run({"x": "someone-elses"})
    assert (status, profile, ssm.value) == ("SUCCESS", "new-id", "new-id")
    assert wireless.created == [(PREFIX + "1", PREFIX + "1")]


def test_delete_touches_nothing(run):
    status, profile, wireless, ssm = run({"p1": PREFIX + "1"}, parameter="p1", request="Delete")
    assert (status, profile, wireless.profiles, ssm.value) == ("SUCCESS", None, {"p1": PREFIX + "1"}, "p1")
