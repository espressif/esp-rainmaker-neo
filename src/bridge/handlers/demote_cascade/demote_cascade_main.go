//go:build !scalable

// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Lambda rmng-bridge-node-roles-changed-hook: core async-invokes it under the node-roles-changed hook when a re-claim changes a node's cloud transport or drops one of its roles. A bridge re-claimed as a plain node relays for its children no more and the presence cascade skips it (it runs only for the bridge role), so this deletes them; any other node has no children. See docs/en/specs/bridge.md §5.8.
package main

import (
	"context"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/aws/aws-lambda-go/lambda"

	"github.com/espressif/esp-rainmaker-neo/src/bridge/cascade"
	"github.com/espressif/esp-rainmaker-neo/src/bridge/db/bridge_children_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func handleDemoteCascade(ctx context.Context, event hooks.NodeRolesChangedEvent) error {
	parent := event.NodeID
	if parent == "" {
		return nil
	}

	rmngCtx := rmngctx.NewRmngContextWithNode(ctx, node.NewNode(parent), parent)
	// A re-claim leaves the node in its group, and children are tethered to their bridge's group.
	myGroup, err := bridge_children_db.NewBridgeChildrenDB(rmngCtx).GetMyGroup()
	if err != nil {
		return rmerror.NewRMError(err, "demote cascade: failed to look up the node's group")
	}
	return cascade.DeleteChildren(rmngCtx, parent, myGroup.Group)
}

func main() {
	lambda.Start(handleDemoteCascade)
}
