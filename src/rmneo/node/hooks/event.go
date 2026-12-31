// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
)

// Node is embedded in every payload so a handler can drop an event not meant for its role or plugin.
type Node struct {
	NodeID         string   `json:"node_id"`
	CloudTransport string   `json:"cloud_transport,omitempty"`
	Roles          []string `json:"roles,omitempty"`
}

// RolesAndPlugin are the names whose hooks are told about the node, so a handler can tell whether an event is its own: Node{CloudTransport: "custom"} -> ["custom"]; Node{CloudTransport: "mqtt", Roles: ["bridge"]} -> ["bridge"].
func (n Node) RolesAndPlugin() []string {
	var plugin []string
	if n.isPlugin() {
		plugin = []string{n.CloudTransport}
	}
	return collections.Union(n.roles(), plugin)
}

// roles drops an empty or repeated role, so no hook is invoked twice or under no name.
func (n Node) roles() []string {
	return collections.Difference(collections.Unique(n.Roles), []string{""})
}

func (n Node) isPlugin() bool {
	return n.CloudTransport != "" && !transport.IsBuiltIn(n.CloudTransport)
}

// NodeAssociatedEvent carries what a plugin's pairing needs from the association, such as the Matter CSR nonce (Challenge).
type NodeAssociatedEvent struct {
	Node
	Association
}

type NodeConfigUploadedEvent struct {
	Node
}

type NodeLeftGroupEvent struct {
	Node
	OldGroupID string `json:"old_group_id"`
	// Alias is the plugin's id the removed row named, since the row is gone when the hook runs.
	Alias string `json:"alias,omitempty"`
}

// NodeRolesChangedEvent names the cloud transport and roles the node had, whose hooks are invoked.
type NodeRolesChangedEvent struct {
	Node
}

// NodeDisconnectedEvent is the node beside the IoT presence event that ended its session, whose JSON names it keeps.
type NodeDisconnectedEvent struct {
	Node
	transport.PresenceEvent
}
