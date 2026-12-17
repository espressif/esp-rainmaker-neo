// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package plugin is what a plugin's Lambdas build on; it imports core, so core must never import it.
package plugin

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// ToNodeLambdaHandler drops what is not for a node on pluginTransport before pluginTransport.ToNode, so a plugin never sends for a node it does not own.
func ToNodeLambdaHandler(pluginTransport transport.Transport) func(context.Context, json.RawMessage) error {
	return func(ctx context.Context, raw json.RawMessage) error {
		var event transport.ToNodeEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			rlog.Error(ctx).Err(err).Msg("Dropped a malformed to-node event")
			return nil
		}
		if strings.HasSuffix(event.Topic, "/from_cloud") {
			return sendFromCloud(ctx, pluginTransport, event)
		}
		return sendParams(ctx, pluginTransport, event)
	}
}

func sendParams(ctx context.Context, pluginTransport transport.Transport, event transport.ToNodeEvent) error {
	nodeID, shadow, err := transport.ParsePluginParamsTopic(pluginTransport.Name(), event.Topic)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("Dropped a to-node message on a topic this plugin does not own")
		return nil
	}
	rctx, groups, err := supportsTransport(ctx, pluginTransport, nodeID, event.SentAt, event.Member)
	if rctx == nil {
		return err
	}
	// Only the shadow segment of the publish grant is bound to the caller, so it is the only proof the publisher holds the node's group.
	if actual := node.GetShadowNameForNodeGroups(groups); actual != shadow {
		rlog.Error(rctx).Str("claimed_shadow", shadow).Msg("Dropped a to-node message whose topic does not match the node's own group")
		return nil
	}
	kind := transport.ToNodeParams
	if len(event.Member) > 0 {
		kind = transport.ToNodeGroupControl
	}
	return pluginTransport.ToNode(rctx, transport.ToNodeMessage{Kind: kind, NodeID: nodeID, Shadow: shadow, Alias: groups.Alias, Payload: event.Payload, SentAt: sentAt(event.SentAt)})
}

func sendFromCloud(ctx context.Context, pluginTransport transport.Transport, event transport.ToNodeEvent) error {
	nodeID, err := transport.ParsePluginFromCloudTopic(pluginTransport.Name(), event.Topic)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("Dropped a to-node message on a topic this plugin does not own")
		return nil
	}
	rctx, groups, err := supportsTransport(ctx, pluginTransport, nodeID, event.SentAt, nil)
	if rctx == nil {
		return err
	}
	return pluginTransport.ToNode(rctx, transport.ToNodeMessage{Kind: transport.ToNodeFromCloud, NodeID: nodeID, Alias: groups.Alias, Payload: event.Payload, SentAt: sentAt(event.SentAt)})
}

// supportsTransport trusts member because only core invokes the Lambda directly, and acts as the node because the rule already proved the publish went to its topic.
func supportsTransport(ctx context.Context, pluginTransport transport.Transport, nodeID string, sentAtMillis int64, member json.RawMessage) (*rmngctx.RmngContext, group_node_db.NodesGroups, error) {
	if maxAge := pluginTransport.ToNodeMaxAge(); maxAge > 0 && sentAtMillis > 0 {
		if age := time.Since(time.UnixMilli(sentAtMillis)); age > maxAge {
			rlog.Warn(ctx).Str("node_id", nodeID).Dur("age", age).Msg("Dropped a to-node message older than the transport sends")
			return nil, group_node_db.NodesGroups{}, nil
		}
	}
	recipient := node.NewNode(nodeID)
	rctx := rmngctx.NewRmngContextWithNode(ctx, recipient, nodeID)
	rctx.EnrichLogger("node_id", nodeID)
	if len(member) > 0 {
		if err := recipient.SetMemberGroups(member); err != nil {
			rlog.Warn(rctx).Err(err).Msg("Dropped a to-node message whose member cannot be read")
			return nil, group_node_db.NodesGroups{}, nil
		}
	}
	groups, err := recipient.GetNodesGroups(rctx)
	if err != nil {
		return nil, group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to read the node's groups")
	}
	switch {
	case groups.Group == "":
		rlog.Warn(rctx).Msg("Dropped a to-node message for a node in no group")
		return nil, group_node_db.NodesGroups{}, nil
	case groups.CloudTransport != pluginTransport.Name():
		rlog.Warn(rctx).Str("transport", groups.CloudTransport).Msg("Dropped a to-node message for a node not on this plugin")
		return nil, group_node_db.NodesGroups{}, nil
	}
	return rctx, groups, nil
}

func sentAt(sentAtMillis int64) time.Time {
	if sentAtMillis == 0 {
		return time.Time{}
	}
	return time.UnixMilli(sentAtMillis)
}
