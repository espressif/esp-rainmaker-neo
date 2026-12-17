// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
)

// TableReadFailure fails every GetItem and Query on one table and its indexes, standing in for a throttled table when the read under test is not the first of the request (DynamoDBMock.NextGetItemError fails only the first GetItem).
type TableReadFailure struct {
	awscommon.DynamoDBClientInterface
	Table string
	Err   error
}

func (t TableReadFailure) GetItem(ctx context.Context, params *dynamodb.GetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if aws.ToString(params.TableName) == t.Table {
		return nil, t.Err
	}
	return t.DynamoDBClientInterface.GetItem(ctx, params, optFns...)
}

func (t TableReadFailure) Query(ctx context.Context, params *dynamodb.QueryInput, optFns ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if aws.ToString(params.TableName) == t.Table {
		return nil, t.Err
	}
	return t.DynamoDBClientInterface.Query(ctx, params, optFns...)
}

// TableUpdateFailure fails every UpdateItem on one table, standing in for a throttled write.
type TableUpdateFailure struct {
	awscommon.DynamoDBClientInterface
	Table string
	Err   error
}

func (t TableUpdateFailure) UpdateItem(ctx context.Context, params *dynamodb.UpdateItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if aws.ToString(params.TableName) == t.Table {
		return nil, t.Err
	}
	return t.DynamoDBClientInterface.UpdateItem(ctx, params, optFns...)
}
