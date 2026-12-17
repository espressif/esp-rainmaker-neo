// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_details_db_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestNodeDetailsDB(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "NodeDetailsDB Suite")
}

var _ = Describe("NodeDetailsDB", func() {
	const nodeID = "node-1"

	var detailsDB *node_details_db.NodeDetailsDB

	BeforeEach(func() {
		test_utils.TestSetup()
		detailsDB = node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
	})

	Describe("AddNode", func() {
		It("refuses a second row for the same node with a conditional-check failure", func() {
			Expect(detailsDB.AddNode(node_details_db.NewNodeDetails(nodeID, "", []string{"hub"}, nil))).To(Succeed())

			err := detailsDB.AddNode(node_details_db.NewNodeDetails(nodeID, "", []string{"bridge"}, nil))
			var ccf *types.ConditionalCheckFailedException
			Expect(errors.As(err, &ccf)).To(BeTrue(), "node.go relies on this to report ErrNodeAlreadyRegistered")

			roles, err := detailsDB.GetRoles(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(roles).To(Equal([]string{"hub"}))
		})
	})

	Describe("GetNodeDetails", func() {
		It("returns nil for a missing row", func() {
			details, err := detailsDB.GetNodeDetails(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(details).To(BeNil())
		})

		It("exposes service columns written at runtime alongside the typed ones", func() {
			Expect(detailsDB.AddNode(node_details_db.NewNodeDetails(nodeID, "", []string{"hub"}, nil))).To(Succeed())
			written, err := detailsDB.UpdateServiceDataWithVersion(nodeID, "schedule", map[string]interface{}{"schedule": []interface{}{"s1"}})
			Expect(err).NotTo(HaveOccurred())

			details, err := detailsDB.GetNodeDetails(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(details).NotTo(BeNil())
			Expect(written).To(Equal(details))
			Expect(details.Roles()).To(Equal([]string{"hub"}))

			data, err := details.GetServiceData("schedule")
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(Equal([]interface{}{"s1"}))

			version, err := details.GetServiceVersion("schedule")
			Expect(err).NotTo(HaveOccurred())
			Expect(version).NotTo(BeNil())
			Expect(*version).To(BeNumerically(">", 0))
		})
	})

	Describe("GetRoles", func() {
		It("returns no roles for a missing row", func() {
			roles, err := detailsDB.GetRoles(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(roles).To(BeEmpty())
		})

		It("returns the roles of an existing node", func() {
			Expect(detailsDB.AddNode(node_details_db.NewNodeDetails(nodeID, "", []string{"hub"}, nil))).To(Succeed())
			roles, err := detailsDB.GetRoles(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(roles).To(Equal([]string{"hub"}))
		})

		It("refuses a caller without NodeGet", func() {
			Expect(detailsDB.AddNode(node_details_db.NewNodeDetails(nodeID, "", []string{"hub"}, nil))).To(Succeed())
			denied := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(user.NewUser("no-permissions")))
			roles, err := denied.GetRoles(nodeID)
			Expect(err).To(MatchError(ContainSubstring("not authorized")))
			Expect(roles).To(BeEmpty())
		})
	})

	Describe("SetRolesAndServices", func() {
		It("overwrites roles and services on an existing row", func() {
			Expect(detailsDB.AddNode(node_details_db.NewNodeDetails(nodeID, "", []string{"hub"}, nil))).To(Succeed())
			Expect(detailsDB.SetRolesAndServices(nodeID, []string{"bridge"}, []string{"s3"})).To(Succeed())

			roles, err := detailsDB.GetRoles(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(roles).To(Equal([]string{"bridge"}))
			details, err := detailsDB.GetNodeDetails(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(details.Services()).To(Equal([]string{"s3"}))
		})

		It("never creates a row", func() {
			err := detailsDB.SetRolesAndServices(nodeID, []string{"hub"}, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to set node roles"))

			details, err := detailsDB.GetNodeDetails(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(details).To(BeNil())
		})
	})

	Describe("SetCloudTransportMatterBridge", func() {
		It("leaves a record already typed on another transport as it was", func() {
			Expect(detailsDB.AddNode(node_details_db.NewNodeDetails(nodeID, "mqtt", nil, nil))).To(Succeed())
			Expect(detailsDB.SetCloudTransportMatterBridge(nodeID)).To(Succeed())

			details, err := detailsDB.GetNodeDetails(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(details.CloudTransport()).To(Equal("mqtt"))
		})

		It("creates the record of a node confirmed before it was ever registered", func() {
			Expect(detailsDB.SetCloudTransportMatterBridge(nodeID)).To(Succeed())

			details, err := detailsDB.GetNodeDetails(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(details.CloudTransport()).To(Equal("matter_bridge"))
		})
	})

	Describe("service data writes", func() {
		It("creates an absent row, as a pure Matter node needs", func() {
			_, err := detailsDB.SetServiceDataForNode(nodeID, "config", map[string]interface{}{"name": "lamp"})
			Expect(err).NotTo(HaveOccurred())

			data, err := detailsDB.GetServiceData(nodeID, "config")
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(Equal(map[string]interface{}{"name": "lamp"}))
		})

		It("returns the record as it was before the write", func() {
			_, err := detailsDB.SetServiceDataForNode(nodeID, "config", map[string]interface{}{"name": "lamp"})
			Expect(err).NotTo(HaveOccurred())

			prior, err := detailsDB.SetServiceDataForNode(nodeID, "config", map[string]interface{}{"name": "lamp 2"})
			Expect(err).NotTo(HaveOccurred())
			Expect(prior.GetServiceData("config")).To(Equal(map[string]interface{}{"name": "lamp"}))
		})

		It("removes a service column without touching the others", func() {
			_, err := detailsDB.SetServiceDataForNode(nodeID, "config", map[string]interface{}{"name": "lamp"})
			Expect(err).NotTo(HaveOccurred())
			Expect(detailsDB.UpdateServiceDataWithVersion(nodeID, "trigger", map[string]interface{}{"t": "1"})).Error().To(Succeed())

			Expect(detailsDB.DeleteServiceData(nodeID, "config")).To(Succeed())

			config, err := detailsDB.GetServiceData(nodeID, "config")
			Expect(err).NotTo(HaveOccurred())
			Expect(config).To(BeNil())
			trigger, err := detailsDB.GetServiceData(nodeID, "trigger")
			Expect(err).NotTo(HaveOccurred())
			Expect(trigger).To(Equal(map[string]interface{}{"t": "1"}))
		})

		It("removes a versioned service column and keeps its version", func() {
			Expect(detailsDB.UpdateServiceDataWithVersion(nodeID, "schedule", map[string]interface{}{"s": "1"})).Error().To(Succeed())

			Expect(detailsDB.DeleteServiceDataWithVersion(nodeID, "schedule")).Error().To(Succeed())

			data, err := detailsDB.GetServiceData(nodeID, "schedule")
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(BeNil())
			details, err := detailsDB.GetNodeDetails(nodeID)
			Expect(err).NotTo(HaveOccurred())
			version, err := details.GetServiceVersion("schedule")
			Expect(err).NotTo(HaveOccurred())
			Expect(version).NotTo(BeNil())
		})

		It("does not fail a delete on a missing row", func() {
			Expect(detailsDB.DeleteServiceData(nodeID, "config")).To(Succeed())
			Expect(detailsDB.DeleteServiceDataWithVersion(nodeID, "schedule")).Error().To(Succeed())
		})
	})
})

var _ = Describe("how a claim types a node record", func() {
	const nodeID = "node-claim-0001"
	var (
		rctx      *rmngctx.RmngContext
		detailsDB *node_details_db.NodeDetailsDB
	)

	record := func() *node_details_db.NodeDetails {
		details, err := detailsDB.GetNodeDetails(nodeID)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return details
	}
	// stored is the record as DynamoDB holds it, for a column a read folds into the new names.
	stored := func() map[string]types.AttributeValue {
		out, err := awscommon.GetDynamoDBClient().GetItem(rctx.Context, &dynamodb.GetItemInput{
			TableName: aws.String(node_details_db.NodeDetailsTable),
			Key:       map[string]types.AttributeValue{"node_id": &types.AttributeValueMemberS{Value: nodeID}},
		})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return out.Item
	}
	addNode := func(cloudTransport string, roles ...string) {
		details := node_details_db.NewNodeDetails(nodeID, cloudTransport, roles, nil)
		details.RegTs = 1
		ExpectWithOffset(1, detailsDB.AddNode(details)).To(Succeed())
	}
	addDirect := func(roles ...string) {
		addNode(transport.TransportMQTT, roles...)
	}
	setAttr := func(name, value string) {
		_, err := awscommon.GetDynamoDBClient().UpdateItem(rctx.Context, &dynamodb.UpdateItemInput{
			TableName:                 aws.String(node_details_db.NodeDetailsTable),
			Key:                       map[string]types.AttributeValue{"node_id": &types.AttributeValueMemberS{Value: nodeID}},
			UpdateExpression:          aws.String("SET #a = :a"),
			ExpressionAttributeNames:  map[string]string{"#a": name},
			ExpressionAttributeValues: map[string]types.AttributeValue{":a": &types.AttributeValueMemberS{Value: value}},
		})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		rctx = rmngctx.NewRmngContext(user.NewUser("claimant-user-1"))
		rctx.SetAllow(utils.NodeAdminAdd, nodeID)
		rctx.SetAllow(utils.NodeGet, nodeID)
		detailsDB = node_details_db.NewNodeDetailsDB(rctx)
	})

	Describe("ClaimForCloudTransportAsRead", func() {
		It("types a node that had no record when read", func() {
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(Succeed())
			Expect(record().CloudTransport()).To(Equal("fake"))
			Expect(record().RegTs).NotTo(BeZero())
		})

		It("accepts a repeat claim of the same transport and keeps the first registration time", func() {
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(Succeed())
			first := record()
			first.RegTs = 1
			item, err := attributevalue.MarshalMap(first)
			Expect(err).NotTo(HaveOccurred())
			_, err = awscommon.GetDynamoDBClient().PutItem(rctx.Context, &dynamodb.PutItemInput{TableName: aws.String(node_details_db.NodeDetailsTable), Item: item})
			Expect(err).NotTo(HaveOccurred())
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", record())).To(Succeed())
			Expect(record().RegTs).To(Equal(int64(1)))
		})

		It("takes an node with no cloud transport on its own session in place, keeping its registration", func() {
			addDirect()
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", record())).To(Succeed())
			Expect(record().CloudTransport()).To(Equal("fake"))
			Expect(record().RegTs).To(Equal(int64(1)))
		})

		It("takes a record registered before the transport attribute existed", func() {
			addNode("")
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", record())).To(Succeed())
			Expect(record().CloudTransport()).To(Equal("fake"))
		})

		It("takes a pure Matter record, which is on no plugin transport, read or not", func() {
			addNode(transport.TransportMatterBridge)
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(Succeed())
			Expect(record().CloudTransport()).To(Equal("fake"))
		})

		It("refuses a node with a role written under the old node_type name", func() {
			addNode("")
			setAttr("node_type", "bridge")
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", record())).To(MatchError(node_details_db.ErrOwnedByOtherCloudTransport))
		})

		It("refuses for good, not as changed, a node whose role is only in the old capabilities list", func() {
			addNode("")
			item := stored()
			item["reg_capabilities"] = &types.AttributeValueMemberL{Value: []types.AttributeValue{&types.AttributeValueMemberS{Value: "controller"}}}
			_, err := awscommon.GetDynamoDBClient().PutItem(rctx.Context, &dynamodb.PutItemInput{TableName: aws.String(node_details_db.NodeDetailsTable), Item: item})
			Expect(err).NotTo(HaveOccurred())
			err = detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", record())
			Expect(err).To(MatchError(node_details_db.ErrOwnedByOtherCloudTransport))
			Expect(err).NotTo(MatchError(node_details_db.ErrNodeChanged))
		})

		It("refuses a node a register hook gave a role, leaving it as it was", func() {
			addDirect("controller")
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", record())).To(MatchError(node_details_db.ErrOwnedByOtherCloudTransport))
			Expect(record().CloudTransport()).To(Equal("mqtt"))
			Expect(record().Roles()).To(Equal([]string{"controller"}))
		})

		It("refuses another plugin's node", func() {
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "other", nil)).To(Succeed())
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", record())).To(MatchError(node_details_db.ErrOwnedByOtherCloudTransport))
			Expect(record().CloudTransport()).To(Equal("other"))
		})

		It("refuses as changed a record created since it read none, leaving it untyped", func() {
			addDirect()
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(MatchError(node_details_db.ErrNodeChanged))
			Expect(record().CloudTransport()).To(Equal("mqtt"))
		})

		It("refuses as another plugin's a node another plugin took since it was read untyped", func() {
			addDirect()
			stale := record()
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "other", record())).To(Succeed())
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", stale)).To(MatchError(node_details_db.ErrOwnedByOtherCloudTransport))
		})

		DescribeTable("refuses a transport that is not a plugin's",
			func(transport string) {
				Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, transport, nil)).NotTo(Succeed())
			},
			Entry("mqtt", "mqtt"), Entry("matter_bridge", "matter_bridge"), Entry("empty", ""),
		)

		It("refuses a caller without the node grant", func() {
			other := node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(user.NewUser("someone-else")))
			Expect(other.ClaimForCloudTransportAsRead(nodeID, "fake", nil)).NotTo(Succeed())
			Expect(record()).To(BeNil())
		})
	})

	Describe("ClaimDirectNode", func() {
		claimFake := func() {
			ExpectWithOffset(1, detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(Succeed())
			setAttr("alias_fk", "device-1")
		}

		It("puts the node back on its own session and changes nothing else, so the plugin's device stays remembered", func() {
			claimFake()
			Expect(detailsDB.ClaimDirectNode(nodeID, "fake", nil, nil)).To(Succeed())
			details := record()
			Expect(details.CloudTransport()).To(Equal("mqtt"))
			Expect(details.Roles()).To(BeEmpty())
			Expect(details.Alias(transport.AliasFor("fk"))).To(Equal("device-1"))
			Expect(details.RegTs).NotTo(BeZero())
		})

		It("records the roles and services the claim gives", func() {
			claimFake()
			Expect(detailsDB.ClaimDirectNode(nodeID, "fake", []string{"hub"}, []string{"kvs"})).To(Succeed())
			Expect(record().Roles()).To(Equal([]string{"hub"}))
			Expect(record().Services()).To(Equal([]string{"kvs"}))
			Expect(record().CloudTransport()).To(Equal("mqtt"))
		})

		It("lets the plugin claim the node back", func() {
			claimFake()
			Expect(detailsDB.ClaimDirectNode(nodeID, "fake", nil, nil)).To(Succeed())
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", record())).To(Succeed())
			Expect(record().CloudTransport()).To(Equal("fake"))
		})

		It("refuses a record that is no longer that plugin's", func() {
			claimFake()
			Expect(detailsDB.ClaimDirectNode(nodeID, "other", nil, nil)).To(MatchError(node_details_db.ErrNodeChanged))
			Expect(record().CloudTransport()).To(Equal("fake"))
		})

		It("refuses a from-transport that is not a plugin's", func() {
			addDirect()
			Expect(detailsDB.ClaimDirectNode(nodeID, "mqtt", nil, nil)).NotTo(Succeed())
		})
	})

	Describe("SetRolesAndServices", func() {
		It("sets and clears the roles of a node on its own session", func() {
			addDirect()
			Expect(detailsDB.SetRolesAndServices(nodeID, []string{"hub"}, nil)).To(Succeed())
			Expect(record().Roles()).To(Equal([]string{"hub"}))
			Expect(detailsDB.SetRolesAndServices(nodeID, nil, nil)).To(Succeed())
			Expect(stored()).NotTo(HaveKey("roles"))
		})

		It("removes the old node_type and reg_capabilities names it replaces", func() {
			addDirect()
			setAttr("node_type", "bridge")
			Expect(detailsDB.SetRolesAndServices(nodeID, []string{"bridge"}, []string{"s3"})).To(Succeed())
			Expect(stored()).NotTo(HaveKey("node_type"))
			Expect(stored()).NotTo(HaveKey("reg_capabilities"))
		})

		It("moves a record registered before the transport attribute existed, naming its cloud transport", func() {
			addNode("")
			Expect(detailsDB.SetRolesAndServices(nodeID, []string{"hub"}, nil)).To(Succeed())
			Expect(stored()["cloud_transport"]).To(Equal(&types.AttributeValueMemberS{Value: "mqtt"}))
		})

		It("keeps the cloud transport a record already names", func() {
			addNode(transport.TransportMatterBridge)
			Expect(detailsDB.SetRolesAndServices(nodeID, nil, []string{"s3"})).To(Succeed())
			Expect(record().CloudTransport()).To(Equal("matter_bridge"))
		})

		It("refuses to give a role to a plugin node", func() {
			Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(Succeed())
			Expect(detailsDB.SetRolesAndServices(nodeID, []string{"hub"}, nil)).To(MatchError(node_details_db.ErrOwnedByOtherCloudTransport))
			Expect(record().CloudTransport()).To(Equal("fake"))
		})

		It("never creates a row", func() {
			Expect(detailsDB.SetRolesAndServices(nodeID, []string{"hub"}, nil)).NotTo(Succeed())
			Expect(record()).To(BeNil())
		})
	})
})

var _ = Describe("a node record written under the old names", func() {
	const nodeID = "node-legacy"
	var detailsDB *node_details_db.NodeDetailsDB

	BeforeEach(func() {
		test_utils.TestSetup()
		detailsDB = node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
		_, err := awscommon.GetDynamoDBClient().PutItem(context.Background(), &dynamodb.PutItemInput{
			TableName: aws.String(node_details_db.NodeDetailsTable),
			Item: map[string]types.AttributeValue{
				"node_id":          &types.AttributeValueMemberS{Value: nodeID},
				"node_type":        &types.AttributeValueMemberS{Value: "bridge"},
				"reg_capabilities": &types.AttributeValueMemberL{Value: []types.AttributeValue{&types.AttributeValueMemberS{Value: "s3"}, &types.AttributeValueMemberS{Value: "controller"}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
	})

	It("reads node_type and the roles in reg_capabilities as its roles", func() {
		Expect(detailsDB.GetRoles(nodeID)).To(Equal([]string{"bridge", "controller"}))
	})

	It("reads the services in reg_capabilities as its services", func() {
		details, err := detailsDB.GetNodeDetails(nodeID)
		Expect(err).NotTo(HaveOccurred())
		Expect(details.Services()).To(Equal([]string{"s3"}))
	})

	It("reads as a node on its own session, as a main release wrote it with no transport", func() {
		details, err := detailsDB.GetNodeDetails(nodeID)
		Expect(err).NotTo(HaveOccurred())
		Expect(details.CloudTransport()).To(Equal("mqtt"))
	})

	It("lists its roles in a batch read", func() {
		Expect(detailsDB.RolesOf([]string{nodeID, "missing"})).To(Equal(map[string][]string{nodeID: {"bridge", "controller"}}))
	})
})

var _ = Describe("how a read names a record's columns", func() {
	const nodeID = "node-read"
	var detailsDB *node_details_db.NodeDetailsDB

	str := func(value string) types.AttributeValue { return &types.AttributeValueMemberS{Value: value} }
	list := func(values ...string) types.AttributeValue {
		out := &types.AttributeValueMemberL{}
		for _, value := range values {
			out.Value = append(out.Value, str(value))
		}
		return out
	}
	type named struct {
		CloudTransport string
		Roles          []string
		Services       []string
	}
	namedOf := func(details *node_details_db.NodeDetails) named {
		return named{CloudTransport: details.CloudTransport(), Roles: details.Roles(), Services: details.Services()}
	}
	put := func(item map[string]types.AttributeValue) {
		item["node_id"] = str(nodeID)
		_, err := awscommon.GetDynamoDBClient().PutItem(context.Background(), &dynamodb.PutItemInput{TableName: aws.String(node_details_db.NodeDetailsTable), Item: item})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		test_utils.TestSetup()
		detailsDB = node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
	})

	DescribeTable("a whole read and a projected read agree",
		func(item map[string]types.AttributeValue, want named) {
			put(item)
			details, err := detailsDB.GetNodeDetails(nodeID)
			Expect(err).NotTo(HaveOccurred())
			Expect(namedOf(details)).To(Equal(want))
			Expect(detailsDB.GetRoles(nodeID)).To(Equal(want.Roles), "GetRoles projects the columns")
		},
		Entry("an old record, from node_type and reg_capabilities",
			map[string]types.AttributeValue{"node_type": str("bridge"), "reg_capabilities": list("s3", "controller")},
			named{CloudTransport: "mqtt", Roles: []string{"bridge", "controller"}, Services: []string{"s3"}}),
		Entry("a new record, from its own names",
			map[string]types.AttributeValue{"cloud_transport": str("fake"), "roles": list("hub"), "services": list("kvs")},
			named{CloudTransport: "fake", Roles: []string{"hub"}, Services: []string{"kvs"}}),
		Entry("a record holding both, from the new names",
			map[string]types.AttributeValue{"roles": list("hub"), "services": list("kvs"), "node_type": str("bridge"), "reg_capabilities": list("s3", "controller")},
			named{CloudTransport: "mqtt", Roles: []string{"hub"}, Services: []string{"kvs"}}),
		Entry("a record naming no transport, as mqtt",
			map[string]types.AttributeValue{"roles": list("hub")},
			named{CloudTransport: "mqtt", Roles: []string{"hub"}}),
	)

	It("keeps the runtime-named columns apart from the fixed ones", func() {
		put(map[string]types.AttributeValue{"reg_ts": &types.AttributeValueMemberN{Value: "7"}, "admin_id": str("admin-1"), "alias_fk": str("dev-1"), "config": &types.AttributeValueMemberM{Value: map[string]types.AttributeValue{"name": str("lamp")}}})
		details, err := detailsDB.GetNodeDetails(nodeID)
		Expect(err).NotTo(HaveOccurred())
		Expect(details.NodeID).To(Equal(nodeID))
		Expect(details.AdminID).To(Equal("admin-1"))
		Expect(details.RegTs).To(Equal(int64(7)))
		Expect(details.Alias(transport.AliasFor("fk"))).To(Equal("dev-1"))
		Expect(details.GetServiceData("config")).To(Equal(map[string]interface{}{"name": "lamp"}))
		Expect(details.GetServiceData("reg_ts")).To(BeNil(), "a fixed column is no service's")
	})

	It("writes only the new names, an empty one left out", func() {
		Expect(detailsDB.AddNode(node_details_db.NewNodeDetails(nodeID, "", []string{"hub"}, nil))).To(Succeed())
		out, err := awscommon.GetDynamoDBClient().GetItem(context.Background(), &dynamodb.GetItemInput{
			TableName: aws.String(node_details_db.NodeDetailsTable),
			Key:       map[string]types.AttributeValue{"node_id": str(nodeID)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(out.Item).To(Equal(map[string]types.AttributeValue{"node_id": str(nodeID), "roles": list("hub")}))
	})

	It("reads no record as mqtt with no roles or services", func() {
		var details *node_details_db.NodeDetails
		Expect(namedOf(details)).To(Equal(named{CloudTransport: "mqtt"}))
	})
})

var _ = Describe("a plugin's own id on the node record", func() {
	alias := transport.AliasFor("fk")
	var db *node_details_db.NodeDetailsDB

	BeforeEach(func() {
		test_utils.TestSetup()
		db = node_details_db.NewNodeDetailsDB(rmngctx.NewRmngContext(utils.NewSystemActor()))
		Expect(db.ClaimForCloudTransportAsRead("n1", "fake", nil)).To(Succeed())
	})

	It("records the id, first recorded wins", func() {
		Expect(db.RecordAlias("n1", alias, "", "dev-1")).To(Equal("dev-1"))
		Expect(db.RecordAlias("n1", alias, "", "dev-2")).To(Equal("dev-1"), "a second mint loses to the first")
		Expect(db.RecordAlias("n1", alias, "dev-1", "dev-3")).To(Equal("dev-3"), "replacing the id it still names")
		details, err := db.GetNodeDetails("n1")
		Expect(err).NotTo(HaveOccurred())
		Expect(details.Alias(alias)).To(Equal("dev-3"))
	})

	It("never creates a record by naming an id on it", func() {
		_, err := db.RecordAlias("ghost", alias, "", "dev-1")
		Expect(err).To(HaveOccurred())
		details, err := db.GetNodeDetails("ghost")
		Expect(err).NotTo(HaveOccurred())
		Expect(details).To(BeNil())
	})

	It("clears the id only while the record still names it", func() {
		Expect(db.RecordAlias("n1", alias, "", "dev-1")).To(Equal("dev-1"))
		Expect(db.ClearAlias("n1", alias, "dev-9")).To(Succeed())
		details, _ := db.GetNodeDetails("n1")
		Expect(details.Alias(alias)).To(Equal("dev-1"), "another id is left alone")
		Expect(db.ClearAlias("n1", alias, "dev-1")).To(Succeed())
		details, _ = db.GetNodeDetails("n1")
		Expect(details.Alias(alias)).To(BeEmpty())
		Expect(db.ClearAlias("n1", alias, "dev-1")).To(Succeed(), "idempotent")
	})
})
