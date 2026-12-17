// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package transport is the bridge transport: it sends on the child's own topic, as mqtt does; the bridge stack's rewrite rule moves it to the parent's session.
package transport

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/builtin/mqtt"
)

const Name = "bridge"

// Child is where add_remove_child places a child; the parent stays mqtt with the bridge role.
var Child = group_node_db.PluginNode(Name, false)

func init() { transport.Register(Transport{}) }

// Embeds mqtt for sending: a child is reached through its bridge.
type Transport struct{ mqtt.Transport }

var _ transport.Transport = Transport{}

func (Transport) Name() string { return Name }

// The parent's left-group and node-roles-changed hooks reach bridge through its bridge role; listing them here would also fire them for every child.
func (Transport) Hooks() []transport.Hook {
	return []transport.Hook{transport.HookNodeDisconnected}
}
