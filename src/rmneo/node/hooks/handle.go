// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"context"
	"slices"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

type NodeConfigUpload struct {
	NodeID  string
	Details *node_details_db.NodeDetails
}

// NodeConfigUploadedLambdaHandler: at least once; the config on the record is the idempotency key.
func NodeConfigUploadedLambdaHandler(pluginTransport transport.Transport, handle func(*rmngctx.RmngContext, NodeConfigUpload) error) func(context.Context, NodeConfigUploadedEvent) error {
	return func(ctx context.Context, event NodeConfigUploadedEvent) error {
		if !forRoleOrPlugin(ctx, pluginTransport.Name(), event.Node, transport.HookNodeConfigUploaded) {
			return nil
		}
		rctx := getContext(ctx, event.NodeID)
		details, err := node_details_db.NewNodeDetailsDB(rctx).GetNodeDetails(event.NodeID)
		if err != nil {
			return err
		}
		if details == nil || details.CloudTransport() != pluginTransport.Name() {
			rlog.Warn(rctx).Msg("Dropped a config upload for a node not on this plugin")
			return nil
		}
		return handle(rctx, NodeConfigUpload{NodeID: event.NodeID, Details: details})
	}
}

// NodeAssociatedLambdaHandler: at least once; (NodeID, GroupID) is the idempotency key.
func NodeAssociatedLambdaHandler(pluginTransport transport.Transport, handle func(*rmngctx.RmngContext, NodeAssociatedEvent) error) func(context.Context, NodeAssociatedEvent) error {
	return func(ctx context.Context, event NodeAssociatedEvent) error {
		if !forRoleOrPlugin(ctx, pluginTransport.Name(), event.Node, transport.HookNodeAssociated) {
			return nil
		}
		rctx := getContext(ctx, event.NodeID)
		rctx.EnrichLogger("group_id", event.GroupID)
		return handle(rctx, event)
	}
}

// NodeLeftGroupLambdaHandler: at least once; (NodeID, OldGroupID) is the idempotency key.
func NodeLeftGroupLambdaHandler(pluginTransport transport.Transport, handle func(*rmngctx.RmngContext, NodeLeftGroupEvent) error) func(context.Context, NodeLeftGroupEvent) error {
	return func(ctx context.Context, event NodeLeftGroupEvent) error {
		if !forRoleOrPlugin(ctx, pluginTransport.Name(), event.Node, transport.HookNodeLeftGroup) {
			return nil
		}
		rctx := getContext(ctx, event.NodeID)
		rctx.EnrichLogger("old_group_id", event.OldGroupID)
		return handle(rctx, event)
	}
}

// NodeDisconnectedLambdaHandler: at least once; (NodeID, Timestamp) is the idempotency key.
func NodeDisconnectedLambdaHandler(pluginTransport transport.Transport, handle func(*rmngctx.RmngContext, NodeDisconnectedEvent) error) func(context.Context, NodeDisconnectedEvent) error {
	return func(ctx context.Context, event NodeDisconnectedEvent) error {
		if !forRoleOrPlugin(ctx, pluginTransport.Name(), event.Node, transport.HookNodeDisconnected) {
			return nil
		}
		return handle(getContext(ctx, event.NodeID), event)
	}
}

// forRoleOrPlugin drops an event whose node does not name this stack as a role or as its plugin transport.
func forRoleOrPlugin(ctx context.Context, name string, node Node, hook transport.Hook) bool {
	if node.NodeID == "" || !slices.Contains(node.RolesAndPlugin(), name) {
		rlog.Warn(ctx).Str("hook", string(hook)).Str("node_id", node.NodeID).Str("transport", node.CloudTransport).Strs("roles", node.Roles).Msg("Dropped a lifecycle event for a node not on this role or plugin")
		return false
	}
	return true
}

// getContext acts only on nodeID: core authorized the event, and the handler works on that one node.
func getContext(ctx context.Context, nodeID string) *rmngctx.RmngContext {
	actor := &utils.SystemActor{SystemID: utils.SYSTEM_ACTOR}
	actor.Permissions.SetAllow(utils.NodeAll.String(), nodeID)
	return rmngctx.NewRmngContextWithNode(ctx, actor, nodeID)
}
