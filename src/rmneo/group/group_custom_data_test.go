// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group_test

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/custom_data_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/user_group_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/group"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Custom data", func() {
	const (
		ownerID     = "cd-owner"
		secondaryID = "cd-secondary"
		subentityID = "cd-subentity"
		strangerID  = "cd-stranger"
	)
	var (
		mockDB          *mock.DynamoDBMock
		groupID         string
		kitchenID       string
		hallwayID       string
		newUserContext  = func(id string) *rmngctx.RmngContext { return rmngctx.NewRmngContext(user.NewUser(id)) }
		customDataPatch = func(body string) customdata.CustomDataPatch {
			var decoded customdata.CustomDataPatch
			Expect(json.Unmarshal([]byte(body), &decoded)).To(Succeed())
			return decoded
		}
		clientError = func(err error) (int, string) {
			var rmErr *rmerror.RMError
			Expect(errors.As(err, &rmErr)).To(BeTrue(), "%v", err)
			return rmErr.ClientError()
		}
		read = func(ctx *rmngctx.RmngContext, subGroupID string) customdata.EntityCustomData {
			data, err := group.GetCustomData(ctx, groupID, subGroupID, nil)
			Expect(err).NotTo(HaveOccurred())
			return data
		}
		stored = func(subGroupID string) (map[string]custom_data_db.ValueWithPerms, bool) {
			ctx := newUserContext(ownerID)
			_, err := group.GetUserGroupAccess(ctx, groupID)
			Expect(err).NotTo(HaveOccurred())
			primary, err := custom_data_db.NewCustomDataDB(ctx).GetRoleCustomData(custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: subGroupID}, customdata.RolePrimary)
			if errors.Is(err, custom_data_db.ErrNotFound) {
				return nil, false
			}
			Expect(err).NotTo(HaveOccurred())
			return primary, true
		}
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		mockDB = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		owner := newUserContext(ownerID)
		created, err := group.CreateGroupForUserWithOptions(owner, "Home", &group.CreateGroupOptions{CustomData: customDataPatch(`{"theme": {"v": "dark"}}`)})
		Expect(err).NotTo(HaveOccurred())
		groupID = created.GroupID
		kitchen, err := group.CreateSubGroup(owner, groupID, "Kitchen", customDataPatch(`{"timer": {"v": 300}}`))
		Expect(err).NotTo(HaveOccurred())
		kitchenID = kitchen.SubGroupID
		hallway, err := group.CreateSubGroup(owner, groupID, "Hallway", nil)
		Expect(err).NotTo(HaveOccurred())
		hallwayID = hallway.SubGroupID
		ShareAndApproveGroup(owner, newUserContext(secondaryID), groupID, utils.GroupSecondaryAccess)
		ShareAndApproveSubGroup(newUserContext(ownerID), newUserContext(subentityID), groupID, kitchenID)
	})

	Describe("access from the membership row", func() {
		DescribeTable("lets each member read the entity it may reach",
			func(id string, subGroup func() string, key string) {
				Expect(read(newUserContext(id), subGroup())).To(HaveKey(key))
			},
			Entry("primary on the group", ownerID, func() string { return "" }, "theme"),
			Entry("secondary on a subgroup", secondaryID, func() string { return kitchenID }, "timer"),
			Entry("subentity member on its subgroup", subentityID, func() string { return kitchenID }, "timer"),
		)

		DescribeTable("answers 404 for an entity the caller cannot reach",
			func(id string, subGroup func() string, message string) {
				_, err := group.GetCustomData(newUserContext(id), groupID, subGroup(), nil)
				status, got := clientError(err)
				Expect([]any{status, got}).To(Equal([]any{http.StatusNotFound, message}))
			},
			Entry("a non-member", strangerID, func() string { return "" }, "Group not found or not accessible"),
			Entry("a subentity member on the group", subentityID, func() string { return "" }, "Group not found or not accessible"),
			Entry("a subentity member on another subgroup", subentityID, func() string { return hallwayID }, "Subgroup not found or not accessible"),
			Entry("the group row through the subgroup route", ownerID, func() string { return "NONE" }, "Subgroup not found or not accessible"),
		)

		It("answers 404 on GET, PATCH and DELETE to a subgroup that does not exist, and writes nothing", func() {
			for _, id := range []string{ownerID, secondaryID} {
				_, err := group.GetCustomData(newUserContext(id), groupID, "zzz", nil)
				status, message := clientError(err)
				Expect([]any{status, message}).To(Equal([]any{http.StatusNotFound, "Subgroup not found or not accessible"}), id)
				_, err = group.UpdateCustomData(newUserContext(id), groupID, "zzz", customDataPatch(`{"k": {"v": 1}}`))
				status, message = clientError(err)
				Expect([]any{status, message}).To(Equal([]any{http.StatusNotFound, "Subgroup not found or not accessible"}), id)
			}
			status, _ := clientError(group.ClearCustomData(newUserContext(ownerID), groupID, "zzz"))
			Expect(status).To(Equal(http.StatusNotFound))
			_, found := stored("zzz")
			Expect(found).To(BeFalse())
		})

		It("reads the subgroup's row only when the subgroup has no item", func() {
			mockDB.ProfileReset()
			_, err := group.UpdateCustomData(newUserContext(ownerID), groupID, kitchenID, customDataPatch(`{"timer": {"v": 60}}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(mockDB.ProfileGet().Accesses[group_db.GroupsTable].ReadCount).To(BeZero())
		})

		It("reads a subgroup with an emptied item as {}, without reading the subgroup's row", func() {
			_, err := group.UpdateCustomData(newUserContext(ownerID), groupID, kitchenID, customDataPatch(`{"timer": null}`))
			Expect(err).NotTo(HaveOccurred())
			for _, id := range []string{ownerID, subentityID} {
				mockDB.ProfileReset()
				Expect(read(newUserContext(id), kitchenID)).To(BeEmpty(), id)
				Expect(mockDB.ProfileGet().Accesses[group_db.GroupsTable].ReadCount).To(BeZero(), id)
			}
		})

		It("reads a subgroup with no item as {}, after reading the subgroup's row once", func() {
			mockDB.ProfileReset()
			Expect(read(newUserContext(ownerID), hallwayID)).To(BeEmpty())
			Expect(mockDB.ProfileGet().Accesses[group_db.GroupsTable].ReadCount).To(Equal(1))
		})

		It("reads the caller's membership row once per request", func() {
			ctx := newUserContext(secondaryID)
			mockDB.ProfileReset()
			Expect(read(ctx, "")).To(HaveKey("theme"))
			Expect(mockDB.ProfileGet().Accesses[user_group_db.UserGroupMappingTable].ReadCount).To(Equal(1))
		})
	})

	Describe("membership changes", func() {
		// Each request reads the role from the membership row, so each spec changes the row with a real share or unshare and checks the access before and after.
		const movingID = "cd-moving"
		var patch = func(id, subGroupID, body string) error {
			_, err := group.UpdateCustomData(newUserContext(id), groupID, subGroupID, customDataPatch(body))
			return err
		}
		var clear = func(id string) error {
			return group.ClearCustomData(newUserContext(id), groupID, "")
		}
		var status = func(err error) int {
			code, _ := clientError(err)
			return code
		}

		BeforeEach(func() {
			Expect(patch(ownerID, "", `{"locked": {"v": 1, "p": {"rw": []}}}`)).To(Succeed())
			Expect(patch(ownerID, kitchenID, `{"timer": {"v": 300, "p": {"rw": ["sec"]}}}`)).To(Succeed())
		})

		It("gives a secondary promoted to primary the locked keys, perms changes and clear", func() {
			ShareAndApproveGroup(newUserContext(ownerID), newUserContext(movingID), groupID, utils.GroupSecondaryAccess)
			Expect(status(patch(movingID, "", `{"locked": {"v": 2}}`))).To(Equal(http.StatusForbidden))
			Expect(status(patch(movingID, kitchenID, `{"timer": {"v": 300, "p": {"rw": []}}}`))).To(Equal(http.StatusForbidden))
			Expect(status(clear(movingID))).To(Equal(http.StatusForbidden))

			ShareAndApproveGroup(newUserContext(ownerID), newUserContext(movingID), groupID, utils.GroupPrimaryAccess)
			Expect(patch(movingID, "", `{"locked": {"v": 2}}`)).To(Succeed())
			Expect(patch(movingID, kitchenID, `{"timer": {"v": 300, "p": {"rw": []}}}`)).To(Succeed())
			Expect(clear(movingID)).To(Succeed())
			data, _ := stored("")
			Expect(data).To(BeEmpty())
		})

		It("takes them from a primary demoted to secondary", func() {
			ShareAndApproveGroup(newUserContext(ownerID), newUserContext(movingID), groupID, utils.GroupPrimaryAccess)
			Expect(patch(movingID, "", `{"locked": {"v": 2}}`)).To(Succeed())

			Expect(group.UnshareGroup(newUserContext(ownerID), groupID, movingID)).To(Succeed())
			ShareAndApproveGroup(newUserContext(ownerID), newUserContext(movingID), groupID, utils.GroupSecondaryAccess)
			Expect(status(patch(movingID, "", `{"locked": {"v": 3}}`))).To(Equal(http.StatusForbidden))
			Expect(status(patch(movingID, kitchenID, `{"timer": {"v": 300, "p": {"rw": []}}}`))).To(Equal(http.StatusForbidden))
			Expect(status(clear(movingID))).To(Equal(http.StatusForbidden))
			data, _ := stored("")
			Expect(data["locked"].Val).To(Equal(float64(2)))
		})

		It("gives a member moved from the group to one subgroup only that subgroup, and no writes its w leaves out", func() {
			ShareAndApproveGroup(newUserContext(ownerID), newUserContext(movingID), groupID, utils.GroupSecondaryAccess)
			Expect(read(newUserContext(movingID), "")).To(HaveKey("locked"))
			Expect(patch(movingID, kitchenID, `{"timer": {"v": 301}}`)).To(Succeed())

			Expect(group.UnshareGroup(newUserContext(ownerID), groupID, movingID)).To(Succeed())
			ShareAndApproveSubGroup(newUserContext(ownerID), newUserContext(movingID), groupID, kitchenID)
			_, err := group.GetCustomData(newUserContext(movingID), groupID, "", nil)
			Expect(status(err)).To(Equal(http.StatusNotFound))
			Expect(read(newUserContext(movingID), kitchenID)).To(HaveKey("timer"))
			Expect(status(patch(movingID, kitchenID, `{"timer": {"v": 302}}`))).To(Equal(http.StatusForbidden))
			data, _ := stored(kitchenID)
			Expect(data["timer"].Val).To(Equal(float64(301)))
		})

		It("refuses an unshared member everything and keeps the keys it wrote", func() {
			ShareAndApproveGroup(newUserContext(ownerID), newUserContext(movingID), groupID, utils.GroupSecondaryAccess)
			Expect(patch(movingID, "", `{"mine": {"v": 1}}`)).To(Succeed())

			Expect(group.UnshareGroup(newUserContext(ownerID), groupID, movingID)).To(Succeed())
			_, err := group.GetCustomData(newUserContext(movingID), groupID, "", nil)
			Expect(status(err)).To(Equal(http.StatusNotFound))
			Expect(status(patch(movingID, "", `{"mine": {"v": 2}}`))).To(Equal(http.StatusNotFound))
			data, _ := stored("")
			Expect(data["mine"].Val).To(Equal(float64(1)))
		})
	})

	Describe("create", func() {
		It("writes the group's and each subgroup's data with the creator's first-write defaults", func() {
			Expect(read(newUserContext(ownerID), "")["theme"].Perms).To(Equal(customdata.Perms{ReadRoles: []string{"prim", "sec"}, ReadWriteRoles: []string{"prim"}}))
			Expect(read(newUserContext(ownerID), kitchenID)["timer"].Perms).To(Equal(customdata.Perms{ReadRoles: []string{"prim", "sec", "sub"}, ReadWriteRoles: []string{"prim"}}))
		})

		It("writes no item for a subgroup created without custom data", func() {
			_, found := stored(hallwayID)
			Expect(found).To(BeFalse())
		})

		It("gives a subgroup created by a secondary the secondary's write default", func() {
			created, err := group.CreateSubGroup(newUserContext(secondaryID), groupID, "Garage", customDataPatch(`{"door": {"v": "closed"}}`))
			Expect(err).NotTo(HaveOccurred())
			data, _ := stored(created.SubGroupID)
			Expect(data["door"].Perms.ReadWriteRoles).To(Equal([]string{"sec"}))
		})

		It("writes nothing when its custom data is refused, and answers with the reason", func() {
			created, err := group.CreateSubGroup(newUserContext(ownerID), groupID, "Attic", customDataPatch(`{"_product": {"v": 1}}`))
			Expect(created).To(BeNil())
			Expect(errors.Is(err, group.ErrInvalidInitialCustomData)).To(BeTrue())
			Expect(errors.Is(err, group.ErrCustomDataNotSaved)).To(BeFalse())
			status, message := clientError(err)
			Expect(status).To(Equal(http.StatusBadRequest))
			Expect(message).To(ContainSubstring("reserved"))
			Expect(message).NotTo(ContainSubstring("was created"))
			owner := newUserContext(ownerID)
			_, err = group.GetUserGroupAccess(owner, groupID)
			Expect(err).NotTo(HaveOccurred())
			loaded, err := group.LoadGroup(owner, groupID)
			Expect(err).NotTo(HaveOccurred())
			Expect(loaded.SubGroups).To(HaveLen(2))
		})

		It("keeps the subgroup when its custom-data write fails, and tells the client to send it with PATCH", func() {
			// Never drains, so the batch write of the role items gives up.
			mockDB.NextBatchWriteUnprocessedCount = 50
			DeferCleanup(func() { mockDB.NextBatchWriteUnprocessedCount = 0 })
			created, err := group.CreateSubGroup(newUserContext(ownerID), groupID, "Attic", customDataPatch(`{"door": {"v": 1}}`))
			Expect(created).To(BeNil())
			Expect(errors.Is(err, group.ErrCustomDataNotSaved)).To(BeTrue())
			_, message := clientError(err)
			Expect(message).To(MatchRegexp(`^Subgroup [a-z0-9]{3} was created, but its custom data was not saved: .*\. Send it with PATCH$`))
			owner := newUserContext(ownerID)
			_, err = group.GetUserGroupAccess(owner, groupID)
			Expect(err).NotTo(HaveOccurred())
			loaded, err := group.LoadGroup(owner, groupID)
			Expect(err).NotTo(HaveOccurred())
			Expect(loaded.SubGroups).To(HaveLen(3))
		})

		It("writes no item for a group created without custom data; it reads {} and its first PATCH creates the map", func() {
			owner := newUserContext(ownerID)
			mockDB.ProfileReset()
			created, err := group.CreateGroupForUserWithOptions(owner, "Office", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].WriteCount).To(BeZero())
			office := newUserContext(ownerID)
			data, err := group.GetCustomData(office, created.GroupID, "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(BeEmpty())
			_, err = group.UpdateCustomData(newUserContext(ownerID), created.GroupID, "", customDataPatch(`{"theme": {"v": "light"}}`))
			Expect(err).NotTo(HaveOccurred())
			data, err = group.GetCustomData(newUserContext(ownerID), created.GroupID, "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(HaveKey("theme"))
		})

		It("costs no custom-data read or write for a subgroup created without custom data", func() {
			mockDB.ProfileReset()
			_, err := group.CreateSubGroup(newUserContext(ownerID), groupID, "Porch", nil)
			Expect(err).NotTo(HaveOccurred())
			access := mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable]
			Expect([]int{access.ReadCount, access.WriteCount}).To(Equal([]int{0, 0}))
		})
	})

	Describe("LoadCustomData", func() {
		It("gives each member only what it may read, one Query per group", func() {
			ctx := newUserContext(subentityID)
			groups, err := group.ListGroupsForUser(ctx, false)
			Expect(err).NotTo(HaveOccurred())
			mockDB.ProfileReset()
			Expect(group.LoadCustomData(ctx, groups)).To(Succeed())
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].ReadCount).To(Equal(1), "one Query, and no Get")
			Expect(groups).To(HaveLen(1))
			Expect(groups[0].CustomData).To(BeEmpty())
			Expect(groups[0].SubGroups).To(HaveLen(1))
			Expect(groups[0].SubGroups[0].CustomData).To(HaveKey("timer"))
		})

		It("gives a device none, without reading custom data", func() {
			groups := []group.Group{{GroupID: groupID, AccessType: utils.GroupDeviceAccess}}
			mockDB.ProfileReset()
			Expect(group.LoadCustomData(newUserContext("device"), groups)).To(Succeed())
			Expect(groups[0].CustomData).To(BeNil())
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].ReadCount).To(BeZero())
		})

		It("is not read by a group listing that does not ask for it", func() {
			mockDB.ProfileReset()
			_, err := group.ListGroupsForUser(newUserContext(ownerID), true)
			Expect(err).NotTo(HaveOccurred())
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].ReadCount).To(BeZero())
		})
	})

	Describe("deletes", func() {
		It("deletes a subgroup's data with the subgroup and keeps its sibling's and the group's", func() {
			_, err := group.UpdateCustomData(newUserContext(ownerID), groupID, hallwayID, customDataPatch(`{"lamp": {"v": 1}}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(group.DeleteSubGroup(newUserContext(ownerID), groupID, kitchenID)).To(Succeed())
			_, found := stored(kitchenID)
			Expect(found).To(BeFalse())
			_, found = stored(hallwayID)
			Expect(found).To(BeTrue())
			Expect(read(newUserContext(ownerID), "")).To(HaveKey("theme"))
		})

		It("deletes the group's data with the group", func() {
			owner := newUserContext(ownerID)
			Expect(group.DeleteSubGroup(owner, groupID, kitchenID)).To(Succeed())
			Expect(group.DeleteSubGroup(newUserContext(ownerID), groupID, hallwayID)).To(Succeed())
			Expect(group.DeleteGroup(newUserContext(ownerID), groupID)).To(Succeed())
			system := custom_data_db.NewCustomDataDB(systemCtxFor(groupID))
			for _, subGroupID := range []string{"", kitchenID, hallwayID} {
				Expect(test_utils.CustomDataItemsByRole(system, custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: subGroupID})).To(BeEmpty(), subGroupID)
			}
		})
	})
})

// systemCtxFor reads a group's custom-data partition after the group, and every grant on it, is gone.
func systemCtxFor(groupID string) *rmngctx.RmngContext {
	ctx := rmngctx.NewRmngContext(user.NewUser("cd-auditor"))
	Expect(ctx.SetAllowMultiple(utils.GetGroupPermissions(utils.GroupPrimaryAccess), groupID)).To(Succeed())
	return ctx
}
