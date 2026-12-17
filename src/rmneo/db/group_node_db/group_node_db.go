// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

/*
Package db provides database operations for the RainMaker platform.

The group_device_mapping table manages the relationships between groups and nodes (devices):

Table Name: group_device_mapping
Primary Key: group_id (Partition Key), node_id (Sort Key)

Schema:
- group_id (String): Partition key, identifies the group
- node_id (String): Sort key, identifies the node/device
- subgrp1 (String): Optional, ID of first subgroup the node belongs to
- subgrp2 (String): Optional, ID of second subgroup the node belongs to
- subgrp3 (String): Optional, ID of third subgroup the node belongs to
- cloud_transport (String): how the cloud reaches the node (docs/en/specs/node_assoc.md#group-node-row).
- transports (List of Strings): every path the node can be reached on, e.g. ["mqtt", "matter"].
- transport_details (Map): per-transport data a plugin supplies, keyed by transport.
  A row written before these names carries capabilities and capability_data instead; they are read as a fallback.
- alias_<cloud_transport> (String): Optional, the plugin's own id for a plugin node, copied from the record's attribute of the same name; key of that plugin's by-alias index.

Secondary Indexes:
- group_device_mapping_node_id_index:
  - Partition Key: node_id
  - Projects all attributes
  - Used to find which group a node belongs to
- rmng-group-node-assoc-by-alias-<plugin>, one per plugin, created by the plugin's own stack:
  - Partition Key: alias_<plugin>
  - Projects all attributes
  - Used to resolve a plugin's device id to the node's row

Example Records:
1. Node in main group only:
   {
     "group_id": "abc123",
     "node_id": "device789",
   }

2. Node in main group and subgroups:
   {
     "group_id": "abc123",
     "node_id": "device789",
     "subgrp1": "x56",
     "subgrp2": "pqr"
   }

3. Node on the group's Matter fabric:
   {
     "group_id": "abc123",
     "node_id": "device789",
     "cloud_transport": "mqtt",
     "transports": ["mqtt", "matter"]
   }

4. Plugin node, found by the plugin's own device id:
   {
     "group_id": "abc123",
     "node_id": "device790",
     "cloud_transport": "custom",
     "transports": ["custom"],
     "alias_custom": "f8c3de3d-1fea-4d7c-a8b0-29f63c4c3454"
   }

Query Patterns:
1. Get node's group:
   - Use node_id_index to find the group(s) a node belongs to
   - Single record expected as node can only be in one group

2. List group's nodes:
   - Query by group_id to get all nodes in a group
   - Also returns subgroup memberships

3. Get specific group-node mapping:
   - Use both group_id and node_id for exact match

Limitations:
- A node can belong to maximum 3 subgroups (subgrp1, subgrp2, subgrp3)
- A node can only be in one main group at a time

Access Control:
- Adding node to group requires permissions on both group and node
- Removing node from group only requires node permission - because ownership of the node is transferred to the new user
- Listing nodes requires group permission
*/

package group_node_db

import (
	"context"
	"errors"
	"maps"
	"slices"

	ddbu "github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
)

const (
	GroupDeviceMappingTable         = "rmng-group-node-assoc"
	GroupDeviceMappingByNodeIDIndex = "rmng-group-node-assoc-by-node-id"
)

var groupNodeSchema = ddbu.Schema{
	Name:     GroupDeviceMappingTable,
	HashKey:  "group_id",
	RangeKey: "node_id",
	Indexes: map[string]ddbu.IndexKeys{
		GroupDeviceMappingByNodeIDIndex: {HashKey: "node_id"},
	},
}

// withAliasIndex is the table's schema plus the plugin's by-alias index, which only the plugin's own stack creates.
func withAliasIndex(alias transport.Alias) ddbu.Schema {
	schema := groupNodeSchema
	schema.Indexes = maps.Clone(groupNodeSchema.Indexes)
	schema.Indexes[alias.Index] = ddbu.IndexKeys{HashKey: alias.Attribute}
	return schema
}

// subGroupSlots are the three attributes a node's subgroup memberships live in, in fill order.
var subGroupSlots = [3]string{"subgrp1", "subgrp2", "subgrp3"}

// subGroups returns the node's subgroup IDs by slot, so index i is the value of subGroupSlots[i].
func (gn *GroupNode) subGroups() [3]string {
	return [3]string{gn.SubGrp1, gn.SubGrp2, gn.SubGrp3}
}

type GroupNodeDB struct {
	Ctx    *rmngctx.RmngContext
	client awscommon.DynamoDBClientInterface
	nodes  *ddbu.Table[GroupNode]
}

type GroupNode struct {
	GroupID        string   `dynamodbav:"group_id"`
	NodeID         string   `dynamodbav:"node_id"`
	SubGrp1        string   `dynamodbav:"subgrp1,omitempty"`
	SubGrp2        string   `dynamodbav:"subgrp2,omitempty"`
	SubGrp3        string   `dynamodbav:"subgrp3,omitempty"`
	CloudTransport string   `dynamodbav:"cloud_transport,omitempty"`
	Transports     []string `dynamodbav:"transports,omitempty"`
	// Alias is stored as alias_<CloudTransport>, so each plugin's index holds only its own nodes.
	Alias string `dynamodbav:"-"`
	// TransportDetails is per-transport detail supplied by the plugin that owns the transport; core returns it verbatim.
	TransportDetails map[string]map[string]interface{} `dynamodbav:"transport_details,omitempty"`
	// Roles copies the record's roles so a path holding the row knows whose hooks to invoke without reading the record; nil on a row main wrote.
	Roles []string `dynamodbav:"roles"`

	// Legacy handling: main's name for Transports, read only from a row not yet rewritten.
	LegacyCapabilities []string `dynamodbav:"capabilities,omitempty"`
	// Legacy handling: main's name for TransportDetails, read only from a row not yet rewritten.
	LegacyCapabilityData map[string]map[string]interface{} `dynamodbav:"capability_data,omitempty"`
	// Legacy handling: set when the row was read under main's names.
	legacy bool
}

// NodesGroups is a node's groups, cloud transport and roles as its row states them, so a caller removing the row need not read it again; Roles is nil on a row main wrote.
type NodesGroups struct {
	Group          string
	SubGroups      []string
	CloudTransport string
	Roles          []string
	Alias          string
}

// ToNodesGroups is the node's group and subgroups as carried by its own row. Exported because a
// caller that has already fetched the row can hand this to node.Node instead of letting it
// re-read the same row through the by-node-id index.
func (gn *GroupNode) ToNodesGroups() NodesGroups {
	nodesGroups := NodesGroups{Group: gn.GroupID, CloudTransport: gn.CloudTransport, Roles: gn.Roles, Alias: gn.Alias}
	for _, sg := range gn.subGroups() {
		if sg != "" {
			nodesGroups.SubGroups = append(nodesGroups.SubGroups, sg)
		}
	}
	return nodesGroups
}

// subGroupSlotHolding returns the slot tagged with subGroupID, or "" when there is none: {SubGrp2: "pqr"}, "pqr" -> "subgrp2".
func (gn *GroupNode) subGroupSlotHolding(subGroupID string) string {
	for i, value := range gn.subGroups() {
		if subGroupID != "" && value == subGroupID {
			return subGroupSlots[i]
		}
	}
	return ""
}

// freeSubGroupSlot returns the first empty slot, or "" when the node is already in three subgroups.
func (gn *GroupNode) freeSubGroupSlot() string {
	for i, value := range gn.subGroups() {
		if value == "" {
			return subGroupSlots[i]
		}
	}
	return ""
}

// GetNodeIDs returns the node IDs from a map of GroupNode entries
func GetNodeIDs(entries map[string]*GroupNode) []string {
	nodeIDs := make([]string, 0, len(entries))
	for nodeID := range entries {
		nodeIDs = append(nodeIDs, nodeID)
	}

	return nodeIDs
}

func NewGroupNodeDB(ctx *rmngctx.RmngContext) *GroupNodeDB {
	client := awscommon.GetDynamoDBClient()
	return &GroupNodeDB{
		Ctx:    ctx,
		client: client,
		nodes:  ddbu.NewTable[GroupNode](client, groupNodeSchema),
	}
}

// AddNode places the node with its node transports and roles, written in the same Put so the row is never half-tagged.
func (g *GroupNodeDB) AddNode(groupID string, nodeID string, nodeTransports NodeTransports, roles []string) error {
	if err := g.Ctx.IsAuthorized(utils.NodeEditGroups, nodeID); err != nil {
		return err
	}
	if err := g.Ctx.IsAuthorized(utils.GroupEditNodes, groupID); err != nil {
		return err
	}

	node := GroupNode{GroupID: groupID, NodeID: nodeID, CloudTransport: nodeTransports.CloudTransport, Transports: nodeTransports.List(), Roles: knownRoles(roles), Alias: nodeTransports.Alias}
	if err := g.nodes.Put(g.Ctx.Context, node); err != nil {
		return rmerror.NewRMError(err, "failed to add node to group in DynamoDB")
	}
	return nil
}

// SyncNodeTransports rewrites the transports and roles of a node already in the group under the new names, keeping capability_data as transport_details; a row already holding them under the new names is left unwritten.
func (g *GroupNodeDB) SyncNodeTransports(row *GroupNode, nodeTransports NodeTransports, roles []string) error {
	if err := g.Ctx.IsAuthorized(utils.NodeEditGroups, row.NodeID); err != nil {
		return err
	}
	if err := g.Ctx.IsAuthorized(utils.GroupEditNodes, row.GroupID); err != nil {
		return err
	}
	if !row.needsSync(nodeTransports, roles) {
		return nil
	}
	update := expression.Set(expression.Name("cloud_transport"), expression.Value(nodeTransports.CloudTransport)).
		Set(expression.Name("transports"), expression.Value(nodeTransports.List())).
		Set(expression.Name("roles"), expression.Value(knownRoles(roles))).
		// Legacy handling: drop main's names, moving its capability_data to transport_details.
		Remove(expression.Name("capabilities")).
		Remove(expression.Name("capability_data"))
	if row.LegacyCapabilityData != nil {
		update = update.Set(expression.Name("transport_details"), expression.Value(row.TransportDetails))
	}
	update = withAlias(update, row.CloudTransport, nodeTransports)
	if _, err := g.nodes.Update(g.Ctx.Context, g.nodes.Key(row.GroupID, row.NodeID), update); err != nil {
		return rmerror.NewRMError(err, "failed to sync node transports in DynamoDB")
	}
	return nil
}

// needsSync tells whether the row differs from the given transports and roles.
func (gn *GroupNode) needsSync(nodeTransports NodeTransports, roles []string) bool {
	// Legacy handling: a row main wrote, with capabilities and no roles, is always rewritten under the new names.
	if gn.LegacyNamed() || gn.Roles == nil {
		return true
	}
	return gn.ToNodeTransports() != nodeTransports || !slices.Equal(gn.Roles, knownRoles(roles))
}

// withAlias names the plugin's id under the row's new cloud transport and drops the one it held under a previous plugin: "custom" -> "other" with Alias "dev-1" sets alias_other and removes alias_custom.
func withAlias(update expression.UpdateBuilder, previous string, nodeTransports NodeTransports) expression.UpdateBuilder {
	current := nodeTransports.CloudTransport
	if transport.IsPluginName(current) {
		attribute := expression.Name(transport.AliasFor(current).Attribute)
		if nodeTransports.Alias != "" {
			update = update.Set(attribute, expression.Value(nodeTransports.Alias))
		} else {
			update = update.Remove(attribute)
		}
	}
	if previous != current && transport.IsPluginName(previous) {
		update = update.Remove(expression.Name(transport.AliasFor(previous).Attribute))
	}
	return update
}

// SetRoles copies the record's new roles onto the node's row; a node in no group has no row, so nothing is written.
func (g *GroupNodeDB) SetRoles(nodeID string, roles []string) error {
	row, err := g.GetGroupNodeByNodeID(nodeID)
	if err != nil || row == nil {
		return err
	}
	if err := g.Ctx.IsAuthorized(utils.NodeEditGroups, nodeID); err != nil {
		return err
	}
	update := expression.Set(expression.Name("roles"), expression.Value(knownRoles(roles)))
	if _, err := g.nodes.Update(g.Ctx.Context, g.nodes.Key(row.GroupID, row.NodeID), update); err != nil {
		return rmerror.NewRMError(err, "failed to set the node's roles on its group row")
	}
	return nil
}

// Legacy handling: sets on rows main wrote the roles readRoles returns and stores them, so later reads need no node record; a node readRoles leaves out gets an empty list, so the caller must hold read access to the nodes.
func (g *GroupNodeDB) LegacyFillRoles(rows []*GroupNode, readRoles func(nodeIDs []string) (map[string][]string, error)) error {
	var lacking []*GroupNode
	var nodeIDs []string
	for _, row := range rows {
		if row.LegacyWithoutRoles() {
			lacking, nodeIDs = append(lacking, row), append(nodeIDs, row.NodeID)
		}
	}
	if len(lacking) == 0 {
		return nil
	}
	roles, err := readRoles(nodeIDs)
	if err != nil {
		return rmerror.NewRMError(err, "failed to read the nodes' roles")
	}
	for _, row := range lacking {
		row.Roles = knownRoles(roles[row.NodeID])
	}
	noRoles := expression.Name("roles").AttributeNotExists()
	_, _, _, err = parallel.ProcessParallel(g.Ctx.Context, lacking, func(ctx context.Context, row *GroupNode) (struct{}, error) {
		if err := g.Ctx.IsAuthorized(utils.NodeGet, row.NodeID); err != nil {
			return struct{}{}, err
		}
		update := expression.Set(expression.Name("roles"), expression.Value(row.Roles))
		_, err := g.nodes.Update(ctx, g.nodes.Key(row.GroupID, row.NodeID), update, ddbu.WriteOpts{If: noRoles})
		if err != nil && !ddbu.IsConditionFailed(err) {
			return struct{}{}, rmerror.NewRMError(err, "failed to copy the roles of node "+row.NodeID+" onto its group row")
		}
		return struct{}{}, nil
	})
	return err
}

// Legacy handling: no roles are stored as an empty list, so a row is told apart from one main wrote: nil -> [].
func knownRoles(roles []string) []string {
	if roles == nil {
		return []string{}
	}
	return roles
}

func (g *GroupNodeDB) RemoveNode(groupID string, nodeID string) error {
	if err := g.Ctx.IsAuthorized(utils.NodeEditGroups, nodeID); err != nil {
		return err
	}
	// We purposefully do not check for permissions on the group here, as we want to allow
	// the user to remove the node from the group even if they do not have permissions to
	// access the group. This is typically possible in scenarios where the device was reset-to-factory
	// and hence the ownership of the node is transferred to the new user. The new user may not
	// have permissions to access the old user's groups.

	if err := g.nodes.DeleteAllowMissing(g.Ctx.Context, g.nodes.Key(groupID, nodeID)); err != nil {
		return rmerror.NewRMError(err, "failed to remove node from group in DynamoDB")
	}
	return nil
}

func (g *GroupNodeDB) GetGroupNodeByNodeID(nodeID string) (*GroupNode, error) {
	if err := g.Ctx.IsAuthorized(utils.NodeGet, nodeID); err != nil {
		return nil, err
	}
	// A node is in at most one group, so the first match is the answer.
	page, err := g.nodes.Query(g.Ctx.Context, expression.Key("node_id").Equal(expression.Value(nodeID)), ddbu.QueryOpts{
		Index: GroupDeviceMappingByNodeIDIndex,
		Limit: 1,
	})
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to query group_device_mapping in DynamoDB")
	}
	if len(page.Items) == 0 {
		return nil, nil
	}
	return &page.Items[0], nil
}

// getRow reads the node's row with no permission check, nil when there is none.
func (g *GroupNodeDB) getRow(groupID, nodeID string) (*GroupNode, error) {
	row, found, err := g.nodes.Get(g.Ctx.Context, g.nodes.Key(groupID, nodeID), ddbu.ReadOpts{})
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get item from group_device_mapping in DynamoDB")
	}
	if !found {
		return nil, nil
	}
	return &row, nil
}

// ErrNodeNotInGroup means the node has no row in the group, or the caller's subgroup share does not include it.
var ErrNodeNotInGroup = errors.New("node not found in group")

// GetGroupNode returns the node's row when the caller sees it as ListGroupNodesWithDBEntry would, granting NodeAll on that node only.
func (g *GroupNodeDB) GetGroupNode(groupID, nodeID string) (*GroupNode, error) {
	if err := g.Ctx.IsAuthorized(utils.GroupListSubEntities, groupID); err != nil {
		return nil, err
	}
	row, err := g.getRow(groupID, nodeID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrNodeNotInGroup
	}
	if g.Ctx.IsAuthorized(utils.GroupGet, groupID) != nil {
		shared, err := g.inSharedSubGroup(groupID, *row)
		if err != nil {
			return nil, err
		}
		if !shared {
			return nil, ErrNodeNotInGroup
		}
	}
	if err := g.Ctx.SetAllow(utils.NodeAll, nodeID); err != nil {
		return nil, rmerror.NewRMError(err, "failed to grant permissions")
	}
	return row, nil
}

func (g *GroupNodeDB) inSharedSubGroup(groupID string, row GroupNode) (bool, error) {
	for _, subGroupID := range row.subGroups() {
		if subGroupID == "" {
			continue
		}
		match, err := g.Ctx.IsConditionMatch(utils.GroupListSubEntities, groupID, subGroupID)
		if err != nil || match {
			return match, err
		}
	}
	return false, nil
}

// ListGroupNodesWithDBEntry returns nodes, subgroups, and the entire group_device_mapping Item for all nodes in the group.
// The return values are:
// 1. map[string]*GroupNode: the entire Item for each node in the group (keyed by node_id)
// 2. map[string]map[string]*GroupNode: the entire Item for each node in each sub-group (keyed by subgroup_id, then node_id)
// 3. error: the error that occurred
func (g *GroupNodeDB) ListGroupNodesWithDBEntry(groupID string) (map[string]*GroupNode, map[string]map[string]*GroupNode, error) {
	if err := g.Ctx.IsAuthorized(utils.GroupListSubEntities, groupID); err != nil {
		return nil, nil, err
	}

	subgrpNodes := make(map[string]map[string]*GroupNode)
	grpNodes := make(map[string]*GroupNode)

	// Paginated: this listing also decides which nodes get a SetAllow below, so a truncated
	// page would drop nodes from the response and deny access to them in the same breath.
	err := g.nodes.QueryEach(g.Ctx.Context, expression.Key("group_id").Equal(expression.Value(groupID)), func(groupNode GroupNode) error {
		grpNodes[groupNode.NodeID] = &groupNode

		for _, subgrpID := range groupNode.subGroups() {
			if subgrpID == "" {
				continue
			}
			if subgrpNodes[subgrpID] == nil {
				subgrpNodes[subgrpID] = make(map[string]*GroupNode)
			}
			subgrpNodes[subgrpID][groupNode.NodeID] = grpNodes[groupNode.NodeID]
		}
		return nil
	})
	if err != nil {
		return nil, nil, rmerror.NewRMError(err, "failed to query group_device_mapping in DynamoDB")
	}

	for subgrpID := range subgrpNodes {
		match, err := g.Ctx.IsConditionMatch(utils.GroupListSubEntities, groupID, subgrpID)
		if err != nil {
			return nil, nil, err
		}
		if !match {
			delete(subgrpNodes, subgrpID)
		}
	}

	if g.Ctx.IsAuthorized(utils.GroupGet, groupID) != nil {
		for nodeID, row := range grpNodes {
			shared, err := g.inSharedSubGroup(groupID, *row)
			if err != nil {
				return nil, nil, err
			}
			if !shared {
				delete(grpNodes, nodeID)
			}
		}
	}

	// Set allow for the nodes that are accessible to the user
	for nodeID := range grpNodes {
		if err := g.Ctx.SetAllow(utils.NodeAll, nodeID); err != nil {
			return nil, nil, rmerror.NewRMError(err, "failed to grant permissions")
		}
	}
	return grpNodes, subgrpNodes, nil
}

type SubGroupOperationType int

const (
	SubGroupOperationTypeAdd SubGroupOperationType = iota
	SubGroupOperationTypeRemove
)

// UpdateSubGroup updates the subgroup of a node in the group_device_mapping table
func (g *GroupNodeDB) UpdateSubGroup(groupID, nodeID, subGroupID string, operationType SubGroupOperationType) (NodesGroups, error) {
	if err := g.Ctx.IsAuthorized(utils.GroupEditNodes, groupID); err != nil {
		return NodesGroups{}, err
	}

	current, err := g.GetGroupNode(groupID, nodeID)
	if err != nil {
		return NodesGroups{}, rmerror.NewRMError(err, "node is not in the group")
	}

	var update expression.UpdateBuilder
	if operationType == SubGroupOperationTypeRemove {
		slot := current.subGroupSlotHolding(subGroupID)
		if slot == "" {
			return NodesGroups{}, rmerror.NewRMError(nil, "node is not in the specified subgroup")
		}
		update = expression.Remove(expression.Name(slot))
	} else {
		if current.subGroupSlotHolding(subGroupID) != "" {
			// Idempotent: a second tag for the same subgroup would survive a removal, which clears only the slot it finds first, so report the current state instead of writing one.
			return current.ToNodesGroups(), nil
		}
		slot := current.freeSubGroupSlot()
		if slot == "" {
			return NodesGroups{}, rmerror.NewRMError(nil, "node is already in 3 subgroups")
		}
		update = expression.Set(expression.Name(slot), expression.Value(subGroupID))
	}

	// Must-exist, not upsert: if the node left the group since the read above, writing would recreate its mapping row and re-grant that group access.
	updated, err := g.nodes.Update(g.Ctx.Context, g.nodes.Key(groupID, nodeID), update)
	if ddbu.IsConditionFailed(err) {
		return NodesGroups{}, rmerror.NewRMError(err, "node is not in the group")
	}
	if err != nil {
		return NodesGroups{}, rmerror.NewRMError(err, "failed to update item in group_device_mapping")
	}
	return updated.ToNodesGroups(), nil
}

// ErrAliasNamedTwice means more than one row names the plugin's id, so neither is resolved.
var ErrAliasNamedTwice = errors.New("more than one group row names the plugin's device")

// RowByAlias is the row naming id as cloudTransport's own, read off that plugin's by-alias index, which projects ALL; nil when no row names it. The index is eventually consistent.
func (g *GroupNodeDB) RowByAlias(cloudTransport, id string) (*GroupNode, error) {
	alias := transport.AliasFor(cloudTransport)
	rows := ddbu.NewTable[GroupNode](g.client, withAliasIndex(alias))
	// Two are read so a duplicate, such as a move whose delete has not propagated, is refused rather than resolved to either row.
	page, err := rows.Query(g.Ctx.Context, expression.Key(alias.Attribute).Equal(expression.Value(id)), ddbu.QueryOpts{Index: alias.Index, Limit: 2})
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to query group_device_mapping by alias")
	}
	if len(page.Items) == 0 {
		return nil, nil
	}
	if len(page.Items) > 1 {
		return nil, ErrAliasNamedTwice
	}
	row := page.Items[0]
	if err := g.Ctx.IsAuthorized(utils.NodeGet, row.NodeID); err != nil {
		return nil, err
	}
	return &row, nil
}

// SetAlias copies a plugin's id onto the node's row when the row is on that plugin, so RowByAlias finds it; a node in no group, or on another transport, has nothing to copy to.
func (g *GroupNodeDB) SetAlias(nodeID, cloudTransport, id string) error {
	row, err := g.GetGroupNodeByNodeID(nodeID)
	if err != nil || row == nil || row.CloudTransport != cloudTransport || row.Alias == id {
		return err
	}
	if err := g.Ctx.IsAuthorized(utils.NodeEditGroups, nodeID); err != nil {
		return err
	}
	update := expression.Set(expression.Name(transport.AliasFor(cloudTransport).Attribute), expression.Value(id))
	cond := expression.Name("cloud_transport").Equal(expression.Value(cloudTransport))
	if _, err := g.nodes.Update(g.Ctx.Context, g.nodes.Key(row.GroupID, nodeID), update, ddbu.WriteOpts{If: cond}); err != nil && !ddbu.IsConditionFailed(err) {
		return rmerror.NewRMError(err, "failed to copy the plugin's id to the node's group row")
	}
	return nil
}

// SetTransportDetails stores a plugin's details for one of the node's transports on its row, which GET groups returns verbatim; a node in no group, or a row not listing that transport, is left alone.
func (g *GroupNodeDB) SetTransportDetails(nodeID, name string, details map[string]interface{}) error {
	row, err := g.GetGroupNodeByNodeID(nodeID)
	if err != nil || row == nil || !slices.Contains(row.Transports, name) {
		return err
	}
	if err := g.Ctx.IsAuthorized(utils.NodeEditGroups, nodeID); err != nil {
		return err
	}
	all := maps.Clone(row.TransportDetails)
	if all == nil {
		all = map[string]map[string]interface{}{}
	}
	all[name] = details
	update := expression.Set(expression.Name("transport_details"), expression.Value(all))
	// Only the row just read: a node that left the group meanwhile must not get its row back.
	cond := expression.Name("node_id").AttributeExists()
	if _, err := g.nodes.Update(g.Ctx.Context, g.nodes.Key(row.GroupID, nodeID), update, ddbu.WriteOpts{If: cond}); err != nil && !ddbu.IsConditionFailed(err) {
		return rmerror.NewRMError(err, "failed to store the plugin's transport details on the node's group row")
	}
	return nil
}

// RemoveAlias drops a plugin's id from the node's row when the row still names it.
func (g *GroupNodeDB) RemoveAlias(nodeID, id string) error {
	row, err := g.GetGroupNodeByNodeID(nodeID)
	if err != nil || row == nil || row.Alias != id {
		return err
	}
	if err := g.Ctx.IsAuthorized(utils.NodeEditGroups, nodeID); err != nil {
		return err
	}
	attribute := expression.Name(transport.AliasFor(row.CloudTransport).Attribute)
	update := expression.Remove(attribute)
	cond := attribute.Equal(expression.Value(id))
	if _, err := g.nodes.Update(g.Ctx.Context, g.nodes.Key(row.GroupID, nodeID), update, ddbu.WriteOpts{If: cond}); err != nil && !ddbu.IsConditionFailed(err) {
		return rmerror.NewRMError(err, "failed to clear the plugin's id on the node's group row")
	}
	return nil
}
