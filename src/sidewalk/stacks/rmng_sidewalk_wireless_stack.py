# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

from aws_cdk import (
    Aws,
    CfnOutput,
    CfnParameter,
    CustomResource,
    Duration,
    Fn,
    Stack,
    aws_iam as iam,
    aws_iot as iot,
    aws_iotwireless as iotwireless,
    aws_lambda as lambda_,
)
from constructs import Construct
from transport_plugin import (
    grant_node_record_read,
    grant_receive_access,
    grant_timeseries_recording,
    grant_trigger_results,
)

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
from arn_utils import get_ssm_parameter_arn, get_topic_arn
from src.sidewalk.handlers.core import (
    SIDEWALK_DEVICE_PROFILE_PARAMETER,
    SIDEWALK_TRANSPORT,
    sidewalk_from_node_destination_name,
    sidewalk_location_destination_name,
)

# Profiles are named <prefix>sidewalk-profile-<region>-<N> (rmng-sidewalk-profile-ap-south-1-1): one per deployment, so each has its own signing budget and ListWirelessDevices can list a deployment's devices by profile. A production deployment's own profile id in SSM is kept.
DEVICE_PROFILE_NAME = "sidewalk-profile-"

_DEVICE_PROFILE_CODE = """
import json
import re
import boto3
import cfnresponse

def _exists(wireless, profile_id):
    try:
        wireless.get_device_profile(Id=profile_id)
        return True
    except wireless.exceptions.ResourceNotFoundException:
        return False

def _highest(wireless, prefix):
    best, kwargs = None, {'DeviceProfileType': 'Sidewalk'}
    while True:
        page = wireless.list_device_profiles(**kwargs)
        for profile in page.get('DeviceProfileList', []):
            match = re.fullmatch(re.escape(prefix) + r'(\\d+)', profile.get('Name') or '')
            if match and (best is None or int(match.group(1)) > best[0]):
                best = (int(match.group(1)), profile['Id'])
        if not page.get('NextToken'):
            return best[1] if best else None
        kwargs['NextToken'] = page['NextToken']

def handler(event, context):
    print('CR_EVENT ' + json.dumps(event))
    physical_id = event.get('PhysicalResourceId') or 'sidewalk-device-profile'
    try:
        if event['RequestType'] in ['Create', 'Update']:
            props = event['ResourceProperties']
            wireless = boto3.client('iotwireless')
            ssm = boto3.client('ssm', region_name=props['ParameterRegion'])
            try:
                current = ssm.get_parameter(Name=props['ParameterName'])['Parameter']['Value']
            except ssm.exceptions.ParameterNotFound:
                current = ''
            # A parameter naming a live profile is the operator's choice and stays, so a manual switch survives every redeploy.
            if current and _exists(wireless, current):
                profile_id, source = current, 'parameter'
            else:
                profile_id, source = _highest(wireless, props['Prefix']), 'name'
                if not profile_id:
                    # The token is the name, so a retried create of this deployment's first profile makes one profile.
                    profile_id = wireless.create_device_profile(
                        Name=props['Prefix'] + '1', Sidewalk={}, ClientRequestToken=props['Prefix'] + '1')['Id']
                    source = 'created'
                ssm.put_parameter(Name=props['ParameterName'], Value=profile_id, Type='String', Overwrite=True)
            print(f'Sidewalk device profile {profile_id} ({source})')
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {'ProfileId': profile_id}, physical_id)
        else:
            # Never deleted: every device minted against it, and its re-claims, depend on it.
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {}, physical_id)
    except Exception as e:
        print(f'Error: {e}')
        cfnresponse.send(event, context, cfnresponse.FAILED, {}, physical_id)
"""


class RMNGSidewalkWirelessStack(Stack):
    """The us-east-1 half of Amazon Sidewalk: the destinations every device of this deployment publishes its frames and its resolved positions through, and the rule and function behind each.

    AWS IoT Core for Amazon Sidewalk runs only in us-east-1, and a rule and its Lambda action live in the topic's region. What the functions touch is in the deployment's region, reached through RmngRegion as the Alexa stack does. One of these stacks exists per deployment, all in us-east-1, so every physical name carries the deployment's region.
    """

    def __init__(self, scope: Construct, construct_id: str,
                 common_resources: CommonResources, *,
                 rmng_region_default: str = "", **kwargs) -> None:
        super().__init__(scope, construct_id, **kwargs)
        self.common_resources = common_resources

        rmng_region_param = CfnParameter(
            self, "RmngRegion",
            type="String",
            description="AWS region where the rmng stack is deployed",
            default=rmng_region_default,
        )
        self.rmng_region = rmng_region_param.value_as_string
        self.rmng_region_default = rmng_region_default

        # Frames and the positions AWS resolves arrive on their own destinations: a device names each separately, so the two can be routed, retried and observed apart (https://docs.aws.amazon.com/iot-wireless/latest/developerguide/sidewalk-location-devices.html).
        from_node_destination = self._route(
            "sidewalk_from_node",
            destination_construct="Sidewalk",
            destination_key="destination",
            destination_name=sidewalk_from_node_destination_name(common_resources.prefix, self.rmng_region),
            what="from-node messages",
        )
        location_destination = self._route(
            "sidewalk_location",
            destination_construct="SidewalkLocation",
            destination_key="location-destination",
            destination_name=sidewalk_location_destination_name(common_resources.prefix, self.rmng_region),
            what="positions AWS resolves",
        )

        # For the device simulator and itests, which publish as IoT Wireless would. Outputs are world-readable, so a region and names only: no ids, ARNs or endpoints.
        CfnOutput(
            self, "SidewalkRadioRegion",
            value=Aws.REGION,
            description="Region AWS IoT Core for Amazon Sidewalk runs this deployment's devices in",
        )
        CfnOutput(
            self, "SidewalkDestinationName",
            value=from_node_destination.name,
            description="IoT Wireless destination this deployment's Sidewalk from-node messages arrive on",
        )
        CfnOutput(
            self, "SidewalkLocationDestinationName",
            value=location_destination.name,
            description="IoT Wireless destination the positions AWS resolves for this deployment's Sidewalk devices arrive on",
        )

        self._device_profile()

    def _route(self, function_name: str, *, destination_construct: str, destination_key: str,
               destination_name: str, what: str) -> iotwireless.CfnDestination:
        """One destination, the rule it publishes to and the function the rule invokes; returns the destination. The topic, rule, roles, function and the function's topic variable derive from function_name: "sidewalk_from_node" -> topic rmng/sidewalk/<region>/from_node, rule sidewalk_from_node_<region>, function <prefix>sidewalk-from-node-<region>, SIDEWALK_FROM_NODE_TOPIC (Go twin in src/sidewalk/topic.go). The destination's name and ids are passed, as the from-node route keeps the ones it was first deployed with."""
        common_resources = self.common_resources
        prefix = common_resources.prefix
        kebab = function_name.replace("_", "-")
        camel = "".join(part.capitalize() for part in function_name.split("_")[1:])
        alias = function_name.removeprefix("sidewalk_")

        # Every deployment's devices publish into one us-east-1 IoT Core, so the topic carries the deployment's region.
        topic = Fn.join("", ["rmng/sidewalk/", self.rmng_region, f"/{alias}"])

        # A rule name allows only [a-zA-Z0-9_], so "ap-south-1" becomes "ap_south_1". Logical ids keep the synth-time region, so existing stacks update the rule and log group in place.
        rule_name = Fn.join("", [f"{function_name}_", Fn.join("_", Fn.split("-", self.rmng_region))])
        rule_logical_name = f"{function_name}_{(self.rmng_region_default or 'unset').replace('-', '_')}"

        # Basic Ingest skips the broker and its charge. topic() is what follows the rule name and the handler checks it, so a bare $aws/rules/<rule> would drop every message (https://docs.aws.amazon.com/iot/latest/developerguide/iot-basic-ingest.html).
        basic_ingest_topic = Fn.join("", ["$aws/rules/", rule_name, "/", topic])

        # Addressed by MQTT topic, not rule name: a destination naming a rule that does not exist yet fails to create.
        destination_role = iam.Role(
            self, f"{destination_construct}DestinationRole",
            role_name=Fn.join("", [f"{prefix}{kebab}-dest-role-", self.rmng_region, "-", Aws.REGION]),
            assumed_by=iam.ServicePrincipal("iotwireless.amazonaws.com"),
            description=f"Role AWS IoT Wireless assumes to publish Sidewalk {what} onto the destination topic",
        )
        destination_role.add_to_policy(iam.PolicyStatement(
            actions=["iot:Publish"],
            resources=[get_topic_arn(basic_ingest_topic, Aws.REGION)],
        ))
        # AWS requires iot:DescribeEndpoint on a destination's role and it takes no resource; without it every message is dropped before the rule, with nothing logged.
        destination_role.add_to_policy(iam.PolicyStatement(
            actions=["iot:DescribeEndpoint"],
            resources=["*"],
        ))
        destination_role.node.default_child.override_logical_id(stable_logical_id("IAMRole", f"{kebab}-dest-role"))

        destination = iotwireless.CfnDestination(
            self, f"{destination_construct}Destination",
            # The CFN parameter, not the synth-time string, so one published template serves every backend.
            name=destination_name,
            expression=basic_ingest_topic,
            expression_type="MqttTopic",
            role_arn=destination_role.role_arn,
            description=f"Amazon Sidewalk {alias.replace('_', '-')} destination for this deployment",
        )
        # A destination is identified by its Name, so a moved construct would be created before the old one is deleted and conflict on it (aws-rules.md Table 1).
        destination.override_logical_id(stable_logical_id("Sidewalk", destination_key))

        lambda_role = create_base_lambda_role(self, function_name, common_resources)
        # IAM is account-global, so the role name carries the deployment's region and this stack's.
        lambda_role.node.default_child.add_property_override(
            "RoleName", Fn.join("", [f"{prefix}{kebab}-role-", self.rmng_region, "-", Aws.REGION]))
        # Data-plane grants name the deployment's region, not this stack's.
        grant_receive_access(lambda_role, SIDEWALK_TRANSPORT, self.rmng_region, presence=False)
        # Decoding a frame, and finding a node's Location service, need the config on the node record.
        grant_node_record_read(lambda_role, self.rmng_region)
        # The radio neither evaluates its triggers nor publishes points, so the from-node Lambda does both.
        grant_trigger_results(lambda_role, self.rmng_region)
        grant_timeseries_recording(lambda_role, self.rmng_region)

        # region= points the helper's own grants at the deployment's region too; they would otherwise name us-east-1.
        function = create_lambda_function(
            self, function_name,
            common_resources,
            lambda_role=lambda_role,
            region=self.rmng_region,
            aws_function_name=Fn.join("", [f"{prefix}{kebab}-", self.rmng_region]),
            environment={
                "RMNG_REGION": self.rmng_region,
                f"{function_name.upper()}_TOPIC": topic,
            },
        )
        # The rule invokes asynchronously, so a returned error is retried once by Lambda.
        limit_lambda_async_retries(function, purpose=f"{kebab}-failures", max_event_age=Duration.seconds(300))

        # No queue in front of the function: a Sidewalk fleet cannot produce the simultaneous surge a Wi-Fi fleet does after a network interruption. The error action fires only when the rule cannot hand the event to Lambda.
        error_log_group = create_iot_rule_log_group(
            self, f"Sidewalk{camel}RuleErrorLogGroup", rule_name=rule_name, logical_name=rule_logical_name)
        error_role = create_iot_rule_role(
            self, f"Sidewalk{camel}RuleErrorRole",
            role_name=f"{kebab}-rule-error",
            common_resources=common_resources,
            description=f"Role the Sidewalk {alias.replace('_', '-')} rule assumes to write its error action",
        )
        # Every deployment puts one of these in us-east-1, so the name carries the backend's region too.
        error_role.node.default_child.add_property_override(
            "RoleName", Fn.join("", [f"{prefix}{kebab}-rule-error-", self.rmng_region, "-", Aws.REGION]))
        error_role.add_to_policy(iam.PolicyStatement(
            actions=["logs:CreateLogStream", "logs:PutLogEvents"],
            resources=[error_log_group.log_group_arn + ":*"],
        ))

        rule = create_iot_topic_rule(
            self, f"Sidewalk{camel}Rule",
            rule_name=rule_name,
            logical_name=rule_logical_name,
            topic_rule_payload=iot.CfnTopicRule.TopicRulePayloadProperty(
                # The topic beside the whole message, which the handler checks. Only the destination role publishes to this rule's Basic Ingest topic: node and user policies grant $aws/rules only under rainmaker/nodes/<own id>. The FROM topic stays reachable through the broker for manual tests.
                sql=f"SELECT topic() AS topic, * AS {alias} FROM '{topic}'",
                aws_iot_sql_version="2016-03-23",
                description=f"Amazon Sidewalk {what} for this deployment",
                rule_disabled=False,
                actions=[iot.CfnTopicRule.ActionProperty(
                    lambda_=iot.CfnTopicRule.LambdaActionProperty(function_arn=function.function_arn),
                )],
                error_action=iot.CfnTopicRule.ActionProperty(
                    cloudwatch_logs=iot.CfnTopicRule.CloudwatchLogsActionProperty(
                        log_group_name=error_log_group.log_group_name,
                        role_arn=error_role.role_arn,
                    ),
                ),
            ),
        )
        rule.node.add_dependency(error_log_group)
        # A destination publishing to a rule that does not exist yet loses every message, so the rule comes first.
        destination.add_dependency(rule)

        # The rule invokes the function, so the function must allow it.
        function.add_permission(
            f"Sidewalk{camel}RuleInvoke",
            principal=iam.ServicePrincipal("iot.amazonaws.com"),
            source_arn=f"arn:aws:iot:{Aws.REGION}:{Aws.ACCOUNT_ID}:rule/{rule_name}",
        )
        return destination

    def _device_profile(self):
        """Makes sure a Sidewalk device profile exists and its id is in SSM in the deployment's region: the one SSM names, else the highest-numbered <prefix>sidewalk-profile-<region>-N, else a new <prefix>sidewalk-profile-<region>-1. CloudFormation's AWS::IoTWireless::DeviceProfile models LoRaWAN only, hence a custom resource."""
        role = iam.Role(
            self, "SidewalkDeviceProfileRole",
            role_name=Fn.join("", [f"{self.common_resources.prefix}sidewalk-device-profile-role-", self.rmng_region, "-", Aws.REGION]),
            assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
            managed_policies=[iam.ManagedPolicy.from_aws_managed_policy_name("service-role/AWSLambdaBasicExecutionRole")],
        )
        role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:ListDeviceProfiles", "iotwireless:CreateDeviceProfile"],
            resources=["*"],
        ))
        role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:GetDeviceProfile"],
            resources=[f"arn:aws:iotwireless:{Aws.REGION}:{Aws.ACCOUNT_ID}:DeviceProfile/*"],
        ))
        role.add_to_policy(iam.PolicyStatement(
            actions=["ssm:GetParameter", "ssm:PutParameter"],
            resources=[get_ssm_parameter_arn(SIDEWALK_DEVICE_PROFILE_PARAMETER, self.rmng_region)],
        ))
        role.node.default_child.override_logical_id(stable_logical_id("IAMRole", "sidewalk-device-profile"))

        fn = lambda_.Function(
            self, "SidewalkDeviceProfileFunction",
            runtime=lambda_.Runtime.PYTHON_3_12,
            handler="index.handler",
            role=role,
            code=lambda_.Code.from_inline(_DEVICE_PROFILE_CODE),
            timeout=Duration.seconds(60),
        )
        fn.node.default_child.override_logical_id(stable_logical_id("LambdaFunc", "sidewalk-device-profile"))

        resource = CustomResource(
            self, "SidewalkDeviceProfile",
            service_token=fn.function_arn,
            properties={
                "ParameterName": SIDEWALK_DEVICE_PROFILE_PARAMETER,
                "ParameterRegion": self.rmng_region,
                "Prefix": Fn.join("", [self.common_resources.prefix, DEVICE_PROFILE_NAME, self.rmng_region, "-"]),
            },
        )
        resource.node.default_child.override_logical_id(stable_logical_id("CustomResource", "sidewalk-device-profile"))
