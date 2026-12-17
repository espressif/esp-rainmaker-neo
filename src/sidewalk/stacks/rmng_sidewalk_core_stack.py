# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

from aws_cdk import (
    Aws,
    CfnOutput,
    Stack,
    aws_iam as iam,
    aws_ssm as ssm,
)
from constructs import Construct
from transport_plugin import (
    TransportAliasIndex,
    TransportPlugin,
    grant_node_group_query,
    grant_node_record_read,
    grant_shadow_write,
)

from app_common import CommonResources, create_api_deployment
from arn_utils import get_table_arn
from src.rmneo.stacks.base_res_constants import (
    NODE_LIFECYCLE_HOOK_EVENTS,
    SSM_PARAMETERS,
    TABLE_NAMES,
)
from src.sidewalk.handlers.core import (
    DEPLOYMENT_TAG_KEY,
    SIDEWALK_REGION,
    SIDEWALK_TO_NODE_MAX_AGE,
    SIDEWALK_TRANSPORT,
    SidewalkCore,
)


class RMNGSidewalkCoreStack(Stack):
    """Amazon Sidewalk in the deployment's own region: the claim route, the plugin's hook and send Lambdas, and its by-alias index, which the from-node function in rmng-sidewalk-wireless queries.

    Reuses the shared API Gateway and its auth: it reads the API id and /v1 resource id from SSM, attaches /v1/sidewalk/claim to the existing /v1, then forces a stage redeploy so the new method goes live.
    """

    def __init__(self, scope: Construct, construct_id: str,
                 common_resources: CommonResources, **kwargs) -> None:
        super().__init__(scope, construct_id, **kwargs)
        self.common_resources = common_resources

        # Shared API Gateway references (published by rmng-base / rmng-core).
        common_resources.api_gateway_id = ssm.StringParameter.value_for_string_parameter(
            self, SSM_PARAMETERS['API_GATEWAY_ID'])
        v1_resource_id = ssm.StringParameter.value_for_string_parameter(
            self, SSM_PARAMETERS['API_GATEWAY_V1_RESOURCE_ID'])

        # The claim resolves its caller through the shared user-auth code, which needs these on every request; without them it panics with a 502.
        common_resources.esp_user_issuer = ssm.StringParameter.value_for_string_parameter(
            self, SSM_PARAMETERS['ESP_USER_ISSUER'])
        common_resources.home_app_client_id = ssm.StringParameter.value_for_string_parameter(
            self, SSM_PARAMETERS['HOME_APP_CLIENT_ID'])
        common_resources.esp_user_jwks = ssm.StringParameter.value_for_string_parameter(
            self, SSM_PARAMETERS['ESP_USER_JWKS'])
        common_resources.esp_admin_user_pool_id = ssm.StringParameter.value_for_string_parameter(
            self, SSM_PARAMETERS['ESP_ADMIN_USER_POOL_ID'])
        common_resources.esp_admin_user_pool_client_id = ssm.StringParameter.value_for_string_parameter(
            self, SSM_PARAMETERS['ESP_ADMIN_USER_POOL_CLIENT_ID'])
        common_resources.esp_admin_user_pool_jwks = ssm.StringParameter.value_for_string_parameter(
            self, SSM_PARAMETERS['ESP_ADMIN_USER_POOL_JWKS'])

        self.sidewalk_core = SidewalkCore(
            self, "SidewalkCore", common_resources,
            v1_resource_id=v1_resource_id,
        )

        self.alias_index = TransportAliasIndex(self, "AliasIndex", SIDEWALK_TRANSPORT, common_resources=common_resources)

        # As src/sidewalk/transport declares: the node-config-uploaded hook, no from_cloud, to-node messages dropped after ToNodeMaxAge.
        config_uploaded = NODE_LIFECYCLE_HOOK_EVENTS['NODE_CONFIG_UPLOADED']
        self.plugin = TransportPlugin(
            self, "Module", common_resources, SIDEWALK_TRANSPORT,
            hooks=[config_uploaded],
            from_cloud=False,
            group_control=True,
            to_node_max_age=SIDEWALK_TO_NODE_MAX_AGE,
        )
        # The config hook finds the node's group row by the node-id index, then reads it by key.
        hook_role = self.plugin.hook_roles[config_uploaded]
        grant_node_group_query(hook_role, self.region)
        hook_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:GetItem"],
            resources=[get_table_arn(TABLE_NAMES['GROUP_DEVICE_MAPPING'], self.region)],
        ))
        # The transport grant is Sidewalk's own: only this deployment's wireless devices, in us-east-1.
        self.plugin.send_role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:SendDataToWirelessDevice"],
            resources=[f"arn:aws:iotwireless:{SIDEWALK_REGION}:{Aws.ACCOUNT_ID}:WirelessDevice/*"],
            conditions={"StringEquals": {f"aws:ResourceTag/{DEPLOYMENT_TAG_KEY}": self.sidewalk_core.deployment_tag}},
        ))
        # The to-node function reads the node record for its device and config; a name or free-form write goes to the node's shadows from here, not over the radio.
        grant_node_record_read(self.plugin.send_role, self.region)
        grant_shadow_write(self.plugin.send_role, self.region)

        # Publish the claim method to the shared API's prod stage, which rmng-base owns and snapshotted before it existed.
        api_deploy = create_api_deployment(
            self, "SidewalkApiGatewayDeploy",
            api_id=common_resources.api_gateway_id,
            description="Auto-deploy sidewalk routes via CDK",
            logical_name="sidewalk-api-gateway-deploy",
        )
        api_deploy.node.add_dependency(self.sidewalk_core)

        # Availability flag only: outputs go to a world-readable bucket, so nothing with an id, an ARN or an endpoint belongs here.
        CfnOutput(
            self, "Sidewalk",
            value="true",
            description="Amazon Sidewalk is enabled on this deployment",
        )
