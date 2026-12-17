// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"errors"
	"net/http"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// ClaimForPlugin moves the node onto the plugin's transport while its record is still as read (nil for none). A node on another plugin or holding a role is 403, and a record that changed since the read is 503, so the caller retries.
func ClaimForPlugin(rmngCtx *rmngctx.RmngContext, nodeID, plugin string, read *node_details_db.NodeDetails) error {
	err := node_details_db.NewNodeDetailsDB(rmngCtx).ClaimForCloudTransportAsRead(nodeID, plugin, read)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, node_details_db.ErrOwnedByOtherCloudTransport):
		return rmerror.NewRMError(err, "the node is on another plugin's transport, or has a role").WithClientStatus(http.StatusForbidden, "This node is on another plugin's transport, or has a role")
	case errors.Is(err, node_details_db.ErrNodeChanged):
		return rmerror.NewRMError(err, "the node changed since it was read").WithClientStatus(http.StatusServiceUnavailable, "The node changed while it was being claimed; retry")
	}
	return rmerror.NewRMError(err, "failed to move the node onto the plugin's transport")
}

// RecordCloudTransport types the node's record for the transports decided at association and returns the alias the plugin recorded: PureMatterNode -> matter_bridge and ""; PluginNode("custom", ...) -> custom and the record's alias_custom, "" before the plugin pairs. A node on its own session is typed by its registration and left alone.
func RecordCloudTransport(rmngCtx *rmngctx.RmngContext, nodeID string, nodeTransports group_node_db.NodeTransports) (alias string, err error) {
	pureMatter := nodeTransports == group_node_db.PureMatterNode
	if !pureMatter && transport.IsBuiltIn(nodeTransports.CloudTransport) {
		return "", nil
	}
	if err := errors.Join(rmngCtx.SetAllow(utils.NodeAdminAdd, nodeID), rmngCtx.SetAllow(utils.NodeGet, nodeID)); err != nil {
		return "", rmerror.NewRMError(err, "failed to set allow")
	}
	if pureMatter {
		if err := node_details_db.NewNodeDetailsDB(rmngCtx).SetCloudTransportMatterBridge(nodeID); err != nil {
			return "", rmerror.NewRMError(err, "failed to record the node's cloud transport")
		}
		return "", nil
	}
	// Claimed against the record as read now, so a registered device's record is moved in place rather than seen as changed.
	read, err := GetRecord(rmngCtx, nodeID)
	if err != nil {
		return "", err
	}
	if err := ClaimForPlugin(rmngCtx, nodeID, nodeTransports.CloudTransport, read); err != nil {
		return "", rmerror.NewRMError(err, "failed to record the node's cloud transport")
	}
	return read.Alias(transport.AliasFor(nodeTransports.CloudTransport)), nil
}
