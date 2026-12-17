// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group

import (
	"errors"
	"maps"
	"slices"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// GetNodesGroup returns the group, subgroups, cloud transport and roles on the node's group-node row; a row written by main gets its roles from the node record, copied onto the row so the next read needs no record. A failed copy is retried on the next read.
func GetNodesGroup(ctx *rmngctx.RmngContext, nodeID string) (group_node_db.NodesGroups, error) {
	row, err := group_node_db.NewGroupNodeDB(ctx).GetGroupNodeByNodeID(nodeID)
	if err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to read the node's group row")
	}
	if row == nil {
		return group_node_db.NodesGroups{}, nil
	}
	// Legacy handling: a row main wrote gets its roles copied from the node record.
	if err := group_node_db.NewGroupNodeDB(ctx).LegacyFillRoles([]*group_node_db.GroupNode{row}, node_details_db.NewNodeDetailsDB(ctx).RolesOf); err != nil {
		rlog.Warn(ctx).Err(err).Str("node_id", nodeID).Msg("failed to copy the node's roles onto its group row")
	}
	return row.ToNodesGroups(), nil
}

// AddNode adds a node to a group with its node transports. If the node is already in another group,
// it is removed from the old group first; if it is already in this group, only a changed node transports is written.
// Returns the old group and subgroups the node was in.
func AddNode(ctx *rmngctx.RmngContext, groupID string, nodeID string, nodeTransports group_node_db.NodeTransports) (group_node_db.NodesGroups, error) {
	// Ahead of the same-group no-op so secondary members cannot re-associate (Wi-Fi reconfiguration), and of the old-group removal (node rights only) so a refusal never leaves the node in no group.
	if err := ctx.IsAuthorized(utils.GroupEditNodes, groupID); err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(errors.Join(ErrNodeAddForbidden, err), "insufficient permissions to add node to group")
	}

	groupNodeDB := group_node_db.NewGroupNodeDB(ctx)
	oldRow, err := groupNodeDB.GetGroupNodeByNodeID(nodeID)
	if err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to get old groups")
	}
	var oldGroup group_node_db.NodesGroups
	if oldRow != nil {
		oldGroup = oldRow.ToNodesGroups()
	}
	roles, readRecord := keepRoles(nodeTransports, oldGroup)
	if readRecord {
		if roles, err = getRolesForNode(ctx, nodeID); err != nil {
			return group_node_db.NodesGroups{}, err
		}
	}
	// The caller passes the alias the record holds; without one, a move keeps the old row's.
	if nodeTransports.Alias == "" && oldGroup.CloudTransport == nodeTransports.CloudTransport && !transport.IsBuiltIn(nodeTransports.CloudTransport) {
		nodeTransports.Alias = oldGroup.Alias
	}
	if oldGroup.Group != "" && oldGroup.Group != groupID {
		// Legacy handling: the old group's row may be one main wrote, with no roles for the caller's hooks.
		if err := legacyFillMissingRoles(ctx, nodeID, &oldGroup); err != nil {
			return group_node_db.NodesGroups{}, err
		}
	}

	if oldGroup.Group == groupID {
		// Already in this group: a Wi-Fi reconfiguration writes nothing, and a node that came back as another kind of device is rewritten.
		nodeTransports = group_node_db.KeepMatter(nodeTransports, oldRow.ToNodeTransports())
		if err := groupNodeDB.SyncNodeTransports(oldRow, nodeTransports, roles); err != nil {
			return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to sync node transports")
		}
		return oldGroup, nil
	}

	if oldGroup.Group != "" {
		// Remove from old group
		err = groupNodeDB.RemoveNode(oldGroup.Group, nodeID)
		if err != nil {
			return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to remove node from old group")
		}
	}

	err = groupNodeDB.AddNode(groupID, nodeID, nodeTransports, roles)
	if err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to add node to new group")
	}

	return oldGroup, nil
}

// keepRoles are the roles a node's new row copies from its old one; readRecord means the caller reads them from the node record instead, as the old row has none to keep: (PluginNode("custom", false), _) -> (nil, false); (MQTTNode, {CloudTransport: "mqtt", Roles: ["bridge"]}) -> (["bridge"], false); (MQTTNode, {}) -> (nil, true).
func keepRoles(incoming group_node_db.NodeTransports, existing group_node_db.NodesGroups) (roles []string, readRecord bool) {
	if !transport.IsBuiltIn(incoming.CloudTransport) {
		return nil, false
	}
	// A node in no group, or one leaving a plugin, has no row of its own roles to keep.
	if !transport.IsBuiltIn(existing.CloudTransport) {
		return nil, true
	}
	// Legacy handling: a row main wrote holds no roles to keep.
	if existing.LegacyWithoutRoles() {
		return nil, true
	}
	return existing.Roles, false
}

// Legacy handling: reads from the node record the roles a group-node row written by main lacks, so the node's hooks can be invoked: {Group: "g1", CloudTransport: "mqtt"} -> Roles ["bridge"]. A row holding roles is left as it is.
func legacyFillMissingRoles(ctx *rmngctx.RmngContext, nodeID string, groups *group_node_db.NodesGroups) error {
	if !groups.LegacyWithoutRoles() {
		return nil
	}
	roles, err := getRolesForNode(ctx, nodeID)
	if err != nil {
		return err
	}
	groups.Roles = roles
	return nil
}

// RolesOfNodes is each node's roles by node id, taken from its group-node row; rows written by main get theirs from the node records in one batch, and a failed read lists those nodes with no roles rather than failing the listing.
func RolesOfNodes(ctx *rmngctx.RmngContext, groups ...Group) map[string][]string {
	var rows []*group_node_db.GroupNode
	for _, grp := range groups {
		rows = slices.AppendSeq(rows, maps.Values(grp.NodeGroupEntries))
	}
	// Legacy handling: rows main wrote get their roles copied from the node records.
	if err := group_node_db.NewGroupNodeDB(ctx).LegacyFillRoles(rows, node_details_db.NewNodeDetailsDB(ctx).RolesOf); err != nil {
		rlog.Warn(ctx).Err(err).Msg("failed to copy some nodes' roles onto their group rows")
	}
	roles := make(map[string][]string)
	for _, grp := range groups {
		for nodeID, row := range grp.NodeGroupEntries {
			roles[nodeID] = row.Roles
		}
	}
	return roles
}

func getRolesForNode(ctx *rmngctx.RmngContext, nodeID string) ([]string, error) {
	if err := ctx.SetAllow(utils.NodeGet, nodeID); err != nil {
		return nil, rmerror.NewRMError(err, "failed to grant node access")
	}
	roles, err := node_details_db.NewNodeDetailsDB(ctx).GetRoles(nodeID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read the node's roles")
	}
	return roles, nil
}

// GetGroupNodes retrieves the nodes in the group and their sub-groups
// The return values are:
// 1. map[string]*group_node_db.GroupNode: the entire Item for each node in the group (keyed by node_id)
// 2. map[string]map[string]*group_node_db.GroupNode: the entire Item for each node in each sub-group (keyed by subgroup_id, then node_id)
// 3. error: the error that occurred
func GetGroupNodes(ctx *rmngctx.RmngContext, groupID string) (map[string]*group_node_db.GroupNode, map[string]map[string]*group_node_db.GroupNode, error) {
	groupNodeDB := group_node_db.NewGroupNodeDB(ctx)
	grpNodes, subgrpNodes, err := groupNodeDB.ListGroupNodesWithDBEntry(groupID)
	if err != nil {
		return nil, nil, err
	}
	return grpNodes, subgrpNodes, nil
}

// LoadNodes retrieves all node IDs and transport data associated with the given group.
func (g *Group) LoadNodes(ctx *rmngctx.RmngContext) error {
	groupNodeDB := group_node_db.NewGroupNodeDB(ctx)
	nodeEntries, subgrpNodes, err := groupNodeDB.ListGroupNodesWithDBEntry(g.GroupID)
	if err != nil {
		return err
	}

	g.NodeGroupEntries = nodeEntries
	for i, subgrp := range g.SubGroups {
		g.SubGroups[i].NodeGroupEntries = subgrpNodes[subgrp.SubGroupID]
	}

	return nil
}

// UpdateNodeAndSubgroup updates a node's subgroup membership - add or remove
// Returns the old groups and subgroups the node was in
func UpdateNodeAndSubgroup(ctx *rmngctx.RmngContext, groupID, nodeID, subGroupID string, operationType group_node_db.SubGroupOperationType) (group_node_db.NodesGroups, error) {
	// Subgroup-scoped load so a subentity member reaches the permission check below instead of failing as a non-member.
	_, err := GetUserSubGroupAccess(ctx, groupID, subGroupID)
	if err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "parent group does not exist")
	}

	// Early exit; the DB layer repeats this check but its failure is indistinguishable from any other.
	if err := ctx.IsAuthorized(utils.GroupEditNodes, groupID); err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(errors.Join(ErrSubGroupNodesForbidden, err), "insufficient permissions to edit subgroup nodes")
	}

	// Validate that the subGroupID is a subgroup of the current group
	subGroupExists, err := IsSubGroup(ctx, groupID, subGroupID)
	if err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to check if subgroup exists")
	}
	if !subGroupExists {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(nil, "subgroup does not exist")
	}

	groupNodeDB := group_node_db.NewGroupNodeDB(ctx)
	updatedResult, err := groupNodeDB.UpdateSubGroup(groupID, nodeID, subGroupID, operationType)
	if err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to update subgroup")
	}

	// updatedResult is the new state of the node
	// we need to return the OLD state of the node
	oldResult := updatedResult
	if operationType == group_node_db.SubGroupOperationTypeAdd {
		// Remove subGroupID from oldResult.SubGroups - that we had added right now
		oldSubGroups := oldResult.SubGroups
		for i, subGroup := range oldSubGroups {
			if subGroup == subGroupID {
				oldResult.SubGroups = append(oldSubGroups[:i], oldSubGroups[i+1:]...)
				break
			}
		}
	} else if operationType == group_node_db.SubGroupOperationTypeRemove {
		// Add subGroupID to oldResult.SubGroups - that we had removed right now
		oldResult.SubGroups = append(oldResult.SubGroups, subGroupID)
	}

	return oldResult, nil
}

// RemoveNode deletes the node's group-node row and returns what it held, roles included, so the caller can invoke the node's hooks; the roles are read before the row goes, so a failed read changes nothing.
func RemoveNode(ctx *rmngctx.RmngContext, groupID string, nodeID string) (group_node_db.NodesGroups, error) {
	groupNodeDB := group_node_db.NewGroupNodeDB(ctx)

	row, err := groupNodeDB.GetGroupNode(groupID, nodeID)
	if err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "node does not exist in any group")
	}
	groupNode := row.ToNodesGroups()
	// Here rather than in the db code, because AddNode's move deletes the old group's row for a caller who may have no access to that group.
	if err := ctx.IsAuthorized(utils.GroupEditNodes, groupID); err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "insufficient permissions to remove node from group")
	}
	// Legacy handling: a row main wrote has no roles for the caller's hooks.
	if err := legacyFillMissingRoles(ctx, nodeID, &groupNode); err != nil {
		return group_node_db.NodesGroups{}, err
	}

	if err := groupNodeDB.RemoveNode(groupID, nodeID); err != nil {
		return group_node_db.NodesGroups{}, rmerror.NewRMError(err, "failed to remove node from group")
	}

	return groupNode, nil
}
