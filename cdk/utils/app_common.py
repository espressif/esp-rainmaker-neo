#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

import json
import os
import re
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path
from typing import NamedTuple

from aws_cdk import (
    ArnFormat,
    Aws,
    CustomResource,
    Duration,
    Fn,
    IResolvable,
    RemovalPolicy,
    Stack,
    Tags,
    aws_apigateway as apigateway,
    aws_apigatewayv2 as apigwv2,
    aws_cloudfront as cloudfront,
    aws_cognito as cognito,
    aws_ec2 as ec2,
    aws_ecs as ecs,
    aws_iam as iam,
    aws_iot as iot,
    aws_kms as kms,
    aws_lambda as lambda_,
    aws_lambda_event_sources as event_sources,
    aws_logs as logs,
    aws_s3 as s3,
    aws_s3_assets as s3_assets,
    aws_sqs as sqs,
    aws_ssm as ssm,
)
from constructs import Construct

from arn_utils import (
    get_api_gateway_invoke_arn,
    get_cloudfront_distribution_arn,
    get_lambda_integration_uri,
    get_ssm_parameter_arn,
    get_table_arn,
    get_user_pool_arn,
)

# The submodule's cdk_go/ (ManagedTable, GSI_MANAGED_BY_TAG_*, gsi_infra) is put on sys.path by
# cdk/apps/_bootstrap.py, which every CDK entry point imports before any repo-local module --
# so it is already there by the time this file loads. There used to be a second insert here
# pointing at <repo>/esp-cloud-common/cdk_go; the submodule is at src/esp-cloud-common, so that
# path never existed and the line only ever added a no-op sys.path entry. _bootstrap is the one
# place that sets this up; a second copy here would be a second place to get the path wrong.
from gsi_infra import ManagedTable as ManagedTable

# This module lives at <repo>/cdk/utils/, so every repo-relative path below is anchored here rather than counted out at each use.
REPO_ROOT = Path(__file__).resolve().parents[2]
# Lambda binaries are packaged from here; a synth test points it at stubs.
BUILD_DIR = REPO_ROOT / "build"


def get_rmng_inputs() -> dict:
    """Read operator-supplied deploy inputs from rmng-inputs.json (written by gather_stack_inputs.py).

    Keyed by Stackfile stack id, e.g. {"espuser-core": {"admin_emails": "..."}}. Returns {} when the
    file is absent or unreadable, so a CDK app falls back to its own defaults.
    """
    try:
        with open('rmng-inputs.json') as f:
            return json.load(f)
    except (FileNotFoundError, json.JSONDecodeError):
        return {}


# Logical-ID stabilisation
#
# stable_logical_id(resource_type, name) produces a CFN-safe (PascalCase alphanumeric) logical ID that is independent of construct path. Refactors that move constructs under different parents no longer trigger CFN-side resource replacement.
#
# Example:
#   stable_logical_id("DDBTable", "rmng-users")
#     → "DDBTableRmngUsers"
#   stable_logical_id("IAMRole", "admin_files_lambda_role")
#     → "IAMRoleAdminFilesLambdaRole"


def stable_logical_id(resource_type: str, name: str) -> str:
    # PascalCase each segment of `name` (split on non-alphanumerics), then concatenate.
    segments = re.split(r'[^a-zA-Z0-9]+', name)
    pascal_name = ''.join(seg[:1].upper() + seg[1:] for seg in segments if seg)
    return f"{resource_type}{pascal_name}"


def _read_rmng_version() -> str:
    """First non-empty line of the repo-root VERSION file, or 'unknown' if absent."""
    try:
        with open(REPO_ROOT / "VERSION") as f:
            for line in f:
                line = line.strip()
                if line:
                    return line
    except FileNotFoundError:
        pass
    return "unknown"


def apply_common_tags(app) -> None:
    """Tag every stack/resource: AppRegion (AWS_REGION) and RMNGVersion (from VERSION).

    Skipped when CDK_PUBLISH=true (publish/synth): published templates are region-agnostic, so a
    baked-in AppRegion would be wrong for whoever deploys them. Tags apply only on a real deploy.
    """
    Tags.of(app).add("RMNGVersion", _read_rmng_version())
    if os.environ.get("CDK_PUBLISH") != "true":
        Tags.of(app).add("AppRegion", os.environ.get("AWS_REGION", "unknown"))


class CommonResources:
    def __init__(self, api_gateway_id: str = None, api_gateway_root_resource_id: str = None, admin_api_resource_id: str = None, cognito_authorizer_id: str = None, prefix: str = ""):
        # CFn references to avoid cyclic dependencies
        self.api_gateway_id = api_gateway_id
        self.api_gateway_root_resource_id = api_gateway_root_resource_id
        self.admin_api_resource_id = admin_api_resource_id
        self.cognito_authorizer_id = cognito_authorizer_id
        # Project prefix prepended to physical AWS resource names owned by this stack.
        self.prefix = prefix
        # GSI orchestrator wiring (set by RMNGBaseStack on construction).
        self.gsi_state_machine_arn: str = None
        self.gsi_trigger_lambda_arn: str = None
        # Cache for API Gateway resources keyed by (parent_id, path_part, api_id)
        self._api_resource_cache = {}
        # Maps each created CfnResource's .ref token → its full URL path
        # ("v1/groups/{groupId}/subgroups"), used to produce stable, path-
        # independent logical IDs for resources and methods.
        self._api_resource_path_by_ref = {}

def lambda_log_group_arn(scope: Construct, aws_function_name: str) -> str:
    """ARN of `/aws/lambda/<aws_function_name>` and its streams, for a logging PolicyStatement.

    `aws_function_name` may end in `*` for functions whose physical name CloudFormation
    generates, where the exact name is not known at synth time.
    """
    return Stack.of(scope).format_arn(
        service="logs",
        resource="log-group",
        resource_name=f"/aws/lambda/{aws_function_name}:*",
        arn_format=ArnFormat.COLON_RESOURCE_NAME,
    )


def create_base_lambda_role(scope: Construct, lambda_name: str, common_resources: CommonResources = None) -> iam.Role:
    """Execution role for a Lambda. The logging grant is added by create_lambda_function, which
    is the first point that knows the physical function name the log group is derived from."""

    iam_role_name = None
    if common_resources is not None:
        kebab_replace = lambda_name.replace("_", "-")
        region = Stack.of(scope).region
        iam_role_name = f"{common_resources.prefix}{kebab_replace}-role-{region}"

    role = iam.Role(
        scope,
        lambda_name + "_lambda_role",
        role_name=iam_role_name,
        assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
    )

    # Stabilise the IAM role's logical ID. The inline DefaultPolicy auxiliary L1
    # remains path-derived (CDK aux L1 — refactor cost still applies if the
    # role's construct parent changes).
    stable_id = stable_logical_id("IAMRole", lambda_name + "_lambda_role")
    role.node.default_child.override_logical_id(stable_id)

    return role


def get_rmng_region() -> str:
    """The deployment's own region. deploy.sh sets AWS_REGION to the region each cdk invocation targets and RMNG_REGION to the backend's, so on a pass in another region (a skill stack's, Sidewalk's us-east-1) this returns the backend's."""
    return os.environ.get("RMNG_REGION") or os.environ.get("AWS_REGION", "us-east-1")


def common_api_policy(lambda_role: iam.Role, common_resources: CommonResources, region: str = Aws.REGION):
    """
    Add IAM policy for Cognito User Pool operations needed for authentication and authorization.
    This grants permissions to read user attributes from Cognito User Pool, which is required for:
    - user.NewContextWithAPIRequest() - to authenticate users and create request context
    - user.User.IsAdmin() - to check if a caller came through the admin pool
    
    Also grants permissions to read JWKS from SSM Parameter Store, which is required for:
    - cognito.NewCognitoService() - to fetch and parse JWKS for token validation
    
    Args:
        lambda_role: The IAM role to add the policy to
        common_resources: CommonResources object containing user pool IDs and JWKS parameter names
    """
    resources = []

    if common_resources and hasattr(common_resources, 'esp_admin_user_pool_id') and common_resources.esp_admin_user_pool_id:
        resources.append(get_user_pool_arn(common_resources.esp_admin_user_pool_id, region))
    
    # Only add policy if we have at least one user pool
    if resources:
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=[
                "cognito-idp:GetUser",
                "cognito-idp:AdminGetUser"
            ],
            resources=resources
        ))
    
    # Collect JWKS SSM parameter ARNs
    jwks_resources = []
    
    # Check for ESP user pool JWKS parameters
    if common_resources and hasattr(common_resources, 'esp_user_jwks') and common_resources.esp_user_jwks:
        jwks_param = common_resources.esp_user_jwks
        jwks_resources.append(get_ssm_parameter_arn(jwks_param, region))
        jwks_resources.append(f"arn:aws:ssm:{region}:{Aws.ACCOUNT_ID}:parameter{jwks_param}")
    
    if common_resources and hasattr(common_resources, 'esp_admin_user_pool_jwks') and common_resources.esp_admin_user_pool_jwks:
        admin_jwks_param = common_resources.esp_admin_user_pool_jwks
        jwks_arn = get_ssm_parameter_arn(admin_jwks_param, region)
        if jwks_arn not in jwks_resources:
            jwks_resources.append(jwks_arn)
            jwks_resources.append(f"arn:aws:ssm:{region}:{Aws.ACCOUNT_ID}:parameter{admin_jwks_param}")
    
    # RLOG: persistent log-level config read at Lambda cold start
    rlog_arn = f"arn:aws:ssm:{region}:{Aws.ACCOUNT_ID}:parameter/rmng/rlog/*"
    jwks_resources.append(rlog_arn)
    from src.rmneo.stacks.base_res_constants import TABLE_NAMES

    # Only add SSM policy if we have at least one SSM parameter
    if jwks_resources:
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=[
                "ssm:GetParameter"
            ],
            resources=jwks_resources
        ))

    # NewContextWithAPIRequest resolves an OIDC end-user caller by reading their
    # espuser-user-details row (GetItem by user_id); admins still resolve via Cognito.
    # Every end-user lambda needs this read now that end users are OIDC-federated.
    lambda_role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:GetItem"],
        resources=[get_table_arn(TABLE_NAMES['USER_DETAILS'], region)]
    ))

    # The RBAC checkpoint (rmneo/principal) resolves a device caller from the certificate its credential-provider session is named after.
    lambda_role.add_to_policy(iam.PolicyStatement(
        actions=["iot:ListPrincipalThings"],
        resources=[f"arn:aws:iot:{region}:{Aws.ACCOUNT_ID}:cert/*"]
    ))


def create_rest_api(scope: Construct, id: str, rest_api_name: str, description: str) -> apigateway.RestApi:
    """
    Create a REST API Gateway with standard CORS preflight options, throttling,
    and default 4XX/5XX CORS gateway responses.

    Args:
        scope: The CDK scope
        id: Unique construct identifier
        rest_api_name: Name of the REST API
        description: Description of the REST API

    Returns:
        The created RestApi
    """
    # Stabilise the RestApi L1. Aux L1s still path-derived:
    #   - Deployment, Stage (created because deploy=True)
    #   - Account (CloudWatch role wiring, created lazily by CDK)
    #   - CloudWatchRole (if logging is enabled at stack level)
    # The 3 CfnGatewayResponse L1s below are explicit L1s — their own override
    # is applied next to each.
    api = apigateway.RestApi(
        scope, id,
        rest_api_name=rest_api_name,
        description=description,
        deploy=True,
        default_cors_preflight_options=apigateway.CorsOptions(
            allow_credentials=False,
            allow_headers=[
                "Content-Type",
                "X-Amz-Date",
                "Authorization",
                "X-Api-Key",
                "X-Amz-Security-Token",
                "X-Amz-User-Agent",
                "X-Amz-Content-Sha256",
                "X-Requested-With"
            ],
            allow_methods=["GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE"],
            allow_origins=["*"],
            max_age=Duration.days(1)
        ),
        deploy_options=apigateway.StageOptions(
            stage_name="prod",
            throttling_rate_limit=2000,
            throttling_burst_limit=5000,
        ),
    )
    api.node.default_child.override_logical_id(stable_logical_id("ApiGwRest", id))
    # RestApi emits a "<id>Endpoint<hash>" output hardcoded to the execute-api URL.
    # It ignores any custom domain and duplicates ApiGatewayUrl/EspUserApiUrl, so drop it.
    api.node.try_remove_child("Endpoint")
    # Stabilise the auto-created Stage and Deployment too. Stage uniqueness on
    # AWS is (RestApi, StageName) — with the RestApi stable and StageName="prod"
    # fixed, a path-derived Stage logical ID would conflict on rename.
    # Deployment has no physical name but pinning it keeps diffs minimal.
    api.deployment_stage.node.default_child.override_logical_id(
        stable_logical_id("ApiGwStage", f"{id}-prod"))
    api.latest_deployment.node.default_child.override_logical_id(
        stable_logical_id("ApiGwDeployment", id))

    # Add gateway response for unauthorized requests
    unauthorized = apigateway.CfnGatewayResponse(
        scope, f"{id}UnauthorizedResponse",
        rest_api_id=api.rest_api_id,
        response_type="UNAUTHORIZED",
        response_parameters={
            "gatewayresponse.header.WWW-Authenticate": "'Bearer realm=\"Cognito\"'"
        },
        status_code="401"
    )
    unauthorized.override_logical_id(stable_logical_id("ApiGwResponse", f"{id}-unauthorized"))

    # Add CORS headers to default 4XX/5XX gateway responses so browsers
    # can read error details instead of seeing an opaque CORS failure
    default_4xx = apigateway.CfnGatewayResponse(
        scope, f"{id}Default4xxResponse",
        rest_api_id=api.rest_api_id,
        response_type="DEFAULT_4XX",
        response_parameters={
            "gatewayresponse.header.Access-Control-Allow-Origin": "'*'",
            "gatewayresponse.header.Access-Control-Allow-Headers": "'Content-Type,X-Amz-Date,Authorization,X-Api-Key,X-Amz-Security-Token'",
        },
    )
    default_4xx.override_logical_id(stable_logical_id("ApiGwResponse", f"{id}-default-4xx"))
    default_5xx = apigateway.CfnGatewayResponse(
        scope, f"{id}Default5xxResponse",
        rest_api_id=api.rest_api_id,
        response_type="DEFAULT_5XX",
        response_parameters={
            "gatewayresponse.header.Access-Control-Allow-Origin": "'*'",
            "gatewayresponse.header.Access-Control-Allow-Headers": "'Content-Type,X-Amz-Date,Authorization,X-Api-Key,X-Amz-Security-Token'",
        },
    )
    default_5xx.override_logical_id(stable_logical_id("ApiGwResponse", f"{id}-default-5xx"))

    return api


def create_lambda_layer(scope: Construct, id: str, layer_path: str, description: str) -> lambda_.LayerVersion:
    """
    Create a Lambda Layer from a local directory.

    Args:
        scope: The CDK scope
        id: Unique identifier for the layer
        layer_path: Absolute path to the layer's root directory. Layer content is
            owned by the consuming module, not by core, so the caller resolves the
            path (typically relative to its own __file__) instead of naming a
            directory under a core-owned layers/ folder.
        description: Description of the layer

    Returns:
        lambda_.LayerVersion: The created layer
    """
    layer = lambda_.LayerVersion(
        scope,
        id,
        code=lambda_.Code.from_asset(layer_path),
        compatible_runtimes=[lambda_.Runtime.PROVIDED_AL2023],
        compatible_architectures=[lambda_.Architecture.ARM_64],
        description=description
    )
    # Use `id` (caller-supplied, unique within scope) rather than the layer path
    # so that two consumers loading the same binary layer get distinct IDs.
    layer.node.default_child.override_logical_id(stable_logical_id("LambdaLayer", id))
    return layer

def create_lambda_log_group(
    scope: Construct,
    construct_id: str,
    *,
    purpose: str,
    aws_function_name: str,
    retention: logs.RetentionDays = logs.RetentionDays.ONE_WEEK,
) -> logs.LogGroup:
    """CDK-managed `/aws/lambda/<aws_function_name>` group to pass as Function(log_group=...).

    Replaces the deprecated `log_retention` prop, which capped retention via a LogRetention
    custom resource (a deploy-time Lambda) rather than a real CloudFormation resource.

    `purpose` seeds the logical ID and must be a literal string; `aws_function_name` may be a
    CDK token (the Alexa stack builds its name with Fn.join), which is why the two are separate.

    MIGRATION: a stack that already deployed this Lambda owns an unmanaged log group of the same
    name, and CloudFormation rejects the change set with AWS::EarlyValidation::ResourceExistenceCheck.
    Clear them first with scripts/delete_unmanaged_lambda_log_groups.py. `cdk deploy
    --import-existing-resources` does NOT work here: auto-import demands a DeletionPolicy of Retain
    or RetainExceptOnCreate, and RemovalPolicy.DESTROY below is deliberate — retaining would leave
    the group behind on `cdk destroy` and collide again on the next deploy. Retention is 7 days, so
    clearing costs at most a week of logs. See managed_log_group on create_lambda_function for the
    per-function opt-out.
    """
    log_group = logs.LogGroup(
        scope, construct_id,
        log_group_name=f"/aws/lambda/{aws_function_name}",
        retention=retention,
        removal_policy=RemovalPolicy.DESTROY,
    )
    log_group.node.default_child.override_logical_id(
        stable_logical_id("LambdaLogGrp", purpose))
    return log_group


def create_lambda_function(
    scope: Construct,
    function_name: str,
    common_resources: CommonResources,
    *,
    lambda_role: iam.Role = None,
    environment: dict = None,
    timeout: Duration = Duration.seconds(30),
    layers: list = None,
    region: str = None,
    aws_function_name: str = None,
    log_retention: logs.RetentionDays = logs.RetentionDays.ONE_WEEK,
    managed_log_group: bool = True,
) -> lambda_.Function:
    """Create a Lambda from build/{function_name}/.

    function_name is the purpose/binary name, used for asset path and construct id
    (passed verbatim). The deployed AWS Lambda name is `{common_resources.prefix}
    {function_name}` — the prefix is set when CommonResources is constructed
    (e.g., prefix="rmng-" in cdk/apps/rmng.py produces Lambda "rmng-hello_world" from
    purpose "hello_world").

    aws_function_name (optional) overrides the auto-derived AWS name. Used when
    the deployed name is a CDK token (e.g., Alexa Skill stack uses
    Fn.join("", ["rmng-alexa-alexa_skill_", rmng_region]) so the region is
    embedded via CloudFormation resolution).

    log_retention caps the /aws/lambda/<name> log group's retention (default 7
    days) so application log groups don't accumulate forever and inflate
    CloudWatch cost. Override per-lambda when a function genuinely needs longer
    history. CDK-managed custom resources (AwsCustomResource and provider
    frameworks; deploy-time only) are intentionally left at CloudWatch's
    never-expire default.

    managed_log_group=True (the default) declares the log group as a
    CloudFormation resource, which is the only way to enforce log_retention.
    Set it to False for a function whose /aws/lambda/<name> group already exists
    outside CloudFormation: CFN cannot create over an existing group and fails
    the deploy with 'already exists'. Lambda then auto-creates the group on first
    invocation and log_retention does not apply — logs never expire, so treat
    False as a temporary migration escape hatch, not a steady state.
    """

    # AWS-deployed Lambda physical name = <common_resources.prefix><purpose>
    # unless caller supplied an explicit aws_function_name (e.g., region-suffixed
    # Alexa name). `prefix` is set when CommonResources is constructed in the cdk/apps/ entry point.
    prefix = getattr(common_resources, "prefix", "") if common_resources else ""
    kebab_replace = function_name.replace("_", "-")
    resolved_aws_name = aws_function_name if aws_function_name is not None else f"{prefix}{kebab_replace}"

    if lambda_role is None:
        # Create role with function name
        lambda_role = create_base_lambda_role(scope, function_name, common_resources)

    # Replaces the AWSLambdaBasicExecutionRole managed policy, which granted these on `*`.
    # Applied here rather than in create_base_lambda_role because resolved_aws_name — and so
    # the log group name — is only known once aws_function_name has been defaulted.
    lambda_role.add_to_policy(
        iam.PolicyStatement(
            effect=iam.Effect.ALLOW,
            actions=["logs:CreateLogStream", "logs:PutLogEvents"],
            resources=[lambda_log_group_arn(scope, resolved_aws_name)],
        )
    )


    # Use stack's deployment region for IAM policy ARNs (SSM, Cognito, DynamoDB are region-scoped).
    # This avoids mismatch when AWS_REGION env differs from actual deployment region.
    policy_region = region if region is not None else Stack.of(scope).region

    # Add common API policy for authentication and authorization
    common_api_policy(lambda_role, common_resources, policy_region)

    if environment is None:
        environment = {}

    base_env = {
        "AWS_ACCOUNT_ID": Aws.ACCOUNT_ID,
        # rmng-core sets the first-party list; other stacks pin the ESP User client alone.
        "USER_CLIENT_ID": (getattr(common_resources, 'first_party_client_ids', None) or getattr(common_resources, 'home_app_client_id', None) or "") if common_resources else "",
        "USER_JWKS_PARA_NAME": common_resources.esp_user_jwks if common_resources and hasattr(common_resources, 'esp_user_jwks') and common_resources.esp_user_jwks else "",
        "ADMIN_USER_POOL_ID": common_resources.esp_admin_user_pool_id if common_resources and hasattr(common_resources, 'esp_admin_user_pool_id') and common_resources.esp_admin_user_pool_id else "",
        "ADMIN_USER_POOL_CLIENT_ID": common_resources.esp_admin_user_pool_client_id if common_resources and hasattr(common_resources, 'esp_admin_user_pool_client_id') and common_resources.esp_admin_user_pool_client_id else "",
        "ADMIN_USER_POOL_JWKS_PARA_NAME": common_resources.esp_admin_user_pool_jwks if common_resources and hasattr(common_resources, 'esp_admin_user_pool_jwks') and common_resources.esp_admin_user_pool_jwks else "",
        "USER_ISSUER": common_resources.esp_user_issuer if common_resources and hasattr(common_resources, 'esp_user_issuer') and common_resources.esp_user_issuer else "",
    }
    # Allow caller to override environment variables
    base_env.update(environment)
    binary_path = str(BUILD_DIR / function_name)

    # Create the Lambda function with the binary directory as an asset
    lambda_props = {
        "function_name": resolved_aws_name,
        "handler": "bootstrap",
        "code": lambda_.Code.from_asset(path=binary_path),
        "runtime": lambda_.Runtime.PROVIDED_AL2023,
        "architecture": lambda_.Architecture.ARM_64,
        "memory_size": 128,
        "timeout": timeout,
        "role": lambda_role,
        "environment": base_env,
    }

    # Omitting log_group entirely (rather than passing None) leaves the Lambda service to
    # create /aws/lambda/<name> implicitly, which is what makes the opt-out collision-free.
    if managed_log_group:
        lambda_props["log_group"] = create_lambda_log_group(
            scope, f"{function_name}_log_group",
            purpose=function_name,
            aws_function_name=resolved_aws_name,
            retention=log_retention,
        )

    if layers:
        lambda_props["layers"] = layers

    func = lambda_.Function(scope, function_name, **lambda_props)
    # Stabilise the Lambda function's logical ID. Auxiliary L1s that the L2
    # Function construct creates and that still use path-derived logical IDs:
    #   - EventInvokeConfig (if onSuccess/onFailure configured)
    #   - Version, Alias (if versioning configured)
    # The lambda's own IAM role logical ID is stabilised separately by
    # create_base_lambda_role when the caller doesn't pass lambda_role=.
    func.node.default_child.override_logical_id(stable_logical_id("LambdaFunc", function_name))
    return func


def limit_lambda_async_retries(
    function: lambda_.Function,
    *,
    purpose: str,
    max_event_age: Duration,
    retry_attempts: int = 1,
) -> None:
    """Bound how long and how often Lambda retries an async-invoked function; Lambda's own default is 2 retries over 6 hours. `purpose` seeds the EventInvokeConfig's logical id and must be a literal."""
    function.configure_async_invoke(
        max_event_age=max_event_age,
        retry_attempts=retry_attempts,
    )
    # Keyed on (function, $LATEST), a composite with a fixed component, so it is pinned like the function.
    function.node.find_child("EventInvokeConfig").node.default_child.override_logical_id(
        stable_logical_id("LambdaEventInvokeConfig", purpose))


@dataclass
class SqsLambdaInfra:
    """Result of setup_sqs_lambda_infra. The IoT topic rule that fans out events to
    `queue` should use `rule_action` and `error_action`, and call add_resource_dependency for
    each entry in `dependencies` to ensure the rule's roles exist first.
    `error_role` is the IAM role assumed by IoT for the CloudWatch Logs error action;
    callers that need to grant iam:PassRole (e.g. the iot-event-mode admin lambda
    when calling ReplaceTopicRule) need both `iot_rule_role` and this role."""
    queue: sqs.Queue
    dlq: sqs.Queue
    rule_action: iot.CfnTopicRule.ActionProperty
    error_action: iot.CfnTopicRule.ActionProperty
    error_role: iam.Role
    dependencies: list


def setup_sqs_lambda_infra(
    scope: Construct,
    name_prefix: str,
    construct_id_prefix: str,
    *,
    lambda_function: lambda_.Function,
    lambda_role: iam.Role,
    iot_rule_role: iam.Role,
    delivery_delay: Duration = None,
) -> SqsLambdaInfra:
    """Wire a Standard SQS queue (with DLQ) as a batch event source for `lambda_function`,
    and prepare an IoT topic-rule action that publishes to that queue plus a CloudWatch
    Logs error action for the rule.

    The caller owns the IoT rule itself (SQL/topic differs per use site) and the
    `iot_rule_role`; this function adds sqs:SendMessage to it. Use the returned
    `rule_action`, `error_action`, and `dependencies` when building the rule.

    Names: queue=f"{name_prefix}-queue", dlq=f"{name_prefix}-dlq",
    log group=f"IoTRules/{construct_id_prefix}".

    delivery_delay: how long SQS holds new messages before they become visible.
    Use this instead of an in-lambda sleep when the handler needs a grace period
    (e.g. presence_event_handler waits for a reconnect's DynamoDB write to land).
    """
    dlq = sqs.Queue(
        scope, f"{construct_id_prefix}DLQ",
        queue_name=f"{name_prefix}-dlq",
        retention_period=Duration.days(14),
    )
    dlq.node.default_child.override_logical_id(
        stable_logical_id("SQSQueue", f"{name_prefix}-dlq"))
    queue_kwargs = dict(
        queue_name=f"{name_prefix}-queue",
        visibility_timeout=Duration.minutes(3),
        dead_letter_queue=sqs.DeadLetterQueue(max_receive_count=3, queue=dlq),
    )
    if delivery_delay is not None:
        queue_kwargs["delivery_delay"] = delivery_delay
    queue = sqs.Queue(scope, f"{construct_id_prefix}Queue", **queue_kwargs)
    queue.node.default_child.override_logical_id(
        stable_logical_id("SQSQueue", f"{name_prefix}-queue"))

    lambda_role.add_to_policy(iam.PolicyStatement(
        actions=[
            "sqs:ReceiveMessage",
            "sqs:DeleteMessage",
            "sqs:GetQueueAttributes",
        ],
        resources=[queue.queue_arn],
    ))

    iot_rule_role.add_to_policy(iam.PolicyStatement(
        actions=["sqs:SendMessage"],
        resources=[queue.queue_arn],
    ))

    # Lambda::EventSourceMapping has no physical name → safe to move across files (CFN delete-create, no "already exists" conflict).
    lambda_function.add_event_source(
        event_sources.SqsEventSource(
            queue,
            batch_size=10,
            max_batching_window=Duration.seconds(1),
            report_batch_item_failures=True,
        )
    )

    error_log_group = logs.LogGroup(
        scope, f"{construct_id_prefix}IoTRuleLogGroup",
        log_group_name=f"IoTRules/{construct_id_prefix}",
        retention=logs.RetentionDays.ONE_WEEK,
        removal_policy=RemovalPolicy.DESTROY,
    )
    error_log_group.node.default_child.override_logical_id(
        stable_logical_id("LogGrp", f"iot-rules-{construct_id_prefix}"))
    # Inline DefaultPolicy aux L1 still path-derived.
    error_role = iam.Role(
        scope, f"{construct_id_prefix}IoTRuleErrorRole",
        assumed_by=iam.ServicePrincipal("iot.amazonaws.com"),
        description="Role for IoT rule error logging",
    )
    error_role.node.default_child.override_logical_id(
        stable_logical_id("IAMRole", f"{construct_id_prefix}-iot-rule-error-role"))
    error_role.add_to_policy(iam.PolicyStatement(
        actions=["logs:CreateLogStream", "logs:PutLogEvents"],
        resources=[error_log_group.log_group_arn],
    ))

    rule_action = iot.CfnTopicRule.ActionProperty(
        sqs=iot.CfnTopicRule.SqsActionProperty(
            queue_url=queue.queue_url,
            role_arn=iot_rule_role.role_arn,
            use_base64=False,
        )
    )
    error_action = iot.CfnTopicRule.ActionProperty(
        cloudwatch_logs=iot.CfnTopicRule.CloudwatchLogsActionProperty(
            log_group_name=error_log_group.log_group_name,
            role_arn=error_role.role_arn,
        )
    )

    return SqsLambdaInfra(
        queue=queue,
        dlq=dlq,
        rule_action=rule_action,
        error_action=error_action,
        error_role=error_role,
        dependencies=[iot_rule_role.node.default_child, error_role.node.default_child],
    )


def create_s3_bucket(scope: Construct, id: str, common_resources: CommonResources, purpose: str,
                     public: bool = False, **bucket_kwargs) -> s3.Bucket:
    """Create a general-purpose S3 bucket. Physical name prefix is composed as
    `{common_resources.prefix}{purpose}` and AWS appends `-<account>-<region>-an`
    via the Account-Regional Namespace opt-in, which is also what makes the name
    globally unique — callers must not hand-roll an account/region suffix.

    `public=True` lifts only the two *policy* blocks so a resource-policy grant to AnyPrincipal takes effect; ACL-based public access stays blocked either way.

    `bucket_kwargs` passes through to `s3.Bucket`, overriding the defaults below,
    so a caller can supply e.g. its own `block_public_access`.
    """
    bucket_name_prefix = f"{common_resources.prefix}{purpose}"
    bucket_kwargs.setdefault("block_public_access", s3.BlockPublicAccess(
        block_public_acls=True,       # reject public-read ACLs on new objects
        ignore_public_acls=True,      # ignore any public ACL already set
        block_public_policy=False,    # allow the AnyPrincipal bucket policy
        restrict_public_buckets=False,  # let that policy actually serve anonymous reads
    ) if public else s3.BlockPublicAccess.BLOCK_ALL)
    # Safe for public buckets: read via the REST endpoint, not the website endpoint.
    bucket_kwargs.setdefault("enforce_ssl", True)
    bucket_kwargs.setdefault("removal_policy", RemovalPolicy.DESTROY)
    bucket_kwargs.setdefault("auto_delete_objects", True)
    bucket_kwargs.setdefault("encryption", s3.BucketEncryption.S3_MANAGED)
    bucket = s3.Bucket(scope, id, **bucket_kwargs)
    
    # Opt into S3 Account-Regional Namespace via L1 escape hatch.
    # aws-cdk-lib 2.198 predates the 2025 feature and has no native kwargs for
    # BucketNamePrefix / BucketNamespace; remove once CDK is bumped.
    cfn_bucket = bucket.node.default_child
    cfn_bucket.add_property_override("BucketNamePrefix", bucket_name_prefix)
    cfn_bucket.add_property_override("BucketNamespace", "account-regional")
    cfn_bucket.add_property_deletion_override("BucketName")
    cfn_bucket.override_logical_id(stable_logical_id("S3Bucket", bucket_name_prefix))
    bucket.rmng_bucket_name_prefix = bucket_name_prefix
    # Pin Custom::S3AutoDeleteObjects — its Delete handler empties the bucket.
    auto_delete = bucket.node.try_find_child("AutoDeleteObjectsCustomResource")
    if auto_delete is not None:
        auto_delete.node.default_child.override_logical_id(
            stable_logical_id("CustomS3AutoDelete", bucket_name_prefix))
    # Pin BucketPolicy — PutBucketPolicy + DeleteBucketPolicy on rename strips
    # the bucket's policy silently.
    pin_s3_bucket_policy(bucket)
    return bucket


def pin_s3_bucket_policy(bucket: s3.Bucket) -> None:
    """Pin the bucket's S3::BucketPolicy logical ID; idempotent, since a grant or OAC creates the policy only after create_s3_bucket has run."""
    policy = bucket.node.try_find_child("Policy")
    if policy is not None:
        policy.node.default_child.override_logical_id(
            stable_logical_id("S3BucketPolicy", bucket.rmng_bucket_name_prefix))


def create_kms_signing_key(
    scope: Construct,
    id: str,
    *,
    alias_name: str,
    description: str,
    key_spec: kms.KeySpec,
    removal_policy: RemovalPolicy = RemovalPolicy.DESTROY,
) -> kms.Key:
    """Create an asymmetric SIGN_VERIFY KMS key with a separate Alias, both logical-ID pinned.

    Signing keys cannot be regenerated, so a path-derived logical ID would let a construct move
    replace the live key with a new one and every signature already issued stops verifying; the
    pinned ID prevents that. Defaults to DESTROY, which schedules deletion within the KMS pending
    window on stack teardown.

    `alias_name` is the bare alias (no `alias/` prefix) and doubles as the logical-ID input, so the
    IDs track the physical alias rather than the construct path. Key rotation is not enabled:
    unsupported for asymmetric keys.
    """
    key = kms.Key(
        scope, id,
        description=description,
        key_spec=key_spec,
        key_usage=kms.KeyUsage.SIGN_VERIFY,
        enable_key_rotation=False,
        removal_policy=removal_policy,
    )
    key.node.default_child.override_logical_id(stable_logical_id("KMSKey", alias_name))
    alias = kms.Alias(
        scope, f"{id}Alias",
        alias_name=f"alias/{alias_name}",
        target_key=key,
    )
    alias.node.default_child.override_logical_id(stable_logical_id("KMSAlias", alias_name))
    return key


def create_iot_rule_log_group(
    scope: Construct,
    construct_id: str,
    *,
    rule_name: str,
    logical_name: str = None,
) -> logs.LogGroup:
    """Create a CloudWatch LogGroup for an IoT topic rule's error action.
    Physical name is `iot-rules/<rule_name>` (globally-unique per region) so the
    logical ID is stabilised to avoid 'already exists' on refactor.
    `logical_name` (default `rule_name`) seeds the logical ID and must be a literal when `rule_name` is a token.
    """
    log_group = logs.LogGroup(
        scope, construct_id,
        log_group_name=f"iot-rules/{rule_name}",
        retention=logs.RetentionDays.ONE_WEEK,
        removal_policy=RemovalPolicy.DESTROY,
    )
    log_group.node.default_child.override_logical_id(
        stable_logical_id("LogGrp", f"iot-rules/{logical_name or rule_name}"))
    return log_group


def create_sqs_dlq(
    scope: Construct,
    construct_id: str,
    *,
    queue_name: str,
    retention: Duration = Duration.days(14),
) -> sqs.Queue:
    """Create a standalone dead-letter queue with a stable logical ID, e.g. an on-failure destination for a stream event source."""
    dlq = sqs.Queue(scope, construct_id, queue_name=queue_name, retention_period=retention)
    dlq.node.default_child.override_logical_id(stable_logical_id("SQSQueue", queue_name))
    return dlq


def create_sqs_queue_with_dlq(
    scope: Construct,
    construct_id: str,
    *,
    queue_name: str,
    visibility_timeout: Duration,
    max_receive_count: int = 3,
    dlq_retention: Duration = Duration.days(14),
) -> sqs.Queue:
    """Create a Standard SQS queue paired with a DLQ. Names are
    `<queue_name>` and `<queue_name>-dlq` (the helper strips a trailing
    '-queue' before adding '-dlq' so `orders-queue` → `orders-dlq`). Both logical
    IDs are stabilised.
    """
    dlq_base = queue_name[:-len("-queue")] if queue_name.endswith("-queue") else queue_name
    dlq_name = f"{dlq_base}-dlq"
    dlq = sqs.Queue(
        scope, f"{construct_id}DLQ",
        queue_name=dlq_name,
        retention_period=dlq_retention,
    )
    dlq.node.default_child.override_logical_id(stable_logical_id("SQSQueue", dlq_name))
    queue = sqs.Queue(
        scope, construct_id,
        queue_name=queue_name,
        visibility_timeout=visibility_timeout,
        dead_letter_queue=sqs.DeadLetterQueue(max_receive_count=max_receive_count, queue=dlq),
    )
    queue.node.default_child.override_logical_id(stable_logical_id("SQSQueue", queue_name))
    return queue


def create_iot_rule_role(
    scope: Construct,
    construct_id: str,
    *,
    role_name: str,
    common_resources: CommonResources,
    description: str = None,
) -> iam.Role:
    """Create an IAM role for an AWS IoT topic rule (assumed_by iot.amazonaws.com).
    Caller adds policies via `.add_to_policy(...)`. The inline DefaultPolicy
    auxiliary L1 (created when the caller adds policies) stays path-derived.
    """
    region = Stack.of(scope).region
    role = iam.Role(
        scope, construct_id,
        role_name=f"{common_resources.prefix}{role_name}-{region}",
        assumed_by=iam.ServicePrincipal("iot.amazonaws.com"),
        description=description,
    )
    role.node.default_child.override_logical_id(stable_logical_id("IAMRole", role_name))
    return role


def create_iot_topic_rule(
    scope: Construct,
    id: str,
    *,
    rule_name: str,
    topic_rule_payload: iot.CfnTopicRule.TopicRulePayloadProperty,
    logical_name: str = None,
) -> iot.CfnTopicRule:
    """Create an AWS IoT topic rule with a stable logical ID derived from `rule_name`.
    `rule_name` is the AWS-required snake_case identifier (e.g. `node_connected_rule`).
    `logical_name` (default `rule_name`) seeds the logical ID and must be a literal when `rule_name` is a token.
    """
    rule = iot.CfnTopicRule(
        scope, id,
        rule_name=rule_name,
        topic_rule_payload=topic_rule_payload,
    )
    rule.override_logical_id(stable_logical_id("IoTTopicRule", logical_name or rule_name))
    return rule


def create_iot_role_alias(
    scope: Construct,
    id: str,
    *,
    role_alias: str,
    role_arn: str,
) -> iot.CfnRoleAlias:
    """Create an AWS IoT role alias with a stable logical ID derived from `role_alias`.
    `role_alias` is consumed by device firmware via the IoT Credential Provider URL
    `/role-aliases/<alias>/credentials` — treat it as a fielded public contract.
    """
    alias = iot.CfnRoleAlias(
        scope, id,
        role_alias=role_alias,
        role_arn=role_arn,
    )
    alias.override_logical_id(stable_logical_id("IoTRoleAlias", role_alias))
    return alias


def create_cognito_authorizer(
    scope: Construct,
    id: str,
    *,
    authorizer_name: str,
    user_pool_arn: str,
    rest_api_id: str,
) -> apigateway.CfnAuthorizer:
    """Create a Cognito User Pool authorizer for an API Gateway REST API with a
    stable logical ID derived from `authorizer_name`.
    """
    auth = apigateway.CfnAuthorizer(
        scope, id,
        rest_api_id=rest_api_id,
        type="COGNITO_USER_POOLS",
        name=authorizer_name,
        identity_source="method.request.header.Authorization",
        provider_arns=[user_pool_arn],
    )
    auth.override_logical_id(stable_logical_id("ApiGwAuthorizer", authorizer_name))
    return auth


def create_http_api(
    scope: Construct,
    id: str,
    *,
    api_name: str,
    cors_preflight: apigwv2.CorsPreflightOptions = None,
) -> apigwv2.HttpApi:
    """Create an HTTP API Gateway v2 with a stable logical ID derived from `api_name`.
    The auto-created `$default` Stage is stabilised too — Stage uniqueness is
    (HttpApi, StageName) and StageName="$default" is fixed, so a path-derived
    Stage logical ID would conflict on rename.
    """
    api = apigwv2.HttpApi(scope, id, api_name=api_name, cors_preflight=cors_preflight)
    api.node.default_child.override_logical_id(stable_logical_id("ApiGwV2Api", api_name))
    api.default_stage.node.default_child.override_logical_id(
        stable_logical_id("ApiGwV2Stage", f"{api_name}-default"))
    return api


def create_cognito_user_pool(
    scope: Construct,
    id: str,
    *,
    user_pool_name: str,
    **kwargs,
) -> cognito.UserPool:
    """Create a Cognito user pool with a stable logical ID derived from
    user_pool_name (the globally-unique pool name like "rmng-user-pool").
    Extra kwargs are forwarded to cognito.UserPool (e.g. sign_in_aliases,
    password_policy, mfa, account_recovery, etc.).

    Settings shared by every RMNG pool (removal policy, email/phone sign-in
    aliasing, auto-verification, verification messages) are applied as
    defaults; pass the kwarg explicitly to override.
    """
    kwargs.setdefault("removal_policy", RemovalPolicy.DESTROY)
    kwargs.setdefault("auto_verify", cognito.AutoVerifiedAttrs(email=True, phone=True))
    kwargs.setdefault("keep_original", cognito.KeepOriginalAttrs(email=True, phone=True))
    kwargs.setdefault("user_verification", cognito.UserVerificationConfig(
        email_subject="Verify your email",
        email_body="Your verification code is {####}",
        email_style=cognito.VerificationEmailStyle.CODE,
        sms_message="Your verification code is {####}",
    ))
    kwargs.setdefault("sign_in_aliases", cognito.SignInAliases(email=True, phone=True))
    kwargs.setdefault("sign_in_case_sensitive", False)
    kwargs.setdefault("password_policy", cognito.PasswordPolicy(
        min_length=8,
        require_uppercase=True,
        require_lowercase=True,
        require_digits=True,
        require_symbols=True,
    ))
    kwargs.setdefault("mfa", cognito.Mfa.OPTIONAL)
    kwargs.setdefault("mfa_second_factor", cognito.MfaSecondFactor(sms=True, otp=True))
    pool = cognito.UserPool(scope, id, user_pool_name=user_pool_name, **kwargs)
    pool.node.default_child.override_logical_id(stable_logical_id("CognitoUserPool", user_pool_name))
    return pool


def create_cognito_user_pool_client(
    scope: Construct,
    id: str,
    *,
    user_pool: cognito.IUserPool,
    user_pool_client_name: str,
    **kwargs,
) -> cognito.UserPoolClient:
    """Create a Cognito user pool client with a stable logical ID derived from
    user_pool_client_name (e.g. "rmng-user-pool-client").

    Settings shared by every RMNG client (non-enumerating error responses,
    password/SRP auth flows, writable standard attributes) are applied as
    defaults; pass the kwarg explicitly to override.
    """
    kwargs.setdefault("prevent_user_existence_errors", True)
    kwargs.setdefault("auth_flows", cognito.AuthFlow(user_password=True, user_srp=True))
    kwargs.setdefault("write_attributes", cognito.ClientAttributes().with_standard_attributes(
        address=True, birthdate=True, email=True, family_name=True, fullname=True,
        gender=True, given_name=True, locale=True, middle_name=True, nickname=True,
        phone_number=True, preferred_username=True, profile_page=True, profile_picture=True,
        timezone=True, website=True,
    ))
    kwargs.setdefault("enable_token_revocation", True)
    kwargs.setdefault("access_token_validity", Duration.hours(1))
    kwargs.setdefault("id_token_validity", Duration.hours(1))
    client = cognito.UserPoolClient(
        scope, id,
        user_pool=user_pool,
        user_pool_client_name=user_pool_client_name,
        **kwargs,
    )
    client.node.default_child.override_logical_id(
        stable_logical_id("CognitoUserPoolClient", user_pool_client_name))
    return client


def create_cognito_user_pool_domain(
    scope: Construct,
    id: str,
    *,
    user_pool: cognito.IUserPool,
    domain_prefix: str,
    **kwargs,
) -> cognito.UserPoolDomain:
    """Create a Cognito user pool domain (Cognito-hosted prefix style)
    with a stable logical ID derived from the construct ``id``.

    Note: ``domain_prefix`` typically embeds ``scope.account``/``scope.region``
    tokens, whose stringified counters shift between synths. Feeding it into
    ``stable_logical_id`` produced logical IDs that drifted on every synth
    (e.g. ``…TokenAWSAccountId7TokenAWSRegion11`` → ``…TokenAWSAccountId9TokenAWSRegion13``),
    which in turn made CloudFormation see an Add + Remove pair with the same
    physical domain name on every redeploy and fail ``ResourceExistenceCheck``.
    We base the logical ID on the caller-provided ``id`` instead, which is a
    plain ASCII string and stable across synths.
    """
    domain = user_pool.add_domain(id, cognito_domain=cognito.CognitoDomainOptions(
        domain_prefix=domain_prefix,
    ), **kwargs)
    # add_domain returns a UserPoolDomain L2 whose default_child is CfnUserPoolDomain.
    # We pin the logical ID to the construct `id` (a plain ASCII string) instead
    # of `domain_prefix` because the prefix embeds CDK tokens for account/region
    # whose stringified counter shifts every synth and broke redeploys with
    # `ResourceExistenceCheck`.
    domain.node.default_child.override_logical_id(
        stable_logical_id("CognitoUserPoolDomain", id))
    return domain


def add_http_api_routes(
    http_api: apigwv2.HttpApi,
    *,
    path: str,
    methods: list,
    integration,
) -> list:
    """Add routes to an HTTP API gateway v2 and stabilise each returned route's
    logical ID using `<path>-<method>`. Wraps `http_api.add_routes(...)`.
    """
    routes = http_api.add_routes(path=path, methods=methods, integration=integration)
    for method, route in zip(methods, routes, strict=True):
        route.node.default_child.override_logical_id(
            stable_logical_id("ApiGwV2Route", f"{path}-{method.value}")
        )
    return routes


def create_ssm_string_parameter(
    scope: Construct,
    id: str,
    *,
    parameter_name: str,
    string_value: str,
    description: str = None,
) -> ssm.StringParameter:
    """Create an SSM string parameter with a stable logical ID derived from
    `parameter_name` (the globally-unique SSM path, e.g. `/rmng/base/api-gateway-id`).
    """
    param = ssm.StringParameter(
        scope, id,
        parameter_name=parameter_name,
        string_value=string_value,
        description=description,
    )
    param.node.default_child.override_logical_id(stable_logical_id("SSMParam", parameter_name))
    return param


def create_write_once_secret(scope: Construct, id: str, *, parameter_name: str, physical_id: str) -> None:
    """Generate a random secret into a SecureString SSM parameter on first deploy. Writes only when the parameter is absent, so a redeploy never rotates it, and the value never enters a template."""
    stack = Stack.of(scope)
    param_arn = f"arn:aws:ssm:{stack.region}:{stack.account}:parameter{parameter_name}"
    seed_fn = lambda_.Function(
        scope, f"{id}Function",
        runtime=lambda_.Runtime.PYTHON_3_12,
        handler="index.handler",
        timeout=Duration.seconds(60),
        code=lambda_.Code.from_inline("""
import secrets, boto3, urllib3

http = urllib3.PoolManager()
PARAM = "%s"
PHYSICAL_ID = "%s"

def send(event, context, status):
    import json
    body = json.dumps({
        "Status": status, "Reason": "See CloudWatch " + context.log_stream_name,
        "PhysicalResourceId": PHYSICAL_ID, "StackId": event["StackId"],
        "RequestId": event["RequestId"], "LogicalResourceId": event["LogicalResourceId"],
    }).encode("utf-8")
    http.request("PUT", event["ResponseURL"], body=body, headers={"content-type": ""})

def handler(event, context):
    try:
        if event["RequestType"] != "Delete":
            ssm = boto3.client("ssm")
            try:
                ssm.get_parameter(Name=PARAM, WithDecryption=True)
            except ssm.exceptions.ParameterNotFound:
                ssm.put_parameter(Name=PARAM, Value=secrets.token_urlsafe(48), Type="SecureString")
        send(event, context, "SUCCESS")
    except Exception as e:
        print("seed secret error:", e)
        send(event, context, "FAILED")
""" % (parameter_name, physical_id)),  # noqa: UP031 - the handler source is full of braces, so .format would need every one escaped
    )
    seed_fn.add_to_role_policy(iam.PolicyStatement(
        actions=["ssm:GetParameter", "ssm:PutParameter"],
        resources=[param_arn],
    ))
    CustomResource(scope, id, service_token=seed_fn.function_arn)


# CloudFormation re-invokes a custom resource only when its properties change, but the
# discovery handlers below must observe what is attached in AWS *now*: custom domains are
# created out-of-band by misc/scripts/custom_domains.py and the documented flow is
# "attach the domains, then redeploy so the stacks discover and publish them". A fresh
# per-synth salt in every discovery resource's properties turns each deploy into an
# Update, so the handlers re-run and stale hostnames/URLs cannot survive a redeploy.
# The handlers ignore the property itself.
_DISCOVERY_SALT = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


_API_DEPLOYMENT_CODE = """
import json
import time
import boto3
import cfnresponse
from botocore.config import Config

# createDeployment is rate-limited per account-region, and every stack that adds routes to the
# shared REST API redeploys its prod stage. Those stacks are independent of each other, so the
# deploy sweep runs them concurrently and their calls land together. Adaptive mode rides out the
# TooManyRequestsException throttle the same way the domain-discovery handler does.
_RETRY = Config(retries={'max_attempts': 10, 'mode': 'adaptive'})

# A throttle is not the only way these collide: API Gateway rejects a createDeployment while
# another deployment on the same API is still in flight, and that ConflictException is not
# something botocore retries. Backing off and re-trying is correct — the other stack's
# deployment finishing does not make ours unnecessary, it only means we have to queue behind it.
_CONFLICT_ATTEMPTS = 12
_CONFLICT_BACKOFF = 10

# createDeployment snapshots every method on the API, and CloudFormation attaches a sibling stack's integration only after creating its method, so this BadRequest clears once that stack catches up.
_PENDING_INTEGRATION = 'No integration defined for method'


def handler(event, context):
    try:
        if event['RequestType'] == 'Delete':
            # The stage outlives any one stack's routes; deleting a deployment record here
            # would be at best a no-op and at worst would strand the stage.
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {})
            return

        props = event['ResourceProperties']
        client = boto3.client('apigateway', config=_RETRY)

        last_error = None
        for attempt in range(_CONFLICT_ATTEMPTS):
            try:
                result = client.create_deployment(
                    restApiId=props['RestApiId'],
                    stageName=props['StageName'],
                    description=props['Description'],
                )
                cfnresponse.send(event, context, cfnresponse.SUCCESS,
                                 {'DeploymentId': result['id']},
                                 physicalResourceId=props['PhysicalId'])
                return
            except (client.exceptions.ConflictException, client.exceptions.BadRequestException) as exc:
                if isinstance(exc, client.exceptions.BadRequestException) and _PENDING_INTEGRATION not in str(exc):
                    raise
                last_error = exc
                print('createDeployment retrying (attempt %d/%d): %s'
                      % (attempt + 1, _CONFLICT_ATTEMPTS, exc))
                time.sleep(_CONFLICT_BACKOFF)

        raise last_error
    except Exception as exc:
        print('createDeployment failed: %s' % exc)
        cfnresponse.send(event, context, cfnresponse.FAILED, {'Error': str(exc)})
"""


def create_api_deployment(scope, id: str, *, api_id: str, description: str,
                          logical_name: str, stage_name: str = "prod"):
    """Redeploy the shared REST API's stage so this stack's routes go live.

    RestApi(deploy=True) in the base stack snapshots its deployment before any other stack's
    methods exist and owns the stage, so every stack that adds routes has to force a fresh
    deployment. CfnDeployment with stage_name is unreliable here — it conflicts with the
    base stack's stage and CloudFormation can silently fail to reassociate it, leaving you to
    press "Deploy API" in the console — so this calls the SDK directly.

    Deliberately not cr.AwsCustomResource: several stacks do this to the *same* API and the
    deploy sweep runs them concurrently, which needs throttle- and conflict-aware retries that
    AwsCustomResource gives no way to configure. See _API_DEPLOYMENT_CODE.

    ``description`` is what shows up against the deployment in the console; a per-synth
    timestamp is appended here so every deploy is an Update and the routes are always
    republished. Returns the CustomResource, so callers can add_dependency() the constructs
    whose methods must exist first.
    """
    shared_id = "ApiDeploymentShared"
    stack = Stack.of(scope)
    fn = stack.node.try_find_child(shared_id)
    if fn is None:
        role = iam.Role(
            stack, f"{shared_id}Role",
            assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
            managed_policies=[
                iam.ManagedPolicy.from_aws_managed_policy_name(
                    "service-role/AWSLambdaBasicExecutionRole"),
            ],
        )
        role.node.default_child.override_logical_id(
            stable_logical_id("IAMRole", "api-deployment"))
        role.add_to_policy(iam.PolicyStatement(
            actions=["apigateway:POST"],
            resources=["arn:aws:apigateway:*::/restapis/*/deployments"],
        ))
        role.add_to_policy(iam.PolicyStatement(
            actions=["apigateway:PATCH"],
            resources=[f"arn:aws:apigateway:*::/restapis/*/stages/{stage_name}"],
        ))

        fn = lambda_.Function(
            stack, shared_id,
            runtime=lambda_.Runtime.PYTHON_3_12,
            handler="index.handler",
            role=role,
            code=lambda_.Code.from_inline(_API_DEPLOYMENT_CODE),
            # _CONFLICT_ATTEMPTS * _CONFLICT_BACKOFF, plus room for the call itself.
            timeout=Duration.seconds(180),
        )
        fn.node.default_child.override_logical_id(
            stable_logical_id("LambdaFunc", "api-deployment"))

    resource = CustomResource(
        scope, id,
        service_token=fn.function_arn,
        properties={
            "RestApiId": api_id,
            "StageName": stage_name,
            "Description": f"{description}: {_DISCOVERY_SALT}",
            "PhysicalId": f"{logical_name}-{_DISCOVERY_SALT}",
        },
    )
    resource.node.default_child.override_logical_id(
        stable_logical_id("CustomResource", logical_name))
    return resource


_API_DOMAIN_DISCOVERY_CODE = """
import json
import boto3
import cfnresponse
from botocore.config import Config

# GetDomainNames/GetBasePathMappings hit API Gateway's account-region control plane, and the api + mcp discovery custom resources across stacks call it concurrently during a parallel deploy, self-throttling to TooManyRequestsException. Adaptive mode adds a client-side rate limiter plus exponential backoff with jitter, and the higher attempt cap rides out the throttle instead of failing the stack after the default 4 retries.
_RETRY = Config(retries={'max_attempts': 10, 'mode': 'adaptive'})

def _rest_mappings(api_id):
    # Yields (domain, base_path) for every custom domain mapping of api_id, lazily so a caller can stop at the first.
    client = boto3.client('apigateway', config=_RETRY)
    for page in client.get_paginator('get_domain_names').paginate():
        for item in page.get('items', []):
            candidate = item['domainName']
            try:
                mappings = client.get_base_path_mappings(domainName=candidate)
            except client.exceptions.NotFoundException:
                continue
            for mapping in mappings.get('items', []):
                if mapping.get('restApiId') == api_id:
                    raw_path = mapping.get('basePath', '')
                    yield candidate, ('' if raw_path in ('(none)', None) else raw_path)

def _http_mappings(api_id):
    client = boto3.client('apigatewayv2', config=_RETRY)
    next_token = None
    while True:
        kwargs = {'MaxResults': '500'}
        if next_token:
            kwargs['NextToken'] = next_token
        page = client.get_domain_names(**kwargs)
        for item in page.get('Items', []):
            candidate = item['DomainName']
            try:
                mappings = client.get_api_mappings(DomainName=candidate)
            except client.exceptions.NotFoundException:
                continue
            for mapping in mappings.get('Items', []):
                if mapping.get('ApiId') == api_id:
                    yield candidate, mapping.get('ApiMappingKey', '') or ''
        next_token = page.get('NextToken')
        if not next_token:
            return

def _only_mapping(mappings, api_id):
    # The issuer is derived from this mapping, so picking one of several would let AWS's listing order decide every token's iss.
    found = list(mappings)
    if len(found) > 1:
        names = ', '.join(f'{d}/{p}' if p else d for d, p in found)
        raise Exception(f'API {api_id} has more than one custom domain mapping ({names}), so its issuer is ambiguous; keep exactly one')
    return found[0] if found else ('', '')

def handler(event, context):
    # Log the raw event first - carries ResponseURL, which unstick_custom_resource.py needs if this hangs.
    print("CR_EVENT " + json.dumps(event))
    # Echo the existing PhysicalResourceId so Update/Delete stay in place.
    physical_id = event.get('PhysicalResourceId')
    try:
        if event['RequestType'] in ['Create', 'Update']:
            props = event['ResourceProperties']
            api_id = props['ApiId']
            default_url = props['DefaultUrl']
            resource_path = props.get('ResourcePath', '')
            mappings = _rest_mappings(api_id) if props['ApiType'] == 'REST' else _http_mappings(api_id)
            if props.get('IsIssuer') == 'true':
                domain_name, base_path = _only_mapping(mappings, api_id)
            else:
                domain_name, base_path = next(mappings, ('', ''))
            print(f'Discovered domain={domain_name!r} base_path={base_path!r}')
            # Resolve the fallback here rather than with a CfnCondition: CloudFormation
            # forbids referencing resource attributes from the Conditions block.
            execute_api_url = default_url.rstrip('/')
            if domain_name:
                # base_path is empty for a root mapping, so no trailing slash.
                url = 'https://' + domain_name + ('/' + base_path if base_path else '')
            else:
                url = execute_api_url
            resource = url + resource_path
            # The execute-api name stays accepted so tokens minted before a domain was mapped keep working.
            audiences = ','.join(dict.fromkeys([execute_api_url + resource_path, resource]))
            cfnresponse.send(event, context, cfnresponse.SUCCESS,
                             {'Url': url, 'Resource': resource, 'Audiences': audiences}, physical_id)
        else:
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {}, physical_id)
    except Exception as e:
        print(f'Error: {str(e)}')
        cfnresponse.send(event, context, cfnresponse.FAILED, {}, physical_id)
"""


class DiscoveredApi(NamedTuple):
    """An API's addresses as discovered at deploy time; ``resource`` and ``audiences`` are its RFC 8707 names."""
    # The custom domain's URL with its base path when one is mapped, else the execute-api URL; no trailing slash.
    url: str
    # The name clients request: url plus any resource path.
    resource: str
    # Comma-separated names an access token's aud may carry: the execute-api name and, when mapped, the domain's.
    audiences: str


def discover_api_custom_domain(
    scope: Construct,
    id: str,
    *,
    name: str,
    api_id: str,
    api_type: str,
    default_url: str,
    resource_path: str = "",
    is_issuer: bool = False,
) -> DiscoveredApi:
    """Discover the custom domain mapped to an API Gateway API at deploy time.

    ``resource_path`` is appended to both RFC 8707 names, e.g. "/v1/mcp" for a server whose resource is a path on its API.

    Discovery is used instead of a CfnParameter because a parameter the installer
    forgets to re-supply reverts to its default, which would silently drop the
    custom domain from outputs on upgrade. ``api_type`` is "REST" or "HTTP".

    ``is_issuer`` marks ``url`` as the API's issuer, so the deploy fails when more than one custom domain is mapped to it; otherwise the first domain found is used. One mapping "sso.example.com" under "auth" -> "https://sso.example.com/auth"; none -> the execute-api URL.
    """
    if api_type not in ("REST", "HTTP"):
        raise ValueError(f"api_type must be 'REST' or 'HTTP', got {api_type!r}")

    shared_id = "ApiCustomDomainDiscoveryShared"
    stack = Stack.of(scope)
    fn = stack.node.try_find_child(shared_id)
    if fn is None:
        role = iam.Role(
            stack, f"{shared_id}Role",
            assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
            managed_policies=[
                iam.ManagedPolicy.from_aws_managed_policy_name(
                    "service-role/AWSLambdaBasicExecutionRole"),
            ],
        )
        role.node.default_child.override_logical_id(
            stable_logical_id("IAMRole", "api-custom-domain-discovery"))
        role.add_to_policy(iam.PolicyStatement(
            actions=["apigateway:GET"],
            resources=["arn:aws:apigateway:*::/domainnames", "arn:aws:apigateway:*::/domainnames/*"],
        ))

        fn = lambda_.Function(
            stack, shared_id,
            runtime=lambda_.Runtime.PYTHON_3_12,
            handler="index.handler",
            role=role,
            code=lambda_.Code.from_inline(_API_DOMAIN_DISCOVERY_CODE),
            timeout=Duration.seconds(120),
        )
        fn.node.default_child.override_logical_id(
            stable_logical_id("LambdaFunc", "api-custom-domain-discovery"))

    properties = {"ApiId": api_id, "ApiType": api_type, "DefaultUrl": default_url,
                  "ResourcePath": resource_path, "RediscoverOn": _DISCOVERY_SALT}
    if is_issuer:
        properties["IsIssuer"] = "true"

    resource = CustomResource(scope, id, service_token=fn.function_arn, properties=properties)
    resource.node.default_child.override_logical_id(stable_logical_id("CustomResource", name))

    # The handler applies the fallback and returns the final URLs. CloudFormation
    # forbids referencing resource attributes from the Conditions block, so this cannot
    # be a CfnCondition on the discovered domain.
    return DiscoveredApi(resource.get_att_string("Url"),
                         resource.get_att_string("Resource"),
                         resource.get_att_string("Audiences"))


_CLIENT_RESOURCES_CODE = """
import json
import time
import boto3
import cfnresponse
from botocore.exceptions import ClientError


def _table(name):
    return boto3.resource('dynamodb').Table(name)


def _api_names(grant):
    \"\"\"Every name the API accepts, its resource first; a grant without Audiences is its resource alone: {Resource: D, Audiences: "E,D"} -> [D, E].\"\"\"
    audiences = [a for a in (grant.get('Audiences') or '').split(',') if a]
    return list(dict.fromkeys([grant['Resource']] + audiences))


def _changes(row, api_names, resource, make_default):
    \"\"\"What granting an API adds to a client row, never removing or replacing: ({}, [D, E], D, True) -> allowed [D, E], default D.\"\"\"
    changes = {}
    allowed = list(row.get('allowed_resources') or [])
    missing = [name for name in api_names if name not in allowed]
    if missing:
        changes['allowed_resources'] = allowed + missing
    if make_default and not row.get('default_resource'):
        changes['default_resource'] = resource
    return changes


def _grant(table, client_id, api_names, resource, make_default):
    \"\"\"False when the client does not exist. The write is conditioned on the row's updated_at, which every registry write moves, so an edit made in between is reread rather than lost.\"\"\"
    for _ in range(5):
        row = table.get_item(Key={'client_id': client_id}, ConsistentRead=True).get('Item')
        if row is None:
            return False
        changes = _changes(row, api_names, resource, make_default)
        if not changes:
            return True
        changes['updated_at'] = int(time.time())
        names = {'#' + attr: attr for attr in changes}
        values = {':' + attr: value for attr, value in changes.items()}
        if 'updated_at' in row:
            guard = '#updated_at = :seen_updated_at'
            values[':seen_updated_at'] = row['updated_at']
        else:
            guard = 'attribute_not_exists(#updated_at)'
        try:
            table.update_item(
                Key={'client_id': client_id},
                UpdateExpression='SET ' + ', '.join(f'#{attr} = :{attr}' for attr in changes),
                ExpressionAttributeNames=names,
                ExpressionAttributeValues=values,
                ConditionExpression='attribute_exists(client_id) AND ' + guard,
            )
            return True
        except ClientError as e:
            if e.response['Error']['Code'] != 'ConditionalCheckFailedException':
                raise
    raise Exception(client_id + ' kept changing while its resources were granted')


def handler(event, context):
    # Log the raw event first - carries ResponseURL, which unstick_custom_resource.py needs if this hangs.
    print("CR_EVENT " + json.dumps(event))
    physical_id = event.get('PhysicalResourceId')
    try:
        if event['RequestType'] in ['Create', 'Update']:
            props = event['ResourceProperties']
            grants = props['Grants']
            # An unresolved name would register a resource no request can ever name.
            for g in grants:
                if not g['Resource']:
                    raise Exception('no resource to grant ' + g['ClientId'])
            table = _table(props['TableName'])
            # A client an operator deleted is reported, not re-created without its secret.
            skipped = [g['ClientId'] for g in grants
                       if not _grant(table, g['ClientId'], _api_names(g), g['Resource'], g['Default'] == 'true')]
            print(f'Granted {len(grants) - len(skipped)}, skipped {skipped}')
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {'Skipped': ','.join(skipped)}, physical_id)
        else:
            # Removing a resource is an operator's decision, so deleting the stack takes none away.
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {}, physical_id)
    except Exception as e:
        print(f'Error: {str(e)}')
        cfnresponse.send(event, context, cfnresponse.FAILED, {}, physical_id)
"""


def grant_client_resources(scope: Construct, id: str, *, name: str, table_name: str, grants: list) -> CustomResource:
    """Add an API's RFC 8707 names to registered OAuth clients once the API is discovered.

    ``grants`` is [(client_id, api, make_default)] with ``api`` a DiscoveredApi: the client gets every name in ``api.audiences`` (split by the handler, as it is a token until deploy) and ``api.resource`` as its default when ``make_default``. A name is only ever added, and a client's default is set only when it has none, so an operator's own entries survive every deploy. Re-runs whenever a granted name changes, e.g. when a custom domain is mapped.
    """
    stack = Stack.of(scope)
    shared_id = "ClientResourceGrantShared"
    fn = stack.node.try_find_child(shared_id)
    if fn is None:
        role = iam.Role(
            stack, f"{shared_id}Role",
            assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
            managed_policies=[
                iam.ManagedPolicy.from_aws_managed_policy_name(
                    "service-role/AWSLambdaBasicExecutionRole"),
            ],
        )
        role.node.default_child.override_logical_id(
            stable_logical_id("IAMRole", "client-resource-grant"))
        role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:GetItem", "dynamodb:UpdateItem"],
            resources=[get_table_arn(table_name, stack.region)],
        ))

        fn = lambda_.Function(
            stack, shared_id,
            runtime=lambda_.Runtime.PYTHON_3_12,
            handler="index.handler",
            role=role,
            code=lambda_.Code.from_inline(_CLIENT_RESOURCES_CODE),
            timeout=Duration.seconds(60),
        )
        fn.node.default_child.override_logical_id(
            stable_logical_id("LambdaFunc", "client-resource-grant"))

    resource = CustomResource(
        scope, id,
        service_token=fn.function_arn,
        properties={
            "TableName": table_name,
            "Grants": [{"ClientId": client_id, "Resource": api.resource, "Audiences": api.audiences,
                        "Default": "true" if make_default else "false"}
                       for client_id, api, make_default in grants],
        },
    )
    resource.node.default_child.override_logical_id(stable_logical_id("CustomResource", name))
    return resource


# Creates each client in the Clients property, and on an existing one fills in only the declared fields, redirects and scopes it lacks.
_SEED_OAUTH_CLIENTS_CODE = """
import json, os, time, secrets, boto3, urllib3
from botocore.exceptions import ClientError

http = urllib3.PoolManager()
SECRET_PARAMS = json.loads(os.environ["SECRET_PARAMS"])
# Stored as string sets, which the redirect registration ADDs to; a list there would make that fail.
SET_FIELDS = ("redirect_uris", "post_logout_redirect_uris")

def _table():
    # The Lambda runs in the target region, so boto3 resolves it from AWS_REGION.
    return boto3.resource("dynamodb").Table(os.environ["TABLE_NAME"])

def _ssm():
    return boto3.client("ssm")

def send(event, context, status):
    body = json.dumps({
        "Status": status, "Reason": "See CloudWatch " + context.log_stream_name,
        "PhysicalResourceId": "seed-oauth-clients", "StackId": event["StackId"],
        "RequestId": event["RequestId"], "LogicalResourceId": event["LogicalResourceId"],
    }).encode("utf-8")
    http.request("PUT", event["ResponseURL"], body=body, headers={"content-type": ""})

def _fill_in(table, declared, declares_scopes):
    # if_not_exists: a value already on the row, whoever set it, is never replaced. Redirects are a set and scopes a list the seed only adds to.
    sets = [f for f in SET_FIELDS if declared.get(f)]
    row = table.get_item(Key={"client_id": declared["client_id"]}, ConsistentRead=True).get("Item", {})
    # A row written outside the registry API can hold these as a list, which ADD cannot extend; it gets the union back as a set, if no registry write moved updated_at since the read.
    listed = [f for f in sets if isinstance(row.get(f), list)]
    added = [f for f in sets if f not in listed]
    # A client that declares its scopes gets back the ones it lacks after its stored list, under the same updated_at guard; a defaulted client's scopes stay if_not_exists.
    stored_scopes = list(row.get("scopes") or [])
    missing_scopes = [s for s in declared["scopes"] if s not in stored_scopes]
    rewritten = listed + (["scopes"] if declares_scopes and "scopes" in row and missing_scopes else [])
    fields = [f for f in declared if f != "client_id" and f not in SET_FIELDS and f not in rewritten]
    assignments = [f"#{f} = if_not_exists(#{f}, :{f})" for f in fields] + [f"#{f} = :{f}" for f in rewritten]
    names = {"#" + f: f for f in fields + sets + rewritten}
    values = {":" + f: declared[f] for f in fields}
    values.update({":" + f: set(row[f]) | set(declared[f]) for f in listed})
    values.update({":" + f: set(declared[f]) for f in added})
    if "scopes" in rewritten:
        values[":scopes"] = stored_scopes + missing_scopes
    condition = "attribute_exists(client_id)"
    if rewritten:
        names["#updated_at"] = "updated_at"
        assignments.append("#updated_at = :now")
        values[":now"] = int(time.time())
        if "updated_at" in row:
            condition += " AND #updated_at = :seen_updated_at"
            values[":seen_updated_at"] = row["updated_at"]
        else:
            condition += " AND attribute_not_exists(#updated_at)"
    expression = "SET " + ", ".join(assignments)
    if added:
        expression += " ADD " + ", ".join(f"#{f} :{f}" for f in added)
    table.update_item(
        Key={"client_id": declared["client_id"]},
        UpdateExpression=expression,
        ExpressionAttributeNames=names,
        ExpressionAttributeValues=values,
        ConditionExpression=condition,
    )

def handler(event, context):
    # Log the raw event first - carries ResponseURL, which unstick_custom_resource.py needs if this hangs.
    print("CR_EVENT " + json.dumps(event))
    try:
        if event["RequestType"] != "Delete":
            table = _table()
            now = int(time.time())
            for c in json.loads(event["ResourceProperties"]["Clients"]):
                declared = dict(c)
                declares_scopes = "scopes" in declared
                declared.setdefault("scopes", ["openid", "email", "phone", "profile"])
                item = dict(declared, created_at=now, updated_at=now)
                for f in SET_FIELDS:
                    if f in item:
                        item[f] = set(item[f])
                # Confidential clients get a generated plaintext secret (retrievable via list get_secret).
                if item["client_type"] == "confidential":
                    item["secret"] = secrets.token_urlsafe(32)
                try:
                    table.put_item(Item=item, ConditionExpression="attribute_not_exists(client_id)")
                except ClientError as e:
                    if e.response["Error"]["Code"] != "ConditionalCheckFailedException":
                        raise
                    _fill_in(table, declared, declares_scopes)
            # The registry holds the secret; this copy is how an operator gets it into an assistant's console, refreshed whenever the seed runs. A confidential client with no secret is a stale row the seed never fills in, so it fails loudly rather than write an empty secret, which SSM rejects with an opaque error.
            for cid, param in SECRET_PARAMS.items():
                secret = table.get_item(Key={"client_id": cid}).get("Item", {}).get("secret", "")
                if not secret:
                    raise Exception(cid + " has no secret; delete the stale row so it is re-seeded as confidential")
                _ssm().put_parameter(Name=param, Value=secret, Type="SecureString", Overwrite=True)
        send(event, context, "SUCCESS")
    except Exception as e:
        print("seed error:", e)
        send(event, context, "FAILED")
"""


def seed_oauth_clients(scope: Construct, id: str, *, name: str, table_name: str, clients: list,
                       secret_params: dict | None = None) -> CustomResource:
    """Create the OAuth clients a stack owns in the ESP User registry; an existing client only gains the declared fields and redirects it lacks, so a re-deploy never replaces an admin's value.

    A client that declares scopes regains its declared scopes on every seed run, so an operator may add scopes to it but not remove them; any other client's scopes are never touched.

    ``secret_params`` names the SecureString each confidential client's secret is handed over in: {"rainmaker-neo-alexa-client": "/rmng/alexa/esp-user-client-secret"}. Re-runs whenever a declared client changes.
    """
    stack = Stack.of(scope)
    secret_params = secret_params or {}
    clients_json = json.dumps(clients, sort_keys=True)
    role = iam.Role(
        scope, f"{id}Role",
        assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
        managed_policies=[
            iam.ManagedPolicy.from_aws_managed_policy_name(
                "service-role/AWSLambdaBasicExecutionRole"),
        ],
    )
    role.node.default_child.override_logical_id(stable_logical_id("IAMRole", name))
    role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:PutItem", "dynamodb:GetItem", "dynamodb:UpdateItem"],
        resources=[get_table_arn(table_name, stack.region)],
    ))
    if secret_params:
        role.add_to_policy(iam.PolicyStatement(
            actions=["ssm:PutParameter"],
            resources=[get_ssm_parameter_arn(param, stack.region) for param in secret_params.values()],
        ))

    fn = lambda_.Function(
        scope, f"{id}Function",
        runtime=lambda_.Runtime.PYTHON_3_12,
        handler="index.handler",
        role=role,
        timeout=Duration.seconds(120),
        environment={"TABLE_NAME": table_name, "SECRET_PARAMS": json.dumps(secret_params)},
        code=lambda_.Code.from_inline(_SEED_OAUTH_CLIENTS_CODE),
    )
    fn.node.default_child.override_logical_id(stable_logical_id("LambdaFunc", name))

    resource = CustomResource(
        scope, id,
        service_token=fn.function_arn,
        properties={
            # A property rather than an environment variable, which Lambda caps at 4 KB for all of them together, and every client's logo is near 2 KB.
            "Clients": clients_json,
            # Bump when the handler changes, so deployments whose clients are unchanged re-run it.
            "SeedVersion": 5,
        },
    )
    resource.node.default_child.override_logical_id(stable_logical_id("CustomResource", name))
    return resource


def create_oauth_client(scope: Construct, id: str, *, name: str, table_name: str, client: dict,
                        secret_param: str, api: DiscoveredApi) -> CustomResource:
    """Create one confidential client a stack owns, hand its secret over in the SecureString ``secret_param``, and make ``api`` its default, so a deployment without that stack carries no client."""
    seed = seed_oauth_clients(scope, id, name=name, table_name=table_name, clients=[client],
                              secret_params={client["client_id"]: secret_param})
    grant = grant_client_resources(scope, f"{id}Resources", name=f"{name}-resources", table_name=table_name,
                                   grants=[(client["client_id"], api, True)])
    grant.node.add_dependency(seed)
    return seed


_IOT_DOMAIN_DISCOVERY_CODE = """
import json
import boto3
import cfnresponse

def handler(event, context):
    # Log the raw event first - carries ResponseURL, which unstick_custom_resource.py needs if this hangs.
    print("CR_EVENT " + json.dumps(event))
    # Echo the existing PhysicalResourceId so Update/Delete stay in place.
    physical_id = event.get('PhysicalResourceId')
    try:
        if event['RequestType'] in ['Create', 'Update']:
            props = event['ResourceProperties']
            service_type = props['ServiceType']
            default_endpoint = props['DefaultEndpoint']
            client = boto3.client('iot')
            domain_name = ''
            marker = None
            while True:
                kwargs = {'serviceType': service_type}
                if marker:
                    kwargs['marker'] = marker
                page = client.list_domain_configurations(**kwargs)
                for item in page.get('domainConfigurations', []):
                    name = item['domainConfigurationName']
                    detail = client.describe_domain_configuration(domainConfigurationName=name)
                    if detail.get('domainType') != 'CUSTOMER_MANAGED':
                        continue
                    if detail.get('domainConfigurationStatus') != 'ENABLED':
                        continue
                    domain_name = detail.get('domainName', '')
                    if domain_name:
                        break
                marker = page.get('nextMarker')
                if domain_name or not marker:
                    break
            print(f'Discovered {service_type} domain={domain_name!r}')
            # Fallback resolved here; CloudFormation forbids referencing resource
            # attributes from the Conditions block.
            cfnresponse.send(event, context, cfnresponse.SUCCESS,
                             {'DomainName': domain_name,
                              'Endpoint': domain_name or default_endpoint}, physical_id)
        else:
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {}, physical_id)
    except Exception as e:
        print(f'Error: {str(e)}')
        cfnresponse.send(event, context, cfnresponse.FAILED, {}, physical_id)
"""


def discover_iot_custom_domain(
    scope: Construct,
    id: str,
    *,
    name: str,
    service_type: str,
    default_endpoint: str,
) -> tuple:
    """Discover the IoT custom domain for ``service_type``, at deploy time.

    Returns ``(custom_domain, endpoint)`` where ``custom_domain`` is "" when no
    enabled customer-managed domain configuration exists and ``endpoint`` then falls
    back to ``default_endpoint`` (the AWS-assigned ATS hostname).

    ``service_type`` must be "DATA" (the MQTT data endpoint); see the check below.

    NOTE: devices must trust the custom domain's server certificate. Firmware that
    pins the AWS-managed CA will fail to connect to a custom domain, so changing the
    device-facing hostname is a fleet-wide firmware concern, not just DNS.
    """
    # Only DATA is accepted: IoT rejects createDomainConfiguration for every other
    # serviceType ("CreateDomainConfiguration only supports DATA Service Type"), despite
    # the SDK model also listing CREDENTIAL_PROVIDER and JOBS. Discovery for those would
    # always find nothing.
    if service_type != "DATA":
        raise ValueError(
            f"IoT custom domains support only serviceType 'DATA', got {service_type!r}")

    shared_id = "IotCustomDomainDiscoveryShared"
    stack = Stack.of(scope)
    fn = stack.node.try_find_child(shared_id)
    if fn is None:
        role = iam.Role(
            stack, f"{shared_id}Role",
            assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
            managed_policies=[
                iam.ManagedPolicy.from_aws_managed_policy_name(
                    "service-role/AWSLambdaBasicExecutionRole"),
            ],
        )
        role.node.default_child.override_logical_id(
            stable_logical_id("IAMRole", "iot-custom-domain-discovery"))
        role.add_to_policy(iam.PolicyStatement(
            actions=["iot:ListDomainConfigurations", "iot:DescribeDomainConfiguration"],
            resources=["*"],
        ))

        fn = lambda_.Function(
            stack, shared_id,
            runtime=lambda_.Runtime.PYTHON_3_12,
            handler="index.handler",
            role=role,
            code=lambda_.Code.from_inline(_IOT_DOMAIN_DISCOVERY_CODE),
            timeout=Duration.seconds(120),
        )
        fn.node.default_child.override_logical_id(
            stable_logical_id("LambdaFunc", "iot-custom-domain-discovery"))

    resource = CustomResource(
        scope, id,
        service_token=fn.function_arn,
        properties={"ServiceType": service_type,
                    "DefaultEndpoint": default_endpoint,
                    "RediscoverOn": _DISCOVERY_SALT},
    )
    resource.node.default_child.override_logical_id(stable_logical_id("CustomResource", name))

    return (resource.get_att_string("DomainName"),
            resource.get_att_string("Endpoint"))


_COGNITO_DOMAIN_DISCOVERY_CODE = """
import json
import boto3
import cfnresponse

def handler(event, context):
    # Log the raw event first - carries ResponseURL, which unstick_custom_resource.py needs if this hangs.
    print("CR_EVENT " + json.dumps(event))
    # Echo the existing PhysicalResourceId so Update/Delete stay in place.
    physical_id = event.get('PhysicalResourceId')
    try:
        if event['RequestType'] in ['Create', 'Update']:
            props = event['ResourceProperties']
            pool = boto3.client('cognito-idp').describe_user_pool(
                UserPoolId=props['UserPoolId'])['UserPool']
            # Absent (not empty) while the pool uses the Cognito-hosted prefix domain.
            domain_name = pool.get('CustomDomain') or ''
            print('Discovered custom domain=' + repr(domain_name))
            # A custom domain is already fully qualified, so the Cognito-hosted suffix
            # must NOT be appended to it. Resolved here because CloudFormation forbids
            # referencing resource attributes from the Conditions block.
            host = domain_name or props['DefaultHost']
            cfnresponse.send(event, context, cfnresponse.SUCCESS,
                             {'DomainName': domain_name, 'OAuthHost': host}, physical_id)
        else:
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {}, physical_id)
    except Exception as e:
        print('Error: ' + str(e))
        cfnresponse.send(event, context, cfnresponse.FAILED, {}, physical_id)
"""


def discover_cognito_custom_domain(
    scope: Construct,
    id: str,
    *,
    name: str,
    user_pool_id: str,
    prefix_domain: str,
) -> tuple:
    """Return (custom_domain, oauth_host) for a user pool, resolved at deploy time.

    custom_domain is "" when the pool still uses the Cognito-hosted prefix domain;
    oauth_host then falls back to <prefix>.auth.<region>.amazoncognito.com. Uses
    describeUserPool rather than a CfnParameter so the value tracks what is actually
    configured in AWS and cannot be lost on upgrade.
    """
    shared_id = "CognitoCustomDomainDiscoveryShared"
    stack = Stack.of(scope)
    fn = stack.node.try_find_child(shared_id)
    if fn is None:
        role = iam.Role(
            stack, f"{shared_id}Role",
            assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
            managed_policies=[
                iam.ManagedPolicy.from_aws_managed_policy_name(
                    "service-role/AWSLambdaBasicExecutionRole"),
            ],
        )
        role.node.default_child.override_logical_id(
            stable_logical_id("IAMRole", "cognito-custom-domain-discovery"))
        role.add_to_policy(iam.PolicyStatement(
            actions=["cognito-idp:DescribeUserPool"],
            resources=["*"],
        ))
        fn = lambda_.Function(
            stack, shared_id,
            runtime=lambda_.Runtime.PYTHON_3_12,
            handler="index.handler",
            role=role,
            code=lambda_.Code.from_inline(_COGNITO_DOMAIN_DISCOVERY_CODE),
            timeout=Duration.seconds(120),
        )
        fn.node.default_child.override_logical_id(
            stable_logical_id("LambdaFunc", "cognito-custom-domain-discovery"))

    default_host = Fn.join("", [
        prefix_domain, ".auth.", Stack.of(scope).region, ".amazoncognito.com"])
    resource = CustomResource(
        scope, id,
        service_token=fn.function_arn,
        properties={"UserPoolId": user_pool_id, "DefaultHost": default_host,
                    "RediscoverOn": _DISCOVERY_SALT},
    )
    resource.node.default_child.override_logical_id(
        stable_logical_id("CustomResource", name))
    return (resource.get_att_string("DomainName"),
            resource.get_att_string("OAuthHost"))


_STACK_RESOURCE_LOOKUP_CODE = """
import json
import boto3
import cfnresponse
from botocore.exceptions import ClientError

def find_physical_id(stack_id, logical_id):
    try:
        return boto3.client('cloudformation').describe_stack_resource(
            StackName=stack_id, LogicalResourceId=logical_id)['StackResourceDetail']['PhysicalResourceId'] or None
    except ClientError as e:
        if 'does not exist' in e.response['Error'].get('Message', ''):
            return None
        raise
"""


_COGNITO_EMAIL_DISCOVERY_CODE = _STACK_RESOURCE_LOOKUP_CODE + """
FIELDS = ['EmailSendingAccount', 'SourceArn', 'From', 'ReplyToEmailAddress', 'ConfigurationSet']

def handler(event, context):
    # Log the raw event first - carries ResponseURL, which unstick_custom_resource.py needs if this hangs.
    print("CR_EVENT " + json.dumps(event))
    physical_id = event.get('PhysicalResourceId')
    try:
        if event['RequestType'] in ['Create', 'Update']:
            pool_id = find_physical_id(event['StackId'], event['ResourceProperties']['UserPoolLogicalId'])
            config = {}
            if pool_id:
                config = boto3.client('cognito-idp').describe_user_pool(UserPoolId=pool_id)['UserPool'].get('EmailConfiguration', {})
            # One object holding only the fields that are set: Cognito rejects "" for SourceArn, ReplyToEmailAddress and ConfigurationSet.
            email_configuration = {f: config[f] for f in FIELDS if config.get(f)}
            email_configuration.setdefault('EmailSendingAccount', 'COGNITO_DEFAULT')
            print('Discovered email configuration=' + json.dumps(email_configuration))
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {'EmailConfiguration': email_configuration}, physical_id)
        else:
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {}, physical_id)
    except Exception as e:
        print('Error: ' + str(e))
        cfnresponse.send(event, context, cfnresponse.FAILED, {}, physical_id)
"""


def discover_cognito_email_configuration(
    scope: Construct,
    id: str,
    *,
    name: str,
    user_pool_logical_id: str,
) -> IResolvable:
    """Return the email configuration the pool has in AWS right now, resolved at deploy time, as one object to assign to CfnUserPool.email_configuration.

    UpdateUserPool resets every omitted setting, so a sender switched to SES outside CDK would revert to COGNITO_DEFAULT on the next pool update. The pool is found through the stack's own resource record, not Ref (the pool itself consumes the result) nor its name (names are not unique); no pool yet (first deploy) yields COGNITO_DEFAULT.
    """
    fn = _stack_resource_lookup_function(
        Stack.of(scope), "cognito_email_discovery", _COGNITO_EMAIL_DISCOVERY_CODE,
        iam.PolicyStatement(actions=["cognito-idp:DescribeUserPool"], resources=["*"]),
    )
    resource = CustomResource(
        scope, id,
        service_token=fn.function_arn,
        properties={"UserPoolLogicalId": user_pool_logical_id, "RediscoverOn": _DISCOVERY_SALT},
    )
    resource.node.default_child.override_logical_id(
        stable_logical_id("CustomResource", name))
    # A whole-object attribute, not one GetAtt per field, so unset fields are absent rather than "".
    return resource.get_att("EmailConfiguration")


def _stack_resource_lookup_function(stack: Stack, purpose: str, code: str, grant: iam.PolicyStatement) -> lambda_.Function:
    """The stack's one Lambda for `purpose`, backing a custom resource that finds a resource of its own stack by logical ID, so it can read a resource that consumes its result without a Ref cycle."""
    fn = stack.node.try_find_child(purpose)
    if fn is not None:
        return fn
    aws_function_name = f"{stack.stack_name}-{purpose.replace('_', '-')}"
    role = create_base_lambda_role(stack, purpose)
    role.add_to_policy(iam.PolicyStatement(
        actions=["logs:CreateLogStream", "logs:PutLogEvents"],
        resources=[lambda_log_group_arn(stack, aws_function_name)],
    ))
    role.add_to_policy(grant)
    role.add_to_policy(iam.PolicyStatement(
        actions=["cloudformation:DescribeStackResource"],
        resources=[stack.stack_id],
    ))
    fn = lambda_.Function(
        stack, purpose,
        function_name=aws_function_name,
        runtime=lambda_.Runtime.PYTHON_3_12,
        handler="index.handler",
        role=role,
        code=lambda_.Code.from_inline(code),
        timeout=Duration.seconds(120),
        log_group=create_lambda_log_group(
            stack, f"{purpose}_log_group",
            purpose=purpose,
            aws_function_name=aws_function_name,
        ),
    )
    fn.node.default_child.override_logical_id(stable_logical_id("LambdaFunc", purpose))
    return fn


_CLOUDFRONT_DOMAIN_DISCOVERY_CODE = """
import json
import boto3
import cfnresponse

def handler(event, context):
    # Log the raw event first - carries ResponseURL, which unstick_custom_resource.py needs if this hangs.
    print("CR_EVENT " + json.dumps(event))
    # Echo the existing PhysicalResourceId so Update/Delete stay in place.
    physical_id = event.get('PhysicalResourceId')
    try:
        if event['RequestType'] in ['Create', 'Update']:
            props = event['ResourceProperties']
            config = boto3.client('cloudfront').get_distribution(
                Id=props['DistributionId'])['Distribution']['DistributionConfig']
            aliases = (config.get('Aliases') or {}).get('Items') or []
            domain_name = aliases[0] if aliases else ''
            print('Discovered alias=' + repr(domain_name))
            # Fallback resolved here; CloudFormation forbids referencing resource
            # attributes from the Conditions block.
            cfnresponse.send(event, context, cfnresponse.SUCCESS,
                             {'DomainName': domain_name,
                              'Host': domain_name or props['DefaultHost']}, physical_id)
        else:
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {}, physical_id)
    except Exception as e:
        print('Error: ' + str(e))
        cfnresponse.send(event, context, cfnresponse.FAILED, {}, physical_id)
"""


_CLOUDFRONT_VIEWER_DISCOVERY_CODE = _STACK_RESOURCE_LOOKUP_CODE + """
# GetDistributionConfig name -> CloudFormation ViewerCertificate name.
CERT_FIELDS = {'ACMCertificateArn': 'AcmCertificateArn', 'IAMCertificateId': 'IamCertificateId',
               'SSLSupportMethod': 'SslSupportMethod', 'MinimumProtocolVersion': 'MinimumProtocolVersion'}
DEFAULT_CERT = {'CloudFrontDefaultCertificate': True}

def viewer_config(distribution_id):
    if not distribution_id:
        return [], DEFAULT_CERT
    config = boto3.client('cloudfront').get_distribution_config(Id=distribution_id)['DistributionConfig']
    aliases = (config.get('Aliases') or {}).get('Items') or []
    cert = config.get('ViewerCertificate') or {}
    # Only the flag for the default certificate: the SSL fields CloudFront reports alongside it are its own, not settings to send back.
    if cert.get('CloudFrontDefaultCertificate'):
        return aliases, DEFAULT_CERT
    return aliases, {cfn: cert[api] for api, cfn in CERT_FIELDS.items() if cert.get(api)}

def handler(event, context):
    # Log the raw event first - carries ResponseURL, which unstick_custom_resource.py needs if this hangs.
    print("CR_EVENT " + json.dumps(event))
    physical_id = event.get('PhysicalResourceId')
    try:
        if event['RequestType'] in ['Create', 'Update']:
            distribution_id = find_physical_id(event['StackId'], event['ResourceProperties']['DistributionLogicalId'])
            aliases, cert = viewer_config(distribution_id)
            print('Discovered aliases=' + json.dumps(aliases) + ' viewer certificate=' + json.dumps(cert))
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {'Aliases': aliases, 'ViewerCertificate': cert}, physical_id)
        else:
            cfnresponse.send(event, context, cfnresponse.SUCCESS, {}, physical_id)
    except Exception as e:
        print('Error: ' + str(e))
        cfnresponse.send(event, context, cfnresponse.FAILED, {}, physical_id)
"""


def _preserve_cloudfront_viewer_config(dist: cloudfront.Distribution, *, name: str) -> None:
    """Feed the distribution's live alternate domain names and viewer certificate back into its own config at deploy time.

    Custom domains are attached outside CDK and CloudFormation sends the whole DistributionConfig on every update, so any change to the distribution, a new RMNGVersion tag included, would otherwise drop them.
    """
    stack = Stack.of(dist)
    cfn_dist = dist.node.default_child
    fn = _stack_resource_lookup_function(
        stack, "cf_viewer_discovery", _CLOUDFRONT_VIEWER_DISCOVERY_CODE,
        iam.PolicyStatement(actions=["cloudfront:GetDistributionConfig"], resources=[get_cloudfront_distribution_arn("*")]),
    )
    resource = CustomResource(
        dist, "ViewerDiscovery",
        service_token=fn.function_arn,
        properties={"DistributionLogicalId": cfn_dist.logical_id, "RediscoverOn": _DISCOVERY_SALT},
    )
    resource.node.default_child.override_logical_id(stable_logical_id("CustomResource", f"{name}-viewer-discovery"))
    cfn_dist.add_property_override("DistributionConfig.Aliases", resource.get_att("Aliases"))
    cfn_dist.add_property_override("DistributionConfig.ViewerCertificate", resource.get_att("ViewerCertificate"))


def discover_cloudfront_custom_domain(
    scope: Construct,
    id: str,
    *,
    name: str,
    distribution_id: str,
    default_host: str,
) -> tuple:
    """Return (custom_domain, host) for a distribution's first alternate domain name.

    custom_domain is "" when no alias is configured; host then falls back to
    default_host (the <id>.cloudfront.net name).
    """
    role = iam.Role(
        scope, f"{id}Role",
        assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
        managed_policies=[
            iam.ManagedPolicy.from_aws_managed_policy_name(
                "service-role/AWSLambdaBasicExecutionRole"),
        ],
    )
    role.node.default_child.override_logical_id(stable_logical_id("IAMRole", name))
    role.add_to_policy(iam.PolicyStatement(
        actions=["cloudfront:GetDistribution"],
        resources=["*"],
    ))
    fn = lambda_.Function(
        scope, f"{id}Lambda",
        runtime=lambda_.Runtime.PYTHON_3_12,
        handler="index.handler",
        role=role,
        code=lambda_.Code.from_inline(_CLOUDFRONT_DOMAIN_DISCOVERY_CODE),
        timeout=Duration.seconds(120),
    )
    fn.node.default_child.override_logical_id(stable_logical_id("LambdaFunc", name))

    resource = CustomResource(
        scope, id,
        service_token=fn.function_arn,
        properties={"DistributionId": distribution_id, "DefaultHost": default_host,
                    "RediscoverOn": _DISCOVERY_SALT},
    )
    resource.node.default_child.override_logical_id(
        stable_logical_id("CustomResource", name))
    return (resource.get_att_string("DomainName"),
            resource.get_att_string("Host"))


# CloudFront names are account-global, so the helpers below suffix the region and pin the logical ID — a changed ID would recreate the resource under a name that still exists.
def _region_scoped_name(name: str) -> str:
    return Fn.join("", [f"{name}-", Aws.REGION])


def create_cloudfront_oac(scope: Construct, id: str, *, name: str) -> cloudfront.S3OriginAccessControl:
    """S3 Origin Access Control (replaces the legacy OAI), letting a distribution read a bucket that blocks all public access."""
    oac = cloudfront.S3OriginAccessControl(
        scope, id,
        origin_access_control_name=_region_scoped_name(name),
    )
    oac.node.default_child.override_logical_id(stable_logical_id("CFOAC", name))
    return oac


def create_cloudfront_function(
    scope: Construct,
    id: str,
    *,
    name: str,
    code: str,
    comment: str = None,
    runtime: cloudfront.FunctionRuntime = cloudfront.FunctionRuntime.JS_2_0,
) -> cloudfront.Function:
    """CloudFront Function (viewer-request/response) from inline JavaScript.

    Defaults to the JS 2.0 runtime; CDK's own default is JS 1.0, which is ES5.1 and
    silently lacks `startsWith`/`endsWith`/`includes`.
    """
    fn = cloudfront.Function(
        scope, id,
        code=cloudfront.FunctionCode.from_inline(code),
        function_name=_region_scoped_name(name),
        comment=comment,
        runtime=runtime,
    )
    fn.node.default_child.override_logical_id(stable_logical_id("CFFunction", name))
    return fn


def cloudfront_security_headers(
    frame_option: cloudfront.HeadersFrameOption = cloudfront.HeadersFrameOption.SAMEORIGIN,
) -> cloudfront.ResponseSecurityHeadersBehavior:
    """nosniff, SAMEORIGIN, strict-origin-when-cross-origin, and HSTS for a year.

    `frame_option=None` omits X-Frame-Options so any site may frame the response;
    the header has no "allow any origin" value, and ALLOW-FROM is not supported.
    """
    return cloudfront.ResponseSecurityHeadersBehavior(
        # nosniff: honour the declared Content-Type instead of sniffing it.
        content_type_options=cloudfront.ResponseHeadersContentTypeOptions(override=True),
        # SAMEORIGIN: no third-party framing (clickjacking).
        frame_options=cloudfront.ResponseHeadersFrameOptions(
            frame_option=frame_option,
            override=True,
        ) if frame_option is not None else None,
        # Cross-origin requests send the origin only, keeping IDs out of Referer.
        referrer_policy=cloudfront.ResponseHeadersReferrerPolicy(
            referrer_policy=cloudfront.HeadersReferrerPolicy.STRICT_ORIGIN_WHEN_CROSS_ORIGIN,
            override=True,
        ),
        # HSTS: closes the first-request downgrade window a redirect alone leaves open.
        strict_transport_security=cloudfront.ResponseHeadersStrictTransportSecurity(
            access_control_max_age=Duration.days(365),
            include_subdomains=True,
            override=True,
        ),
    )


def create_cloudfront_cache_policy(
    scope: Construct,
    id: str,
    *,
    name: str,
    **kwargs,
) -> cloudfront.CachePolicy:
    """Custom cache policy, for when the cache key needs headers/cookies/query strings the managed policies drop."""
    policy = cloudfront.CachePolicy(
        scope, id,
        cache_policy_name=_region_scoped_name(name),
        **kwargs,
    )
    policy.node.default_child.override_logical_id(stable_logical_id("CFCachePolicy", name))
    return policy


def create_cloudfront_response_headers_policy(
    scope: Construct,
    id: str,
    *,
    name: str,
    custom_headers: list = None,
    **kwargs,
) -> cloudfront.ResponseHeadersPolicy:
    """Policy carrying `cloudfront_security_headers()` plus any `custom_headers` `(header, value)` pairs, all with `override=True`."""
    kwargs.setdefault("security_headers_behavior", cloudfront_security_headers())
    if custom_headers:
        kwargs.setdefault("custom_headers_behavior", cloudfront.ResponseCustomHeadersBehavior(
            custom_headers=[
                cloudfront.ResponseCustomHeader(header=header, value=value, override=True)
                for header, value in custom_headers
            ],
        ))
    policy = cloudfront.ResponseHeadersPolicy(
        scope, id,
        response_headers_policy_name=_region_scoped_name(name),
        **kwargs,
    )
    policy.node.default_child.override_logical_id(stable_logical_id("CFResponseHeaders", name))
    return policy


_DEFAULT_HEADERS_POLICY_ID = "DefaultCloudFrontResponseHeaders"


def default_cloudfront_response_headers_policy(scope: Construct) -> cloudfront.ResponseHeadersPolicy:
    """The stack's shared security-headers policy, created on first use and named from the stack so distributions share one and stacks never collide."""
    stack = Stack.of(scope)
    existing = stack.node.try_find_child(_DEFAULT_HEADERS_POLICY_ID)
    if existing is not None:
        return existing
    return create_cloudfront_response_headers_policy(
        stack, _DEFAULT_HEADERS_POLICY_ID,
        name=f"{stack.stack_name}-headers",
        comment=f"Baseline security headers for {stack.stack_name}",
    )


def create_cloudfront_behavior(scope: Construct, **kwargs) -> cloudfront.BehaviorOptions:
    """BehaviorOptions defaulting to security headers, HTTPS-only viewers and compression. Pass any of them to override."""
    # Not setdefault(): it would build the shared policy even when unused.
    if kwargs.get("response_headers_policy") is None:
        kwargs["response_headers_policy"] = default_cloudfront_response_headers_policy(scope)
    # OPTIONS included so CORS preflights reach the origin and are cached.
    kwargs.setdefault("allowed_methods", cloudfront.AllowedMethods.ALLOW_GET_HEAD_OPTIONS)
    kwargs.setdefault("cached_methods", cloudfront.CachedMethods.CACHE_GET_HEAD_OPTIONS)
    # 301 plain HTTP to HTTPS rather than serving cleartext.
    kwargs.setdefault("viewer_protocol_policy", cloudfront.ViewerProtocolPolicy.REDIRECT_TO_HTTPS)
    # gzip/brotli at the edge.
    kwargs.setdefault("compress", True)
    return cloudfront.BehaviorOptions(**kwargs)


def create_cloudfront_distribution(
    scope: Construct,
    id: str,
    *,
    distribution_name: str,
    default_behavior: cloudfront.BehaviorOptions,
    default_root_object: str = None,
    error_responses: list = None,
    **kwargs,
) -> cloudfront.Distribution:
    """CloudFront Distribution with a stable logical ID, which keeps `DistributionId` (and `<id>.cloudfront.net`) constant across refactors.

    Alternate domain names and the viewer certificate are not set here: they are attached outside CDK and carried over on every deploy by _preserve_cloudfront_viewer_config.
    """
    dist = cloudfront.Distribution(
        scope, id,
        default_behavior=default_behavior,
        default_root_object=default_root_object,
        error_responses=error_responses,
        **kwargs,
    )
    dist.node.default_child.override_logical_id(
        stable_logical_id("CFDistribution", distribution_name))
    _preserve_cloudfront_viewer_config(dist, name=distribution_name)
    return dist


def create_container(
    scope: Construct,
    id: str,
    common_resources: CommonResources,
    policy: iam.Policy,
    ecs_container_name: str,
    binary_name: str,
    cpu: int = 512,
    memory_mib: int = 1024,
) -> dict:
    """
    Creates a Fargate container with the specified parameters.

    Args:
        scope: The CDK scope
        id: The CDK id
        common_resources: Common resources object
        policy: IAM policy to attach to the task role
        binary_name: Name of the binary to run in the container
        cpu: CPU units for the task (default: 512)
        memory_mib: Memory in MiB for the task (default: 1024)

    Returns:
        Dictionary with all exported parameters
    """
    region = Aws.REGION
    # Create CloudWatch Log Group
    log_group = logs.LogGroup(
        scope,
        f"{id}LogGroup",
        log_group_name=f"/ecs/{ecs_container_name}",
        removal_policy=RemovalPolicy.DESTROY,
        retention=logs.RetentionDays.ONE_WEEK
    )
    log_group.node.default_child.override_logical_id(
        stable_logical_id("LogGrp", f"ecs-{ecs_container_name}"))

    # Create Task Role
    task_role_name = f"{ecs_container_name}-task-role"
    task_role = iam.Role(
        scope,
        f"{id}TaskRole",
        role_name=f"{common_resources.prefix}{task_role_name}-{Stack.of(scope).region}",
        assumed_by=iam.ServicePrincipal("ecs-tasks.amazonaws.com")
    )
    # Inline DefaultPolicy (attached below) stays path-derived.
    task_role.node.default_child.override_logical_id(
        stable_logical_id("IAMRole", task_role_name))

    # Attach the provided policy
    task_role.attach_inline_policy(policy)

    # Create Task Execution Role
    execution_role_name = f"{ecs_container_name}-exec-role"
    execution_role = iam.Role(
        scope,
        f"{id}ExecutionRole",
        role_name=f"{common_resources.prefix}{execution_role_name}-{Stack.of(scope).region}",
        assumed_by=iam.ServicePrincipal("ecs-tasks.amazonaws.com"),
        managed_policies=[
            iam.ManagedPolicy.from_aws_managed_policy_name("service-role/AmazonECSTaskExecutionRolePolicy")
        ]
    )
    execution_role.node.default_child.override_logical_id(
        stable_logical_id("IAMRole", execution_role_name))

    # Add permissions for logging
    execution_role.add_to_policy(iam.PolicyStatement(
        actions=[
            "logs:CreateLogStream",
            "logs:PutLogEvents"
        ],
        resources=[f"{log_group.log_group_arn}:*"]
    ))

    # Create VPC for Fargate task (cost-optimized: public subnets only).
    # VPC L1 is stabilised below; aux L1s (Subnet, RouteTable, IGW, etc.) have
    # no physical names → safe to move (CFN replaces them cleanly). Caveat:
    # moving DOES kill running Fargate tasks (no graceful drain) and produces
    # new subnet/SG IDs — anything storing those externally must update.
    vpc = ec2.Vpc(
        scope,
        f"{id}VPC",
        max_azs=1,
        nat_gateways=0,
        subnet_configuration=[
            ec2.SubnetConfiguration(
                name="PublicSubnet",
                subnet_type=ec2.SubnetType.PUBLIC,
                cidr_mask=28
            )
        ]
    )
    vpc.node.default_child.override_logical_id(
        stable_logical_id("VPC", f"{ecs_container_name}-vpc"))

    # Create security group for Fargate task
    security_group = ec2.SecurityGroup(
        scope,
        f"{id}SecurityGroup",
        vpc=vpc,
        description=f"Security group for {ecs_container_name} task",
        allow_all_outbound=True
    )
    security_group.node.default_child.override_logical_id(
        stable_logical_id("SecGrp", f"{ecs_container_name}-sg"))

    # Create ECS Cluster
    cluster = ecs.Cluster(
        scope,
        f"{id}Cluster",
        vpc=vpc,
        cluster_name=f"{ecs_container_name}-cluster"
    )
    cluster.node.default_child.override_logical_id(
        stable_logical_id("ECSCluster", f"{ecs_container_name}-cluster"))

    # Create Task Definition. Aux L1s still path-derived: the container
    # definition (added via add_container) and its log-driver wiring.
    task_definition = ecs.FargateTaskDefinition(
        scope,
        f"{id}TaskDefinition",
        family=ecs_container_name,
        cpu=cpu,
        memory_limit_mib=memory_mib,
        task_role=task_role,
        execution_role=execution_role,
        runtime_platform=ecs.RuntimePlatform(
            cpu_architecture=ecs.CpuArchitecture.ARM64,
            operating_system_family=ecs.OperatingSystemFamily.LINUX
        )
    )
    task_definition.node.default_child.override_logical_id(
        stable_logical_id("ECSTaskDef", ecs_container_name))

    # Upload the binary as an asset
    binary_asset = s3_assets.Asset(
        scope,
        f"{id}BinaryAsset",
        path=str(REPO_ROOT / "build" / binary_name)
    )

    # Add Container to Task Definition using Alpine
    container = task_definition.add_container(
        f"{id}Container",
        container_name=ecs_container_name,
        image=ecs.ContainerImage.from_registry("alpine:latest"),
        logging=ecs.LogDrivers.aws_logs(
            stream_prefix=f"{ecs_container_name}",
            log_group=log_group
        ),
        command=[
            "/bin/sh", "-c",
            "apk add --no-cache aws-cli unzip && " +
            f"aws s3 cp s3://{binary_asset.s3_bucket_name}/{binary_asset.s3_object_key} asset.zip && " +
            "unzip asset.zip && " +
            "chmod +x ./bootstrap && " +
            "./bootstrap"
        ],
        environment={
            "AWS_REGION": region
        }
    )

    # Grant read permissions to the task role for the binary asset
    binary_asset.grant_read(task_role)

    # Return all the exported parameters
    return {
        "task_role_arn": task_role.role_arn,
        "execution_role_arn": execution_role.role_arn,
        "cluster_arn": cluster.cluster_arn,
        "task_definition_arn": task_definition.task_definition_arn,
        "public_subnet_ids": ",".join([subnet.subnet_id for subnet in vpc.public_subnets]),
        "security_group_id": security_group.security_group_id,
        "container_name": container.container_name
    }

# CFn API Gateway Helper Functions to avoid cyclic dependencies

def _create_cfn_api_resource(
    scope: Construct,
    id: str,
    common_resources: CommonResources,
    parent_id: str,
    path_part: str,
    api_id: str = None,
):
    """Create API Gateway resource using CFn to avoid cyclic dependencies.

    Logical ID is derived from the resource's full URL path
    ("v1/groups/{groupId}/subgroups"), making it path-independent in the
    construct tree. The mapping is maintained in
    `common_resources._api_resource_path_by_ref` so that `create_cfn_api_method`
    can produce method IDs from `<url-path>-<verb>`. Resources whose
    `parent_id` is from outside the helper (e.g. an imported root) fall back to
    an empty parent URL, so the URL starts at the bare `path_part`.
    """
    # Use provided api_id or default to main API gateway
    rest_api_id = api_id if api_id else common_resources.api_gateway_id
    parent_url = common_resources._api_resource_path_by_ref.get(parent_id, "")
    full_url = f"{parent_url}/{path_part}".lstrip("/")
    resource = apigateway.CfnResource(
        scope, id,
        rest_api_id=rest_api_id,
        parent_id=parent_id,
        path_part=path_part
    )
    common_resources._api_resource_path_by_ref[resource.ref] = full_url
    resource.override_logical_id(stable_logical_id("ApiGwResource", full_url))
    return resource

def get_or_create_api_resource(
    scope: Construct,
    id: str,
    common_resources: CommonResources,
    parent_id: str,
    path_part: str,
    api_id: str = None,
):
    """
    Get existing API resource ID from common_resources cache or create a new one using CFn.
    Resources are cached by (parent_id, path_part, api_id) to avoid duplicates.
    Returns the Resource ID (Ref).
    """
    # Initialize cache if it doesn't exist (for backward compatibility)
    if not hasattr(common_resources, '_api_resource_cache'):
        common_resources._api_resource_cache = {}

    cache_key = (parent_id, path_part, api_id)
    if cache_key in common_resources._api_resource_cache:
        return common_resources._api_resource_cache[cache_key]

    resource = _create_cfn_api_resource(scope, id, common_resources, parent_id, path_part, api_id)
    resource_ref = resource.ref
    common_resources._api_resource_cache[cache_key] = resource_ref
    return resource_ref

def create_cfn_api_method(scope: Construct, id: str, common_resources: CommonResources, resource_id: str,
                         http_method: str, lambda_function, authorization_type: str = "AWS_IAM",
                         authorizer_id: str = None, api_id: str = None, api_key_required: bool = False,
                         authorization_scopes: list[str] = None):
    """Create API Gateway method using CFn to avoid cyclic dependencies.

    Logical ID is derived as `<full-url-path>-<verb>` using the URL-path
    registry populated by `_create_cfn_api_resource`. If `resource_id` is from
    outside the helper (imported, root), the URL path falls back to empty and
    the logical ID becomes just `ApiGwMethod-<verb>` — call sites with imported
    resources should expect a less-stable ID for those few methods.

    authorization_scopes selects which Cognito token a COGNITO_USER_POOLS
    authorizer accepts, and there is no middle setting:

      - omitted  -> API Gateway validates the **ID token**. An access token is
                    rejected with 401 before the Lambda is ever invoked.
      - provided -> API Gateway validates the **access token** and requires its
                    `scope` claim to contain one of these values. An ID token,
                    which carries no `scope` claim, is then rejected with 401.

    So an endpoint that wants to authenticate callers by access token must set
    this; changing only the handler is not enough.
    """
    # Use stack's deployment region for integration URI and Lambda permission.
    # Mismatch (e.g. AWS_REGION=us-east-1 vs deployment in ap-south-1) causes Lambda to reject API Gateway invocations.
    region = Stack.of(scope).region
    # Use provided api_id or default to main API gateway
    rest_api_id = api_id if api_id else common_resources.api_gateway_id
    integration_uri = get_lambda_integration_uri(lambda_function.function_arn, region)
    
    method_props = {
        "rest_api_id": rest_api_id,
        "resource_id": resource_id,
        "http_method": http_method,
        "authorization_type": authorization_type,
        "api_key_required": api_key_required,
        "integration": apigateway.CfnMethod.IntegrationProperty(
            type="AWS_PROXY",
            integration_http_method="POST",
            uri=integration_uri
        )
    }
    
    if authorizer_id:
        method_props["authorizer_id"] = authorizer_id

    if authorization_scopes:
        method_props["authorization_scopes"] = authorization_scopes

    method = apigateway.CfnMethod(scope, id, **method_props)
    url_path = common_resources._api_resource_path_by_ref.get(resource_id, "")
    method.override_logical_id(stable_logical_id("ApiGwMethod", f"{url_path}-{http_method}"))

    # Grant API Gateway permission to invoke Lambda (source_arn must match API Gateway's deployment region).
    # No stable logical ID, Lambda::Permission has no physical name → safe to move across files (CFN delete-create, no "already exists" conflict).
    lambda_function.add_permission(
        f"{id}ApiGatewayInvoke",
        principal=iam.ServicePrincipal("apigateway.amazonaws.com"),
        action="lambda:InvokeFunction",
        source_arn=get_api_gateway_invoke_arn(rest_api_id, region, http_method, "*")
    )

    return method

def add_cors_options(scope: Construct, id: str, common_resources: CommonResources,
                     resource_id: str, allowed_methods: list[str], api_id: str = None):
    """
    Add CORS OPTIONS method to an API Gateway resource.

    Creates an unauthenticated OPTIONS method with MOCK integration to handle CORS preflight requests.
    The method is handled entirely by API Gateway without invoking Lambda.

    Args:
        scope: The CDK scope
        id: Unique identifier for the OPTIONS method
        common_resources: CommonResources object containing API Gateway ID
        resource_id: The API Gateway resource ID to add the OPTIONS method to
        allowed_methods: List of HTTP methods allowed (e.g., ["GET", "POST"])
        api_id: Optional API Gateway ID (defaults to common_resources.api_gateway_id)
    
    Returns:
        The created CfnMethod
    """
    # Use provided api_id or default to main API gateway
    rest_api_id = api_id if api_id else common_resources.api_gateway_id
    
    # Standard CORS headers matching default configuration
    cors_headers = "Content-Type,X-Amz-Date,Authorization,X-Api-Key,X-Amz-Security-Token,X-Amz-User-Agent,X-Amz-Content-Sha256,X-Requested-With"
    # Convert allowed_methods to uppercase comma-separated string, always include OPTIONS
    cors_methods_list = [method.upper() for method in allowed_methods]
    if "OPTIONS" not in cors_methods_list:
        cors_methods_list.append("OPTIONS")
    cors_methods = ",".join(cors_methods_list)
    allowed_origins = '*'
    max_age_seconds = int(Duration.days(1).to_seconds())

    # Create OPTIONS method with MOCK integration for CORS preflight
    options_method = apigateway.CfnMethod(
        scope, id,
        rest_api_id=rest_api_id,
        resource_id=resource_id,
        http_method="OPTIONS",
        authorization_type="NONE",  # CORS preflight must be unauthenticated
        integration=apigateway.CfnMethod.IntegrationProperty(
            type="MOCK",
            passthrough_behavior="WHEN_NO_MATCH",  # Allow preflight requests without Content-Type
            request_templates={
                "application/json": "{\"statusCode\": 200}"
            },
            integration_responses=[
                apigateway.CfnMethod.IntegrationResponseProperty(
                    status_code="200",
                    response_parameters={
                        "method.response.header.Access-Control-Allow-Headers": f"'{cors_headers}'",
                        "method.response.header.Access-Control-Allow-Methods": f"'{cors_methods}'",
                        "method.response.header.Access-Control-Allow-Origin": f"'{allowed_origins}'",
                        "method.response.header.Access-Control-Max-Age": f"'{max_age_seconds}'"
                    }
                )
            ]
        ),
        method_responses=[
            apigateway.CfnMethod.MethodResponseProperty(
                status_code="200",
                response_parameters={
                    "method.response.header.Access-Control-Allow-Headers": True,
                    "method.response.header.Access-Control-Allow-Methods": True,
                    "method.response.header.Access-Control-Allow-Origin": True,
                    "method.response.header.Access-Control-Max-Age": True
                }
            )
        ]
    )
    url_path = common_resources._api_resource_path_by_ref.get(resource_id, "")
    options_method.override_logical_id(stable_logical_id("ApiGwMethod", f"{url_path}-OPTIONS"))

    return options_method

