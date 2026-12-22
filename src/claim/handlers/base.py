# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

from aws_cdk import (
    RemovalPolicy,
    aws_dynamodb as dynamodb,
    aws_kms as kms,
)
from constructs import Construct

from app_common import (
    CommonResources,
    ManagedTable,
    create_ssm_string_parameter,
    stable_logical_id,
)
from src.rmneo.stacks.base_res_constants import SSM_PARAMETERS, TABLE_NAMES


class ClaimBase(Construct):
    """Stateful resources for assisted claiming — the node-ID reservation table
    and the CA signing key.

    Instantiated only when a claiming variant is enabled, so a deployment with
    claiming off gets neither (see docs/en/specs/assisted-claiming.md).

    The reservation is the record that makes certificate identity
    server-determined: claim-verify reads the node ID from here rather than
    from anything the caller submits. The CA certificate itself is not minted
    here — it is minted at runtime through the admin bootstrap API
    (assisted-claiming §3.9), since it must be signed by the key below, which
    only exists once this stack is deployed.
    """

    def __init__(self, scope: Construct, id: str, common_resources: CommonResources, **kwargs) -> None:
        super().__init__(scope, id, **kwargs)

        self.node_id_reservations_table = ManagedTable(
            self,
            "NodeIDReservationsTable",
            table_name=TABLE_NAMES['NODE_ID_RESERVATIONS'],
            partition_key=dynamodb.Attribute(
                name="claimant_id",
                type=dynamodb.AttributeType.STRING
            ),
            sort_key=dynamodb.Attribute(
                name="mac_addr",
                type=dynamodb.AttributeType.STRING
            ),
            # This table is the authoritative {device, claimant} -> node_id
            # mapping: losing it re-assigns every claimed device a fresh node ID
            # on its next claim, orphaning its IoT Thing, certificate, and shadow.
            removal_policy=RemovalPolicy.DESTROY,
        )

        # Per-claimant quota overrides, keyed like the reservations so a claim reads its override with one GetItem.
        self.claimant_quotas_table = ManagedTable(
            self,
            "ClaimantQuotasTable",
            table_name=TABLE_NAMES['CLAIMANT_QUOTAS'],
            partition_key=dynamodb.Attribute(
                name="claimant_id",
                type=dynamodb.AttributeType.STRING
            ),
            removal_policy=RemovalPolicy.DESTROY,
        )

        # Claiming CA signing key, P-256 to match the ECDSA-SHA256 certificates it signs. It never leaves KMS, so even a compromised Lambda cannot sign offline, and every use is logged as kms:Sign in CloudTrail.
        #
        # DESTROY schedules deletion; once the KMS pending window lapses, every claimed device's chain is permanently invalid.
        self.claiming_ca_key = kms.Key(
            self,
            "ClaimingCAKey",
            description="RMNG assisted claiming CA signing key (ECDSA P-256)",
            key_spec=kms.KeySpec.ECC_NIST_P256,
            key_usage=kms.KeyUsage.SIGN_VERIFY,
            alias=f"{common_resources.prefix}claiming-ca",
            enable_key_rotation=False,  # unsupported for asymmetric keys
            removal_policy=RemovalPolicy.DESTROY,
        )
        self.claiming_ca_key.node.default_child.override_logical_id(
            stable_logical_id("KMSKey", "claiming-ca"))

        # Published so the claim Lambdas resolve the key at runtime rather than
        # taking a cross-stack CFN reference.
        create_ssm_string_parameter(
            self, "ClaimingCAKeyArnParameter",
            parameter_name=SSM_PARAMETERS['CLAIMING_CA_KEY_ARN'],
            string_value=self.claiming_ca_key.key_arn,
            description="KMS key ARN for the assisted-claiming CA",
        )
