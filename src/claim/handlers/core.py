# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

from aws_cdk import (
    Aws,
    Stack,
    aws_iam as iam,
    aws_ssm as ssm,
)
from constructs import Construct

from app_common import (
    CommonResources,
    add_cors_options,
    create_base_lambda_role,
    create_cfn_api_method,
    create_lambda_function,
    get_or_create_api_resource,
)
from arn_utils import (
    get_index_arn,
    get_kvs_channel_arn,
    get_ssm_parameter_arn,
    get_table_arn,
)
from src.espuser.stacks.base_res_constants import USER_TABLE_NAMES
from src.rmneo.stacks.base_res_constants import (
    CLAIMING_CA_ID,
    IOT_RESOURCES,
    NODE_LIFECYCLE_HOOK_EVENTS,
    SSM_PARAMETERS,
    TABLE_NAMES,
    node_lifecycle_hook_pattern,
)


def grant_claim_chain(scope: Construct, role: iam.Role, region: str) -> str:
    """Grant what claim.ReserveNodeID and claim.BuildIssuer need: the reservation and quota-override tables, the claiming config and CA material in SSM, and signing with the CA key. Returns the CA key ARN."""
    # Point read, conditional create and the quota count (a base-table Query on claimant_id); no path removes a reservation.
    role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem", "dynamodb:Query"],
        resources=[get_table_arn(TABLE_NAMES['NODE_ID_RESERVATIONS'], region)]
    ))
    # The quota check reads the caller's override; only the admin API writes it.
    role.add_to_policy(iam.PolicyStatement(
        actions=["dynamodb:GetItem"],
        resources=[get_table_arn(TABLE_NAMES['CLAIMANT_QUOTAS'], region)]
    ))
    # The claiming config (quota, leaf subject and validity), the CA key ARN and the public CA certificate. The private key is never in SSM.
    role.add_to_policy(iam.PolicyStatement(
        actions=["ssm:GetParameter"],
        resources=[
            get_ssm_parameter_arn(SSM_PARAMETERS['CLAIMING_CONFIG'], region),
            get_ssm_parameter_arn(SSM_PARAMETERS['CLAIMING_CA_KEY_ARN'], region),
            get_ssm_parameter_arn(SSM_PARAMETERS['CLAIMING_CA_CERT_PEM'], region),
        ]
    ))
    # The key ARN comes from rmng-claim-base through SSM, not a cross-stack export, so the stacks deploy independently. Only Sign and GetPublicKey: nothing here can export the key or widen its use.
    ca_key_arn = ssm.StringParameter.value_for_string_parameter(scope, SSM_PARAMETERS['CLAIMING_CA_KEY_ARN'])
    role.add_to_policy(iam.PolicyStatement(
        actions=["kms:Sign", "kms:GetPublicKey"],
        resources=[ca_key_arn],
    ))
    return ca_key_arn


class ClaimCore(Construct):
    """Compute and API resources for assisted claiming.

    One Lambda backs both claim routes (POST /v1/claim/initiate and
    POST /v1/claim/verify), dispatching on the resource path — the same
    one-handler-per-subsystem shape the rest of the codebase uses. This keeps a
    single function, role, log group and permission set in CloudFormation
    instead of duplicating them per route.

    Nothing here is created unless a claiming variant is enabled, so a
    deployment with claiming off has no claim Lambda and no claim routes
    (see docs/en/specs/assisted-claiming.md Req 16).
    """

    def __init__(self, scope: Construct, id: str, common_resources: CommonResources,
                 node_register_policy: iam.Policy = None, v1_resource_id: str = None,
                 **kwargs) -> None:
        super().__init__(scope, id, **kwargs)

        region = Stack.of(self).region
        function_name = "claim_handler"
        lambda_role = create_base_lambda_role(self, function_name, common_resources)

        # Initiate runs under a role that can sign though it never does; folding both routes into one function and role is the reason that is acceptable.
        ca_key_arn = grant_claim_chain(self, lambda_role, region)

        # Resolving the caller's user context reads the user-details row.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:GetItem"],
            resources=[get_table_arn(USER_TABLE_NAMES['USER_DETAILS'], region)]
        ))

        # Certificate binding reuses the shared node register/update helpers, so the role needs the IoT and node-table grants registration uses (create thing, register/attach/detach certs, attach policies).
        if node_register_policy is not None:
            lambda_role.attach_inline_policy(node_register_policy)

        # The claiming variant and per-claimant quota are runtime configuration,
        # read from the claiming-config SSM document set through the admin API —
        # not deploy-time env vars — so the stack carries no claiming inputs. The
        # CA-material SSM parameter paths are likewise ca_bootstrap Go constants
        # (matching the gva/alexa admin config handlers). CLAIMING_CA_ID is a
        # value, not a parameter path, so it stays an env var.
        # A Wi-Fi re-claim of a plugin node moves its group row onto MQTT (node.ReplaceNodeInRmng): find the row by node id, then update it.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:Query"],
            resources=[get_index_arn('GROUP_DEVICE_MAPPING_NODE_ID', region)],
        ))
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:UpdateItem"],
            resources=[get_table_arn(TABLE_NAMES['GROUP_DEVICE_MAPPING'], region)],
        ))

        environment = {
            "CLAIMING_CA_ID": CLAIMING_CA_ID,
            "DEFAULT_THING_POLICY_NAME": IOT_RESOURCES['DEFAULT_THING_POLICY_NAME'],
            "DEVICE_FILE_POLICY_NAME": IOT_RESOURCES['DEVICE_FILE_POLICY_NAME'],
            "DEVICE_VIDEO_POLICY_NAME": IOT_RESOURCES['DEVICE_VIDEO_POLICY_NAME'],
        }

        # A re-claim that drops a role async-invokes the node-roles-changed hook (e.g. a module deletes what a demoted node owned). Granted by name: the Lambda belongs to an optional stack, and when it is absent the failed invoke is only logged.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["lambda:InvokeFunction"],
            resources=[
                f"arn:aws:lambda:{region}:{Aws.ACCOUNT_ID}:function:{node_lifecycle_hook_pattern(NODE_LIFECYCLE_HOOK_EVENTS['NODE_ROLES_CHANGED'])}",
            ],
        ))


        # A claim requesting the "kvs" service creates the node's signaling
        # channel (rmng-v1-{node_id}), as admin registration does: the device
        # video role can connect to it but not create it.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=[
                "kinesisvideo:CreateSignalingChannel",
                "kinesisvideo:DescribeSignalingChannel",
            ],
            resources=[get_kvs_channel_arn("rmng-v1-*", region)],
        ))

        self.claim_function = create_lambda_function(
            self, function_name,
            common_resources,
            lambda_role=lambda_role,
            environment=environment,
        )

        # /v1/claim, then a resource per route, both wired to the one function.
        # The shared API's /v1 is owned by rmng-core; when a parent id is
        # supplied (the separate claim stack passes it from SSM) attach /claim
        # under it rather than recreating /v1, which would collide on the API.
        v1_parent_id = v1_resource_id or get_or_create_api_resource(
            self, "V1Resource", common_resources,
            common_resources.api_gateway_root_resource_id, "v1"
        )
        claim_resource_id = get_or_create_api_resource(
            self, "ClaimResource", common_resources,
            v1_parent_id, "claim"
        )

        initiate_resource_id = get_or_create_api_resource(
            self, "ClaimInitiateResource", common_resources,
            claim_resource_id, "initiate"
        )
        create_cfn_api_method(
            self, "ClaimInitiatePostMethod", common_resources,
            initiate_resource_id, "POST", self.claim_function
        )
        add_cors_options(
            self, "ClaimInitiateOptionsMethod", common_resources,
            initiate_resource_id, allowed_methods=["POST"]
        )

        verify_resource_id = get_or_create_api_resource(
            self, "ClaimVerifyResource", common_resources,
            claim_resource_id, "verify"
        )
        create_cfn_api_method(
            self, "ClaimVerifyPostMethod", common_resources,
            verify_resource_id, "POST", self.claim_function
        )
        add_cors_options(
            self, "ClaimVerifyOptionsMethod", common_resources,
            verify_resource_id, allowed_methods=["POST"]
        )

        self._build_admin_api(common_resources, region, ca_key_arn)

    def _build_admin_api(self, common_resources, region, ca_key_arn):
        """Admin CA configuration and bootstrap API (assisted-claiming §3.9).

        A Lambda separate from the claim handler: it is admin-gated and
        holds the CA-minting grants — signing and writes to the config and CA
        certificate parameters — that the user-facing claim handler must never
        have. Certificate identity/validity is set here at runtime, so it never
        passes through rmng-inputs.json or deploy inputs.
        """
        function_name = "claim_admin"
        admin_role = create_base_lambda_role(self, function_name, common_resources)

        # Read the key ARN, the certificate config and the CA cert; write the
        # config and the CA cert. Scoped to exactly the three claiming params.
        admin_role.add_to_policy(iam.PolicyStatement(
            actions=["ssm:GetParameter"],
            resources=[
                get_ssm_parameter_arn(SSM_PARAMETERS['CLAIMING_CA_KEY_ARN'], region),
                get_ssm_parameter_arn(SSM_PARAMETERS['CLAIMING_CA_CERT_PEM'], region),
                get_ssm_parameter_arn(SSM_PARAMETERS['CLAIMING_CONFIG'], region),
            ]
        ))
        admin_role.add_to_policy(iam.PolicyStatement(
            actions=["ssm:PutParameter"],
            resources=[
                get_ssm_parameter_arn(SSM_PARAMETERS['CLAIMING_CA_CERT_PEM'], region),
                get_ssm_parameter_arn(SSM_PARAMETERS['CLAIMING_CONFIG'], region),
            ]
        ))
        # Resolving the caller's admin status reads the user-details row; naming the users in the quota overrides batch-reads them.
        admin_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:GetItem", "dynamodb:BatchGetItem"],
            resources=[get_table_arn(USER_TABLE_NAMES['USER_DETAILS'], region)]
        ))
        # An override can name its user by email or phone, resolved through these GSIs; a table ARN does not cover its indexes.
        admin_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:Query"],
            resources=[
                get_index_arn('USER_DETAILS_EMAIL', region),
                get_index_arn('USER_DETAILS_PHONE', region),
            ]
        ))
        # Per-user quota overrides: the admin API is the only writer.
        admin_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem", "dynamodb:DeleteItem", "dynamodb:Scan"],
            resources=[get_table_arn(TABLE_NAMES['CLAIMANT_QUOTAS'], region)]
        ))
        # Minting signs the CA with the one key; GetPublicKey builds the cert.
        admin_role.add_to_policy(iam.PolicyStatement(
            actions=["kms:Sign", "kms:GetPublicKey"],
            resources=[ca_key_arn],
        ))

        # No custom env: the CA-material parameter paths are ca_bootstrap Go
        # constants, and create_lambda_function supplies the user-pool/JWKS env
        # the admin check needs.
        self.claim_admin_function = create_lambda_function(
            self, function_name,
            common_resources,
            lambda_role=admin_role,
        )

        # /v1/admin/claiming/{config,ca,quota-overrides[/{userId}]}, all wired to the one admin function.
        # /v1/admin is the shared admin resource (created by rmng-base, its id
        # published to SSM); attach /claiming under it rather than recreating it.
        claiming_parent_id = get_or_create_api_resource(
            self, "AdminClaimingResource", common_resources,
            common_resources.admin_api_resource_id, "claiming"
        )
        config_id = get_or_create_api_resource(
            self, "AdminClaimingConfigResource", common_resources,
            claiming_parent_id, "config"
        )
        ca_id = get_or_create_api_resource(
            self, "AdminClaimingCAResource", common_resources,
            claiming_parent_id, "ca"
        )
        overrides_id = get_or_create_api_resource(
            self, "AdminClaimingQuotaOverridesResource", common_resources,
            claiming_parent_id, "quota-overrides"
        )
        override_id = get_or_create_api_resource(
            self, "AdminClaimingQuotaOverrideResource", common_resources,
            overrides_id, "{userId}"
        )
        admin_routes = (
            ("Config", config_id, ["GET", "PUT"]),
            ("CA", ca_id, ["GET", "POST"]),
            ("QuotaOverrides", overrides_id, ["GET", "POST"]),
            ("QuotaOverride", override_id, ["GET", "PATCH", "DELETE"]),
        )
        for name, resource_id, methods in admin_routes:
            for method in methods:
                create_cfn_api_method(
                    self, f"AdminClaiming{name}{method}Method", common_resources,
                    resource_id, method, self.claim_admin_function
                )
            add_cors_options(
                self, f"AdminClaiming{name}OptionsMethod", common_resources,
                resource_id, allowed_methods=methods
            )
