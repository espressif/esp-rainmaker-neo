// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package custom_data_db_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/custom_data_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func TestCustomDataDB(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "CustomDataDB Suite")
}

const (
	groupID    = "g1"
	subGroupID = "k3x"
)

var (
	groupEntity    = custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID}
	subgroupEntity = custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: subGroupID}
	userEntity     = custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeUser, EntityID: "u1"}
	// The roles that can hold an item of each entity, as the customdata service passes them to a delete.
	groupRoles    = []string{"prim", "sec", "node", "ad"}
	subgroupRoles = []string{"prim", "sec", "sub", "node", "ad"}
)

func valueWithPerms(val any) custom_data_db.ValueWithPerms {
	return custom_data_db.ValueWithPerms{Val: val, Perms: custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}}
}

// keys is a role item holding each key with value val.
func keys(val any, names ...string) custom_data_db.EntityCustomData {
	customData := custom_data_db.EntityCustomData{}
	for _, name := range names {
		customData[name] = valueWithPerms(val)
	}
	return customData
}

// memberDB is the table as a group member sees it, with the grants a membership read gives; a subentity member is scoped to scope.
func memberDB(access utils.GroupAccessType, scope ...string) *custom_data_db.CustomDataDB {
	ctx := rmngctx.NewRmngContext(user.NewUser("user-" + string(access)))
	Expect(ctx.SetAllowMultiple(utils.GetGroupPermissions(access), groupID)).To(Succeed())
	if access == utils.GroupSubEntityAccess {
		Expect(ctx.SetScopedConditions(utils.GroupListSubEntities, groupID, scope)).To(Succeed())
	}
	return custom_data_db.NewCustomDataDB(ctx)
}

var _ = Describe("CustomDataDB", func() {
	var (
		mockDB  *mock.DynamoDBMock
		primary *custom_data_db.CustomDataDB
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		mockDB = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		primary = memberDB(utils.GroupPrimaryAccess)
	})

	seed := func(db *custom_data_db.CustomDataDB, entity custom_data_db.CustomDataEntityKey, byRole custom_data_db.CustomDataByRole) {
		impliedRole := "prim"
		if entity.EntityType == custom_data_db.EntityTypeUser {
			impliedRole = "usr"
		}
		Expect(db.UpdateEntityCustomDataByRole(entity, impliedRole, nil, byRole)).To(Succeed())
	}
	byRole := func(db *custom_data_db.CustomDataDB, entity custom_data_db.CustomDataEntityKey) custom_data_db.CustomDataByRole {
		return test_utils.CustomDataItemsByRole(db, entity)
	}
	writes := func() int { return mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].WriteCount }

	Describe("GetRoleCustomData", func() {
		It("answers ErrNotFound for a role with no item", func() {
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k")})
			_, err := primary.GetRoleCustomData(groupEntity, "sec")
			Expect(err).To(MatchError(custom_data_db.ErrNotFound))
		})

		It("keeps each role of the group, each subgroup and a user in separate items", func() {
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k"), "sec": keys(float64(2), "k")})
			seed(primary, subgroupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(3), "k"), "sub": keys(float64(3), "k")})
			userDB := custom_data_db.NewCustomDataDB(rmngctx.NewRmngContext(user.NewUser("u1")))
			seed(userDB, userEntity, custom_data_db.CustomDataByRole{"usr": keys(float64(4), "k")})
			var vals []any
			for _, read := range []struct {
				db     *custom_data_db.CustomDataDB
				entity custom_data_db.CustomDataEntityKey
				role   string
			}{{primary, groupEntity, "prim"}, {primary, groupEntity, "sec"}, {primary, subgroupEntity, "sub"}, {userDB, userEntity, "usr"}} {
				customData, err := read.db.GetRoleCustomData(read.entity, read.role)
				Expect(err).NotTo(HaveOccurred())
				vals = append(vals, customData["k"].Val)
			}
			Expect(vals).To(Equal([]any{float64(1), float64(2), float64(3), float64(4)}))
		})
	})

	Describe("GetRoleCustomDataConsistent", func() {
		It("returns the role's item with one read, and none of the copies' or siblings' keys", func() {
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "g")})
			seed(primary, subgroupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "a", "b"), "sub": keys(float64(1), "a")})
			mockDB.ProfileReset()
			customData, err := primary.GetRoleCustomDataConsistent(subgroupEntity, "prim")
			Expect(err).NotTo(HaveOccurred())
			Expect(customData).To(Equal(keys(float64(1), "a", "b")))
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].ReadCount).To(Equal(1))
		})

		It("returns ErrNotFound for an entity with no data", func() {
			_, err := primary.GetRoleCustomDataConsistent(subgroupEntity, "prim")
			Expect(errors.Is(err, custom_data_db.ErrNotFound)).To(BeTrue())
		})
	})

	Describe("validateAndNormalizeEntityCustomData", func() {
		groupItemKey := map[string]ddbtypes.AttributeValue{
			"entity_id":     &ddbtypes.AttributeValueMemberS{Value: "group#" + groupID},
			"sub_entity_id": &ddbtypes.AttributeValueMemberS{Value: "prim#NONE"},
		}
		rawPut := func(rawValue ddbtypes.AttributeValue) {
			item := map[string]ddbtypes.AttributeValue{"custom_data": &ddbtypes.AttributeValueMemberM{Value: map[string]ddbtypes.AttributeValue{"k": rawValue}}}
			for name, value := range groupItemKey {
				item[name] = value
			}
			_, err := mockDB.PutItem(context.Background(), &dynamodb.PutItemInput{TableName: aws.String(custom_data_db.CustomDataTable), Item: item})
			Expect(err).NotTo(HaveOccurred())
		}
		rawEntry := func(val, lists ddbtypes.AttributeValue) ddbtypes.AttributeValue {
			return &ddbtypes.AttributeValueMemberM{Value: map[string]ddbtypes.AttributeValue{
				"v": val,
				"p": &ddbtypes.AttributeValueMemberM{Value: map[string]ddbtypes.AttributeValue{"r": lists, "rw": lists}},
			}}
		}

		storedKey := func() map[string]ddbtypes.AttributeValue {
			out, err := mockDB.GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String(custom_data_db.CustomDataTable), Key: groupItemKey})
			Expect(err).NotTo(HaveOccurred())
			return out.Item["custom_data"].(*ddbtypes.AttributeValueMemberM).Value["k"].(*ddbtypes.AttributeValueMemberM).Value
		}

		It("leaves p out when both lists are empty, and reads it back as empty lists", func() {
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": {"k": {Val: float64(1)}}})
			Expect(storedKey()).To(Equal(map[string]ddbtypes.AttributeValue{"v": &ddbtypes.AttributeValueMemberN{Value: "1"}}))
			customData, err := primary.GetRoleCustomData(groupEntity, "prim")
			Expect(err).NotTo(HaveOccurred())
			Expect(customData["k"]).To(Equal(valueWithPerms(float64(1))))
		})

		It("stores each JSON type as DynamoDB's own type and reads it back equal", func() {
			val := map[string]any{"text": "300", "number": 21.5, "on": true, "none": nil, "list": []any{float64(1), "a"}, "no_items": []any{}, "no_fields": map[string]any{}}
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": keys(val, "k")})
			Expect(storedKey()["v"]).To(Equal(&ddbtypes.AttributeValueMemberM{Value: map[string]ddbtypes.AttributeValue{
				"text":      &ddbtypes.AttributeValueMemberS{Value: "300"},
				"number":    &ddbtypes.AttributeValueMemberN{Value: "21.5"},
				"on":        &ddbtypes.AttributeValueMemberBOOL{Value: true},
				"none":      &ddbtypes.AttributeValueMemberNULL{Value: true},
				"list":      &ddbtypes.AttributeValueMemberL{Value: []ddbtypes.AttributeValue{&ddbtypes.AttributeValueMemberN{Value: "1"}, &ddbtypes.AttributeValueMemberS{Value: "a"}}},
				"no_items":  &ddbtypes.AttributeValueMemberL{Value: []ddbtypes.AttributeValue{}},
				"no_fields": &ddbtypes.AttributeValueMemberM{Value: map[string]ddbtypes.AttributeValue{}},
			}}))
			Expect(primary.GetRoleCustomData(groupEntity, "prim")).To(Equal(keys(val, "k")))
		})

		It("stores an empty list next to a non-empty one as an empty list, not NULL", func() {
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": {"k": {Val: float64(1), Perms: custom_data_db.Perms{ReadRoles: []string{"sec"}}}}})
			perms := storedKey()["p"].(*ddbtypes.AttributeValueMemberM).Value
			Expect(perms["r"]).To(Equal(&ddbtypes.AttributeValueMemberL{Value: []ddbtypes.AttributeValue{&ddbtypes.AttributeValueMemberS{Value: "sec"}}}))
			Expect(perms["rw"]).To(Equal(&ddbtypes.AttributeValueMemberL{Value: []ddbtypes.AttributeValue{}}))
		})

		It("reads NULL lists back as empty lists", func() {
			rawPut(rawEntry(&ddbtypes.AttributeValueMemberN{Value: "1"}, &ddbtypes.AttributeValueMemberNULL{Value: true}))
			customData, err := primary.GetRoleCustomData(groupEntity, "prim")
			Expect(err).NotTo(HaveOccurred())
			Expect(customData["k"]).To(Equal(valueWithPerms(float64(1))))
		})

		It("refuses an item whose v JSON has no type for instead of reading part of the map", func() {
			rawPut(rawEntry(&ddbtypes.AttributeValueMemberB{Value: []byte("x")}, &ddbtypes.AttributeValueMemberL{}))
			_, err := primary.GetRoleCustomData(groupEntity, "prim")
			Expect(err).To(HaveOccurred())
			_, err = primary.GetRoleCustomDataConsistent(groupEntity, "prim")
			Expect(err).To(HaveOccurred())
			_, err = primary.ListCustomData(custom_data_db.EntityTypeGroup, groupID, nil, "prim")
			Expect(err).To(HaveOccurred())
		})

		It("refuses to write a v JSON has no type for, writing no role item", func() {
			err := primary.UpdateEntityCustomDataByRole(groupEntity, "prim", nil, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k"), "sec": keys([]byte("x"), "k")})
			Expect(err).To(HaveOccurred())
			Expect(byRole(primary, groupEntity)).To(BeEmpty())
		})
	})

	Describe("UpdateEntityCustomDataByRole", func() {
		read := custom_data_db.CustomDataByRole{"prim": keys(float64(1), "keep", "old"), "sec": keys(float64(1), "keep"), "node": keys(float64(1), "old")}
		changed := custom_data_db.CustomDataByRole{"prim": {"keep": valueWithPerms(float64(1)), "new": valueWithPerms(float64(2))}, "sec": keys(float64(1), "keep"), "ad": keys(float64(2), "new")}

		BeforeEach(func() {
			seed(primary, groupEntity, read)
		})

		It("updates the primary's item, then replaces each copy that changed, keeping an emptied copy as {}", func() {
			mockDB.ProfileReset()
			Expect(primary.UpdateEntityCustomDataByRole(groupEntity, "prim", read, changed)).To(Succeed())
			Expect(byRole(primary, groupEntity)).To(Equal(custom_data_db.CustomDataByRole{"prim": changed["prim"], "sec": keys(float64(1), "keep"), "ad": keys(float64(2), "new"), "node": {}}))
			Expect(writes()).To(Equal(3), "prim updated, ad created, node emptied; sec unchanged")
		})

		It("keeps the primary's item as {} when every key is removed", func() {
			Expect(primary.UpdateEntityCustomDataByRole(groupEntity, "prim", read, nil)).To(Succeed())
			Expect(byRole(primary, groupEntity)).To(Equal(custom_data_db.CustomDataByRole{"prim": {}, "sec": {}, "node": {}}))
		})

		DescribeTable("answers ErrWriteConflict and writes nothing when the primary's map changed since the read",
			func(stalePrimary custom_data_db.EntityCustomData) {
				stale := custom_data_db.CustomDataByRole{"prim": stalePrimary, "sec": keys(float64(1), "keep"), "node": keys(float64(1), "old")}
				err := primary.UpdateEntityCustomDataByRole(groupEntity, "prim", stale, custom_data_db.CustomDataByRole{"prim": keys(float64(9), "keep"), "sec": keys(float64(9), "keep")})
				Expect(errors.Is(err, custom_data_db.ErrWriteConflict)).To(BeTrue())
				Expect(byRole(primary, groupEntity)).To(Equal(read))
			},
			Entry("a key was added", keys(float64(1), "keep")),
			Entry("a value changed", keys(float64(2), "keep", "old")),
		)

		It("refuses a first write when another one created the primary's item", func() {
			err := primary.UpdateEntityCustomDataByRole(groupEntity, "prim", nil, custom_data_db.CustomDataByRole{"prim": keys(float64(9), "keep")})
			Expect(errors.Is(err, custom_data_db.ErrWriteConflict)).To(BeTrue())
			Expect(byRole(primary, groupEntity)).To(Equal(read))
		})

		It("leaves a copy alone that a later write already replaced", func() {
			newer := map[string]ddbtypes.AttributeValue{
				"entity_id":     &ddbtypes.AttributeValueMemberS{Value: "group#" + groupID},
				"sub_entity_id": &ddbtypes.AttributeValueMemberS{Value: "sec#NONE"},
				"custom_data":   &ddbtypes.AttributeValueMemberM{Value: map[string]ddbtypes.AttributeValue{}},
				"rev":           &ddbtypes.AttributeValueMemberN{Value: "5"},
			}
			_, err := mockDB.PutItem(context.Background(), &dynamodb.PutItemInput{TableName: aws.String(custom_data_db.CustomDataTable), Item: newer})
			Expect(err).NotTo(HaveOccurred())
			Expect(primary.UpdateEntityCustomDataByRole(groupEntity, "prim", read, custom_data_db.CustomDataByRole{"prim": keys(float64(2), "keep"), "sec": keys(float64(2), "keep")})).To(Succeed())
			Expect(byRole(primary, groupEntity)["prim"]).To(Equal(keys(float64(2), "keep")))
			Expect(byRole(primary, groupEntity)["sec"]).To(BeEmpty(), "rev 5 is newer than this write's rev 2")
		})

		It("answers ErrCopyNotWritten when a copy write fails after the implied role's, and repairs the copies when sent again", func() {
			awscommon.SetDynamoDBClient(&mock.FailingPutItem{DynamoDBMock: mockDB, TableName: custom_data_db.CustomDataTable})
			DeferCleanup(awscommon.SetDynamoDBClient, mockDB)
			Expect(memberDB(utils.GroupPrimaryAccess).UpdateEntityCustomDataByRole(groupEntity, "prim", read, changed)).To(MatchError(custom_data_db.ErrCopyNotWritten))
			awscommon.SetDynamoDBClient(mockDB)
			afterFailure := byRole(primary, groupEntity)
			Expect(afterFailure["prim"]).To(Equal(changed["prim"]))
			Expect(afterFailure).NotTo(HaveKey("ad"))
			Expect(afterFailure["node"]).To(Equal(keys(float64(1), "old")), "stale")

			Expect(primary.UpdateEntityCustomDataByRole(groupEntity, "prim", changed, changed)).To(Succeed())
			Expect(byRole(primary, groupEntity)["ad"]).To(Equal(changed["ad"]))
		})

		It("writes the implied role's item and every copy for an unchanged map", func() {
			mockDB.ProfileReset()
			Expect(primary.UpdateEntityCustomDataByRole(groupEntity, "prim", read, read)).To(Succeed())
			Expect(writes()).To(Equal(3))
			Expect(byRole(primary, groupEntity)).To(Equal(read))
		})
	})

	Describe("ClearEntityCustomDataByRole", func() {
		It("lets the primary clear, and refuses a member without group:managecustomdata, on the group and on a subgroup", func() {
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "a")})
			seed(primary, subgroupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "a")})
			Expect(memberDB(utils.GroupSecondaryAccess).ClearEntityCustomDataByRole(groupEntity, "prim", byRole(primary, groupEntity), nil)).To(HaveOccurred())
			Expect(memberDB(utils.GroupSecondaryAccess).ClearEntityCustomDataByRole(subgroupEntity, "prim", byRole(primary, subgroupEntity), nil)).To(HaveOccurred())
			Expect(memberDB(utils.GroupSubEntityAccess, subGroupID).ClearEntityCustomDataByRole(subgroupEntity, "prim", byRole(primary, subgroupEntity), nil)).To(HaveOccurred())
			Expect(byRole(primary, subgroupEntity)["prim"]).To(HaveKey("a"))
			Expect(primary.ClearEntityCustomDataByRole(groupEntity, "prim", byRole(primary, groupEntity), nil)).To(Succeed())
			Expect(byRole(primary, groupEntity)).To(Equal(custom_data_db.CustomDataByRole{"prim": {}}))
		})

		It("clears a map of more keys than one update expression can name, keeping the product's", func() {
			names := []string{"_ver"}
			for i := range 1000 {
				names = append(names, fmt.Sprintf("key-%d", i))
			}
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), names...), "sec": keys(float64(1), names[1:]...)})
			Expect(primary.ClearEntityCustomDataByRole(groupEntity, "prim", byRole(primary, groupEntity), custom_data_db.CustomDataByRole{"prim": keys(float64(1), "_ver")})).To(Succeed())
			Expect(byRole(primary, groupEntity)).To(Equal(custom_data_db.CustomDataByRole{"prim": keys(float64(1), "_ver"), "sec": {}}))
		})
	})

	Describe("ListCustomData", func() {
		subgroups := []string{"s00", "s01", "s02"}
		BeforeEach(func() {
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": keys("g", "k"), "sec": keys("g", "k")})
			for _, subGroupID := range subgroups {
				seed(primary, custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: subGroupID}, custom_data_db.CustomDataByRole{"prim": keys(subGroupID, "k"), "sub": keys(subGroupID, "k")})
			}
		})

		It("reads one role's item of the group and of each subgroup, leaving out an entity with none", func() {
			mockDB.ProfileReset()
			bySubGroup, err := primary.ListCustomData(custom_data_db.EntityTypeGroup, groupID, append(subgroups, "s09"), "sec")
			Expect(err).NotTo(HaveOccurred())
			Expect(bySubGroup).To(Equal(map[string]custom_data_db.EntityCustomData{"": keys("g", "k")}))
			bySubGroup, err = primary.ListCustomData(custom_data_db.EntityTypeGroup, groupID, subgroups, "prim")
			Expect(err).NotTo(HaveOccurred())
			Expect(bySubGroup).To(HaveLen(4))
			Expect(bySubGroup["s01"]).To(Equal(keys("s01", "k")))
		})

		It("gives a subentity member only its scoped subgroups", func() {
			bySubGroup, err := memberDB(utils.GroupSubEntityAccess, "s01").ListCustomData(custom_data_db.EntityTypeGroup, groupID, subgroups, "sub")
			Expect(err).NotTo(HaveOccurred())
			Expect(bySubGroup).To(Equal(map[string]custom_data_db.EntityCustomData{"s01": keys("s01", "k")}))
		})

		It("reads the whole group in one Query, and every page of it", func() {
			mockDB.MaxPageItems = 2
			mockDB.ProfileReset()
			bySubGroup, err := primary.ListCustomData(custom_data_db.EntityTypeGroup, groupID, subgroups, "prim")
			Expect(err).NotTo(HaveOccurred())
			Expect(bySubGroup).To(HaveLen(4))
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].Operations[0].Name).To(Equal("Query"))
		})

		It("leaves out a subgroup the caller did not list, though the Query reads its item", func() {
			bySubGroup, err := primary.ListCustomData(custom_data_db.EntityTypeGroup, groupID, []string{"s00"}, "sub")
			Expect(err).NotTo(HaveOccurred())
			Expect(bySubGroup).To(Equal(map[string]custom_data_db.EntityCustomData{"s00": keys("s00", "k")}))
		})

		It("reads nothing when the caller may read none of the entities", func() {
			mockDB.ProfileReset()
			bySubGroup, err := memberDB(utils.GroupSubEntityAccess, "elsewhere").ListCustomData(custom_data_db.EntityTypeGroup, groupID, subgroups, "sub")
			Expect(err).NotTo(HaveOccurred())
			Expect(bySubGroup).To(BeEmpty())
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].ReadCount).To(BeZero())
		})
	})

	Describe("CreateOrReplaceEntityCustomData", func() {
		created := custom_data_db.CustomDataByRole{"prim": keys(float64(1), "new"), "sec": {}, "sub": keys(float64(1), "new"), "node": {}, "ad": {}}
		leftover := custom_data_db.CustomDataByRole{"prim": keys(float64(9), "old"), "sec": keys(float64(9), "old"), "sub": keys(float64(9), "old")}

		It("replaces every role item a deleted subgroup left, and a later write reaches each copy", func() {
			seed(primary, subgroupEntity, leftover)
			// A second write raises the leftovers' rev above a new item's.
			Expect(primary.UpdateEntityCustomDataByRole(subgroupEntity, "prim", leftover, custom_data_db.CustomDataByRole{"prim": keys(float64(10), "old"), "sec": keys(float64(10), "old"), "sub": keys(float64(10), "old")})).To(Succeed())
			Expect(primary.CreateOrReplaceEntityCustomData(subgroupEntity, created)).To(Succeed())
			Expect(byRole(primary, subgroupEntity)).To(Equal(created))

			next := custom_data_db.CustomDataByRole{"prim": keys(float64(2), "new"), "sec": keys(float64(2), "new"), "sub": keys(float64(2), "new"), "node": {}, "ad": {}}
			Expect(primary.UpdateEntityCustomDataByRole(subgroupEntity, "prim", created, next)).To(Succeed())
			Expect(byRole(primary, subgroupEntity)).To(Equal(next))
		})

		It("re-submits unprocessed items until every role item is written", func() {
			DeferCleanup(func() { mockDB.NextBatchWriteUnprocessedCount = 0 })
			mockDB.NextBatchWriteUnprocessedCount = awscommon.SDK_MAX_ATTEMPTS - 1
			Expect(primary.CreateOrReplaceEntityCustomData(subgroupEntity, created)).To(Succeed())
			Expect(byRole(primary, subgroupEntity)).To(Equal(created))
		})
	})

	Describe("deletes", func() {
		sibling := custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: "sib"}
		BeforeEach(func() {
			seed(primary, groupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k"), "sec": keys(float64(1), "k")})
			seed(primary, subgroupEntity, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k"), "sub": keys(float64(1), "k")})
			seed(primary, sibling, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k")})
		})

		It("deletes every role item of a subgroup and leaves its sibling and the group", func() {
			Expect(primary.DeleteEntityCustomData(subgroupEntity, subgroupRoles)).To(Succeed())
			Expect(byRole(primary, subgroupEntity)).To(BeEmpty())
			Expect(byRole(primary, sibling)).To(HaveKey("prim"))
			Expect(byRole(primary, groupEntity)).To(HaveLen(2))
		})

		It("deletes the node and ad copies too, with no Query", func() {
			full := custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: "full"}
			seed(primary, full, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k"), "sec": keys(float64(1), "k"), "sub": keys(float64(1), "k"), "node": keys(float64(1), "k"), "ad": keys(float64(1), "k")})
			mockDB.ProfileReset()
			Expect(primary.DeleteEntityCustomData(full, subgroupRoles)).To(Succeed())
			Expect(byRole(primary, full)).To(BeEmpty())
			for _, operation := range mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].Operations {
				Expect(operation.Name).NotTo(Equal("Query"))
			}
		})

		It("re-submits unprocessed deletes until no role item is left", func() {
			full := custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: "full"}
			seed(primary, full, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k"), "sec": keys(float64(1), "k"), "sub": keys(float64(1), "k"), "node": keys(float64(1), "k"), "ad": keys(float64(1), "k")})
			DeferCleanup(func() { mockDB.NextBatchWriteUnprocessedCount = 0 })
			mockDB.NextBatchWriteUnprocessedCount = awscommon.SDK_MAX_ATTEMPTS - 1
			Expect(primary.DeleteEntityCustomData(full, subgroupRoles)).To(Succeed())
			Expect(byRole(primary, full)).To(BeEmpty())
		})

		It("accepts a subgroup delete when the items are already gone", func() {
			Expect(primary.DeleteEntityCustomData(custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: "never"}, subgroupRoles)).To(Succeed())
		})

		It("deletes only the group's own role items", func() {
			Expect(primary.DeleteEntityCustomData(groupEntity, groupRoles)).To(Succeed())
			Expect(byRole(primary, groupEntity)).To(BeEmpty())
			Expect(byRole(primary, subgroupEntity)).To(HaveLen(2))
			Expect(primary.DeleteEntityCustomData(groupEntity, groupRoles)).To(Succeed())
		})

		It("leaves another group's partition alone", func() {
			otherCtx := rmngctx.NewRmngContext(user.NewUser("other-primary"))
			Expect(otherCtx.SetAllowMultiple(utils.GetGroupPermissions(utils.GroupPrimaryAccess), "other")).To(Succeed())
			other := custom_data_db.NewCustomDataDB(otherCtx)
			seed(other, custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: "other"}, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k")})
			Expect(primary.DeleteEntityCustomData(groupEntity, groupRoles)).To(Succeed())
			Expect(byRole(other, custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: "other"})).To(HaveKey("prim"))
		})

		It("refuses a group delete from a secondary, and a subgroup delete from a subentity member", func() {
			Expect(memberDB(utils.GroupSecondaryAccess).DeleteEntityCustomData(groupEntity, groupRoles)).To(HaveOccurred())
			Expect(memberDB(utils.GroupSubEntityAccess, subGroupID).DeleteEntityCustomData(subgroupEntity, subgroupRoles)).To(HaveOccurred())
			Expect(byRole(primary, groupEntity)).To(HaveLen(2))
			Expect(byRole(primary, subgroupEntity)).To(HaveLen(2))
		})
	})

	Describe("access", func() {
		DescribeTable("refuses before touching the table",
			func(db func() *custom_data_db.CustomDataDB, entity custom_data_db.CustomDataEntityKey) {
				mockDB.ProfileReset()
				_, err := db().GetRoleCustomData(entity, "sec")
				Expect(err).To(HaveOccurred())
				_, err = db().GetRoleCustomDataConsistent(entity, "prim")
				Expect(err).To(HaveOccurred())
				Expect(db().UpdateEntityCustomDataByRole(entity, "prim", nil, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k")})).To(HaveOccurred())
				access := mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable]
				Expect(access.ReadCount + access.WriteCount).To(BeZero())
			},
			Entry("a subentity member on the main group", func() *custom_data_db.CustomDataDB { return memberDB(utils.GroupSubEntityAccess, subGroupID) }, groupEntity),
			Entry("a subentity member on a subgroup outside its scope", func() *custom_data_db.CustomDataDB { return memberDB(utils.GroupSubEntityAccess, "sib") }, subgroupEntity),
			Entry("an entity with no type", func() *custom_data_db.CustomDataDB { return primary }, custom_data_db.CustomDataEntityKey{EntityID: groupID}),
			Entry("a non-member", func() *custom_data_db.CustomDataDB {
				return custom_data_db.NewCustomDataDB(rmngctx.NewRmngContext(user.NewUser("stranger")))
			}, groupEntity),
			Entry("another user on a user's data", func() *custom_data_db.CustomDataDB {
				return custom_data_db.NewCustomDataDB(rmngctx.NewRmngContext(user.NewUser("u2")))
			}, userEntity),
		)

		It("lets a subentity member reach a subgroup in its scope", func() {
			Expect(memberDB(utils.GroupSubEntityAccess, subGroupID).UpdateEntityCustomDataByRole(subgroupEntity, "prim", nil, custom_data_db.CustomDataByRole{"prim": keys(float64(1), "k"), "sub": keys(float64(1), "k")})).To(Succeed())
			Expect(byRole(primary, subgroupEntity)).To(HaveLen(2))
		})
	})
})
