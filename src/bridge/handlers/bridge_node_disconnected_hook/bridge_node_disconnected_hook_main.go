// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Lambda rmng-bridge-node-disconnected-hook: core invokes it when a bridge's current session ends; it marks the bridge's children offline.
package main

import (
	"context"
	"errors"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/aws/aws-lambda-go/lambda"

	"github.com/espressif/esp-rainmaker-neo/src/bridge/db/bridge_children_db"
	bridgetransport "github.com/espressif/esp-rainmaker-neo/src/bridge/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/nodes_online_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// presenceFanoutConcurrency bounds in-flight UpdateThingShadow calls
// per bridge disconnect.
const presenceFanoutConcurrency uint = 10

// onBridgeDisconnect marks a bridge's children offline. A failure is returned so the event is retried, and the session is checked again because a retry can run after the bridge reconnected.
func onBridgeDisconnect(rmngCtx *rmngctx.RmngContext, event hooks.NodeDisconnectedEvent) error {
	parent := event.NodeID

	current, err := nodes_online_db.NewNodesOnlineDB(rmngCtx).GetNodeSessionInfo(parent)
	if err != nil && !errors.Is(err, nodes_online_db.ErrNodeNotFound) {
		return rmerror.NewRMError(err, "failed to read the bridge's session")
	}
	if err != nil || !node.SessionMatches(current, event.PresenceEvent) {
		rlog.Debug(rmngCtx).Str("parent", parent).Msg("the event is not for the bridge's current session; its children stay as they are")
		return nil
	}

	children, err := bridge_children_db.NewBridgeChildrenDB(rmngCtx).GetChildrenByParent(parent)
	if err != nil {
		return rmerror.NewRMError(err, "failed to list the bridge's children")
	}

	// DisconnectInfo carries the bridge's disconnect timing — semantically
	// correct for each child since they are offline because their bridge dropped.
	shadowData := node.BuildDisconnectShadow(event.PresenceEvent)

	_, _, _, err = parallel.ProcessParallel(rmngCtx.Context, children, func(_ context.Context, child bridge_children_db.ChildEntry) (struct{}, error) {
		childNode := node.NewNode(child.ChildNodeID)
		childCtx := rmngctx.NewRmngContextWithCtx(rmngCtx.Context, childNode)
		err := errors.Join(childNode.WriteToReportedShadow(childCtx, shadowData), childNode.WriteToIndexedReportedShadow(childCtx, shadowData))
		if err != nil {
			return struct{}{}, rmerror.NewRMError(err, "failed to mark child "+child.ChildNodeID+" offline")
		}
		return struct{}{}, nil
	}, parallel.ParallelOptions{MaxRoutines: presenceFanoutConcurrency})
	return err
}

func main() {
	lambda.Start(hooks.NodeDisconnectedLambdaHandler(bridgetransport.Transport{}, onBridgeDisconnect))
}
