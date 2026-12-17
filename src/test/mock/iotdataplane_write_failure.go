// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"context"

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
