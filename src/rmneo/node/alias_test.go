// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var _ = Describe("GetNodeByAlias", func() {
	const (
		nodeID     = "n1"
		groupID    = "g1"
		externalID = "dev-1"
	)
	var (
		dynamo *mock.DynamoDBMock
		alias  = transport.AliasFor(test_utils.FakeTransportName)
	)
	systemCtx := func() *rmngctx.RmngContext { return rmngctx.NewRmngContext(utils.NewSystemActor()) }
	claim := func(id, externalID string) {
		db := node_details_db.NewNodeDetailsDB(systemCtx())
		Expect(db.ClaimForCloudTransportAsRead(id, test_utils.FakeTransportName, nil)).To(Succeed())
		Expect(db.RecordAlias(id, alias, "", externalID)).To(Equal(externalID))
	}
	addToGroup := func(group, id string, nodeTransports group_node_db.NodeTransports) {
		Expect(group_node_db.NewGroupNodeDB(systemCtx()).AddNode(group, id, nodeTransports, nil)).To(Succeed())
	}
	onFake := func(externalID string) group_node_db.NodeTransports {
		nodeTransports := group_node_db.PluginNode(test_utils.FakeTransportName, false)
		nodeTransports.Alias = externalID
		return nodeTransports
	}
	get := func() (*node.Node, error) {
		return node.GetNodeByAlias(systemCtx(), test_utils.FakeTransportName, externalID)
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		dynamo = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		// Every listing pages, so a duplicate is found only by a read that follows LastEvaluatedKey.
		dynamo.MaxPageItems = 1
	})

	It("finds the node with its groups loaded, so naming its shadow reads nothing more", func() {
		claim("n0", "dev-0")
		claim(nodeID, externalID)
		addToGroup(groupID, nodeID, onFake(externalID))

		got, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(got.ThingName).To(Equal(nodeID))
		awscommon.SetDynamoDBClient(&mock.FailingIndexQuery{DynamoDBMock: dynamo})
		groups, err := got.GetNodesGroups(systemCtx())
		Expect(err).NotTo(HaveOccurred())
		Expect(groups.Group).To(Equal(groupID))
		Expect(groups.CloudTransport).To(Equal(test_utils.FakeTransportName))
	})

	DescribeTable("drops a message with no single node on this transport",
		func(seed func()) {
			seed()
			got, err := get()
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(BeNil())
		},
		Entry("a device two group rows name", func() {
			claim(nodeID, externalID)
			addToGroup(groupID, nodeID, onFake(externalID))
			addToGroup("g2", nodeID, onFake(externalID))
		}),
		Entry("a device no group row names", func() {}),
		Entry("a claimed node in no group", func() { claim(nodeID, externalID) }),
		Entry("a row that names another transport", func() {
			claim(nodeID, externalID)
			addToGroup(groupID, nodeID, group_node_db.NodeTransports{CloudTransport: "other", Alias: externalID})
		}),
	)

	It("fails when the alias index cannot be read", func() {
		awscommon.SetDynamoDBClient(&mock.FailingIndexQuery{DynamoDBMock: dynamo, IndexName: alias.Index})
		got, err := get()
		Expect(err).To(HaveOccurred())
		Expect(got).To(BeNil())
	})
})
