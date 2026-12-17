// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// GetRecord reads the node's record; nil, nil when it has none.
func GetRecord(rmngCtx *rmngctx.RmngContext, nodeID string) (*node_details_db.NodeDetails, error) {
	details, err := node_details_db.NewNodeDetailsDB(rmngCtx).GetNodeDetails(nodeID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read the node's record")
	}
	return details, nil
}

// RecordAlias names id as the plugin's own on the node's record in place of previous ("" for none) and returns the id the record names afterwards, as the first recorded wins: ("n1", alias, "", "d2") on a record naming "d1" returns "d1".
func RecordAlias(rmngCtx *rmngctx.RmngContext, nodeID string, alias transport.Alias, previous, id string) (string, error) {
	recorded, err := node_details_db.NewNodeDetailsDB(rmngCtx).RecordAlias(nodeID, alias, previous, id)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to record the plugin's id on the node")
	}
	return recorded, nil
}
