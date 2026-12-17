// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// SetNodeAlias copies the plugin's own id for the device to the node's group row, when the row is the plugin's.
func SetNodeAlias(rmngCtx *rmngctx.RmngContext, nodeID, cloudTransport, id string) error {
	if err := group_node_db.NewGroupNodeDB(rmngCtx).SetAlias(nodeID, cloudTransport, id); err != nil {
		return rmerror.NewRMError(err, "failed to copy the plugin's id to the node's group row")
	}
	return nil
}

// SetNodeTransportDetails stores the plugin's details for its transport on the node's group row, which GET groups lists under transport_details.
func SetNodeTransportDetails(rmngCtx *rmngctx.RmngContext, nodeID, name string, details map[string]interface{}) error {
	if err := group_node_db.NewGroupNodeDB(rmngCtx).SetTransportDetails(nodeID, name, details); err != nil {
		return rmerror.NewRMError(err, "failed to store the plugin's transport details on the node's group row")
	}
	return nil
}
