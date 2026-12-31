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
from transport_plugin import grant_row_alias_write

from app_common import (
    CommonResources,
    add_cors_options,
    create_base_lambda_role,
    create_cfn_api_method,
    create_lambda_function,
    get_or_create_api_resource,
)
from arn_utils import get_iot_thing_arn, get_ssm_parameter_arn, get_table_arn
from src.claim.handlers.core import grant_claim_chain
from src.espuser.stacks.base_res_constants import USER_TABLE_NAMES
from src.rmneo.stacks.base_res_constants import CLAIMING_CA_ID, TABLE_NAMES

# The values src/sidewalk/transport declares: its Name and ToNodeMaxAge.
SIDEWALK_TRANSPORT = "sidewalk"
SIDEWALK_TO_NODE_MAX_AGE = Duration.seconds(120)

# AWS IoT Core for Amazon Sidewalk operates only here, so the from-node resources every grant names are in us-east-1 whatever region a stack is deployed to. Must match the `sidewalk)` entry of regions_for_group in scripts/deploy.sh.
SIDEWALK_REGION = "us-east-1"

# Every deployment in an account shares us-east-1, so a role reaches only wireless devices carrying this deployment's value. Must match deploymentTagKey in the claim handler.
DEPLOYMENT_TAG_KEY = "rmng_deployment"

# The device profile new devices are minted against. The wireless stack creates one when none exists and writes its id here; the claim reads it at claim time, so an operator moves to a new profile by changing this parameter alone (docs/en/specs/sidewalk.md section 2).
SIDEWALK_DEVICE_PROFILE_PARAMETER = "/rmng/sidewalk/device-profile-id"


def sidewalk_from_node_destination_name(prefix: str, rmng_region: str) -> str:
    """The IoT Wireless destination a deployment's from-node messages arrive on, which the claim names on every device: ("rmng-", "ap-south-1") -> "rmng-sidewalk-wireless-ap-south-1"."""
    return f"{prefix}sidewalk-wireless-{rmng_region}"


def sidewalk_location_destination_name(prefix: str, rmng_region: str) -> str:
    """The IoT Wireless destination the positions AWS resolves go to: ("rmng-", "ap-south-1") -> "rmng-sidewalk-location-ap-south-1"."""
    return f"{prefix}sidewalk-location-{rmng_region}"


class SidewalkCore(Construct):
    """Amazon Sidewalk in the deployment's own region: the claim route and its function. Nothing here exists unless the sidewalk group is deployed (docs/en/specs/sidewalk.md)."""

    def __init__(self, scope: Construct, id: str, common_resources: CommonResources,
                 v1_resource_id: str,
                 **kwargs) -> None:
        super().__init__(scope, id, **kwargs)

        region = Stack.of(self).region
        self.deployment_tag = deployment_tag = f"{common_resources.prefix}{region}"
        function_name = "sidewalk_claim"
        lambda_role = create_base_lambda_role(self, function_name, common_resources)

        # Resolving the caller's user context reads the user-details row.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:GetItem"],
            resources=[get_table_arn(USER_TABLE_NAMES['USER_DETAILS'], region)]
        ))

        from_node_destination_name = sidewalk_from_node_destination_name(common_resources.prefix, region)
        location_destination_name = sidewalk_location_destination_name(common_resources.prefix, region)

        # rmng-claim-base publishes the CA key ARN, so a deployment without the claim group fails here.
        grant_claim_chain(self, lambda_role, region)
        # The node record: the transport and the device's alias_sidewalk, both conditional updates; consistent reads find the device to reuse and catch a Wi-Fi claim's move.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["dynamodb:GetItem", "dynamodb:UpdateItem"],
            resources=[get_table_arn(TABLE_NAMES['NODE_DETAILS'], region)]
        ))
        # group_node_db.SetAlias puts the device on the node's group row.
        grant_row_alias_write(lambda_role, region)
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iot:CreateThing", "iot:ListThingPrincipals"],
            # Node ids are opaque UUIDs, so there is no name to scope on; bridge grants the same.
            resources=[get_iot_thing_arn("*", region)]
        ))
        # Every claim registers a new certificate, attaches it to the thing with no policy, then deactivates and detaches the thing's others. RegisterCertificateWithoutCA names no resource type in the IAM reference, so it takes "*"; Attach/DetachThingPrincipal are checked against the cert.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iot:RegisterCertificateWithoutCA"],
            resources=["*"]
        ))
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iot:AttachThingPrincipal", "iot:DescribeCertificate", "iot:DetachThingPrincipal", "iot:UpdateCertificate"],
            resources=[f"arn:aws:iot:{region}:{Aws.ACCOUNT_ID}:cert/*"]
        ))
        # CreateWirelessDevice is checked against the new WirelessDevice and the destinations and profile it names. The request tag exists only for the new device, so it is required there; the destinations are pinned by exact ARN.
        sidewalk_arn = f"arn:aws:iotwireless:{SIDEWALK_REGION}:{Aws.ACCOUNT_ID}"
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:CreateWirelessDevice"],
            resources=[f"{sidewalk_arn}:WirelessDevice/*"],
            conditions={"StringEquals": {f"aws:RequestTag/{DEPLOYMENT_TAG_KEY}": deployment_tag}},
        ))
        # Any profile in the account: the one in use comes from SSM at claim time, and a reused device is packed with the profile it was minted against.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:CreateWirelessDevice"],
            resources=[f"{sidewalk_arn}:Destination/{from_node_destination_name}",
                       f"{sidewalk_arn}:Destination/{location_destination_name}",
                       f"{sidewalk_arn}:DeviceProfile/*"],
        ))
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:GetDeviceProfile"],
            resources=[f"{sidewalk_arn}:DeviceProfile/*"]
        ))
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["ssm:GetParameter"],
            resources=[get_ssm_parameter_arn(SIDEWALK_DEVICE_PROFILE_PARAMETER, region)]
        ))
        # Tags on create are authorised as TagResource, where aws:ResourceTag carries the request's tags (IAM global condition keys reference); on an existing device the resource condition stops another deployment's device being re-tagged into scope.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:TagResource"],
            resources=[f"{sidewalk_arn}:WirelessDevice/*"],
            conditions={"StringEquals": {
                f"aws:RequestTag/{DEPLOYMENT_TAG_KEY}": deployment_tag,
                f"aws:ResourceTag/{DEPLOYMENT_TAG_KEY}": deployment_tag,
            }},
        ))
        # GetWirelessDevice returns the device's private keys, so only this deployment's devices. Delete is for the surplus device of a claim that lost the race to name one, or could not name it. Update turns on positioning for a reused device minted without it.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:GetWirelessDevice", "iotwireless:DeleteWirelessDevice", "iotwireless:UpdateWirelessDevice"],
            resources=[f"{sidewalk_arn}:WirelessDevice/*"],
            conditions={"StringEquals": {f"aws:ResourceTag/{DEPLOYMENT_TAG_KEY}": deployment_tag}},
        ))
        # The update is also checked against the location destination it names, which carries no deployment tag.
        lambda_role.add_to_policy(iam.PolicyStatement(
            actions=["iotwireless:UpdateWirelessDevice"],
            resources=[f"{sidewalk_arn}:Destination/{location_destination_name}"],
        ))

        environment = {
            "SIDEWALK_DEVICE_PROFILE_PARAMETER": SIDEWALK_DEVICE_PROFILE_PARAMETER,
            "SIDEWALK_FROM_NODE_DESTINATION_NAME": from_node_destination_name,
            "SIDEWALK_LOCATION_DESTINATION_NAME": location_destination_name,
            "SIDEWALK_DEPLOYMENT_TAG": deployment_tag,
            "CLAIMING_CA_ID": CLAIMING_CA_ID,
        }

        self.sidewalk_claim_function = create_lambda_function(
            self, function_name,
            common_resources,
            lambda_role=lambda_role,
            environment=environment,
        )

        # /v1 is owned by rmng-core; attach under the SSM id rather than recreate it. Single call, so no verify route.
        sidewalk_resource_id = get_or_create_api_resource(
            self, "SidewalkResource", common_resources,
            v1_resource_id, "sidewalk"
        )
        claim_resource_id = get_or_create_api_resource(
            self, "SidewalkClaimResource", common_resources,
            sidewalk_resource_id, "claim"
        )
        create_cfn_api_method(
            self, "SidewalkClaimPostMethod", common_resources,
            claim_resource_id, "POST", self.sidewalk_claim_function
        )
        add_cors_options(
            self, "SidewalkClaimOptionsMethod", common_resources,
            claim_resource_id, allowed_methods=["POST"]
        )
