#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""
Base Resource Constants for RMNG infrastructure.

This file contains constants for resources defined in the base stack
that need to be referenced in the core stack.
"""

import re

from src.espuser.stacks.base_res_constants import (
    OFFLINE_CLIENT_SCOPES,
    SMART_HOME_SCOPE,
    asset_data_uri,
)

# DynamoDB Table Names
TABLE_NAMES = {
    'USER_GROUP_MAPPING': 'rmng-user-group-assoc',
    'USER_ENDPOINTS': 'rmng-user-endpoints',
    # user_details lives in the espuser-base CDK stack (espuser/base_res_constants.py)
    # but rmng-side lambdas need to read it to join email/phone onto group user lists.
    # Name MUST match espuser/base_res_constants.py['USER_DETAILS'].
    'USER_DETAILS': 'espuser-user-details',

    'GROUPS': 'rmng-groups',
    'GROUP_DEVICE_MAPPING': 'rmng-group-node-assoc',
    'SHARING_REQUESTS': 'rmng-sharing-requests',
    'AUTOMATIONS': 'rmng-automations',
    'CUSTOM_DATA': 'rmng-custom-data',

    'NODE_DETAILS': 'rmng-nodes',
    'NODES_ONLINE': 'rmng-nodes-online',
    'ASSOC_REQUESTS': 'rmng-node-assoc-reqs',
    'NODE_IPARAMS': 'rmng-node-init-params',
    'NODE_REG_REQS': 'rmng-node-reg-reqs',
    'NODE_REG_FAILED_NODES': 'rmng-node-reg-failed-nodes',
    # Assisted claiming only: node-ID reservations mapping a claim key to the
    # cloud-assigned node ID (see docs/en/specs/assisted-claiming.md).
    # Created only when claiming is enabled.
    'NODE_ID_RESERVATIONS': 'rmng-node-id-reservations',
    # Assisted claiming only: an admin-set quota per claimant that overrides the
    # configured max_nodes_per_claimant for that one claimant.
    'CLAIMANT_QUOTAS': 'rmng-claimant-quotas',

    'RAW_TS_DATA': 'rmng-raw-ts-data',
    'PROCESSED_TS_DATA': 'rmng-processed-ts-data',

    # Shared runtime-set admin configuration. Single-row-per-feature key/value
    # store consumed by the reapply custom-resource pattern (see
    # docs/en/specs/iot_event_mode.md §4.4 and rmneo/handlers/admin/admin_config_base.py).
    'ADMIN_CONFIG': 'rmng-admin-configs',
}

# DynamoDB Index Names
# Pattern: <table-name>-by-<attribute> for partition-key lookups;
# <table-name>-list for single-shard list-views.
INDEX_NAMES = {
    'USER_GROUP_MAPPING_GROUP_ID': 'rmng-user-group-assoc-by-group-id',
    'USER_DETAILS_EMAIL': 'espuser-user-details-by-email',
    # Name MUST match espuser/base_res_constants.py['USER_DETAILS_PHONE'].
    'USER_DETAILS_PHONE': 'espuser-user-details-by-phone',
    'GROUP_DEVICE_MAPPING_NODE_ID': 'rmng-group-node-assoc-by-node-id',
    'SHARING_REQUESTS_GROUP': 'rmng-sharing-requests-by-group',
    'NODE_REG_REQS_LIST': 'rmng-node-reg-reqs-list',
    # rmng-node-id-reservations has no GSIs: claimant_id is its partition key,
    # so quota counting is a base-table query (see claim/handlers/base.py).
}

# Mapping from index name to table name (logical key references; unchanged)
INDEX_TO_TABLE = {
    'USER_GROUP_MAPPING_GROUP_ID': 'USER_GROUP_MAPPING',
    'USER_DETAILS_EMAIL': 'USER_DETAILS',
    'USER_DETAILS_PHONE': 'USER_DETAILS',
    'GROUP_DEVICE_MAPPING_NODE_ID': 'GROUP_DEVICE_MAPPING',
    'SHARING_REQUESTS_GROUP': 'SHARING_REQUESTS',
    'NODE_REG_REQS_LIST': 'NODE_REG_REQS',
}

# IoT Resources
# Note: NODE_ROLE_NAME has the region appended (e.g., 'rmng-iot-node-role-us-east-1').
# IAM is account-global, so the region suffix is mandatory to avoid cross-region collision.
IOT_RESOURCES = {
    'NODE_ROLE_NAME': 'rmng-iot-node-role',
    'DEFAULT_THING_POLICY_NAME': 'rmng-base-node-policy',
    'DEVICE_FILE_POLICY_NAME': 'rmng-node-file-policy',
    'DEVICE_FILE_ROLE_NAME': 'rmng-node-file-role',
    'DEVICE_FILE_ROLE_ALIAS': 'rmng-node-file-role-v1',
    'DEVICE_VIDEO_POLICY_NAME': 'rmng-node-video-policy',
    'DEVICE_VIDEO_ROLE_NAME': 'rmng-node-video-role',
    'DEVICE_VIDEO_ROLE_ALIAS': 'rmng-node-video-role-v1',
}

# Go twins: node.TimeseriesBatchRuleName and trigger's notifyRuleName, through which core publishes for a node whose device publishes neither.
IOT_RULE_NAMES = {
    'NODE_NOTIFY': 'node_notify_rule',
    'NODE_TS_BATCH': 'node_ts_batch_rule',
}

# Lifecycle hooks invoked for each of the node's roles, then its plugin transport. Go twin: hooks.FunctionName.
NODE_LIFECYCLE_HOOK_EVENTS = {
    'NODE_ASSOCIATED': 'node-associated',
    'NODE_CONFIG_UPLOADED': 'node-config-uploaded',
    'NODE_LEFT_GROUP': 'node-left-group',
    'NODE_ROLES_CHANGED': 'node-roles-changed',
    'NODE_DISCONNECTED': 'node-disconnected',
}

_NAME_TOKEN = re.compile(r'^[a-z][a-z0-9]{1,15}$')


def node_lifecycle_hook_name(name: str, hook: str) -> str:
    """Name a role or plugin transport deploys its handler for hook under: ('custom', 'node-left-group') -> 'rmng-custom-node-left-group-hook'."""
    if not _NAME_TOKEN.match(name or ''):
        raise ValueError(f'{name!r} is not a transport or role name')
    if hook not in NODE_LIFECYCLE_HOOK_EVENTS.values():
        raise ValueError(f'unknown lifecycle hook {hook!r}')
    return f'rmng-{name}-{hook}-hook'


def transport_to_node_function_name(transport: str) -> str:
    """Name a plugin deploys its to-node Lambda under, which core's group control invokes: 'custom' -> 'rmng-custom-to-node'. Go twin: transport.ToNodeFunctionName."""
    if not _NAME_TOKEN.match(transport or ''):
        raise ValueError(f'transport {transport!r} names no plugin')
    return f'rmng-{transport}-to-node'


def transport_to_node_function_pattern() -> str:
    """IAM resource pattern covering every plugin's to-node Lambda."""
    return 'rmng-*-to-node'


def node_lifecycle_hook_pattern(hook: str) -> str:
    """IAM resource pattern covering hook for every role and plugin transport."""
    if hook not in NODE_LIFECYCLE_HOOK_EVENTS.values():
        raise ValueError(f'unknown lifecycle hook {hook!r}')
    return f'rmng-*-{hook}-hook'


# SSM Parameter Names (kebab path segments)
SSM_PARAMETERS = {
    # Assisted claiming only. The CA certificate is public material — the
    # private key is a non-exportable KMS key and never appears here or in any
    # other store (see docs/en/specs/assisted-claiming.md Req 11.3). Used by the CDK
    # to create the key-ARN parameter and to grant ssm access; the runtime
    # readers (claim handler and admin API) name these paths as constants in
    # claim/ca_bootstrap — keep the two in sync.
    'CLAIMING_CA_KEY_ARN': '/rmng/base/claiming-ca-key-arn',
    'CLAIMING_CA_CERT_PEM': '/rmng/base/claiming-ca-cert-pem',
    'CLAIMING_CONFIG': '/rmng/base/claiming-config',

    'API_GATEWAY_ID': '/rmng/base/api-gateway-id',
    'API_GATEWAY_URL': '/rmng/base/api-gateway-url',
    'API_GATEWAY_ROOT_RESOURCE_ID': '/rmng/base/api-gateway-root-resource-id',
    # The shared API's /v1 resource, published by rmng-core so a separate stack
    # (e.g. rmng-claim-core) can attach routes under /v1 without recreating it.
    'API_GATEWAY_V1_RESOURCE_ID': '/rmng/base/api-gateway-v1-resource-id',
    # /v1/admin, published by rmng-core so a separate stack (rmng-claim-core)
    # can attach admin routes under it without recreating it (which collides).
    'API_GATEWAY_V1_ADMIN_RESOURCE_ID': '/rmng/base/api-gateway-v1-admin-resource-id',
    'API_GATEWAY_V1_INTEGRATIONS_RESOURCE_ID': '/rmng/base/api-gateway-v1-integrations-resource-id',
    'API_GATEWAY_V1_ADMIN_INTEGRATIONS_RESOURCE_ID': '/rmng/base/api-gateway-v1-admin-integrations-resource-id',
    'ADMIN_RESOURCE_ID': '/rmng/base/admin-api-resource-id',
    'COGNITO_AUTHORIZER_ID': '/rmng/base/cognito-authorizer-id',
    'IDENTITY_POOL_ID': '/rmng/base/identity-pool-id',
    'RAW_TS_DATA_STREAM_ARN': '/rmng/base/raw-ts-data-stream-arn',
    'IOT_DATA_ATS_ENDPOINT': '/rmng/base/iot-data-ats-endpoint',
    'FILES_BUCKET_NAME': '/rmng/base/files-bucket-name',
    'OTA_SERVICE_ROLE_ARN': '/rmng/base/ota-service-role-arn',
    'RMNG_API_AUDIENCES': '/rmng/base/api-audiences',
    'RMNG_API_RESOURCE': '/rmng/base/api-resource',
    'ESP_USER_ISSUER': '/rmng/base/esp-user-issuer',
    'HOME_APP_CLIENT_ID': '/rmng/base/home-app-client-id',
    'ESP_ADMIN_USER_POOL_ID': '/rmng/base/esp-admin-user-pool-id',
    'ESP_ADMIN_USER_POOL_CLIENT_ID': '/rmng/base/esp-admin-user-pool-client-id',
    'ESP_USER_JWKS': '/rmng/base/esp-user-jwks',
    'ESP_ADMIN_USER_POOL_JWKS': '/rmng/base/esp-admin-user-pool-jwks',
    'GSI_TRIGGER_LAMBDA_ARN': '/rmng/base/gsi-trigger-lambda-arn',
    'GSI_STATE_MACHINE_ARN': '/rmng/base/gsi-state-machine-arn',
}

# SSM Parameter Prefixes
SSM_PARAMETER_PREFIXES = {
    'GVA_CONFIG': '/rmng/gva/',
    'ALEXA_CONFIG': '/rmng/alexa/',
    'ST_CONFIG': '/rmng/smartthings/',
    # Published by the itest test-infra stack (test/infra); absent in every production account.
    'TEST_MOCK': '/rmng/test/webhook-mock',
}

# S3 Bucket Name Pattern
S3_BUCKETS = {
    'FILES_BUCKET_NAME': 'esp-rm-files',
}

# Lambda function names (deployed name = prefix + purpose; see
# app_common.create_lambda_function). Referenced by deterministic name for
# cross-lambda async invokes without a CFN cross-stack dependency.
FUNCTION_NAMES = {
    'NOTIFICATIONS': 'rmng-notifications',
    # Core handlers a transport plugin's stack points a rule or an invoke at by name (cdk/utils/transport_plugin.py).
    'NODE_CONN': 'rmng-node-conn',
    'NODE_TO_CLOUD': 'rmng-node-to-cloud',
    'GROUP_CONTROL': 'rmng-group-control',
}


# One OAuth client per voice assistant, created by that assistant's stack so a deployment without it carries none; its secret is handed over in the SecureString named here.
ALEXA_CLIENT_ID = 'rainmaker-neo-alexa-client'
GVA_CLIENT_ID = 'rainmaker-neo-gva-client'
SMART_THINGS_CLIENT_ID = 'rainmaker-neo-smartthings-client'
# An assistant views and controls the person's devices, so it asks for smarthome on top of an offline client's scopes.
VOICE_ASSISTANT_SCOPES = OFFLINE_CLIENT_SCOPES + [SMART_HOME_SCOPE]
# A person links an assistant to the account they already use in the Home app, so an assistant's sign-in page offers no account creation.
_VOICE_ASSISTANT_CLIENT = {'client_type': 'confidential', 'application_type': 'web', 'grant_types': ['authorization_code', 'refresh_token'],
                           'scopes': VOICE_ASSISTANT_SCOPES, 'allow_sign_up': False}
# Names and logos follow each owner's brand rules: Google's account-linking page must name Google, not Google Home, and SmartThings is never "Samsung SmartThings"; see NOTICE.
ALEXA_OAUTH_CLIENT = {'client_id': ALEXA_CLIENT_ID, 'client_name': 'Amazon Alexa',
                      'logo_uri': asset_data_uri('oauth_client_logos/amazon_alexa.webp'), **_VOICE_ASSISTANT_CLIENT}
GVA_OAUTH_CLIENT = {'client_id': GVA_CLIENT_ID, 'client_name': 'Google',
                    'logo_uri': asset_data_uri('oauth_client_logos/google.webp'), **_VOICE_ASSISTANT_CLIENT}
SMART_THINGS_OAUTH_CLIENT = {'client_id': SMART_THINGS_CLIENT_ID, 'client_name': 'SmartThings',
                             'logo_uri': asset_data_uri('oauth_client_logos/smartthings.webp'), **_VOICE_ASSISTANT_CLIENT}
VOICE_ASSISTANT_CLIENT_SECRET_PARAMS = {
    ALEXA_CLIENT_ID: '/rmng/alexa/esp-user-client-secret',
    GVA_CLIENT_ID: '/rmng/gva/esp-user-client-secret',
    SMART_THINGS_CLIENT_ID: '/rmng/smartthings/esp-user-client-secret',
}

# The issuing-CA id every claim records on its reservation (CLAIMING_CA_ID, claim.CAIDEnv). A value, not a path.
CLAIMING_CA_ID = 'claiming-ca-1'
