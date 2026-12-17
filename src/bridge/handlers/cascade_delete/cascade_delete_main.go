//go:build !scalable

// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Lambda rmng-bridge-node-left-group-hook: core async-invokes it under the node-left-group hook when a bridge is removed from its group (DELETE API or node_reset) or moved to a new one; it deletes the bridge's children. See docs/en/specs/bridge.md §5.8.
package main

import (
	"context"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/aws/aws-lambda-go/lambda"

	"github.com/espressif/esp-rainmaker-neo/src/bridge/cascade"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func handleCascadeDelete(ctx context.Context, event hooks.NodeLeftGroupEvent) error {
	parent := event.NodeID
	if parent == "" {
		return nil
	}
	// Core fires the hook with no old group on a first association, which §5.8 does not cascade; doing so would delete children added right after association.
	if event.OldGroupID == "" {
		return nil
	}

	rmngCtx := rmngctx.NewRmngContextWithNode(ctx, node.NewNode(parent), parent)
	// The bridge has been removed from its old group before cascade runs, so the event is the only carrier of that group's identity.
	return cascade.DeleteChildren(rmngCtx, parent, event.OldGroupID)
}

func main() {
	lambda.Start(handleCascadeDelete)
}
