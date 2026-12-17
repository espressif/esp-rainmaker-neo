// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Sidewalk to-node: turn a parameter write published to a Sidewalk node's to-node topic into a message on the radio (see docs/en/specs/sidewalk.md section 9).
//
// The phone app publishes there directly and every other sender through node.SendParams, so one rule catches all of them.
package main

import (
	"github.com/aws/aws-lambda-go/lambda"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/plugin"
	sidewalktransport "github.com/espressif/esp-rainmaker-neo/src/sidewalk/transport"
)

func main() {
	lambda.Start(plugin.ToNodeLambdaHandler(sidewalktransport.Transport{}))
}
