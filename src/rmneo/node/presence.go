// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/nodes_online_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// RecordConnect stores the session a connect event opened, so a later disconnect can be matched to it.
func RecordConnect(rmngCtx *rmngctx.RmngContext, event transport.PresenceEvent) error {
	err := nodes_online_db.NewNodesOnlineDB(rmngCtx).AddNodeSession(nodes_online_db.NodesOnlineEntry{
		ClientID:      event.ClientID,
		SessionID:     event.SessionID,
		IPAddress:     event.IPAddress,
		PrincipalID:   event.PrincipalID,
		Timestamp:     event.Timestamp,
		EventType:     event.EventType,
		VersionNumber: event.VersionNumber,
	})
	if err != nil {
		return rmerror.NewRMError(err, "failed to record the node's session")
	}
	return nil
}

// RecordDisconnect marks the node offline and tells its roles and plugin; a disconnect of an older session than the stored one changes nothing.
func RecordDisconnect(rmngCtx *rmngctx.RmngContext, event transport.PresenceEvent) error {
	ends, err := endsCurrentSession(rmngCtx, event)
	if err != nil || !ends {
		return err
	}
	n := NewNode(event.ClientID)
	// The hooks still run when the shadow write fails, as the node is offline either way.
	offlineErr := n.markOffline(rmngCtx, event)
	return errors.Join(offlineErr, n.invokeDisconnectedHooks(rmngCtx, event))
}

func endsCurrentSession(rmngCtx *rmngctx.RmngContext, event transport.PresenceEvent) (bool, error) {
	current, err := nodes_online_db.NewNodesOnlineDB(rmngCtx).GetNodeSessionInfo(event.ClientID)
	if errors.Is(err, nodes_online_db.ErrNodeNotFound) {
		return false, nil
	}
	if err != nil {
		return false, rmerror.NewRMError(err, "failed to read the node's session")
	}
	return SessionMatches(current, event), nil
}

func (n *Node) markOffline(rmngCtx *rmngctx.RmngContext, event transport.PresenceEvent) error {
	shadow := BuildDisconnectShadow(event)
	writes := []func() error{
		func() error { return n.WriteToReportedShadow(rmngCtx, shadow) },
		func() error { return n.WriteToIndexedReportedShadow(rmngCtx, shadow) },
	}
	if _, _, _, err := parallel.ProcessParallel(rmngCtx.Context, writes, func(_ context.Context, write func() error) (struct{}, error) { return struct{}{}, write() }); err != nil {
		return rmerror.NewRMError(err, "failed to mark the node offline")
	}
	return nil
}

// invokeDisconnectedHooks takes the transport and roles from the group-node row markOffline already read, and from the node record only for a node in no group.
func (n *Node) invokeDisconnectedHooks(rmngCtx *rmngctx.RmngContext, event transport.PresenceEvent) error {
	hooksNode := hooks.Node{NodeID: n.ThingName}
	// Legacy handling: a row main wrote whose roles could not be copied falls through to the node record.
	if groups, err := n.GetNodesGroups(rmngCtx); err == nil && groups.Group != "" && !groups.LegacyWithoutRoles() {
		hooksNode.CloudTransport, hooksNode.Roles = groups.CloudTransport, groups.Roles
	} else {
		details, err := node_details_db.NewNodeDetailsDB(rmngCtx).GetNodeDetails(n.ThingName)
		if err != nil {
			return rmerror.NewRMError(err, "failed to read the node to invoke its node-disconnected hook")
		}
		if details == nil {
			return nil
		}
		hooksNode.CloudTransport, hooksNode.Roles = details.CloudTransport(), details.Roles()
	}
	hooks.OnNodeDisconnected(rmngCtx, hooksNode, event)
	return nil
}
