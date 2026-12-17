// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group_node_db_test

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The expected transports are what GET groups listed for each legacy row shape, under the names docs/en/specs/node_assoc.md#group-node-row gives them; a change here is an API change.
var _ = DescribeTable("a legacy row's node transports and its transports",
	func(nodeID string, stored []string, nodeTransports group_node_db.NodeTransports, transports []string) {
		item, err := attributevalue.MarshalMap(map[string]interface{}{"group_id": "g1", "node_id": nodeID})
		Expect(err).NotTo(HaveOccurred())
		if stored != nil {
			item["capabilities"], err = attributevalue.Marshal(stored)
			Expect(err).NotTo(HaveOccurred())
		}
		var row group_node_db.GroupNode
		Expect(attributevalue.UnmarshalMap(item, &row)).To(Succeed())
		Expect(row.ToNodeTransports()).To(Equal(nodeTransports))
		Expect(row.Transports).To(Equal(transports))
		Expect(row.LegacyNamed()).To(BeTrue())
		Expect(row.LegacyWithoutRoles()).To(BeTrue(), "main copied no roles onto its rows")
	},
	Entry("Wi-Fi node tagged rmng", "node-1", []string{"rmng"}, group_node_db.MQTTNode, []string{"mqtt"}),
	Entry("Matter device on its own session", "node-1", []string{"rmng", "matter"}, group_node_db.MQTTMatterNode, []string{"mqtt", "matter"}),
	Entry("tags stored matter-first", "node-1", []string{"matter", "rmng"}, group_node_db.MQTTMatterNode, []string{"mqtt", "matter"}),
	Entry("pure Matter node", "0123456789abcdef", []string{"matter"}, group_node_db.PureMatterNode, []string{"matter_bridge", "matter"}),
	Entry("untagged row with a 16-hex id reads as pure Matter", "0123456789abcdef", nil, group_node_db.PureMatterNode, []string{"matter_bridge", "matter"}),
	Entry("untagged row with any other id reads as a Wi-Fi node", "node-1", nil, group_node_db.MQTTNode, []string{"mqtt"}),
	Entry("untagged bridge child reads as a Wi-Fi node, as before", "bridge-1--child", nil, group_node_db.MQTTNode, []string{"mqtt"}),
	Entry("a 15-character hex id is not a Matter id", "0123456789abcde", nil, group_node_db.MQTTNode, []string{"mqtt"}),
	Entry("a 16-character non-hex id is not a Matter id", "0123456789abcdeg", nil, group_node_db.MQTTNode, []string{"mqtt"}),
)

var _ = DescribeTable("a row's transports, from its node transports",
	func(nodeTransports group_node_db.NodeTransports, transports []string) {
		Expect(nodeTransports.List()).To(Equal(transports))
	},
	Entry("Wi-Fi", group_node_db.MQTTNode, []string{"mqtt"}),
	Entry("Wi-Fi + Matter", group_node_db.MQTTMatterNode, []string{"mqtt", "matter"}),
	Entry("pure Matter lists matter_bridge first", group_node_db.PureMatterNode, []string{"matter_bridge", "matter"}),
	Entry("plugin node on the fabric", group_node_db.PluginNode("custom", true), []string{"custom", "matter"}),
	Entry("bridge child", group_node_db.PluginNode("bridge", false), []string{"bridge"}),
)

var _ = DescribeTable("a row that lacks roles",
	func(row group_node_db.GroupNode, lacks bool) {
		Expect(row.LegacyWithoutRoles()).To(Equal(lacks))
		Expect(row.ToNodesGroups().LegacyWithoutRoles()).To(Equal(lacks))
	},
	Entry("mqtt row with no roles, as main wrote it", group_node_db.GroupNode{CloudTransport: "mqtt"}, true),
	Entry("matter_bridge row with no roles", group_node_db.GroupNode{CloudTransport: "matter_bridge"}, true),
	Entry("mqtt row holding an empty list", group_node_db.GroupNode{CloudTransport: "mqtt", Roles: []string{}}, false),
	Entry("bridge row", group_node_db.GroupNode{CloudTransport: "mqtt", Roles: []string{"bridge"}}, false),
	Entry("plugin node's row, which holds no roles by design", group_node_db.GroupNode{CloudTransport: "fake"}, false),
)

var _ = Describe("a row's stored node transports", func() {
	const groupID = "grp-node-transports"
	var db *group_node_db.GroupNodeDB

	BeforeEach(func() {
		test_utils.TestSetup()
		db = group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
	})

	read := func(nodeID string) *group_node_db.GroupNode {
		row, err := db.GetGroupNode(groupID, nodeID)
		Expect(err).NotTo(HaveOccurred())
		Expect(row).NotTo(BeNil())
		return row
	}

	It("writes the cloud transport and the transports", func() {
		Expect(db.AddNode(groupID, "n-matter", group_node_db.MQTTMatterNode, nil)).To(Succeed())
		row := read("n-matter")
		Expect(row.CloudTransport).To(Equal("mqtt"))
		Expect(row.Transports).To(Equal([]string{"mqtt", "matter"}))
		Expect(row.ToNodeTransports()).To(Equal(group_node_db.MQTTMatterNode))
		Expect(row.LegacyNamed()).To(BeFalse())
	})

	It("names a plugin node's cloud transport in its transports", func() {
		Expect(db.AddNode(groupID, "n-plugin", group_node_db.PluginNode("addon", true), nil)).To(Succeed())
		row := read("n-plugin")
		Expect(row.Transports).To(Equal([]string{"addon", "matter"}))
		Expect(row.ToNodeTransports()).To(Equal(group_node_db.PluginNode("addon", true)))
	})

	It("rewrites a legacy row under the new names on a sync, keeping its per-transport data", func() {
		item, err := attributevalue.MarshalMap(map[string]interface{}{"group_id": groupID, "node_id": "n-sync", "capabilities": []string{"rmng", "matter"}, "capability_data": map[string]map[string]interface{}{"matter": {"k": "v"}}})
		Expect(err).NotTo(HaveOccurred())
		_, err = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock).PutItem(context.Background(), &dynamodb.PutItemInput{TableName: aws.String(group_node_db.GroupDeviceMappingTable), Item: item})
		Expect(err).NotTo(HaveOccurred())
		legacy := read("n-sync")
		Expect(legacy.TransportDetails).To(Equal(map[string]map[string]interface{}{"matter": {"k": "v"}}))
		Expect(db.SyncNodeTransports(legacy, group_node_db.PluginNode("addon", true), nil)).To(Succeed())
		row := read("n-sync")
		Expect(row.CloudTransport).To(Equal("addon"))
		Expect(row.Transports).To(Equal([]string{"addon", "matter"}))
		Expect(row.LegacyCapabilities).To(BeNil())
		Expect(row.TransportDetails).To(Equal(map[string]map[string]interface{}{"matter": {"k": "v"}}))
		Expect(row.LegacyCapabilityData).To(BeNil())
		Expect(row.LegacyNamed()).To(BeFalse())
	})

	It("drops matter when a sync takes the node off the fabric", func() {
		Expect(db.AddNode(groupID, "n-off", group_node_db.MQTTMatterNode, nil)).To(Succeed())
		Expect(db.SyncNodeTransports(read("n-off"), group_node_db.PluginNode("addon", false), nil)).To(Succeed())
		row := read("n-off")
		Expect(row.ToNodeTransports()).To(Equal(group_node_db.PluginNode("addon", false)))
		Expect(row.Transports).To(Equal([]string{"addon"}))
	})

	It("stores a plugin node's own id under its plugin's name, and a sync moves or drops it with the cloud transport", func() {
		const nodeID = "n-alias"
		stored := func() map[string]types.AttributeValue {
			key := map[string]types.AttributeValue{"group_id": &types.AttributeValueMemberS{Value: groupID}, "node_id": &types.AttributeValueMemberS{Value: nodeID}}
			out, err := awscommon.GetDynamoDBClient().GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String(group_node_db.GroupDeviceMappingTable), Key: key})
			Expect(err).NotTo(HaveOccurred())
			return out.Item
		}
		onAddon := group_node_db.PluginNode("addon", false)
		onAddon.Alias = "dev-1"
		Expect(db.AddNode(groupID, nodeID, onAddon, nil)).To(Succeed())
		Expect(stored()).To(HaveKeyWithValue("alias_addon", &types.AttributeValueMemberS{Value: "dev-1"}))
		Expect(stored()).NotTo(HaveKey("alias"))
		Expect(read(nodeID).ToNodeTransports()).To(Equal(onAddon))

		onOther := group_node_db.PluginNode("other", false)
		onOther.Alias = "dev-2"
		Expect(db.SyncNodeTransports(read(nodeID), onOther, nil)).To(Succeed())
		Expect(stored()).NotTo(HaveKey("alias_addon"))
		Expect(stored()).To(HaveKeyWithValue("alias_other", &types.AttributeValueMemberS{Value: "dev-2"}))
		Expect(read(nodeID).Alias).To(Equal("dev-2"))

		Expect(db.SyncNodeTransports(read(nodeID), group_node_db.MQTTNode, nil)).To(Succeed())
		Expect(stored()).NotTo(HaveKey("alias_other"))
		Expect(read(nodeID).Alias).To(BeEmpty())
	})

	It("stores matter_bridge and matter for a pure Matter node", func() {
		Expect(db.AddNode(groupID, "0123456789abcdef", group_node_db.PureMatterNode, nil)).To(Succeed())
		row := read("0123456789abcdef")
		Expect(row.CloudTransport).To(Equal("matter_bridge"))
		Expect(row.Transports).To(Equal([]string{"matter_bridge", "matter"}))
	})
})

var _ = DescribeTable("transports listed under the capabilities name main used",
	func(transports, want []string) {
		Expect(group_node_db.LegacyCapabilitiesOf(transports)).To(Equal(want))
	},
	Entry("a Wi-Fi node", []string{"mqtt"}, []string{"rmng"}),
	Entry("a Wi-Fi node on the fabric", []string{"mqtt", "matter"}, []string{"rmng", "matter"}),
	Entry("a pure Matter node", []string{"matter_bridge", "matter"}, []string{"matter"}),
	Entry("a bridge child", []string{"bridge"}, []string{"rmng"}),
	Entry("a plugin node", []string{"sidewalk"}, []string{"sidewalk"}),
	Entry("a plugin node on the fabric", []string{"addon", "matter"}, []string{"addon", "matter"}),
)

var _ = DescribeTable("KeepMatter keeps a node on the fabric only on the same transport",
	func(incoming, existing, want group_node_db.NodeTransports) {
		Expect(group_node_db.KeepMatter(incoming, existing)).To(Equal(want))
	},
	Entry("re-verification of a Matter device", group_node_db.MQTTNode, group_node_db.MQTTMatterNode, group_node_db.MQTTMatterNode),
	Entry("a pure Matter node becoming a Wi-Fi node", group_node_db.MQTTNode, group_node_db.PureMatterNode, group_node_db.MQTTNode),
	Entry("a node never on the fabric", group_node_db.MQTTNode, group_node_db.MQTTNode, group_node_db.MQTTNode),
)
