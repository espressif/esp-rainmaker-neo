# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Synth tests for rmng-sidewalk-core: the claim carries both destinations, and only the claim can turn AWS positioning on. Run with `pytest test/unittest/`; no AWS credentials needed: SSM lookups synthesize to tokens."""
import json
import os
import re
import sys

import pytest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "../.."))
sys.path.insert(0, os.path.join(REPO_ROOT, "cdk/apps"))

import _bootstrap  # noqa: E402,F401

import aws_cdk as cdk  # noqa: E402
import common.lambda_factory as shared_lambda_factory  # noqa: E402

import app_common  # noqa: E402
from app_common import CommonResources  # noqa: E402
from src.sidewalk.handlers.core import (  # noqa: E402
    sidewalk_from_node_destination_name,
    sidewalk_location_destination_name,
)
from src.sidewalk.stacks.rmng_sidewalk_core_stack import (  # noqa: E402
    RMNGSidewalkCoreStack,
)

REGION = "ap-south-1"
PREFIX = "rmng-"
CLAIM = "rmng-sidewalk-claim"
BINARIES = ["sidewalk_claim", "sidewalk_node_config_uploaded_hook", "sidewalk_to_node", "gsi_readiness_check", "gsi_readiness_signal"]


def go_env_name(path, const):
    """The env var a Go handler reads under const, so a rename on one side fails here rather than at the first claim."""
    with open(os.path.join(REPO_ROOT, path), encoding="utf-8") as f:
        found = re.search(rf'{const} = "(\w+)"', f.read())
    assert found, f"{path} declares no {const}"
    return found.group(1)


@pytest.fixture(scope="module")
def template(tmp_path_factory):
    build = tmp_path_factory.mktemp("build")
    for binary in BINARIES:
        (build / binary).mkdir()
        (build / binary / "bootstrap").touch()
    with pytest.MonkeyPatch.context() as patch:
        patch.setattr(app_common, "BUILD_DIR", build)
        patch.setattr(shared_lambda_factory, "_build_dir", lambda name: str(build / name))
        app = cdk.App()
        resources = CommonResources(api_gateway_id="", api_gateway_root_resource_id="", admin_api_resource_id="", cognito_authorizer_id="", prefix=PREFIX)
        RMNGSidewalkCoreStack(app, "rmng-sidewalk-core", common_resources=resources, env=cdk.Environment(account="123456789012", region=REGION))
        yield app.synth().get_stack_by_name("rmng-sidewalk-core").template


def of_type(template, kind):
    return {logical_id: resource for logical_id, resource in template["Resources"].items() if resource["Type"] == kind}


def function(template, name):
    return next(lambda_function["Properties"] for lambda_function in of_type(template, "AWS::Lambda::Function").values() if lambda_function["Properties"].get("FunctionName") == name)


def test_the_claim_names_the_from_node_destination(template):
    env = function(template, CLAIM)["Environment"]["Variables"]
    assert env[go_env_name("src/sidewalk/handlers/sidewalk_claim/sidewalk_claim_main.go", "fromNodeDestinationNameEnv")] == sidewalk_from_node_destination_name(PREFIX, REGION)


def test_the_claim_names_the_location_destination(template):
    env = function(template, CLAIM)["Environment"]["Variables"]
    assert env[go_env_name("src/sidewalk/handlers/sidewalk_claim/sidewalk_claim_main.go", "locationDestinationNameEnv")] == sidewalk_location_destination_name(PREFIX, REGION)


def test_only_the_claim_can_turn_positioning_on(template):
    """Every device gets positioning at its claim; the update reaches only this deployment's devices and names only the location destination."""
    updates = [(logical_id, statement) for logical_id, policy in of_type(template, "AWS::IAM::Policy").items()
               for statement in policy["Properties"]["PolicyDocument"]["Statement"]
               if "iotwireless:UpdateWirelessDevice" in (statement["Action"] if isinstance(statement["Action"], list) else [statement["Action"]])]
    assert len(updates) == 2
    assert all("sidewalkclaim" in logical_id.lower() for logical_id, _ in updates)
    devices, destinations = sorted((statement for _, statement in updates), key=lambda statement: "Condition" not in statement)
    assert "aws:ResourceTag/" in json.dumps(devices["Condition"])
    assert sidewalk_location_destination_name(PREFIX, REGION) in json.dumps(destinations["Resource"])
    assert "WirelessDevice" not in json.dumps(destinations["Resource"])
