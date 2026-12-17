// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/hooks"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/assoc_request_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("confirmNodeAssociation node transports", func() {
	const requestID = "req-node-transports"
	var (
		ctx     *rmngctx.RmngContext
		grp     *group.Group
		assocDB *assoc_request_db.AssocRequestDB
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		ctx = rmngctx.NewRmngContext(user.NewUser("confirm-user"))
		var err error
		grp, err = group.CreateGroupForUserWithOptions(ctx, "Confirm Group", nil)
		Expect(err).NotTo(HaveOccurred())
		assocDB = assoc_request_db.NewAssocRequestDB(ctx)
		Expect(assocDB.StoreAssocRequest(&assoc_request_db.AssocRequestEntry{
			RequestID: requestID, UserID: "confirm-user", GroupID: grp.GroupID, IsMatterGroup: true,
			Status: assoc_request_db.AssocStatusVerified, ExpirationTime: time.Now().Add(time.Minute).Unix(),
		})).To(Succeed())
	})

	row := func(nodeID string) *group_node_db.GroupNode {
		row, err := group_node_db.NewGroupNodeDB(ctx).GetGroupNode(grp.GroupID, nodeID)
		Expect(err).NotTo(HaveOccurred())
		Expect(row).NotTo(BeNil())
		return row
	}
	recordTransport := func(nodeID string) string {
		details, err := node_details_db.NewNodeDetailsDB(ctx).GetNodeDetails(nodeID)
		Expect(err).NotTo(HaveOccurred())
		if details == nil {
			return ""
		}
		return details.CloudTransport()
	}

	It("types a pure Matter node as none on its record and places it none/matter", func() {
		const nodeID = "0123456789abcdef"
		Expect(confirmNodeAssociation(ctx, requestID, nodeID, grp.GroupID, group_node_db.PureMatterNode, hooks.Association{})).To(Succeed())
		Expect(row(nodeID).ToNodeTransports()).To(Equal(group_node_db.PureMatterNode))
		Expect(recordTransport(nodeID)).To(Equal(transport.TransportMatterBridge))
	})

	It("places a registered device that joined the fabric on its own session and leaves its record alone", func() {
		const nodeID = "registered-node"
		Expect(confirmNodeAssociation(ctx, requestID, nodeID, grp.GroupID, group_node_db.MQTTMatterNode, hooks.Association{})).To(Succeed())
		Expect(row(nodeID).ToNodeTransports()).To(Equal(group_node_db.MQTTMatterNode))
		Expect(recordTransport(nodeID)).To(BeEmpty())
	})

	It("keeps the request and places nothing when the record cannot be typed", func() {
		const nodeID = "0123456789abcdef"
		original := awscommon.GetDynamoDBClient()
		awscommon.SetDynamoDBClient(&mock.FailingUpdateItem{DynamoDBMock: original.(*mock.DynamoDBMock), TableName: node_details_db.NodeDetailsTable})
		DeferCleanup(func() { awscommon.SetDynamoDBClient(original) })

		Expect(confirmNodeAssociation(ctx, requestID, nodeID, grp.GroupID, group_node_db.PureMatterNode, hooks.Association{})).NotTo(Succeed())
		awscommon.SetDynamoDBClient(original)

		entry, err := assocDB.GetAssocRequestByID(requestID)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry).NotTo(BeNil(), "the retry needs the same request")
		test_utils.AssertNodeNotInGroup(grp.GroupID, nodeID)
	})

	It("keeps the request when the node's plugin cannot be told, and a retry succeeds", func() {
		const nodeID = "0123456789abcdef"
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true, Subscribed: []transport.Hook{transport.HookNodeAssociated, transport.HookNodeConfigUploaded, transport.HookNodeLeftGroup, transport.HookNodeRolesChanged}}))
		lambdaMock := awscommon.GetLambdaClient().(*mock.LambdaMock)
		lambdaMock.InvokeError = errors.New("throttled")
		onPlugin := group_node_db.NodeTransports{CloudTransport: "fake", Matter: true}
		assoc := hooks.Association{GroupID: grp.GroupID}

		Expect(confirmNodeAssociation(ctx, requestID, nodeID, grp.GroupID, onPlugin, assoc)).NotTo(Succeed())
		entry, err := assocDB.GetAssocRequestByID(requestID)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry).NotTo(BeNil(), "the retry needs the same request")

		lambdaMock.InvokeError = nil
		Expect(confirmNodeAssociation(ctx, requestID, nodeID, grp.GroupID, onPlugin, assoc)).To(Succeed())
		entry, err = assocDB.GetAssocRequestByID(requestID)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry).To(BeNil())
	})

	It("copies the id the plugin recorded at claim onto the group row, so the node's first message finds it", func() {
		const nodeID, externalID = "claimed-node", "ext-1"
		DeferCleanup(test_utils.UseTransports(test_utils.FakeTransport{NoFromCloud: true}))
		system := rmngctx.NewRmngContext(utils.NewSystemActor())
		detailsDB := node_details_db.NewNodeDetailsDB(system)
		Expect(detailsDB.ClaimForCloudTransportAsRead(nodeID, "fake", nil)).To(Succeed())
		_, err := detailsDB.RecordAlias(nodeID, transport.AliasFor("fake"), "", externalID)
		Expect(err).NotTo(HaveOccurred())

		Expect(confirmNodeAssociation(ctx, requestID, nodeID, grp.GroupID, group_node_db.PluginNode("fake", false), hooks.Association{})).To(Succeed())

		Expect(row(nodeID).Alias).To(Equal(externalID))
		found, err := node.GetNodeByAlias(system, "fake", externalID)
		Expect(err).NotTo(HaveOccurred())
		Expect(found).NotTo(BeNil())
		Expect(found.ThingName).To(Equal(nodeID))
	})

	It("burns the request only after the record is typed", func() {
		const nodeID = "0123456789abcdef"
		Expect(confirmNodeAssociation(ctx, requestID, nodeID, grp.GroupID, group_node_db.PureMatterNode, hooks.Association{})).To(Succeed())
		entry, err := assocDB.GetAssocRequestByID(requestID)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry).To(BeNil())
	})
})
