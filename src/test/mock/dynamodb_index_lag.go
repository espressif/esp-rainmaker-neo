// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
)

// IndexLag answers every Query on one index with Items, standing in for a global secondary index that has not caught up with the base table (DynamoDBMock's indexes never lag).
type IndexLag struct {
	awscommon.DynamoDBClientInterface
	Index string
	Items []map[string]types.AttributeValue
}

func (l IndexLag) Query(ctx context.Context, params *dynamodb.QueryInput, optFns ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if aws.ToString(params.IndexName) == l.Index {
		return &dynamodb.QueryOutput{Items: l.Items, Count: int32(len(l.Items))}, nil
	}
	return l.DynamoDBClientInterface.Query(ctx, params, optFns...)
}
