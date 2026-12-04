# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

from aws_cdk import (
    Duration,
    Stack,
    aws_apigatewayv2 as apigwv2,
    aws_apigatewayv2_integrations as apigwv2_integ,
    aws_iam as iam,
    aws_lambda as lambda_,
)
from constructs import Construct

from app_common import (
    add_http_api_routes,
    create_http_api,
    create_lambda_log_group,
    discover_api_custom_domain,
    lambda_log_group_arn,
    stable_logical_id,
)

# The MCP endpoint's path, which is also the path of the server's RFC 8707 resource names.
MCP_PATH = "/v1/mcp"
PROTECTED_RESOURCE_METADATA_PATH = "/.well-known/oauth-protected-resource"


class McpServerConfig:
    """Configuration for the McpServerConstruct."""

    def __init__(
        self,
        # The ESP User issuer whose access tokens the server accepts, and the SSM parameter holding its JWKS.
        user_issuer: str = None,
        user_jwks_parameter: str = None,
        mcp_binary_path: str = None,
        mcp_extra_env: dict = None,
        mcp_extra_policies: list = None,
        mcp_timeout: Duration = Duration.seconds(10),
        # Family prefix prepended to Lambda physical names (e.g., "rmng-").
        prefix: str = "",
    ):
        self.user_issuer = user_issuer
        self.user_jwks_parameter = user_jwks_parameter
        self.mcp_binary_path = mcp_binary_path
        self.mcp_extra_env = mcp_extra_env or {}
        self.mcp_extra_policies = mcp_extra_policies or []
        self.mcp_timeout = mcp_timeout
        self.prefix = prefix


class McpServerConstruct(Construct):
    """Deploys the MCP server as a self-contained HTTP API: the API with CORS, and the MCP Lambda serving /v1/mcp and its own protected-resource metadata (RFC 9728), which names ESP User as the authorization server."""

    def __init__(self, scope: Construct, id: str, config: McpServerConfig, **kwargs) -> None:
        super().__init__(scope, id, **kwargs)

        region = Stack.of(self).region
        account_id = Stack.of(self).account

        # --- HTTP API Gateway v2 ---
        # TODO: The purpose for using this, instead of REST API Gateway was that we could send the WWW-Authenticate
        # custom header in the Unauthorized response. Check if that is truly the case, or we can use the REST API Gateway instead.
        self.http_api = create_http_api(
            self, "McpHttpApi",
            api_name="mcp-http-api",
            cors_preflight=apigwv2.CorsPreflightOptions(
                allow_methods=[apigwv2.CorsHttpMethod.GET, apigwv2.CorsHttpMethod.POST],
                allow_origins=["*"],
                allow_headers=["Content-Type", "Authorization"],
                max_age=Duration.days(1),
            ),
        )
        self.mcp_api = discover_api_custom_domain(
            self, "McpCustomDomainDiscovery",
            name="mcp-custom-domain-discovery",
            api_id=self.http_api.api_id,
            api_type="HTTP",
            default_url=self.http_api.api_endpoint,
            resource_path=MCP_PATH,
        )

        # --- MCP Lambda ---
        mcp_role_name = "mcp-server-role"
        mcp_role = iam.Role(
            self, "mcp_lambda_role",
            role_name=f"{config.prefix}{mcp_role_name}-{region}",
            assumed_by=iam.ServicePrincipal("lambda.amazonaws.com"),
        )
        mcp_role.node.default_child.override_logical_id(
            stable_logical_id("IAMRole", mcp_role_name))
        mcp_role.add_to_policy(iam.PolicyStatement(
            actions=["logs:CreateLogStream", "logs:PutLogEvents"],
            resources=[lambda_log_group_arn(self, f"{config.prefix}mcp-server")],
        ))

        # Add project-specific extra policies
        for stmt in config.mcp_extra_policies:
            mcp_role.add_to_policy(stmt)

        # The MCP verifier resolves the issuer + JWKS from these, and accepts only tokens addressed to this server's own names.
        mcp_env = {
            "AWS_ACCOUNT_ID": account_id,
            "USER_ISSUER": config.user_issuer or "",
            "USER_JWKS_PARA_NAME": config.user_jwks_parameter or "",
            "ACCEPTED_AUDIENCES": self.mcp_api.audiences,
        }
        mcp_env.update(config.mcp_extra_env)

        mcp_purpose = "mcp-server"
        mcp_aws_name = f"{config.prefix}{mcp_purpose}"
        self.mcp_function = lambda_.Function(
            self, "mcp",
            function_name=mcp_aws_name,
            handler="bootstrap",
            code=lambda_.Code.from_asset(path=config.mcp_binary_path),
            runtime=lambda_.Runtime.PROVIDED_AL2023,
            architecture=lambda_.Architecture.ARM_64,
            memory_size=128,
            timeout=config.mcp_timeout,
            role=mcp_role,
            environment=mcp_env,
            log_group=create_lambda_log_group(
                self, "mcp_log_group",
                purpose=mcp_purpose,
                aws_function_name=mcp_aws_name,
            ),
        )
        self.mcp_function.node.default_child.override_logical_id(
            stable_logical_id("LambdaFunc", mcp_purpose))

        # MCP routes
        mcp_integration = apigwv2_integ.HttpLambdaIntegration(
            "MCPIntegration", self.mcp_function
        )

        add_http_api_routes(
            self.http_api,
            path=MCP_PATH,
            methods=[apigwv2.HttpMethod.GET, apigwv2.HttpMethod.POST, apigwv2.HttpMethod.OPTIONS],
            integration=mcp_integration,
        )
        # The server's own RFC 9728 metadata, at the root form its 401 challenge names and the path-inserted form for its path.
        for path in (PROTECTED_RESOURCE_METADATA_PATH, PROTECTED_RESOURCE_METADATA_PATH + MCP_PATH):
            add_http_api_routes(self.http_api, path=path, methods=[apigwv2.HttpMethod.GET], integration=mcp_integration)
