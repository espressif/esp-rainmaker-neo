# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

from aws_cdk import (
    RemovalPolicy,
    Stack,
    aws_dynamodb as dynamodb,
    aws_iam as iam,
    aws_iot as iot,
)
from constructs import Construct

from app_common import (
    CommonResources,
    ManagedTable,
    create_base_lambda_role,
    create_iot_rule_log_group,
    create_iot_rule_role,
    create_iot_topic_rule,
    create_lambda_function,
    create_ssm_string_parameter,
    setup_sqs_lambda_infra,
)
from arn_utils import get_table_arn
from src.rmneo.stacks.base_res_constants import (
    IOT_RULE_NAMES,
    SSM_PARAMETERS,
    TABLE_NAMES,
)


class TimeseriesBase(Construct):
    """Base/infrastructure resources for Timeseries service - DynamoDB tables"""

    def __init__(self, scope: Construct, construct_id: str, common_resources: CommonResources, **kwargs) -> None:
        super().__init__(scope, construct_id, **kwargs)

        # Create DynamoDB table for raw_ts_data
        self.raw_ts_data_table = ManagedTable(
            self,
            "RawTsDataTable",
            common_resources=common_resources,
            table_name=TABLE_NAMES['RAW_TS_DATA'],
            partition_key=dynamodb.Attribute(
                name="node_key_dt",
                type=dynamodb.AttributeType.STRING
            ),
            sort_key=dynamodb.Attribute(
                name="ts",
                type=dynamodb.AttributeType.NUMBER
            ),
            stream=dynamodb.StreamViewType.NEW_AND_OLD_IMAGES,
            time_to_live_attribute="expires_on",
            removal_policy=RemovalPolicy.DESTROY,
        )

        # Create DynamoDB table for processed_ts_data
        self.processed_ts_data_table = ManagedTable(
            self,
            "ProcessedTsDataTable",
            common_resources=common_resources,
            table_name=TABLE_NAMES['PROCESSED_TS_DATA'],
            partition_key=dynamodb.Attribute(
                name="node_key_dt",
                type=dynamodb.AttributeType.STRING
            ),
            sort_key=dynamodb.Attribute(
                name="interval_key",
                type=dynamodb.AttributeType.STRING
            ),
            removal_policy=RemovalPolicy.DESTROY,
        )

        # Store stream ARN in SSM for use in core stack
        # Cannot be hardcoded as stream ARNs include a timestamp generated at table creation time
        create_ssm_string_parameter(
            self, "RawTsDataTableStreamArnParameter",
            parameter_name=SSM_PARAMETERS['RAW_TS_DATA_STREAM_ARN'],
            string_value=self.raw_ts_data_table.table_stream_arn,
            description="DynamoDB Stream ARN for raw_ts_data table"
        )


class TimeseriesCore(Construct):
    """Core/compute resources for Timeseries service - IoT rule for data ingestion"""
    
    def __init__(self, scope: Construct, construct_id: str, common_resources: CommonResources, **kwargs) -> None:
        super().__init__(scope, construct_id, **kwargs)

        region = Stack.of(self).region
        log_group = create_iot_rule_log_group(
            self, "TimeseriesLogGroup", rule_name="timeseries",
        )

        # Keep legacy single-point timeseries messages on the direct IoT Rule -> DynamoDB
        # path so existing devices do not incur a Lambda invocation.
        iot_rule_role = create_iot_rule_role(
            self, "TimeseriesIoTRuleRole",
            role_name="timeseries-iot-rule-role",
            common_resources=common_resources,
            description="Role for timeseries IoT rules to access DynamoDB and SQS",
        )
        iot_rule_role.add_to_policy(iam.PolicyStatement(
            actions=[
                "dynamodb:PutItem",
                "dynamodb:UpdateItem"
            ],
            resources=[get_table_arn(TABLE_NAMES['RAW_TS_DATA'], region)]
        ))

        # Batched timeseries messages use a dedicated topic and Lambda which writes one raw
        # table row per data point.
        function_name = "timeseries_ingest_handler"
        timeseries_ingest_role = create_base_lambda_role(self, function_name, common_resources)
        timeseries_ingest_role.add_to_policy(iam.PolicyStatement(
            actions=[
                "dynamodb:BatchWriteItem",
                "dynamodb:PutItem",
            ],
            resources=[get_table_arn(TABLE_NAMES['RAW_TS_DATA'], region)]
        ))
        self.timeseries_ingest_function = create_lambda_function(
            self,
            function_name,
            common_resources,
            lambda_role=timeseries_ingest_role,
        )

        # Provision both delivery paths so node_ts_batch_rule can be switched
        # between Lambda-direct and SQS at runtime. In SQS mode, the event
        # source mapping batches MQTT timeseries messages and applies backpressure before
        # invoking timeseries_ingest_handler.
        batch_sqs_infra = setup_sqs_lambda_infra(
            self,
            name_prefix="timeseries-ingest",
            construct_id_prefix="TimeseriesIngest",
            lambda_function=self.timeseries_ingest_function,
            lambda_role=timeseries_ingest_role,
            iot_rule_role=iot_rule_role,
        )
        self.timeseries_ingest_queue = batch_sqs_infra.queue
        self.timeseries_ingest_dlq = batch_sqs_infra.dlq
        self.iot_rule_role = iot_rule_role
        self.iot_rule_error_role = batch_sqs_infra.error_role

        # Keep the legacy single-point rule's existing error-action role.
        error_role = create_iot_rule_role(
            self, "TimeseriesErrorRole",
            role_name="timeseries-iot-rule-error-role",
            common_resources=common_resources,
        )
        error_role.add_to_policy(iam.PolicyStatement(
            actions=[
                "logs:CreateLogStream",
                "logs:PutLogEvents"
            ],
            resources=[log_group.log_group_arn + ":*"]
        ))

        # Legacy single-point ingestion rule. In expires_on, `d + 0 = d` rejects a string d: comparisons coerce "30" to a number, but + concatenates it ("30" + 0 = "300").
        node_ts_rule = create_iot_topic_rule(
            self, "NodeTsRule",
            rule_name="node_ts_rule",
            topic_rule_payload=iot.CfnTopicRule.TopicRulePayloadProperty(
                sql="""
                SELECT
                    topic(3) as node_id,
                    k as key,
                    dt,
                    tz,
                    t as ts,
                    v as value,
                    cumulative,
                    CASE d >= 1 AND d <= 65535 AND floor(d) = d AND d + 0 = d
                        WHEN true THEN floor(t / 1000) + d * 86400
                    END as expires_on,
                    concat(topic(3), '.', k, '.', dt) as node_key_dt
                FROM 'rainmaker/nodes/+/ts/+'
                """,
                aws_iot_sql_version="2016-03-23",
                actions=[
                    iot.CfnTopicRule.ActionProperty(
                        dynamo_d_bv2=iot.CfnTopicRule.DynamoDBv2ActionProperty(
                            put_item=iot.CfnTopicRule.PutItemInputProperty(
                                table_name=TABLE_NAMES['RAW_TS_DATA']
                            ),
                            role_arn=iot_rule_role.role_arn
                        )
                    )
                ],
                rule_disabled=False,
                description="Rule for timeseries data ingestion with basic ingest",
                error_action=iot.CfnTopicRule.ActionProperty(
                    cloudwatch_logs=iot.CfnTopicRule.CloudwatchLogsActionProperty(
                        log_group_name=log_group.log_group_name,
                        role_arn=error_role.role_arn
                    )
                )
            )
        )

        # Add dependency to ensure the role is created before the rule
        node_ts_rule.add_resource_dependency(iot_rule_role.node.default_child)
        node_ts_rule.add_resource_dependency(error_role.node.default_child)

        # Dedicated batch ingestion rule. The extra "batch" topic segment keeps
        # it disjoint from node_ts_rule while remaining covered by existing
        # device and plugin `.../ts/*` publish policies.
        node_ts_batch_rule = create_iot_topic_rule(
            self, "NodeTsBatchRule",
            rule_name=IOT_RULE_NAMES['NODE_TS_BATCH'],
            topic_rule_payload=iot.CfnTopicRule.TopicRulePayloadProperty(
                sql="""
                SELECT
                    topic(3) as node_id,
                    * as payload
                FROM 'rainmaker/nodes/+/ts/+/batch'
                """,
                aws_iot_sql_version="2016-03-23",
                actions=[
                    iot.CfnTopicRule.ActionProperty(
                        lambda_=iot.CfnTopicRule.LambdaActionProperty(
                            function_arn=self.timeseries_ingest_function.function_arn
                        )
                    )
                ],
                rule_disabled=False,
                description="Rule for batched timeseries data ingestion with basic ingest",
                error_action=batch_sqs_infra.error_action,
            )
        )

        self.timeseries_ingest_function.add_permission(
            "TimeseriesIngestInvokePermission",
            principal=iam.ServicePrincipal("iot.amazonaws.com"),
            action="lambda:InvokeFunction",
            source_arn=node_ts_batch_rule.attr_arn,
        )

        for dep in batch_sqs_infra.dependencies:
            node_ts_batch_rule.add_resource_dependency(dep)

        # Store rule references for potential use in other constructs.
        self.node_ts_rule = node_ts_rule
        self.node_ts_batch_rule = node_ts_batch_rule
