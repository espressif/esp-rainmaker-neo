// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package lambdautil

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// InvokeAsync invokes the named Lambda function asynchronously with the given payload.
func InvokeAsync(ctx context.Context, functionName string, payload interface{}) error {
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	lambdaClient := awscommon.GetLambdaClient()
	_, err = lambdaClient.Invoke(ctx, &lambda.InvokeInput{
		FunctionName:   aws.String(functionName),
		InvocationType: types.InvocationTypeEvent,
		Payload:        payloadBytes,
	})
	return err
}

// IsNotDeployed reports an invoke of a function that does not exist, which a caller of an optional hook treats as a no-op.
func IsNotDeployed(err error) bool {
	var notFound *types.ResourceNotFoundException
	return errors.As(err, &notFound)
}

// IsDeployed reports whether functionName exists, by a DryRun invoke that runs nothing, so it needs only the caller's lambda:InvokeFunction grant.
func IsDeployed(ctx context.Context, functionName string) (bool, error) {
	_, err := awscommon.GetLambdaClient().Invoke(ctx, &lambda.InvokeInput{
		FunctionName:   aws.String(functionName),
		InvocationType: types.InvocationTypeDryRun,
	})
	if IsNotDeployed(err) {
		return false, nil
	}
	return err == nil, err
}
