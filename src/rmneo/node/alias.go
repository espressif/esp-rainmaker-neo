// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// GetNodeByAlias is the node whose group row holds externalID, the cloud transport's own id for a device, with its groups loaded so naming its shadow costs no read; nil, nil means drop the message.
func GetNodeByAlias(rmngCtx *rmngctx.RmngContext, cloudTransport, externalID string) (*Node, error) {
	row, err := group_node_db.NewGroupNodeDB(rmngCtx).RowByAlias(cloudTransport, externalID)
	if errors.Is(err, group_node_db.ErrAliasNamedTwice) {
		rlog.Warn(rmngCtx).Err(err).Msg("Refused a from-node message from a device two group rows name")
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Dropped rather than retried: the device was never claimed here, or its node is in no group.
	if row == nil {
		rlog.Warn(rmngCtx).Msg("Discarded a from-node message from a device no group row names")
		return nil, nil
	}
	rmngCtx.EnrichLogger("node_id", row.NodeID)
	node := NewNode(row.NodeID)
	node.SetNodesGroups(row.ToNodesGroups())
	return node, nil
}
