// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group_test

import (
	"github.com/espressif/esp-cloud-common/go/rbac/rbac"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_node_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// scopedDevice is a device principal of one group, as principal builds it from its certificate.
type scopedDevice struct {
	nodeID, groupID string
	permissions     rbac.EntityPermissions
}

func (d *scopedDevice) GetID() string                           { return d.nodeID }
func (d *scopedDevice) GetPermissions() *rbac.EntityPermissions { return &d.permissions }
func (d *scopedDevice) ScopedNodeID() string                    { return d.nodeID }
func (d *scopedDevice) ScopedGroupID() string                   { return d.groupID }

var _ = Describe("GetUserNodeAccess", func() {
	const (
		sharedNode  = "node-in-shared-subgroup"
		otherNode   = "node-in-other-subgroup"
		looseNode   = "node-in-no-subgroup"
		outsideNode = "node-in-another-group"
	)
	var (
		ownerCtx  *rmngctx.RmngContext
		sharedCtx *rmngctx.RmngContext
		parentID  string
	)

	place := func(nodeID, subGroupID string) {
		test_utils.ManuallyAddNodeToGroup(ownerCtx.Context, parentID, nodeID)
		if subGroupID == "" {
			return
		}
		_, err := group_node_db.NewGroupNodeDB(rmngctx.NewRmngContext(utils.NewSystemActor())).UpdateSubGroup(parentID, nodeID, subGroupID, group_node_db.SubGroupOperationTypeAdd)
		Expect(err).To(BeNil())
	}

	BeforeEach(func() {
		test_utils.TestSetup()

		ownerCtx = rmngctx.NewRmngContext(user.NewUser("node-access-owner"))
		sharedCtx = rmngctx.NewRmngContext(user.NewUser("node-access-subentity"))

		parentGroup, err := group.CreateGroupForUserWithOptions(ownerCtx, "Node Access Parent", nil)
		Expect(err).To(BeNil())
		parentID = parentGroup.GroupID
		sharedSub, err := group.CreateSubGroup(ownerCtx, parentID, "Shared", nil)
		Expect(err).To(BeNil())
		otherSub, err := group.CreateSubGroup(ownerCtx, parentID, "Other", nil)
		Expect(err).To(BeNil())
		ShareAndApproveSubGroup(ownerCtx, sharedCtx, parentID, sharedSub.SubGroupID)

		place(sharedNode, sharedSub.SubGroupID)
		place(otherNode, otherSub.SubGroupID)
		place(looseNode, "")
		test_utils.ManuallyAddNodeToGroup(ownerCtx.Context, "another-group-id", outsideNode)
		// Fresh contexts: setup granted the owner's on the way.
		ownerCtx = rmngctx.NewRmngContext(user.NewUser("node-access-owner"))
		sharedCtx = rmngctx.NewRmngContext(user.NewUser("node-access-subentity"))
	})

	It("lets a whole-group user reach any node of the group, granting that node alone, on one read of its row", func() {
		db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		db.ProfileReset()

		row, err := group.GetUserNodeAccess(ownerCtx, parentID, looseNode)
		Expect(err).To(BeNil())
		Expect(row.NodeID).To(Equal(looseNode))
		Expect(ownerCtx.IsAuthorized(utils.NodePutConfig, looseNode)).To(Succeed())
		Expect(ownerCtx.IsAuthorized(utils.NodeGet, otherNode)).NotTo(Succeed())
		Expect(db.ProfileGet().Accesses[group_node_db.GroupDeviceMappingTable].ReadCount).To(Equal(1))
	})

	It("lets a subgroup member reach a node of a subgroup shared with them", func() {
		_, err := group.GetUserNodeAccess(sharedCtx, parentID, sharedNode)
		Expect(err).To(BeNil())
		Expect(sharedCtx.IsAuthorized(utils.NodeGet, sharedNode)).To(Succeed())
	})

	DescribeTable("refuses a subgroup member a node outside their share, granting nothing",
		func(nodeID string) {
			_, err := group.GetUserNodeAccess(sharedCtx, parentID, nodeID)
			Expect(err).To(MatchError(group.ErrNodeAccessDenied))
			Expect(sharedCtx.IsAuthorized(utils.NodeGet, nodeID)).NotTo(Succeed())
		},
		Entry("in another subgroup", otherNode),
		Entry("in no subgroup", looseNode),
	)

	It("refuses a node that is not in the group", func() {
		_, err := group.GetUserNodeAccess(ownerCtx, parentID, outsideNode)
		Expect(err).To(MatchError(group.ErrNodeAccessDenied))
	})

	It("refuses a caller with no grant on the group", func() {
		stranger := rmngctx.NewRmngContext(user.NewUser("node-access-stranger"))
		_, err := group.GetUserNodeAccess(stranger, parentID, looseNode)
		Expect(err).To(MatchError(group.ErrGroupAccessDenied))
	})

	Describe("for a device of the group", func() {
		var deviceCtx *rmngctx.RmngContext
		BeforeEach(func() {
			device := &scopedDevice{nodeID: sharedNode, groupID: parentID}
			deviceCtx = rmngctx.NewRmngContextWithNode(ownerCtx.Context, device, sharedNode)
			Expect(deviceCtx.SetAllowMultiple(utils.GetGroupPermissions(utils.GroupDeviceAccess), parentID)).To(Succeed())
		})

		It("reaches the nodes the group listing would grant it", func() {
			_, err := group.GetUserNodeAccess(deviceCtx, parentID, otherNode)
			Expect(err).To(BeNil())
			Expect(deviceCtx.IsAuthorized(utils.NodeGet, otherNode)).To(Succeed())
		})

		It("has no grant on another group", func() {
			_, err := group.GetUserNodeAccess(deviceCtx, "another-group-id", outsideNode)
			Expect(err).To(MatchError(group.ErrGroupAccessDenied))
		})
	})
})
