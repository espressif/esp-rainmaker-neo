// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group_node_db

import (
	"slices"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/ids"
)

// Legacy handling: the tag a row main wrote lists for a node on its own session.
const legacyTagRMNG = "rmng"

// Legacy handling: the bridge plugin's transport name, listed as "rmng" because main stored a bridge child's row with no list.
const legacyBridgeChild = "bridge"

// NodeTransports is how the cloud reaches a node in a group, and whether the node is on the group's Matter fabric (docs/en/specs/node_params_messaging.md#transports).
type NodeTransports struct {
	CloudTransport string
	Matter         bool
	// Alias is the cloud transport's own id for the node, copied from the record so a from-node message resolves the row in one query.
	Alias string
}

var (
	MQTTNode       = NodeTransports{CloudTransport: transport.TransportMQTT}
	MQTTMatterNode = NodeTransports{CloudTransport: transport.TransportMQTT, Matter: true}
	PureMatterNode = NodeTransports{CloudTransport: transport.TransportMatterBridge, Matter: true}
)

// PluginNode is the transports of a node a plugin transport reaches.
func PluginNode(cloudTransport string, matter bool) NodeTransports {
	return NodeTransports{CloudTransport: cloudTransport, Matter: matter}
}

// KeepMatter keeps incoming on the Matter fabric when existing is on it over the same cloud transport, since a re-verification on the node's own session does not undo the NOC it was issued: KeepMatter(MQTTNode, MQTTMatterNode) -> MQTTMatterNode; KeepMatter(MQTTNode, PureMatterNode) -> MQTTNode.
func KeepMatter(incoming, existing NodeTransports) NodeTransports {
	if incoming.CloudTransport == existing.CloudTransport && existing.Matter {
		incoming.Matter = true
	}
	return incoming
}

// List is every path to the node: its cloud transport, then matter for a fabric node. PureMatterNode -> ["matter_bridge", "matter"]; PluginNode("custom", true) -> ["custom", "matter"].
func (nt NodeTransports) List() []string {
	transports := []string{nt.CloudTransport}
	if nt.Matter {
		transports = append(transports, transport.TransportMatter)
	}
	return transports
}

// UnmarshalDynamoDBAttributeValue fills the new names on a row written before them, so every read holds one shape: {capabilities: ["rmng", "matter"], capability_data: {"matter": {...}}} -> CloudTransport "mqtt", Transports ["mqtt", "matter"], TransportDetails {"matter": {...}}; an untagged row is classified from its node id, as GET groups always did. Alias is read from alias_<CloudTransport>.
func (gn *GroupNode) UnmarshalDynamoDBAttributeValue(av types.AttributeValue) error {
	type plainGroupNode GroupNode
	if err := attributevalue.Unmarshal(av, (*plainGroupNode)(gn)); err != nil {
		return err
	}
	// Legacy handling: a row main wrote has capabilities and no cloud_transport, so read it under the new names.
	if gn.CloudTransport == "" {
		gn.legacy = true
		nodeTransports := legacyNodeTransports(gn.NodeID, gn.LegacyCapabilities)
		gn.CloudTransport, gn.Transports = nodeTransports.CloudTransport, nodeTransports.List()
	}
	if gn.TransportDetails == nil {
		gn.TransportDetails = gn.LegacyCapabilityData
	}
	if item, ok := av.(*types.AttributeValueMemberM); ok && transport.IsPluginName(gn.CloudTransport) {
		if alias, ok := item.Value[transport.AliasFor(gn.CloudTransport).Attribute].(*types.AttributeValueMemberS); ok {
			gn.Alias = alias.Value
		}
	}
	return nil
}

// MarshalDynamoDBAttributeValue stores Alias under its plugin's attribute: {CloudTransport: "custom", Alias: "dev-1"} -> {..., alias_custom: "dev-1"}.
func (gn GroupNode) MarshalDynamoDBAttributeValue() (types.AttributeValue, error) {
	type plainGroupNode GroupNode
	item, err := attributevalue.MarshalMap(plainGroupNode(gn))
	if err != nil {
		return nil, err
	}
	if gn.Alias != "" && transport.IsPluginName(gn.CloudTransport) {
		item[transport.AliasFor(gn.CloudTransport).Attribute] = &types.AttributeValueMemberS{Value: gn.Alias}
	}
	return &types.AttributeValueMemberM{Value: item}, nil
}

// ToNodeTransports is the row's transports as the struct AddNode takes.
func (gn *GroupNode) ToNodeTransports() NodeTransports {
	return NodeTransports{CloudTransport: gn.CloudTransport, Matter: slices.Contains(gn.Transports, transport.TransportMatter), Alias: gn.Alias}
}

// Legacy handling: NodesGroups.LegacyWithoutRoles for the row itself.
func (gn *GroupNode) LegacyWithoutRoles() bool {
	return NodesGroups{CloudTransport: gn.CloudTransport, Roles: gn.Roles}.LegacyWithoutRoles()
}

// Legacy handling: nil roles on mqtt or matter_bridge mark a row main wrote; a plugin node's row holds none by design, so it never lacks them.
func (ng NodesGroups) LegacyWithoutRoles() bool {
	return ng.Roles == nil && transport.IsBuiltIn(ng.CloudTransport)
}

// Legacy handling: the row still carries a name docs/en/specs/node_assoc.md#group-node-row replaced, so the next association rewrites it.
func (gn *GroupNode) LegacyNamed() bool {
	return gn.legacy || gn.LegacyCapabilities != nil || gn.LegacyCapabilityData != nil
}

// Legacy handling: the node transports a main row's capabilities tags meant; an untagged row is classified from its node id.
func legacyNodeTransports(nodeID string, tags []string) NodeTransports {
	if len(tags) == 0 {
		if ids.IsMatterNodeIDFormat(nodeID) {
			return PureMatterNode
		}
		return MQTTNode
	}
	matter := slices.Contains(tags, transport.TransportMatter)
	switch {
	case matter && slices.Contains(tags, legacyTagRMNG):
		return MQTTMatterNode
	case matter:
		return PureMatterNode
	default:
		return MQTTNode
	}
}

// Legacy handling: transports named as main listed them, where a node on its own or a parent's session was "rmng" and a pure Matter node had only "matter": ["mqtt", "matter"] -> ["rmng", "matter"], ["bridge"] -> ["rmng"], ["matter_bridge", "matter"] -> ["matter"].
func LegacyCapabilitiesOf(transports []string) []string {
	out := make([]string, 0, len(transports))
	for _, transportName := range transports {
		switch transportName {
		case transport.TransportMatterBridge:
			continue
		case transport.TransportMQTT, legacyBridgeChild:
			transportName = legacyTagRMNG
		}
		out = append(out, transportName)
	}
	return out
}
