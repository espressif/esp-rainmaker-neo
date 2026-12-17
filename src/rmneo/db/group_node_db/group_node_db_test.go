// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group_node_db_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestGroupNodeDB(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "GroupNodeDB Suite")
}

// The mock's MaxPageItems stands in for DynamoDB's 1 MB page cap; the group is seeded past it, so a failure means the listing dropped rows.
var _ = Describe("group node listing spanning more than one DynamoDB page", func() {
	const (
		pageSize   = 3
		totalItems = 10
		groupID    = "grp001"
	)

	var mockDB *mock.DynamoDBMock

	BeforeEach(func() {
		test_utils.TestSetup()

		mockDB = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		mockDB.MaxPageItems = pageSize
		mockDB.ProfileReset()
	})

	AfterEach(func() {
		mockDB.MaxPageItems = 0
	})

	It("returns every node in a group, and grants access to all of them", func() {
		nodeDB := group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
		want := make([]string, 0, totalItems)
		for i := range totalItems {
			nodeID := fmt.Sprintf("node-%02d", i)
			Expect(nodeDB.AddNode(groupID, nodeID, group_node_db.MQTTNode, nil)).To(Succeed())
			want = append(want, nodeID)
		}

		ctx := rmngctx.NewRmngContext(user.NewUser("paginated-user"))
		ctx.SetAllowMultiple(utils.GetGroupPermissions(utils.GroupPrimaryAccess), groupID)
		nodes, _, err := group_node_db.NewGroupNodeDB(ctx).ListGroupNodesWithDBEntry(groupID)
		Expect(err).ToNot(HaveOccurred())

		got := make([]string, 0, len(nodes))
		for nodeID := range nodes {
			got = append(got, nodeID)
		}
		Expect(got).To(ConsistOf(want))

		// The listing is also what grants node access for the rest of the request, so a node missing from it is a node the caller can no longer touch.
		for _, nodeID := range want {
			Expect(ctx.IsAuthorized(utils.NodeGet, nodeID)).To(Succeed(), "no access granted for %s", nodeID)
		}
	})
})

// deletesBeforeUpdate removes the target row just before an UpdateItem reaches DynamoDB, standing in for a node moving out of the group between a read and the write that follows it.
type deletesBeforeUpdate struct {
	*mock.DynamoDBMock
}

func (d deletesBeforeUpdate) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if _, err := d.DynamoDBMock.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: in.TableName, Key: in.Key}); err != nil {
		return nil, err
	}
	return d.DynamoDBMock.UpdateItem(ctx, in, opts...)
}

var _ = Describe("UpdateSubGroup when the node leaves the group mid-update", func() {
	It("fails instead of writing the group's mapping row back", func() {
		test_utils.TestSetup()
		mockDB := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		ctx := rmngctx.NewRmngContext(utils.NewSystemActor())
		Expect(group_node_db.NewGroupNodeDB(ctx).AddNode("grp001", "node-01", group_node_db.MQTTNode, nil)).To(Succeed())

		awscommon.SetDynamoDBClient(deletesBeforeUpdate{mockDB})
		DeferCleanup(awscommon.SetDynamoDBClient, mockDB)
		_, err := group_node_db.NewGroupNodeDB(ctx).UpdateSubGroup("grp001", "node-01", "sub1", group_node_db.SubGroupOperationTypeAdd)
		Expect(err).To(MatchError(HavePrefix("node is not in the group")))

		awscommon.SetDynamoDBClient(mockDB)
		entry, err := group_node_db.NewGroupNodeDB(ctx).GetGroupNodeByNodeID("node-01")
		Expect(err).ToNot(HaveOccurred())
		Expect(entry).To(BeNil(), "the removed mapping row was recreated")
	})
})

var _ = Describe("the roles a group row copies from the node's record", func() {
	const groupID, nodeID = "grp-roles", "node-roles"
	var db *group_node_db.GroupNodeDB

	BeforeEach(func() {
		test_utils.TestSetup()
		db = group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
	})

	row := func() *group_node_db.GroupNode {
		row, err := db.GetGroupNode(groupID, nodeID)
		Expect(err).NotTo(HaveOccurred())
		return row
	}

	It("stores no roles as an empty list, so the row is told apart from one written before roles were copied", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.MQTTNode, nil)).To(Succeed())
		Expect(row().Roles).To(Equal([]string{}))
		Expect(row().ToNodesGroups().Roles).NotTo(BeNil())
	})

	It("stores the roles it is given, and SetRoles and SyncNodeTransports replace them", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.MQTTNode, []string{"bridge"})).To(Succeed())
		Expect(row().Roles).To(Equal([]string{"bridge"}))

		Expect(db.SetRoles(nodeID, []string{"controller"})).To(Succeed())
		Expect(row().Roles).To(Equal([]string{"controller"}))

		Expect(db.SyncNodeTransports(row(), group_node_db.PluginNode("fake", false), nil)).To(Succeed())
		Expect(row().Roles).To(Equal([]string{}))
	})

	It("SyncNodeTransports writes nothing to a row that already holds the transports and roles under the new names", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.MQTTNode, []string{"bridge"})).To(Succeed())
		mockDB := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		mockDB.ProfileReset()

		Expect(db.SyncNodeTransports(row(), group_node_db.MQTTNode, []string{"bridge"})).To(Succeed())
		Expect(mockDB.ProfileGet().Accesses[group_node_db.GroupDeviceMappingTable].WriteCount).To(BeZero())

		Expect(db.SyncNodeTransports(row(), group_node_db.MQTTNode, []string{"controller"})).To(Succeed())
		Expect(row().Roles).To(Equal([]string{"controller"}))
	})

	It("refuses SetRoles to a caller that cannot edit the node's groups", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.MQTTNode, nil)).To(Succeed())
		stranger := group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(user.NewUser("stranger")))
		Expect(stranger.SetRoles(nodeID, []string{"bridge"})).NotTo(Succeed())
		Expect(row().Roles).To(Equal([]string{}))
	})

	It("LegacyFillRoles fills in only a row that has no roles yet, reads roles for those rows only, and creates no row", func() {
		test_utils.ManuallyAddNodeToGroup(context.Background(), groupID, nodeID)
		legacy := row()
		Expect(legacy.Roles).To(BeNil())
		holding := &group_node_db.GroupNode{GroupID: groupID, NodeID: "holding", CloudTransport: "mqtt", Roles: []string{"controller"}}
		gone := &group_node_db.GroupNode{GroupID: groupID, NodeID: "gone", CloudTransport: "mqtt"}
		var asked []string
		read := func(nodeIDs []string) (map[string][]string, error) {
			asked = nodeIDs
			return map[string][]string{nodeID: {"bridge"}}, nil
		}

		Expect(db.LegacyFillRoles([]*group_node_db.GroupNode{legacy, holding, gone}, read)).To(Succeed())
		Expect(asked).To(ConsistOf(nodeID, "gone"))
		Expect(legacy.Roles).To(Equal([]string{"bridge"}))
		Expect(gone.Roles).To(Equal([]string{}))
		Expect(holding.Roles).To(Equal([]string{"controller"}))
		Expect(row().Roles).To(Equal([]string{"bridge"}))
		_, err := db.GetGroupNode(groupID, "gone")
		Expect(err).To(MatchError(group_node_db.ErrNodeNotInGroup), "LegacyFillRoles created no row for a removed node")

		stale := &group_node_db.GroupNode{GroupID: groupID, NodeID: nodeID, CloudTransport: "mqtt"}
		Expect(db.LegacyFillRoles([]*group_node_db.GroupNode{stale}, func([]string) (map[string][]string, error) { return map[string][]string{nodeID: {"stale"}}, nil })).To(Succeed())
		Expect(row().Roles).To(Equal([]string{"bridge"}), "a row that got its roles meanwhile is not overwritten")
	})

	It("writes nothing for a node in no group", func() {
		Expect(db.SetRoles("no-row", []string{"bridge"})).To(Succeed())
		row, err := db.GetGroupNodeByNodeID("no-row")
		Expect(err).NotTo(HaveOccurred())
		Expect(row).To(BeNil())
	})
})

var _ = Describe("a cloud transport's own id on the group row", func() {
	const groupID, nodeID, plugin = "grp-alias", "node-alias", test_utils.FakeTransportName
	var db *group_node_db.GroupNodeDB

	BeforeEach(func() {
		test_utils.TestSetup()
		db = group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
	})

	It("sets the id on a row on that transport, finds the row by it, and removes it", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.PluginNode(plugin, false), nil)).To(Succeed())
		Expect(db.SetAlias(nodeID, plugin, "dev-1")).To(Succeed())
		row, err := db.RowByAlias(plugin, "dev-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(row.NodeID).To(Equal(nodeID))

		Expect(db.RemoveAlias(nodeID, "dev-9")).To(Succeed())
		Expect(db.RowByAlias(plugin, "dev-1")).NotTo(BeNil(), "another id is left alone")
		Expect(db.RemoveAlias(nodeID, "dev-1")).To(Succeed())
		Expect(db.RowByAlias(plugin, "dev-1")).To(BeNil())
	})

	It("leaves a row on another transport, or a node with no row, without the id", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.MQTTNode, nil)).To(Succeed())
		Expect(db.SetAlias(nodeID, plugin, "dev-1")).To(Succeed())
		Expect(db.SetAlias("no-row", plugin, "dev-2")).To(Succeed())
		Expect(db.RowByAlias(plugin, "dev-1")).To(BeNil())
		Expect(db.RowByAlias(plugin, "dev-2")).To(BeNil())
	})

	It("refuses an id two rows carry", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.PluginNode(plugin, false), nil)).To(Succeed())
		Expect(db.AddNode(groupID, "node-other", group_node_db.PluginNode(plugin, false), nil)).To(Succeed())
		Expect(db.SetAlias(nodeID, plugin, "dev-1")).To(Succeed())
		Expect(db.SetAlias("node-other", plugin, "dev-1")).To(Succeed())
		_, err := db.RowByAlias(plugin, "dev-1")
		Expect(err).To(MatchError(group_node_db.ErrAliasNamedTwice))
	})
})

var _ = Describe("a plugin's transport details on the group row", func() {
	const groupID, nodeID, plugin = "grp-details", "node-details", test_utils.FakeTransportName
	var db *group_node_db.GroupNodeDB
	details := func(id string) map[string]map[string]interface{} {
		row, err := db.GetGroupNodeByNodeID(id)
		Expect(err).NotTo(HaveOccurred())
		if row == nil {
			return nil
		}
		return row.TransportDetails
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		db = group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
	})

	It("stores the details under the transport and replaces them on a second write", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.PluginNode(plugin, false), nil)).To(Succeed())
		Expect(db.SetTransportDetails(nodeID, plugin, map[string]interface{}{"endpoint_id": "ep-1"})).To(Succeed())
		Expect(details(nodeID)).To(Equal(map[string]map[string]interface{}{plugin: {"endpoint_id": "ep-1"}}))
		Expect(db.SetTransportDetails(nodeID, plugin, map[string]interface{}{"endpoint_id": "ep-2"})).To(Succeed())
		Expect(details(nodeID)).To(Equal(map[string]map[string]interface{}{plugin: {"endpoint_id": "ep-2"}}))
	})

	It("leaves a row not listing the transport, and a node in no group, without details", func() {
		Expect(db.AddNode(groupID, nodeID, group_node_db.MQTTNode, nil)).To(Succeed())
		Expect(db.SetTransportDetails(nodeID, plugin, map[string]interface{}{"endpoint_id": "ep-1"})).To(Succeed())
		Expect(details(nodeID)).To(BeEmpty())
		Expect(db.SetTransportDetails("no-row", plugin, map[string]interface{}{"endpoint_id": "ep-1"})).To(Succeed())
		Expect(details("no-row")).To(BeNil())
	})
})
