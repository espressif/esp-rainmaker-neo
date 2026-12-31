#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""CDK app for the optional `sidewalk` stack group (Amazon Sidewalk support).

Deploying this group *is* the enablement: it stands up the claim route, the
plugin's hooks and the from-node resources. Sidewalk keeps no table or index of its
own: it records the node's wireless device on the node record and its group row. A deployment that does not deploy it creates nothing
(see docs/en/specs/sidewalk.md).

The group is kept out of the default `make deploy` sweep through
DEPLOY_SKIP_GROUPS and deployed only when named explicitly
(`make deploy-sidewalk`). `make publish` still ships its templates.

Two regions are in play. AWS IoT Core for Amazon Sidewalk operates only in
us-east-1, so the destinations, the wireless devices and the from-node and
location rules -- and therefore the functions those rules invoke, since a rule's
Lambda action is same-region -- are pinned there. Everything else lives in the deployment's own
region and is reached across the boundary with RMNG_REGION, the way the Alexa
and SmartThings skill stacks already work.

Bootstraps under its own `sidewalk` qualifier, like alexa, so run `make setup-sidewalk` once. A shared `rmng`
qualifier would put the rmng bootstrap names in us-east-1 under this group's toolkit stack.
"""
import _bootstrap  # noqa: F401 — sys.path setup; must precede every repo-local import

import os

import aws_cdk as cdk
from aws_cdk import Tags

from app_common import CommonResources, apply_common_tags, get_rmng_region
from src.sidewalk.handlers.core import SIDEWALK_REGION
from src.sidewalk.stacks.rmng_sidewalk_core_stack import RMNGSidewalkCoreStack
from src.sidewalk.stacks.rmng_sidewalk_wireless_stack import RMNGSidewalkWirelessStack

app = cdk.App()
apply_common_tags(app)

is_publish = os.environ.get("CDK_PUBLISH") == "true"
rmng_region = get_rmng_region()
deploy_region = os.environ.get("AWS_REGION", "")
if not is_publish:
    Tags.of(app).add("AppRegion", rmng_region)

# A fresh synthesizer per stack, as in alexa.py: one shared instance makes every stack publish every other stack's assets.
def custom_synthesizer() -> cdk.DefaultStackSynthesizer:
    return cdk.DefaultStackSynthesizer(
        qualifier="sidewalk",
        file_assets_bucket_name="cdk-${Qualifier}-assets-${AWS::AccountId}-${AWS::Region}",
    )


def _common():
    return CommonResources(
        api_gateway_id="",
        api_gateway_root_resource_id="",
        admin_api_resource_id="",
        cognito_authorizer_id="",
        prefix="rmng-",
    )


# deploy.sh runs this app once per region regions_for_group lists for sidewalk, so each stack is emitted only on its own pass; `is_publish or not deploy_region` keeps both in a published template.

# The deployment's own region: the claim route, the config hook, the to-node function.
if is_publish or not deploy_region or deploy_region == rmng_region:
    RMNGSidewalkCoreStack(
        app, "rmng-sidewalk-core", _common(),
        synthesizer=custom_synthesizer(),
        description="RMNG Sidewalk Core Stack - claim route, config hook, to-node rule and function",
    )

# One wireless stack per deployment, all in us-east-1, so the stack name carries the deployment's region; the construct id matches the Stackfile's `template:` value.
if is_publish or not deploy_region or deploy_region == SIDEWALK_REGION:
    RMNGSidewalkWirelessStack(
        app, "rmng-sidewalk-wireless", _common(),
        stack_name=f"rmng-sidewalk-wireless-{rmng_region}",
        # Blank when publishing, following alexa, so a published template carries no one deployment's region.
        rmng_region_default="" if is_publish else rmng_region,
        synthesizer=custom_synthesizer(),
        description="RMNG Sidewalk Wireless Stack - IoT Wireless from-node and location destinations, rules and functions",
    )

app.synth()
