# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

from aws_cdk import (
    Aws,
    Duration,
    Stack,
    aws_iam as iam,
)
from constructs import Construct

from app_common import (
    CommonResources,
    create_base_lambda_role,
    create_lambda_function,
    limit_lambda_async_retries,
)
from arn_utils import get_table_arn
from src.rmneo.stacks.base_res_constants import (
    TABLE_NAMES,
    transport_to_node_function_pattern,
)

# A group control message older than this is not handed on: a failed hand-over is retried once, about a minute later, and a to-node message applied later than that surprises whoever sent it. Each member's write then meets its plugin's own staleness check.
GROUP_CONTROL_MAX_AGE_SECONDS = 120


class GroupControl(Construct):
    """Group and subgroup control for plugin nodes: rmng-group-control hands each plugin member its own parameter write to the plugin's to-node Lambda (docs/en/specs/group-control-feature.md section 3.6). Always deployed and idle until a broadcasting plugin installs its group control rules on the control topics, which is the plugin's construct's doing (cdk/utils/transport_plugin.py); core installs no rule. Direct nodes hear the broadcast themselves and are not touched."""

    def __init__(self, scope: Construct, id: str, common_resources: CommonResources, **kwargs) -> None:
        super().__init__(scope, id, **kwargs)
        region = Stack.of(self).region
        function_name = "group_control"
        role = create_base_lambda_role(self, function_name, common_resources)
        # The group's rows and the plugin's to-node Lambda; the plugin reads each member's config itself.
        role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:Query"],
            resources=[get_table_arn(TABLE_NAMES['GROUP_DEVICE_MAPPING'], region)],
        ))
        role.add_to_policy(iam.PolicyStatement(
            actions=["lambda:InvokeFunction"],
            resources=[f"arn:aws:lambda:{region}:{Aws.ACCOUNT_ID}:function:{transport_to_node_function_pattern()}"],
        ))

        self.function = create_lambda_function(
            self, function_name, common_resources,
            lambda_role=role,
            timeout=Duration.minutes(1),
        )
        limit_lambda_async_retries(
            self.function,
            purpose="group-control-failures",
            max_event_age=Duration.seconds(GROUP_CONTROL_MAX_AGE_SECONDS),
        )
