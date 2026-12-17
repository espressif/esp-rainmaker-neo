// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = DescribeTable("keepRoles names the roles a new row copies, or that the record's are needed",
	func(incoming group_node_db.NodeTransports, existing group_node_db.NodesGroups, roles []string, readRecord bool) {
		gotRoles, gotReadRecord := keepRoles(incoming, existing)
		Expect(gotRoles).To(Equal(roles))
		Expect(gotReadRecord).To(Equal(readRecord))
	},
	Entry("a plugin node holds none", group_node_db.PluginNode("custom", false), group_node_db.NodesGroups{CloudTransport: "mqtt", Roles: []string{"bridge"}}, nil, false),
	Entry("a built-in node keeps the old built-in row's roles", group_node_db.MQTTNode, group_node_db.NodesGroups{CloudTransport: "mqtt", Roles: []string{"bridge"}}, []string{"bridge"}, false),
	Entry("a node in no group reads its record", group_node_db.MQTTNode, group_node_db.NodesGroups{}, nil, true),
	Entry("an old row written before roles were copied reads the record", group_node_db.MQTTNode, group_node_db.NodesGroups{CloudTransport: "mqtt"}, nil, true),
	Entry("a node leaving a plugin reads the record", group_node_db.MQTTNode, group_node_db.NodesGroups{CloudTransport: "custom", Roles: []string{}}, nil, true),
)
