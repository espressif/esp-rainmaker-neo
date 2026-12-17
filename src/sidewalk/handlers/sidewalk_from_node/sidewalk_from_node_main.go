// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Sidewalk from-node runs in us-east-1, the only region AWS IoT Core for Amazon Sidewalk serves, and reaches the deployment's region through RMNG_REGION (docs/en/specs/sidewalk.md section 8).
package main

import (
	"github.com/aws/aws-lambda-go/lambda"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
)

func main() {
	lambda.Start(sidewalktransport.Transport{}.FromNode)
}
