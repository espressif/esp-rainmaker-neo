// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("where core publishes for a node", func() {
	const (
		groupID = "grproute"
		nodeID  = "node-route"
	)
	var (
		ctx     *rmngctx.RmngContext
		iotMock *mock.IoTDataPlaneMock
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		ctx = rmngctx.NewRmngContext(utils.NewSystemActor())
		iotMock = awscommon.GetIoTDataPlaneClient().(*mock.IoTDataPlaneMock)
		DeferCleanup(test_utils.UseTransports(
			test_utils.FakeTransport{},
			test_utils.FakeTransport{TransportName: "radio", NoFromCloud: true},
		))
	})

	place := func(nodeTransports group_node_db.NodeTransports) {
		Expect(group_node_db.NewGroupNodeDB(ctx).AddNode(groupID, nodeID, nodeTransports, nil)).To(Succeed())
	}

	// published is the topic send published on, "" when it published nothing.
	published := func(send func() error) string {
		iotMock.PublishCalls = nil
		Expect(send()).To(Succeed())
		if len(iotMock.PublishCalls) == 0 {
			return ""
		}
		return *iotMock.PublishCalls[0].Topic
	}
	params := map[string]interface{}{"Light": map[string]interface{}{"Power": true}}

	DescribeTable("the topics follow the row's node transports",
		func(nodeTransports group_node_db.NodeTransports, paramsTopic, fromCloudTopic string) {
			place(nodeTransports)
			Expect(published(func() error { return node.NewNode(nodeID).SendParams(ctx, params) })).To(Equal(paramsTopic))
			Expect(published(func() error { return node.NewNode(nodeID).SendFromCloud(ctx, params) })).To(Equal(fromCloudTopic))
		},
		Entry("Wi-Fi node", group_node_db.MQTTNode, "rainmaker/nodes/node-route/user/params-grproute/params", "rainmaker/nodes/node-route/from_cloud"),
		Entry("Matter device on its own session", group_node_db.MQTTMatterNode, "rainmaker/nodes/node-route/user/params-grproute/params", "rainmaker/nodes/node-route/from_cloud"),
		Entry("pure Matter node has no path", group_node_db.PureMatterNode, "", ""),
		Entry("plugin node whose plugin takes from_cloud", group_node_db.PluginNode("fake", false), "rainmaker_fake/nodes/node-route/user/params-grproute/params", "rainmaker_fake/nodes/node-route/from_cloud"),
		Entry("plugin node whose plugin takes no from_cloud", group_node_db.PluginNode("radio", false), "rainmaker_radio/nodes/node-route/user/params-grproute/params", ""),
	)

	It("drops a publish the node has no path for, without an error and without a publish", func() {
		place(group_node_db.PureMatterNode)
		testNode := node.NewNode(nodeID)
		Expect(testNode.SendParams(ctx, map[string]interface{}{"Light": map[string]interface{}{"Power": true}})).To(Succeed())
		Expect(testNode.SendFromCloud(ctx, map[string]interface{}{"event": []string{"x"}})).To(Succeed())
		Expect(iotMock.PublishCalls).To(BeEmpty())
	})

	It("takes the transport the caller names instead of reading the row", func() {
		testNode := node.NewNode("node-without-row")
		testNode.SetCloudTransport("fake")
		Expect(published(func() error { return testNode.SendFromCloud(ctx, params) })).To(Equal("rainmaker_fake/nodes/node-without-row/from_cloud"))
		testNode = node.NewNode("node-without-row")
		testNode.SetCloudTransport("")
		Expect(published(func() error { return testNode.SendFromCloud(ctx, params) })).To(Equal("rainmaker/nodes/node-without-row/from_cloud"))
	})

	It("treats a node in no group as reached over its own session", func() {
		Expect(published(func() error { return node.NewNode("node-without-row").SendFromCloud(ctx, params) })).To(Equal("rainmaker/nodes/node-without-row/from_cloud"))
	})

	It("sends a plugin node's group info on its plugin's from_cloud topic when it leaves its group", func() {
		place(group_node_db.PluginNode("fake", false))
		row, err := group_node_db.NewGroupNodeDB(ctx).GetGroupNode(groupID, nodeID)
		Expect(err).NotTo(HaveOccurred())
		old := row.ToNodesGroups()
		Expect(old.CloudTransport).To(Equal("fake"))

		iotMock.PublishCalls = nil
		Expect(node.NewNode(nodeID).NotifyCleaupNodeFromGroupSync(ctx, old)).To(Succeed())

		var topics []string
		for _, call := range iotMock.PublishCalls {
			topics = append(topics, *call.Topic)
		}
		Expect(topics).To(ContainElement("rainmaker_fake/nodes/" + nodeID + "/from_cloud"))
	})
})
