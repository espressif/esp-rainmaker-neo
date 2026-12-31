# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Synth tests for cdk/utils/transport_plugin.py over a fake plugin passed as arguments, as each plugin's stack passes the values its Go package declares.

This is where a drift between the names core invokes and the names the constructs deploy shows up: hook function names, the rules and their SQL, and the region every grant names. Run with `pytest test/unittest/`; no AWS credentials and no deployed stack needed: SSM lookups synthesize to tokens.
"""
import json
import os
import sys

import pytest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "../.."))
sys.path.insert(0, os.path.join(REPO_ROOT, "cdk/apps"))

import _bootstrap  # noqa: E402,F401

import aws_cdk as cdk  # noqa: E402
import common.lambda_factory as shared_lambda_factory  # noqa: E402
from aws_cdk import Duration, Stack  # noqa: E402
from transport_plugin import (  # noqa: E402
    TransportAliasIndex,
    TransportPlugin,
    grant_receive_access,
    grant_timeseries_recording,
    grant_trigger_results,
)

import app_common  # noqa: E402
from app_common import CommonResources, create_base_lambda_role  # noqa: E402
from src.rmneo.stacks.base_res_constants import node_lifecycle_hook_name  # noqa: E402

NAME = "fake"
HOOKS = ["node-config-uploaded", "node-associated", "node-left-group"]
TO_NODE_MAX_AGE = Duration.seconds(120)
DATA_REGION = "ap-south-1"
STACK_REGION = "us-east-1"


@pytest.fixture(scope="module")
def build_stubs(tmp_path_factory):
    """create_lambda_function packages build/<name>/; point it at stub binaries in a temp dir, so no test touches the repo's build/."""
    build = tmp_path_factory.mktemp("build")
    for binary in [f"{NAME}_{h.replace('-', '_')}_hook" for h in HOOKS] + [f"{NAME}_to_node", "gsi_readiness_check", "gsi_readiness_signal"]:
        (build / binary).mkdir()
        (build / binary / "bootstrap").touch()
    with pytest.MonkeyPatch.context() as patch:
        patch.setattr(app_common, "BUILD_DIR", build)
        patch.setattr(shared_lambda_factory, "_build_dir", lambda name: str(build / name))
        yield


def common_resources():
    return CommonResources(api_gateway_id="", api_gateway_root_resource_id="", admin_api_resource_id="", cognito_authorizer_id="", prefix="rmng-")


def synth(*, from_cloud=True, group_control=True):
    app = cdk.App()
    stack = Stack(app, "test-transport", env=cdk.Environment(account="123456789012", region=DATA_REGION))
    TransportPlugin(stack, "Module", common_resources(), NAME, hooks=HOOKS, records_alias=True,
                    from_cloud=from_cloud, group_control=group_control, to_node_max_age=TO_NODE_MAX_AGE)
    return app.synth().get_stack_by_name("test-transport").template


def resources(template, kind):
    return {k: v for k, v in template["Resources"].items() if v["Type"] == kind}


def test_a_plugins_environment_and_timeouts_reach_its_lambdas(build_stubs):
    app = cdk.App()
    stack = Stack(app, "test-transport", env=cdk.Environment(account="123456789012", region=DATA_REGION))
    TransportPlugin(stack, "Module", common_resources(), NAME, hooks=["node-associated"], from_cloud=False, group_control=False,
                    environment={"PLUGIN_SETTING": "on"}, timeouts={"node-associated": Duration.minutes(5)})
    functions = {f["Properties"]["FunctionName"]: f["Properties"] for f in resources(app.synth().get_stack_by_name("test-transport").template, "AWS::Lambda::Function").values()}
    hook = functions[node_lifecycle_hook_name(NAME, "node-associated")]
    assert hook["Timeout"] == 300
    assert hook["Environment"]["Variables"]["PLUGIN_SETTING"] == "on"
    assert functions["rmng-fake-to-node"]["Timeout"] == 30


def test_role_lambdas_carry_the_names_core_invokes(build_stubs):
    names = {f["Properties"]["FunctionName"] for f in resources(synth(), "AWS::Lambda::Function").values()}
    for hook in HOOKS:
        assert node_lifecycle_hook_name(NAME, hook) in names
    assert "rmng-fake-to-node" in names


def test_rules_project_what_the_sdk_decodes(build_stubs):
    rules = {r["Properties"]["RuleName"]: r["Properties"]["TopicRulePayload"]["Sql"] for r in resources(synth(), "AWS::IoT::TopicRule").values()}
    assert rules["fake_params_rule"] == "SELECT topic() as topic, timestamp() as sent_at, * as payload FROM 'rainmaker_fake/nodes/+/user/+/params'"
    assert rules["fake_from_cloud_rule"] == "SELECT topic() as topic, timestamp() as sent_at, * as payload FROM 'rainmaker_fake/nodes/+/from_cloud'"
    assert rules["node_to_cloud_fake_rule"] == "SELECT topic(3) as thing_name, 'fake' as cloud_transport, * as data FROM 'rainmaker_fake/nodes/+/to_cloud'"
    assert rules["fake_group_control_rule"] == "SELECT topic() as topic, timestamp() as sent_at, 'fake' as cloud_transport, * as payload FROM 'rainmaker/nodes/groups/+/control'"
    assert rules["fake_subgroup_control_rule"] == "SELECT topic() as topic, timestamp() as sent_at, 'fake' as cloud_transport, * as payload FROM 'rainmaker/nodes/groups/+/subgroups/+/control'"


def test_a_plugin_without_broadcast_or_from_cloud_installs_no_such_rule(build_stubs):
    rules = {r["Properties"]["RuleName"] for r in resources(synth(from_cloud=False, group_control=False), "AWS::IoT::TopicRule").values()}
    assert rules == {"fake_params_rule"}


def grant_statements(template):
    return [s for p in resources(template, "AWS::IAM::Policy").values() for s in p["Properties"]["PolicyDocument"]["Statement"]]


def assert_data_plane_grants_name_only_the_data_region(statements):
    arns = [json.dumps(s["Resource"]) for s in statements]
    data_plane = [a for a in arns if "dynamodb" in a or ":iot:" in a or "function:rmng-node-conn" in a]
    assert data_plane, "the role grants name DynamoDB, IoT and the presence handler"
    assert all(DATA_REGION in a for a in data_plane), [a for a in data_plane if DATA_REGION not in a]
    assert not any(STACK_REGION in a for a in data_plane), [a for a in data_plane if STACK_REGION in a]


def test_every_grant_names_the_data_plane_region(build_stubs):
    assert_data_plane_grants_name_only_the_data_region(grant_statements(synth()))


def test_a_receive_role_in_the_transports_region_names_the_data_plane_region():
    """A radio stack lives where the transport is; its from-node function reads the tables and the shadows where the deployment is."""
    app = cdk.App()
    stack = Stack(app, "radio", env=cdk.Environment(account="123456789012", region=STACK_REGION))
    role = create_base_lambda_role(stack, "from_node", common_resources())
    grant_receive_access(role, NAME, DATA_REGION, presence=True)
    assert_data_plane_grants_name_only_the_data_region(grant_statements(app.synth().get_stack_by_name("radio").template))


def test_only_a_receive_role_that_reports_presence_may_call_the_presence_handler():
    for presence in (False, True):
        app = cdk.App()
        stack = Stack(app, "radio", env=cdk.Environment(account="123456789012", region=STACK_REGION))
        role = create_base_lambda_role(stack, "from_node", common_resources())
        grant_receive_access(role, NAME, DATA_REGION, presence=presence)
        template = app.synth().get_stack_by_name("radio").template
        statements = [s for p in resources(template, "AWS::IAM::Policy").values() for s in p["Properties"]["PolicyDocument"]["Statement"]]
        invokes = [s for s in statements if "lambda:InvokeFunction" in json.dumps(s["Action"]) and "rmng-node-conn" in json.dumps(s["Resource"])]
        assert bool(invokes) == presence


@pytest.mark.parametrize("grant, rule_topic", [
    (grant_trigger_results, "$aws/rules/node_notify_rule/rainmaker/nodes/*/notify/*"),
    (grant_timeseries_recording, "$aws/rules/node_ts_batch_rule/rainmaker/nodes/*/ts/*/batch"),
], ids=["trigger_results", "timeseries"])
def test_a_role_publishes_only_with_a_cloud_grant_and_only_into_its_rule(grant, rule_topic):
    """Each also reads a shadow: trigger evaluation for the reported params, timeseries recording for the node's timezone."""
    for cloud in (False, True):
        app = cdk.App()
        stack = Stack(app, "radio", env=cdk.Environment(account="123456789012", region=STACK_REGION))
        role = create_base_lambda_role(stack, "from_node", common_resources())
        grant_receive_access(role, NAME, DATA_REGION, presence=False)
        if cloud:
            grant(role, DATA_REGION)
        template = app.synth().get_stack_by_name("radio").template
        statements = [statement for policy in resources(template, "AWS::IAM::Policy").values() for statement in policy["Properties"]["PolicyDocument"]["Statement"]]
        publishes = [statement for statement in statements if "iot:Publish" in json.dumps(statement["Action"])]
        reads = [statement for statement in statements if "iot:GetThingShadow" in json.dumps(statement["Action"])]
        if not cloud:
            assert publishes == [] and reads == []
            continue
        assert len(publishes) == 1
        resource = json.dumps(publishes[0]["Resource"])
        assert f"arn:aws:iot:{DATA_REGION}:" in resource
        assert f":topic/{rule_topic}" in resource
        assert len(reads) == 1
        assert all(f"arn:aws:iot:{DATA_REGION}:" in json.dumps(read["Resource"]) for read in reads)


def test_each_role_holds_only_what_its_wrapper_reads(build_stubs):
    template = synth()
    names = {k: v["Properties"]["RoleName"] for k, v in resources(template, "AWS::IAM::Role").items()}
    actions = {}
    for policy in resources(template, "AWS::IAM::Policy").values():
        role = names.get(policy["Properties"]["Roles"][0]["Ref"])
        if role is None:
            continue
        for statement in policy["Properties"]["PolicyDocument"]["Statement"]:
            granted = statement["Action"] if isinstance(statement["Action"], list) else [statement["Action"]]
            # The caller-resolution grants every role gets from create_base_lambda_role are not the plugin's.
            if "rmng-nodes" in json.dumps(statement["Resource"]) or "rmng-group-node-assoc" in json.dumps(statement["Resource"]) or "iot:UpdateThingShadow" in granted:
                actions.setdefault(role, set()).update(a for a in granted if a.startswith(("dynamodb:", "iot:")))
    by_role = {role.split("-role-")[0].removeprefix("rmng-"): granted for role, granted in actions.items()}
    assert by_role["fake-to-node"] == {"dynamodb:Query"}
    assert by_role["fake-node-config-uploaded-hook"] == {"dynamodb:GetItem", "iot:UpdateThingShadow"}
    assert by_role["fake-node-associated-hook"] == {"dynamodb:Query", "dynamodb:UpdateItem"}
    assert by_role["fake-node-left-group-hook"] == {"dynamodb:Query", "dynamodb:UpdateItem"}


def test_each_async_lambda_bounds_its_retries(build_stubs):
    template = synth()
    assert not resources(template, "AWS::SQS::Queue")
    assert not resources(template, "AWS::CloudWatch::Alarm")
    configs = resources(template, "AWS::Lambda::EventInvokeConfig")
    assert len(configs) == 4
    assert not any("DestinationConfig" in c["Properties"] for c in configs.values())
    to_node = next(c for c in configs.values() if c["Properties"]["MaximumRetryAttempts"] == 1)
    assert to_node["Properties"]["MaximumEventAgeInSeconds"] == TO_NODE_MAX_AGE.to_seconds()


def test_a_receive_role_resolves_a_device_through_the_group_rows_alias_index():
    app = cdk.App()
    stack = Stack(app, "radio", env=cdk.Environment(account="123456789012", region=STACK_REGION))
    role = create_base_lambda_role(stack, "from_node", common_resources())
    grant_receive_access(role, NAME, DATA_REGION, presence=False)
    queries = [json.dumps(s["Resource"]) for s in grant_statements(app.synth().get_stack_by_name("radio").template) if s["Action"] == "dynamodb:Query"]
    assert any("rmng-group-node-assoc/index/rmng-group-node-assoc-by-alias-fake" in q for q in queries)
    assert not any("by-node-id" in q for q in queries), "the alias row already names the node's groups"
    assert not any("rmng-nodes/index" in q for q in queries), "the node record has no alias index"


def test_a_plugins_alias_index_is_its_own_on_the_group_rows(build_stubs):
    app = cdk.App()
    stack = Stack(app, "plugin", env=cdk.Environment(account="123456789012", region=DATA_REGION))
    TransportAliasIndex(stack, "AliasIndex", NAME, common_resources=common_resources())
    indexes = resources(app.synth().get_stack_by_name("plugin").template, "Custom::GsiIndex")
    assert len(indexes) == 1
    properties = next(iter(indexes.values()))["Properties"]
    assert properties["table_name"] == "rmng-group-node-assoc"
    assert properties["operation"]["Create"] == {
        "IndexName": "rmng-group-node-assoc-by-alias-fake",
        "KeySchema": [{"AttributeName": "alias_fake", "KeyType": "HASH"}],
        "Projection": {"ProjectionType": "ALL"},
    }
    assert properties["attribute_definitions"] == [{"AttributeName": "alias_fake", "AttributeType": "S"}]
