# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Unit tests for the CloudFront viewer-config discovery handler. Run with `pytest test/unittest/`; no AWS needed."""
import os
import sys
import types

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "../../cdk/apps"))
import _bootstrap  # noqa: E402,F401  puts cdk/utils and the gsi_infra submodule on the path

DEFAULT_CERT = {"CloudFrontDefaultCertificate": True}
CERT_ARN = "arn:aws:acm:us-east-1:123456789012:certificate/example"


@pytest.fixture
def discover(monkeypatch):
    """Runs the inline handler against a stubbed stack and distribution; returns the attributes it sends to CloudFormation."""
    sent = []
    stubs = {
        "boto3": types.ModuleType("boto3"),
        "cfnresponse": types.SimpleNamespace(SUCCESS="SUCCESS", FAILED="FAILED", send=lambda event, ctx, status, data, physical_id: sent.append((status, data))),
        "botocore": types.ModuleType("botocore"),
        "botocore.exceptions": types.SimpleNamespace(ClientError=Exception),
    }
    for name, module in stubs.items():
        monkeypatch.setitem(sys.modules, name, module)
    from app_common import _CLOUDFRONT_VIEWER_DISCOVERY_CODE

    def run(distribution_config):
        namespace = {}
        exec(_CLOUDFRONT_VIEWER_DISCOVERY_CODE, namespace)
        distribution_id = "E123" if distribution_config is not None else None
        namespace["find_physical_id"] = lambda stack_id, logical_id: distribution_id
        namespace["boto3"].client = lambda service: types.SimpleNamespace(get_distribution_config=lambda Id: {"DistributionConfig": distribution_config})
        event = {"RequestType": "Update", "StackId": "stack", "PhysicalResourceId": "pid", "ResourceProperties": {"DistributionLogicalId": "CFDistributionRmngAdminDashboard"}}
        namespace["handler"](event, None)
        status, data = sent[-1]
        assert status == "SUCCESS"
        return data

    return run


def test_no_distribution_yet_keeps_the_default_certificate(discover):
    assert discover(None) == {"Aliases": [], "ViewerCertificate": DEFAULT_CERT}


def test_default_certificate_drops_the_ssl_fields_cloudfront_reports(discover):
    config = {"Aliases": {"Quantity": 0}, "ViewerCertificate": {"CloudFrontDefaultCertificate": True, "SSLSupportMethod": "vip", "MinimumProtocolVersion": "TLSv1", "CertificateSource": "cloudfront"}}
    assert discover(config) == {"Aliases": [], "ViewerCertificate": DEFAULT_CERT}


def test_attached_domain_and_acm_certificate_are_carried_over(discover):
    config = {
        "Aliases": {"Quantity": 1, "Items": ["dashboard.example.com"]},
        "ViewerCertificate": {"CloudFrontDefaultCertificate": False, "ACMCertificateArn": CERT_ARN, "SSLSupportMethod": "sni-only", "MinimumProtocolVersion": "TLSv1.2_2021", "Certificate": CERT_ARN, "CertificateSource": "acm"},
    }
    assert discover(config) == {
        "Aliases": ["dashboard.example.com"],
        "ViewerCertificate": {"AcmCertificateArn": CERT_ARN, "SslSupportMethod": "sni-only", "MinimumProtocolVersion": "TLSv1.2_2021"},
    }


def test_distribution_takes_its_aliases_and_certificate_from_the_discovery():
    from aws_cdk import (
        App,
        Stack,
        aws_cloudfront as cloudfront,
        aws_cloudfront_origins as origins,
    )
    from aws_cdk.assertions import Template

    from app_common import create_cloudfront_distribution

    stack = Stack(App(), "rmng-admin-dashboard")
    create_cloudfront_distribution(
        stack, "Distribution", distribution_name="rmng-admin-dashboard",
        default_behavior=cloudfront.BehaviorOptions(origin=origins.HttpOrigin("origin.example.com")),
    )
    template = Template.from_stack(stack)

    config = template.to_json()["Resources"]["CFDistributionRmngAdminDashboard"]["Properties"]["DistributionConfig"]
    discovery = "CustomResourceRmngAdminDashboardViewerDiscovery"
    assert (config["Aliases"], config["ViewerCertificate"]) == ({"Fn::GetAtt": [discovery, "Aliases"]}, {"Fn::GetAtt": [discovery, "ViewerCertificate"]})
    template.has_resource_properties("AWS::CloudFormation::CustomResource", {"DistributionLogicalId": "CFDistributionRmngAdminDashboard"})
