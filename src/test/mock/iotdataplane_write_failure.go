// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
)

// ShadowWriteFailure fails every UpdateThingShadow with Err and passes every other call through, standing in for a throttled shadow write.
type ShadowWriteFailure struct {
	awscommon.IoTDataPlaneClientInterface
	Err error
}

func (s ShadowWriteFailure) UpdateThingShadow(context.Context, *iotdataplane.UpdateThingShadowInput, ...func(*iotdataplane.Options)) (*iotdataplane.UpdateThingShadowOutput, error) {
	return nil, s.Err
}

// PublishFailure passes every Publish to the wrapped client, so a mock there records it, then fails it with Err; with Topic set only a Publish on Topic fails.
type PublishFailure struct {
	awscommon.IoTDataPlaneClientInterface
	Err   error
	Topic string
}

func (p PublishFailure) Publish(ctx context.Context, in *iotdataplane.PublishInput, optFns ...func(*iotdataplane.Options)) (*iotdataplane.PublishOutput, error) {
	out, err := p.IoTDataPlaneClientInterface.Publish(ctx, in, optFns...)
	if err != nil || (p.Topic != "" && aws.ToString(in.Topic) != p.Topic) {
		return out, err
	}
	return nil, p.Err
}

// ShadowReadFailure fails every GetThingShadow with Err.
type ShadowReadFailure struct {
	awscommon.IoTDataPlaneClientInterface
	Err error
}

func (s ShadowReadFailure) GetThingShadow(context.Context, *iotdataplane.GetThingShadowInput, ...func(*iotdataplane.Options)) (*iotdataplane.GetThingShadowOutput, error) {
	return nil, s.Err
}
