# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

from aws_cdk import Stack, aws_iam as iam
from constructs import Construct

from app_common import (
    CommonResources,
    add_cors_options,
    create_base_lambda_role,
    create_cfn_api_method,
    create_lambda_function,
    get_or_create_api_resource,
)
from arn_utils import get_table_arn
from src.rmneo.stacks.base_res_constants import TABLE_NAMES


class UserCustomDataAPI(Construct):
    """GET, PATCH and DELETE on /v1/user/custom-data: the signed-in user's own custom data."""

    def __init__(self, scope: Construct, id: str, common_resources: CommonResources, **kwargs) -> None:
        super().__init__(scope, id, **kwargs)

        region = Stack.of(self).region
        function_name = "user_custom_data"
        role = create_base_lambda_role(self, function_name, common_resources)
        role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem"],
            resources=[get_table_arn(TABLE_NAMES['CUSTOM_DATA'], region)],
        ))
        self.user_custom_data_function = create_lambda_function(
            self, function_name, common_resources, lambda_role=role,
        )

        v1_parent_id = get_or_create_api_resource(
            self, "V1Resource", common_resources,
            common_resources.api_gateway_root_resource_id, "v1"
        )
        user_resource_id = get_or_create_api_resource(
            self, "V1UserResource", common_resources, v1_parent_id, "user"
        )
        custom_data_resource_id = get_or_create_api_resource(
            self, "UserCustomDataResource", common_resources, user_resource_id, "custom-data"
        )
        for method in ("GET", "PATCH", "DELETE"):
            create_cfn_api_method(
                self, f"UserCustomData{method.capitalize()}Method", common_resources,
                custom_data_resource_id, method, self.user_custom_data_function
            )
        add_cors_options(
            self, "UserCustomDataOptionsMethod", common_resources,
            custom_data_resource_id, allowed_methods=["GET", "PATCH", "DELETE"]
        )
