# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""CDK helpers for a plugin transport (docs/en/specs/node_params_messaging.md#transports): the alias index, the hook Lambdas, the send Lambda and its rules, and the grants of a from-node Lambda. Each plugin's stack passes, as arguments, the values its Go transport package declares; core holds no plugin name."""

from collections.abc import Sequence
from dataclasses import dataclass
from types import SimpleNamespace

from aws_cdk import (
    Aws,
    CustomResource,
    Duration,
    RemovalPolicy,
    Stack,
    aws_iam as iam,
    aws_iot as iot,
    aws_lambda as lambda_,
    aws_ssm as ssm,
)
from constructs import Construct

from app_common import (
    CommonResources,
    create_base_lambda_role,
    create_iot_rule_log_group,
    create_iot_rule_role,
    create_iot_topic_rule,
    create_lambda_function,
    limit_lambda_async_retries,
    stable_logical_id,
)
from arn_utils import (
    get_index_arn,
    get_iot_thing_arn,
    get_table_arn,
    get_table_index_arn,
    get_topic_arn,
)
from gsi_infra import GsiReadinessGate
from src.rmneo.stacks.base_res_constants import (
    FUNCTION_NAMES,
    IOT_RULE_NAMES,
    NODE_LIFECYCLE_HOOK_EVENTS,
    SSM_PARAMETERS,
    TABLE_NAMES,
    node_lifecycle_hook_name,
    transport_to_node_function_name,
)

# What each rule projects is what the Go side decodes: transport.ToNodeEvent (params and from_cloud), the group control event and node_to_cloud's PublishInputEvent. A one-character drift is silent non-delivery.
PARAMS_RULE_SQL = "SELECT topic() as topic, timestamp() as sent_at, * as payload FROM 'rainmaker_{name}/nodes/+/user/+/params'"
FROM_CLOUD_RULE_SQL = "SELECT topic() as topic, timestamp() as sent_at, * as payload FROM 'rainmaker_{name}/nodes/+/from_cloud'"
TO_CLOUD_RULE_SQL = "SELECT topic(3) as thing_name, '{name}' as cloud_transport, * as data FROM 'rainmaker_{name}/nodes/+/to_cloud'"
# A broadcasting plugin installs these on core's control topics; the rule names the transport so one invocation expands only this plugin's members, and its timestamp is what every member's write carries as SentAt.
GROUP_CONTROL_RULE_SQL = "SELECT topic() as topic, timestamp() as sent_at, '{name}' as cloud_transport, * as payload FROM 'rainmaker/nodes/groups/+/control'"
SUBGROUP_CONTROL_RULE_SQL = "SELECT topic() as topic, timestamp() as sent_at, '{name}' as cloud_transport, * as payload FROM 'rainmaker/nodes/groups/+/subgroups/+/control'"

HOOK_MAX_EVENT_AGE = Duration.minutes(15)
HOOK_RETRY_ATTEMPTS = 2
# A to-node Lambda whose plugin keeps every to-node message, whatever its age, still stops retrying at some point.
DEFAULT_TO_NODE_MAX_EVENT_AGE = Duration.minutes(5)


@dataclass(frozen=True)
class Alias:
    """Where a plugin keeps its own device id: the attribute on the node record and on its group row, and the plugin's sparse index of group rows on it. Python twin of transport.Alias."""
    attribute: str
    index: str

    @classmethod
    def of(cls, name: str) -> "Alias":
        """Every plugin's alias, as Go's transport.AliasFor builds it: "custom" -> alias_custom, rmng-group-node-assoc-by-alias-custom."""
        return cls(attribute=f"alias_{name}", index=f"{TABLE_NAMES['GROUP_DEVICE_MAPPING']}-by-alias-{name}")

    def index_arn(self, region: str) -> str:
        return get_table_index_arn(TABLE_NAMES['GROUP_DEVICE_MAPPING'], self.index, region)


def grant_shadow_write(role: iam.Role, region: str) -> None:
    """A plugin writing a node's reported shadow: UpdateThingShadow on the data-plane region's things."""
    role.add_to_policy(iam.PolicyStatement(
        actions=["iot:UpdateThingShadow"],
        resources=[get_iot_thing_arn('*', region)],
    ))


def grant_receive_presence(role: iam.Role, region: str) -> None:
    """Node.ReceivePresence: the reported shadows and core's presence handler, in the data-plane region."""
    grant_shadow_write(role, region)
    role.add_to_policy(iam.PolicyStatement(
        actions=["lambda:InvokeFunction"],
        resources=[f"arn:aws:lambda:{region}:{Aws.ACCOUNT_ID}:function:{FUNCTION_NAMES['NODE_CONN']}"],
    ))


def grant_node_group_query(role: iam.Role, region: str) -> None:
    """The node's group row by node id, which node.GetNodesGroups and the group-row reads go through."""
    role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:Query"],
        resources=[get_index_arn('GROUP_DEVICE_MAPPING_NODE_ID', region)],
    ))


def grant_node_record_read(role: iam.Role, region: str) -> None:
    role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:GetItem"],
        resources=[get_table_arn(TABLE_NAMES['NODE_DETAILS'], region)],
    ))


def grant_row_alias_write(role: iam.Role, region: str) -> None:
    """group_node_db SetAlias and RemoveAlias: the node's group row by node id, then UpdateItem on it."""
    grant_node_group_query(role, region)
    role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:UpdateItem"],
        resources=[get_table_arn(TABLE_NAMES['GROUP_DEVICE_MAPPING'], region)],
    ))


def grant_alias_write(role: iam.Role, region: str) -> None:
    """transport.RecordAlias and ClearAlias on the node record, and the copy on the node's group row."""
    role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:UpdateItem"],
        resources=[get_table_arn(TABLE_NAMES['NODE_DETAILS'], region)],
    ))
    grant_row_alias_write(role, region)


def grant_receive_access(role: iam.Role, name: str, region: str, *, presence: bool) -> None:
    """The role of plugin `name`'s from-node Lambda (which calls node.GetNodeByAlias), in the data-plane region `region`: the group row off the plugin's by-alias index (which projects ALL), the reported shadows and, when the plugin calls Node.ReceivePresence, core's connection handler. Nothing on the tables themselves."""
    role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:Query"],
        resources=[Alias.of(name).index_arn(region)],
    ))
    if presence:
        grant_receive_presence(role, region)
    else:
        grant_shadow_write(role, region)


def _grant_reported_shadow_read(role: iam.Role, region: str) -> None:
    role.add_to_policy(iam.PolicyStatement(
        actions=["iot:GetThingShadow"],
        # Any node, and node ids are not known at deploy time.
        resources=[get_iot_thing_arn('*', region)],
    ))


def grant_trigger_results(role: iam.Role, region: str) -> None:
    """A from-node role whose nodes cannot evaluate their own triggers: the reported shadow, to tell a flip, and the node's notify topic."""
    _grant_reported_shadow_read(role, region)
    role.add_to_policy(iam.PolicyStatement(
        actions=["iot:Publish"],
        # Any node's topic through Basic Ingest, which reaches the notify rule and nothing else: node ids are not known at deploy time.
        resources=[get_topic_arn(f"$aws/rules/{IOT_RULE_NAMES['NODE_NOTIFY']}/rainmaker/nodes/*/notify/*", region)],
    ))


def grant_timeseries_recording(role: iam.Role, region: str) -> None:
    """A from-node role whose nodes publish no points: the reported shadow, for the node's timezone, and a node's batch ts topic through Basic Ingest, which reaches the batch rule and nothing else."""
    _grant_reported_shadow_read(role, region)
    role.add_to_policy(iam.PolicyStatement(
        actions=["iot:Publish"],
        # Any node's topic: node ids are not known at deploy time.
        resources=[get_topic_arn(f"$aws/rules/{IOT_RULE_NAMES['NODE_TS_BATCH']}/rainmaker/nodes/*/ts/*/batch", region)],
    ))


class TransportAliasIndex(Construct):
    """Plugin `name`'s sparse by-alias index on the group-node table, created through rmng-base's GSI orchestrator; the stack holds until it is readable. Lives in the data-plane region and deploys before the plugin's from-node Lambda."""

    def __init__(self, scope: Construct, id: str, name: str, *, common_resources: CommonResources, **kwargs) -> None:
        super().__init__(scope, id, **kwargs)
        alias = Alias.of(name)
        table_name = TABLE_NAMES['GROUP_DEVICE_MAPPING']
        state_machine_arn = ssm.StringParameter.value_for_string_parameter(self, SSM_PARAMETERS['GSI_STATE_MACHINE_ARN'])
        self.index = CustomResource(
            self, "AliasIndex",
            service_token=ssm.StringParameter.value_for_string_parameter(self, SSM_PARAMETERS['GSI_TRIGGER_LAMBDA_ARN']),
            resource_type="Custom::GsiIndex",
            properties={
                "state_machine_arn": state_machine_arn,
                "table_name": table_name,
                "operation": {
                    "Create": {
                        "IndexName": alias.index,
                        "KeySchema": [{"AttributeName": alias.attribute, "KeyType": "HASH"}],
                        "Projection": {"ProjectionType": "ALL"},
                    }
                },
                "attribute_definitions": [{"AttributeName": alias.attribute, "AttributeType": "S"}],
            },
            removal_policy=RemovalPolicy.DESTROY,
        )
        self.index.node.default_child.override_logical_id(stable_logical_id("GsiIndex", f"{table_name}-{alias.index}"))
        # The index is created fire-and-forget; without the gate the plugin's first reads fail while DynamoDB builds it.
        self.ready = GsiReadinessGate(
            self, "AliasIndexReady",
            common_resources=SimpleNamespace(prefix=common_resources.prefix, gsi_state_machine_arn=state_machine_arn),
            # A plugin's base stack may already run a gate under the plugin's own name, whose Lambdas would take these names.
            name=f"{name}-alias",
            indexes={table_name: [alias.index]},
            depends_on=[self.index],
        )


class TransportPlugin(Construct):
    """A plugin's compute under the names core invokes (docs/en/specs/node_params_messaging.md#transports): a hook Lambda rmng-<name>-<hook>-hook per hook, and the send Lambda (plugin.ToNodeLambdaHandler, deployed as rmng-<name>-to-node) behind <name>_params_rule, plus <name>_from_cloud_rule and node_to_cloud_<name>_rule when `from_cloud`, and <name>_group_control_rule and <name>_subgroup_control_rule when `group_control`. The stack passes the values its Go transport package declares. Each Lambda is built from build/<name>_<role>/, with `environment` and `layers`, and the timeout `timeouts` gives its hook or "to_node" (30 s otherwise). The plugin adds its transport grants on `hook_roles[hook]` and `send_role`."""

    def __init__(self, scope: Construct, id: str, common_resources: CommonResources, name: str, *,
                 hooks: Sequence[str] = (), records_alias: bool = False, from_cloud: bool, group_control: bool,
                 to_node_max_age: Duration | None = None,
                 environment: dict | None = None, layers: list | None = None, timeouts: dict | None = None, **kwargs) -> None:
        super().__init__(scope, id, **kwargs)
        self.name = name
        self.records_alias = records_alias
        self._environment = environment or {}
        self._layers = layers or []
        self._timeouts = timeouts or {}
        self.common_resources = common_resources
        self.region = Stack.of(self).region

        self.hook_functions = {}
        self.hook_roles = {}
        for hook in hooks:
            self._hook(hook)

        self.rules = {}
        self._send(from_cloud, to_node_max_age)

        self.to_cloud_rule = None
        if from_cloud:
            self._to_cloud_rule()

        self.control_rules = {}
        if group_control:
            self._control_rules()

    def _function(self, role: str, construct: str, *, aws_function_name: str) -> tuple:
        binary = f"{self.name}_{construct}"
        lambda_role = create_base_lambda_role(self, binary, self.common_resources)
        function = create_lambda_function(
            self, binary, self.common_resources,
            lambda_role=lambda_role,
            region=self.region,
            aws_function_name=aws_function_name,
            environment=dict(self._environment),
            layers=self._layers or None,
            timeout=self._timeouts.get(role, Duration.seconds(30)),
        )
        return function, lambda_role

    def _hook(self, hook: str) -> None:
        function, role = self._function(hook, f"{hook.replace('-', '_')}_hook", aws_function_name=node_lifecycle_hook_name(self.name, hook))
        limit_lambda_async_retries(
            function,
            purpose=f"{self.name}-{hook}-failures",
            max_event_age=HOOK_MAX_EVENT_AGE,
            retry_attempts=HOOK_RETRY_ATTEMPTS,
        )
        if hook == NODE_LIFECYCLE_HOOK_EVENTS['NODE_CONFIG_UPLOADED']:
            grant_node_record_read(role, self.region)
            grant_receive_presence(role, self.region)
        elif self.records_alias:
            grant_alias_write(role, self.region)
        self.hook_functions[hook] = function
        self.hook_roles[hook] = role

    def _rule_error_action(self, construct: str, rule_name: str, role_name: str, description: str) -> tuple:
        log_group = create_iot_rule_log_group(self, f"{construct}ErrorLogGroup", rule_name=rule_name)
        error_role = create_iot_rule_role(
            self, f"{construct}ErrorRole",
            role_name=role_name,
            common_resources=self.common_resources,
            description=description,
        )
        error_role.add_to_policy(iam.PolicyStatement(
            actions=["logs:CreateLogStream", "logs:PutLogEvents"],
            resources=[log_group.log_group_arn + ":*"],
        ))
        return log_group, iot.CfnTopicRule.ActionProperty(
            cloudwatch_logs=iot.CfnTopicRule.CloudwatchLogsActionProperty(
                log_group_name=log_group.log_group_name,
                role_arn=error_role.role_arn,
            ),
        )

    def _rule(self, rule_name: str, sql: str, description: str, function_arn: str, log_group, error_action) -> iot.CfnTopicRule:
        rule = create_iot_topic_rule(
            self, rule_name,
            rule_name=rule_name,
            topic_rule_payload=iot.CfnTopicRule.TopicRulePayloadProperty(
                sql=sql.format(name=self.name),
                aws_iot_sql_version="2016-03-23",
                description=description,
                rule_disabled=False,
                actions=[iot.CfnTopicRule.ActionProperty(
                    lambda_=iot.CfnTopicRule.LambdaActionProperty(function_arn=function_arn),
                )],
                error_action=error_action,
            ),
        )
        rule.node.add_dependency(log_group)
        return rule

    def _send(self, from_cloud: bool, to_node_max_age: Duration | None) -> None:
        name = self.name
        self.send_function, self.send_role = self._function("to_node", "to_node", aws_function_name=transport_to_node_function_name(name))
        grant_node_group_query(self.send_role, self.region)
        # ToNodeLambdaHandler drops an event older than the transport's ToNodeMaxAge, so retrying past it is waste.
        limit_lambda_async_retries(
            self.send_function,
            purpose=f"{name}-to-node-failures",
            max_event_age=to_node_max_age or DEFAULT_TO_NODE_MAX_EVENT_AGE,
        )
        log_group, error_action = self._rule_error_action("ToNodeRule", f"{name}_to_node", f"{name}-to-node-rule-error", f"Role the {name} to-node rules assume to write their error action")

        rules = {f"{name}_params_rule": (PARAMS_RULE_SQL, "Parameter writes for")}
        if from_cloud:
            rules[f"{name}_from_cloud_rule"] = (FROM_CLOUD_RULE_SQL, "from_cloud messages for")
        for rule_name, (sql, what) in rules.items():
            self.rules[rule_name] = self._rule(rule_name, sql, f"{what} the {name} plugin's nodes", self.send_function.function_arn, log_group, error_action)
            self.send_function.add_permission(
                f"{rule_name}Invoke",
                principal=iam.ServicePrincipal("iot.amazonaws.com"),
                source_arn=self.rules[rule_name].attr_arn,
            )

    def _core_function_arn(self, key: str) -> str:
        return f"arn:aws:lambda:{self.region}:{Aws.ACCOUNT_ID}:function:{FUNCTION_NAMES[key]}"

    def _core_invoke_permission(self, construct: str, key: str, rule: iot.CfnTopicRule) -> None:
        # The function lives in rmng-core, so this is an L1 on its name: from_function_arn().add_permission() emits nothing for an imported function.
        lambda_.CfnPermission(
            self, construct,
            action="lambda:InvokeFunction",
            function_name=FUNCTION_NAMES[key],
            principal="iot.amazonaws.com",
            source_arn=rule.attr_arn,
        )

    def _to_cloud_rule(self) -> None:
        """A device's to_cloud, republished by the plugin on rainmaker_<name>/nodes/<thing>/to_cloud, goes to core's node_to_cloud handler by name. Lambda-direct whatever mode core's own rule is in: the admin API flips only core's three rules (docs/en/specs/iot_event_mode.md)."""
        name = self.name
        rule_name = f"node_to_cloud_{name}_rule"
        log_group, error_action = self._rule_error_action("ToCloudRule", rule_name, f"{name}-to-cloud-rule-error", f"Role the {name} to_cloud rule assumes to write its error action")
        self.to_cloud_rule = self._rule(rule_name, TO_CLOUD_RULE_SQL, f"to_cloud of the {name} plugin's nodes, to core's handler", self._core_function_arn('NODE_TO_CLOUD'), log_group, error_action)
        self._core_invoke_permission("ToCloudRuleInvoke", 'NODE_TO_CLOUD', self.to_cloud_rule)

    def _control_rules(self) -> None:
        """A group or subgroup control message reaches core's group control once per broadcasting plugin; the rule carries the plugin's name, so the invocation expands only this transport's members. A deployment with no such plugin has no rule on the control topics."""
        # TODO: every group command in a deployment with such a plugin pays a rule action, an invoke and a row Query, even for a group with no plugin member, and once per plugin; a sender that publishes a plugin control topic only for groups with plugin members would remove both (needs the app and every sender).
        name = self.name
        log_group, error_action = self._rule_error_action("ControlRule", f"{name}_control", f"{name}-control-rule-error", f"Role the {name} group control rules assume to write their error action")
        for rule_name, sql in {f"{name}_group_control_rule": GROUP_CONTROL_RULE_SQL, f"{name}_subgroup_control_rule": SUBGROUP_CONTROL_RULE_SQL}.items():
            rule = self._rule(rule_name, sql, f"{rule_name}: one parameter write per member on the {name} transport", self._core_function_arn('GROUP_CONTROL'), log_group, error_action)
            self._core_invoke_permission(f"{rule_name}Invoke", 'GROUP_CONTROL', rule)
            self.control_rules[rule_name] = rule
