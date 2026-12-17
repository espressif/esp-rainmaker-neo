// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var _ = Describe("node row", func() {
	const (
		groupID = "g1"
		nodeID  = "n1"
	)
	systemCtx := func() *rmngctx.RmngContext { return rmngctx.NewRmngContext(utils.NewSystemActor()) }
	addNode := func(nodeTransports group_node_db.NodeTransports) {
		Expect(group_node_db.NewGroupNodeDB(systemCtx()).AddNode(groupID, nodeID, nodeTransports, nil)).To(Succeed())
	}

	BeforeEach(func() {
		test_utils.TestSetup()
	})

	Describe("SetNodeAlias", func() {
		It("copies the plugin's id to the plugin's row", func() {
			addNode(group_node_db.PluginNode(test_utils.FakeTransportName, false))
			Expect(group.SetNodeAlias(systemCtx(), nodeID, test_utils.FakeTransportName, "d1")).To(Succeed())
			row, err := group_node_db.NewGroupNodeDB(systemCtx()).GetGroupNode(groupID, nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.Alias).To(Equal("d1"))
		})

		It("leaves a row on the node's own session alone", func() {
			addNode(group_node_db.MQTTNode)
			Expect(group.SetNodeAlias(systemCtx(), nodeID, test_utils.FakeTransportName, "d1")).To(Succeed())
			row, err := group_node_db.NewGroupNodeDB(systemCtx()).GetGroupNode(groupID, nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(row.Alias).To(BeEmpty())
		})
	})
})
