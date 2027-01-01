// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package customdata_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cd "github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/custom_data_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/group_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func TestCustomData(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "CustomData Suite")
}

const (
	groupID    = "g1"
	subGroupID = "k3x"
	userID     = "u1"
)

var (
	groupEntity    = cd.NewEntity(groupKey, cd.RolePrimary, []string{cd.RoleSecondary, cd.RoleNode, cd.RoleAdmin})
	subgroupEntity = newSubgroupEntity(subGroupID)
	userEntity     = cd.NewEntity(userKey, cd.RoleUser, []string{cd.RoleAdmin})
)

func newSubgroupEntity(id string) cd.Entity {
	key := custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: id}
	return cd.NewEntity(key, cd.RolePrimary, []string{cd.RoleSecondary, cd.RoleSubgroup, cd.RoleNode, cd.RoleAdmin})
}

func deleteAsPrimary(entity cd.Entity) error {
	ctx, _ := member(utils.GroupPrimaryAccess)
	return cd.DeleteCustomData(ctx, entity)
}

func customDataPatch(body string) cd.CustomDataPatch {
	var decoded cd.CustomDataPatch
	Expect(json.Unmarshal([]byte(body), &decoded)).To(Succeed())
	return decoded
}

// roles is the Caller role the group service gives each access type.
var roles = map[utils.GroupAccessType]string{utils.GroupPrimaryAccess: cd.RolePrimary, utils.GroupSecondaryAccess: cd.RoleSecondary, utils.GroupSubEntityAccess: cd.RoleSubgroup}

// member is a group member's context and Caller, with the grants a membership read gives; a subentity member is scoped to subGroupID.
func member(access utils.GroupAccessType) (*rmngctx.RmngContext, cd.Caller) {
	ctx := rmngctx.NewRmngContext(user.NewUser("user-" + string(access)))
	Expect(ctx.SetAllowMultiple(utils.GetGroupPermissions(access), groupID)).To(Succeed())
	if access == utils.GroupSubEntityAccess {
		Expect(ctx.SetScopedConditions(utils.GroupListSubEntities, groupID, []string{subGroupID})).To(Succeed())
	}
	return ctx, cd.Caller{Role: roles[access], ManagesCustomData: ctx.IsAuthorized(utils.GroupManageCustomData, groupID) == nil}
}

// userCaller is a user on their own data.
var userCaller = cd.Caller{Role: cd.RoleUser, ManagesCustomData: true}

func userCtx(id string) *rmngctx.RmngContext {
	return rmngctx.NewRmngContext(user.NewUser(id))
}

// seed writes an entity's first map as the primary would, through the create path.
func seed(entity cd.Entity, body string) {
	ctx, caller := member(utils.GroupPrimaryAccess)
	Expect(cd.ValidateInitialCustomData(entity, caller, customDataPatch(body))).To(Succeed())
	Expect(cd.CreateInitialCustomData(ctx, entity, caller, customDataPatch(body))).To(Succeed())
}

func dbCtx(key custom_data_db.CustomDataEntityKey) *rmngctx.RmngContext {
	if key.EntityType == custom_data_db.EntityTypeUser {
		return userCtx(key.EntityID)
	}
	ctx, _ := member(utils.GroupPrimaryAccess)
	return ctx
}

func impliedRole(key custom_data_db.CustomDataEntityKey) string {
	if key.EntityType == custom_data_db.EntityTypeUser {
		return cd.RoleUser
	}
	return cd.RolePrimary
}

// storedItem reads the implied role's item, which holds the whole map, bypassing the perms checks; empty when it has none.
func storedItem(key custom_data_db.CustomDataEntityKey) map[string]custom_data_db.ValueWithPerms {
	return test_utils.CustomDataItemsByRole(custom_data_db.NewCustomDataDB(dbCtx(key)), key)[impliedRole(key)]
}

// store replaces an entity's map as stored, bypassing the request checks: the whole map goes to the implied role's item, and each key to the item of every role it names, a product key also to ad's.
func store(key custom_data_db.CustomDataEntityKey, data map[string]custom_data_db.ValueWithPerms) {
	byRole := custom_data_db.CustomDataByRole{impliedRole(key): {}}
	for name, value := range data {
		roles := slices.Concat([]string{impliedRole(key)}, value.Perms.ReadRoles, value.Perms.ReadWriteRoles)
		if strings.HasPrefix(name, "_") {
			roles = append(roles, cd.RoleAdmin)
		}
		for _, role := range roles {
			if byRole[role] == nil {
				byRole[role] = custom_data_db.EntityCustomData{}
			}
			byRole[role][name] = value
		}
	}
	db := custom_data_db.NewCustomDataDB(dbCtx(key))
	Expect(db.UpdateEntityCustomDataByRole(key, impliedRole(key), test_utils.CustomDataItemsByRole(db, key), byRole)).To(Succeed())
}

var (
	groupKey    = custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID}
	subgroupKey = custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: subGroupID}
	userKey     = custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeUser, EntityID: userID}
)

// manyKeys is a patch body setting count keys: 2 -> {"k0": {"v": 0}, "k1": {"v": 1}}.
func manyKeys(count int) string {
	keys := make([]string, count)
	for index := range keys {
		keys[index] = fmt.Sprintf(`"k%d": {"v": %d}`, index, index)
	}
	return "{" + strings.Join(keys, ", ") + "}"
}

// nested is a JSON array nested depth levels: 2 -> [[]].
func nested(depth int) string {
	return strings.Repeat("[", depth) + strings.Repeat("]", depth)
}

func patchAs(access utils.GroupAccessType, entity cd.Entity, body string) (cd.EntityCustomData, error) {
	ctx, caller := member(access)
	return cd.UpdateCustomData(ctx, entity, caller, customDataPatch(body))
}

func patchUser(body string) (cd.EntityCustomData, error) {
	return cd.UpdateCustomData(userCtx(userID), userEntity, userCaller, customDataPatch(body))
}

// primaryPatch is the primary's PATCH on entity, for tables that take a write function.
func primaryPatch(entity cd.Entity) func(string) (cd.EntityCustomData, error) {
	return func(body string) (cd.EntityCustomData, error) { return patchAs(utils.GroupPrimaryAccess, entity, body) }
}

// racingRead runs race right after the next custom-data read, a write's read, like another member's write landing between read and write. consistent records whether each custom-data read was consistent.
type racingRead struct {
	*mock.DynamoDBMock
	race       func()
	consistent []bool
}

func (r *racingRead) GetItem(ctx context.Context, params *dynamodb.GetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	out, err := r.DynamoDBMock.GetItem(ctx, params, optFns...)
	if aws.ToString(params.TableName) == custom_data_db.CustomDataTable {
		r.consistent = append(r.consistent, aws.ToBool(params.ConsistentRead))
	}
	if aws.ToString(params.TableName) == custom_data_db.CustomDataTable && r.race != nil {
		race := r.race
		r.race = nil
		race()
	}
	return out, err
}

func expectStatus(err error, status int, messagePart string) {
	var rmErr *rmerror.RMError
	Expect(errors.As(err, &rmErr)).To(BeTrue(), "%v", err)
	gotStatus, message := rmErr.ClientError()
	Expect(gotStatus).To(Equal(status))
	Expect(message).To(ContainSubstring(messagePart))
}

var _ = Describe("customdata", func() {
	var mockDB *mock.DynamoDBMock

	BeforeEach(func() {
		test_utils.TestSetup()
		mockDB = awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		ctx, _ := member(utils.GroupPrimaryAccess)
		Expect(group_db.NewGroupDB(ctx).CreateSubGroup(groupID, "Kitchen", subGroupID)).To(Succeed())
	})

	Describe("decoding a request", func() {
		It("reads a null patch key as a delete and a null val as a value", func() {
			decoded := customDataPatch(`{"gone": null, "kept": {"v": null}}`)
			Expect(decoded["gone"]).To(BeNil())
			Expect(string(decoded["kept"].Val)).To(Equal("null"))
		})

		DescribeTable("refuses hostile input without a panic",
			func(body string) {
				var decoded cd.CustomDataPatch
				Expect(json.Unmarshal([]byte(body), &decoded)).NotTo(Succeed())
			},
			Entry("an unknown field in a patch key", `{"k": {"v": 1, "entity": "x"}}`),
			Entry("an unknown perms field", `{"k": {"v": 1, "p": {"x": []}}}`),
			Entry("a patch key that is not an object", `{"k": 5}`),
			Entry("roles that are not strings", `{"k": {"v": 1, "p": {"r": [1]}}}`),
			Entry("nesting past the decoder's depth limit", `{"k": {"v": `+strings.Repeat("[", 10001)+strings.Repeat("]", 10001)+`}}`),
		)
	})

	Describe("validation", func() {
		DescribeTable("refuses with 400 and writes nothing",
			func(entity cd.Entity, body, messagePart string) {
				_, err := patchAs(utils.GroupPrimaryAccess, entity, body)
				expectStatus(err, http.StatusBadRequest, messagePart)
			},
			Entry("a key over 64 characters", groupEntity, `{"`+strings.Repeat("k", 65)+`": {"v": 1}}`, "must match"),
			Entry("a key with a dot", groupEntity, `{"a.b": {"v": 1}}`, "must match"),
			Entry("a reserved key", groupEntity, `{"_theme": {"v": 1}}`, "reserved"),
			Entry("a reserved key delete", groupEntity, `{"_theme": null}`, "reserved"),
			Entry("a patch key without val", groupEntity, `{"k": {"p": {"r": []}}}`, "no v"),
			Entry("an unknown op", groupEntity, `{"k": {"v": 1, "op": "append"}}`, "op"),
			Entry("sub on the main group", groupEntity, `{"k": {"v": 1, "p": {"rw": ["sub"]}}}`, `"sub"`),
			Entry("an unknown role", subgroupEntity, `{"k": {"v": 1, "p": {"r": ["guest"]}}}`, `"guest"`),
			Entry("201 keys, one past the limit", groupEntity, manyKeys(201), "at most 200 keys"),
			Entry("a val nested 29 levels, one past the limit", groupEntity, `{"k": {"v": `+nested(29)+`}}`, "deeper than 28"),
			Entry("a number past DynamoDB's range", groupEntity, `{"k": {"v": {"a": [1e126]}}}`, "cannot be stored"),
			Entry("a number past a float64's range", groupEntity, `{"k": {"v": 1e400}}`, "cannot be stored"),
			Entry("an empty field name", groupEntity, `{"k": {"v": {"": 1}}}`, "cannot be stored"),
		)

		It("accepts 200 keys and a val nested 28 levels, at the limits", func() {
			seed(groupEntity, `{}`)
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, manyKeys(200))
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(groupKey)).To(HaveLen(200))
			_, err = patchAs(utils.GroupPrimaryAccess, groupEntity, `{"deep": {"v": `+nested(28)+`}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(groupKey)).To(HaveKey("deep"))
		})

		It("refuses sec on user data", func() {
			_, err := patchUser(`{"k": {"v": 1, "p": {"r": ["sec"]}}}`)
			expectStatus(err, http.StatusBadRequest, `"sec"`)
		})

		It("refuses node on user data", func() {
			_, err := patchUser(`{"k": {"v": 1, "p": {"r": ["node"]}}}`)
			expectStatus(err, http.StatusBadRequest, `"node"`)
		})

		DescribeTable("refuses a role the entity's lists cannot name, and writes nothing",
			func(write func(string) (cd.EntityCustomData, error), key custom_data_db.CustomDataEntityKey, body, role string) {
				mockDB.ProfileReset()
				_, err := write(body)
				expectStatus(err, http.StatusBadRequest, `"`+role+`"`)
				Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].WriteCount).To(BeZero())
				Expect(storedItem(key)).To(BeEmpty())
			},
			Entry("sub on user data", patchUser, userKey, `{"k": {"v": 1, "p": {"rw": ["sub"]}}}`, "sub"),
			Entry("prim on user data", patchUser, userKey, `{"k": {"v": 1, "p": {"r": ["prim"]}}}`, "prim"),
			Entry("usr on the group", primaryPatch(groupEntity), groupKey, `{"k": {"v": 1, "p": {"r": ["usr"]}}}`, "usr"),
			Entry("usr on a subgroup", primaryPatch(subgroupEntity), subgroupKey, `{"k": {"v": 1, "p": {"rw": ["usr"]}}}`, "usr"),
			Entry("node in rw on the group with an unknown role beside it", primaryPatch(groupEntity), groupKey, `{"k": {"v": 1, "p": {"rw": ["node", "owner"]}}}`, "owner"),
		)

		It("drops prim when the primary names it on the group", func() {
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"k": {"v": 1, "p": {"r": ["prim", "sec"], "rw": ["prim"]}}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(groupKey)["k"].Perms).To(Equal(custom_data_db.Perms{ReadRoles: []string{"sec"}, ReadWriteRoles: []string{}}))
		})

		DescribeTable("stores node and ad when a writer names them, in a fixed order",
			func(entity cd.Entity, key custom_data_db.CustomDataEntityKey, body string, expected custom_data_db.Perms) {
				var err error
				if key.EntityType == custom_data_db.EntityTypeUser {
					_, err = patchUser(body)
				} else {
					_, err = patchAs(utils.GroupPrimaryAccess, entity, body)
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(storedItem(key)["k"].Perms).To(Equal(expected))
			},
			Entry("on the group", groupEntity, groupKey, `{"k": {"v": 1, "p": {"r": ["ad", "node", "sec"], "rw": ["ad"]}}}`, custom_data_db.Perms{ReadRoles: []string{"sec", "node", "ad"}, ReadWriteRoles: []string{"ad"}}),
			Entry("on a subgroup", subgroupEntity, subgroupKey, `{"k": {"v": 1, "p": {"r": ["node", "sub"], "rw": ["node"]}}}`, custom_data_db.Perms{ReadRoles: []string{"sub", "node"}, ReadWriteRoles: []string{"node"}}),
			Entry("ad on user data", userEntity, userKey, `{"k": {"v": 1, "p": {"r": ["ad"], "rw": ["ad"]}}}`, custom_data_db.Perms{ReadRoles: []string{"ad"}, ReadWriteRoles: []string{"ad"}}),
		)

		It("accepts a key of exactly 64 characters", func() {
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"`+strings.Repeat("k", 64)+`": {"v": 1}}`)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("defaults on a key's first write", func() {
		DescribeTable("fill the omitted lists",
			func(access utils.GroupAccessType, entity cd.Entity, key custom_data_db.CustomDataEntityKey, want custom_data_db.Perms) {
				_, err := patchAs(access, entity, `{"k": {"v": 1}}`)
				Expect(err).NotTo(HaveOccurred())
				Expect(storedItem(key)["k"].Perms).To(Equal(want))
			},
			Entry("group, written by prim", utils.GroupPrimaryAccess, groupEntity, groupKey, custom_data_db.Perms{ReadRoles: []string{"sec"}, ReadWriteRoles: []string{}}),
			Entry("group, written by sec", utils.GroupSecondaryAccess, groupEntity, groupKey, custom_data_db.Perms{ReadRoles: []string{"sec"}, ReadWriteRoles: []string{"sec"}}),
			Entry("subgroup, written by prim", utils.GroupPrimaryAccess, subgroupEntity, subgroupKey, custom_data_db.Perms{ReadRoles: []string{"sec", "sub"}, ReadWriteRoles: []string{}}),
			Entry("subgroup, written by sec", utils.GroupSecondaryAccess, subgroupEntity, subgroupKey, custom_data_db.Perms{ReadRoles: []string{"sec", "sub"}, ReadWriteRoles: []string{"sec"}}),
			Entry("subgroup, written by sub", utils.GroupSubEntityAccess, subgroupEntity, subgroupKey, custom_data_db.Perms{ReadRoles: []string{"sec", "sub"}, ReadWriteRoles: []string{"sub"}}),
		)

		It("fills a user's lists with nothing, since only the user reads and writes", func() {
			_, err := patchUser(`{"k": {"v": 1}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(userKey)["k"].Perms).To(Equal(custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}))
		})

		It("stores sent lists without the entity role, deduplicated and in the entity's order", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, subgroupEntity, `{"k": {"v": 1, "p": {"r": ["sub", "prim", "sec", "sub"], "rw": ["prim"]}}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(subgroupKey)["k"].Perms).To(Equal(custom_data_db.Perms{ReadRoles: []string{"sec", "sub"}, ReadWriteRoles: []string{}}))
		})

		It("drops usr when a user names it", func() {
			_, err := patchUser(`{"k": {"v": 1, "p": {"r": ["usr"], "rw": ["usr"]}}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(userKey)["k"].Perms).To(Equal(custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}))
		})

		It("stores a new key's val as sent, nulls included", func() {
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"k": {"v": {"a": null}}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(storedItem(groupKey)["k"].Val)).To(MatchJSON(`{"a": null}`))
		})
	})

	Describe("updating an existing key", func() {
		BeforeEach(func() {
			seed(groupEntity, `{"k": {"v": {"a": 1, "b": {"c": 2, "d": 3}, "l": [1, 2]}, "p": {"r": ["sec"], "rw": ["sec"]}}, "other": {"v": 1}}`)
		})

		It("merges val per RFC 7396 and keeps the stored perms", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"k": {"v": {"a": null, "b": {"c": 9}, "l": [3], "e": {"f": null}}}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(storedItem(groupKey)["k"].Val)).To(MatchJSON(`{"b": {"c": 9, "d": 3}, "l": [3], "e": {}}`))
			Expect(storedItem(groupKey)["k"].Perms).To(Equal(custom_data_db.Perms{ReadRoles: []string{"sec"}, ReadWriteRoles: []string{"sec"}}))
		})

		It("takes val whole with op replace", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"k": {"v": {"x": null}, "op": "replace"}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(storedItem(groupKey)["k"].Val)).To(MatchJSON(`{"x": null}`))
		})

		It("replaces an object with a scalar", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"k": {"v": 5}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(storedItem(groupKey)["k"].Val)).To(MatchJSON(`5`))
		})

		It("costs one read and a write to each role item holding the key, here the primary's and the secondary's", func() {
			ctx, caller := member(utils.GroupSecondaryAccess)
			mockDB.ProfileReset()
			_, err := cd.UpdateCustomData(ctx, groupEntity, caller, customDataPatch(`{"k": {"v": 2}}`))
			Expect(err).NotTo(HaveOccurred())
			access := mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable]
			Expect([]int{access.ReadCount, access.WriteCount}).To(Equal([]int{1, 2}))
		})
	})

	Describe("deleting a key", func() {
		It("removes a stored key and ignores a missing one", func() {
			seed(groupEntity, `{"k": {"v": 1}}`)
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"k": null, "missing": null}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(groupKey)).To(BeEmpty())
		})
	})

	Describe("who may write", func() {
		BeforeEach(func() {
			seed(groupEntity, `{
				"owner_only": {"v": 1, "p": {"r": ["sec"], "rw": []}},
				"shared":     {"v": 1, "p": {"r": ["sec"], "rw": ["sec"]}}
			}`)
		})

		It("lets any member create a key with any valid perms", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"new": {"v": 1, "p": {"r": [], "rw": []}}}`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("refuses the whole request with a 403 naming each key w shuts the caller out of", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"owner_only": {"v": 2}, "shared": {"v": 2}, "new": {"v": 1}}`)
			expectStatus(err, http.StatusForbidden, "owner_only")
			Expect(errors.Is(err, cd.ErrWriteDenied)).To(BeTrue())
			Expect(storedItem(groupKey)).NotTo(HaveKey("new"))
		})

		It("does not count resending the stored lists, in any order, as a perms change", func() {
			seed(subgroupEntity, `{"k": {"v": 1, "p": {"r": ["sec", "sub"], "rw": ["sec"]}}}`)
			_, err := patchAs(utils.GroupSecondaryAccess, subgroupEntity, `{"k": {"v": 2, "p": {"r": ["sub", "prim", "sec"], "rw": ["sec"]}}}`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("never refuses the user on their own data", func() {
			_, err := patchUser(`{"k": {"v": 1, "p": {"r": [], "rw": []}}}`)
			Expect(err).NotTo(HaveOccurred())
			_, err = patchUser(`{"k": {"v": 2, "p": {"rw": []}}}`)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("every role on every key state", func() {
		// Seeded by the primary. Group roles a rule may name: sec; subgroup: sec and sub. rw_only: a role in rw alone also reads.
		const (
			groupKeys = `{
				"open":       {"v": {"n": 1}, "p": {"r": ["sec"], "rw": ["sec"]}},
				"owner_only": {"v": {"n": 1}, "p": {"r": ["sec"], "rw": []}},
				"rw_only":    {"v": {"n": 1}, "p": {"r": [], "rw": ["sec"]}},
				"hidden_all": {"v": {"n": 1}, "p": {"r": [], "rw": []}}
			}`
			subgroupKeys = `{
				"open":       {"v": {"n": 1}, "p": {"r": ["sec", "sub"], "rw": ["sec", "sub"]}},
				"sec_writes": {"v": {"n": 1}, "p": {"r": ["sec", "sub"], "rw": ["sec"]}},
				"owner_only": {"v": {"n": 1}, "p": {"r": ["sec", "sub"], "rw": []}},
				"rw_only":    {"v": {"n": 1}, "p": {"r": ["sec"], "rw": ["sec", "sub"]}},
				"hidden_all": {"v": {"n": 1}, "p": {"r": [], "rw": []}}
			}`
		)

		BeforeEach(func() {
			seed(groupEntity, groupKeys)
			seed(subgroupEntity, subgroupKeys)
		})

		type caseRow struct {
			access      utils.GroupAccessType
			entityName  string
			entity      cd.Entity
			key         string
			read        bool
			write       bool
			entityScope bool // false: the caller cannot reach this entity at all
		}
		prim, sec, sub := utils.GroupPrimaryAccess, utils.GroupSecondaryAccess, utils.GroupSubEntityAccess
		rows := []caseRow{
			{prim, "group", groupEntity, "open", true, true, true},
			{prim, "group", groupEntity, "owner_only", true, true, true},
			{prim, "group", groupEntity, "rw_only", true, true, true},
			{prim, "group", groupEntity, "hidden_all", true, true, true},
			{sec, "group", groupEntity, "open", true, true, true},
			{sec, "group", groupEntity, "owner_only", true, false, true},
			{sec, "group", groupEntity, "rw_only", true, true, true},
			{sec, "group", groupEntity, "hidden_all", false, false, true},
			{sub, "group", groupEntity, "open", false, false, false},
			{prim, "subgroup", subgroupEntity, "open", true, true, true},
			{prim, "subgroup", subgroupEntity, "sec_writes", true, true, true},
			{prim, "subgroup", subgroupEntity, "owner_only", true, true, true},
			{prim, "subgroup", subgroupEntity, "rw_only", true, true, true},
			{prim, "subgroup", subgroupEntity, "hidden_all", true, true, true},
			{sec, "subgroup", subgroupEntity, "open", true, true, true},
			{sec, "subgroup", subgroupEntity, "sec_writes", true, true, true},
			{sec, "subgroup", subgroupEntity, "owner_only", true, false, true},
			{sec, "subgroup", subgroupEntity, "rw_only", true, true, true},
			{sec, "subgroup", subgroupEntity, "hidden_all", false, false, true},
			{sub, "subgroup", subgroupEntity, "open", true, true, true},
			{sub, "subgroup", subgroupEntity, "sec_writes", true, false, true},
			{sub, "subgroup", subgroupEntity, "owner_only", true, false, true},
			{sub, "subgroup", subgroupEntity, "rw_only", true, true, true},
			{sub, "subgroup", subgroupEntity, "hidden_all", false, false, true},
		}
		storedKeys := map[string]custom_data_db.CustomDataEntityKey{"group": groupKey, "subgroup": subgroupKey}
		// togglesRead is a perms change that differs from what the key stores: sec taken out of r, or added.
		togglesRead := func(row caseRow) string {
			if slices.Contains(storedItem(storedKeys[row.entityName])[row.key].Perms.ReadRoles, "sec") {
				return `{"v": {"n": 1}, "p": {"r": []}}`
			}
			return `{"v": {"n": 1}, "p": {"r": ["sec"]}}`
		}
		writes := []struct {
			name, patchKey string
			stored         func(map[string]custom_data_db.ValueWithPerms, string)
		}{
			{"merges val", `{"v": {"m": 2}}`, func(item map[string]custom_data_db.ValueWithPerms, key string) {
				Expect(json.Marshal(item[key].Val)).To(MatchJSON(`{"n": 1, "m": 2}`))
			}},
			{"replaces val", `{"v": [2], "op": "replace"}`, func(item map[string]custom_data_db.ValueWithPerms, key string) {
				Expect(json.Marshal(item[key].Val)).To(MatchJSON(`[2]`))
			}},
			{"sets val to null", `{"v": null}`, func(item map[string]custom_data_db.ValueWithPerms, key string) {
				Expect(json.Marshal(item[key].Val)).To(MatchJSON(`null`))
			}},
			{"deletes the key", `null`, func(item map[string]custom_data_db.ValueWithPerms, key string) {
				Expect(item).NotTo(HaveKey(key))
			}},
		}

		var readEntries, writeEntries, permsEntries []TableEntry
		for _, row := range rows {
			label := fmt.Sprintf("%s on the %s's %s key", row.access, row.entityName, row.key)
			readEntries = append(readEntries, Entry(label, row))
			for _, write := range writes {
				writeEntries = append(writeEntries, Entry(label+": "+write.name, row, write.patchKey, write.stored))
			}
			permsEntries = append(permsEntries, Entry(label, row))
		}

		DescribeTable("read",
			func(row caseRow) {
				ctx, caller := member(row.access)
				visible, err := cd.GetCustomData(ctx, row.entity, caller, nil)
				if !row.entityScope {
					Expect(err).To(HaveOccurred())
					return
				}
				Expect(err).NotTo(HaveOccurred())
				if row.read {
					Expect(visible).To(HaveKey(row.key))
				} else {
					Expect(visible).NotTo(HaveKey(row.key))
				}
			},
			readEntries,
		)

		DescribeTable("write",
			func(row caseRow, patchKey string, stored func(map[string]custom_data_db.ValueWithPerms, string)) {
				before := storedItem(storedKeys[row.entityName])[row.key]
				_, err := patchAs(row.access, row.entity, `{"`+row.key+`": `+patchKey+`}`)
				switch {
				case !row.entityScope:
					Expect(err).To(HaveOccurred())
				case !row.write:
					expectStatus(err, http.StatusForbidden, row.key)
				default:
					Expect(err).NotTo(HaveOccurred())
					stored(storedItem(storedKeys[row.entityName]), row.key)
					return
				}
				Expect(storedItem(storedKeys[row.entityName])[row.key]).To(Equal(before))
			},
			writeEntries,
		)

		DescribeTable("change perms, which only the primary may",
			func(row caseRow) {
				before := storedItem(storedKeys[row.entityName])[row.key]
				_, err := patchAs(row.access, row.entity, `{"`+row.key+`": `+togglesRead(row)+`}`)
				switch {
				case !row.entityScope:
					Expect(err).To(HaveOccurred())
				case row.access != prim:
					expectStatus(err, http.StatusForbidden, row.key)
				default:
					Expect(err).NotTo(HaveOccurred())
					Expect(storedItem(storedKeys[row.entityName])[row.key].Perms.ReadRoles).NotTo(Equal(before.Perms.ReadRoles))
					return
				}
				Expect(storedItem(storedKeys[row.entityName])[row.key]).To(Equal(before))
			},
			permsEntries,
		)

		DescribeTable("resend the stored perms with a new val, which any writer may",
			func(row caseRow) {
				stored := storedItem(storedKeys[row.entityName])[row.key].Perms
				resend, err := json.Marshal(map[string]any{"v": 2, "p": map[string][]string{"r": stored.ReadRoles, "rw": stored.ReadWriteRoles}})
				Expect(err).NotTo(HaveOccurred())
				_, err = patchAs(row.access, row.entity, `{"`+row.key+`": `+string(resend)+`}`)
				switch {
				case !row.entityScope:
					Expect(err).To(HaveOccurred())
				case !row.write:
					expectStatus(err, http.StatusForbidden, row.key)
				default:
					Expect(err).NotTo(HaveOccurred())
					Expect(storedItem(storedKeys[row.entityName])[row.key].Perms).To(Equal(stored))
				}
			},
			permsEntries,
		)

		DescribeTable("clear, which only the primary may",
			func(access utils.GroupAccessType, entityName string, entity cd.Entity, allowed bool) {
				ctx, caller := member(access)
				err := cd.ClearCustomData(ctx, entity, caller)
				if allowed {
					Expect(err).NotTo(HaveOccurred())
					Expect(storedItem(storedKeys[entityName])).To(BeEmpty())
					return
				}
				Expect(err).To(HaveOccurred())
				Expect(storedItem(storedKeys[entityName])).To(HaveKey("open"))
			},
			Entry("prim on the group", prim, "group", groupEntity, true),
			Entry("prim on the subgroup", prim, "subgroup", subgroupEntity, true),
			Entry("sec on the group", sec, "group", groupEntity, false),
			Entry("sec on the subgroup", sec, "subgroup", subgroupEntity, false),
			Entry("sub on the group", sub, "group", groupEntity, false),
			Entry("sub on the subgroup", sub, "subgroup", subgroupEntity, false),
		)
	})

	Describe("each role's item", func() {
		// itemsByRole is each role's stored item of key, as its sorted key names: the keys that role may read.
		itemsByRole := func(key custom_data_db.CustomDataEntityKey) map[string][]string {
			names := map[string][]string{}
			for role, customData := range test_utils.CustomDataItemsByRole(custom_data_db.NewCustomDataDB(dbCtx(key)), key) {
				names[role] = slices.Sorted(maps.Keys(customData))
			}
			return names
		}

		DescribeTable("holds exactly the keys its role may read",
			func(write func(string) (cd.EntityCustomData, error), key custom_data_db.CustomDataEntityKey, body string, want map[string][]string) {
				_, err := write(body)
				Expect(err).NotTo(HaveOccurred())
				Expect(itemsByRole(key)).To(Equal(want))
			},
			Entry("on the group: prim, sec, node and ad", primaryPatch(groupEntity), groupKey, `{
				"sec_r":   {"v": 1, "p": {"r": ["sec"]}},
				"node_rw": {"v": 1, "p": {"r": [], "rw": ["node"]}},
				"ad_r":    {"v": 1, "p": {"r": ["ad"]}},
				"hidden":  {"v": 1, "p": {"r": [], "rw": []}}
			}`, map[string][]string{
				"prim": {"ad_r", "hidden", "node_rw", "sec_r"},
				"sec":  {"sec_r"},
				"node": {"node_rw"},
				"ad":   {"ad_r"},
			}),
			Entry("on a subgroup: prim, sec, sub, node and ad", primaryPatch(subgroupEntity), subgroupKey, `{
				"sec_r":   {"v": 1, "p": {"r": ["sec"]}},
				"sec_rw":  {"v": 1, "p": {"r": [], "rw": ["sec"]}},
				"sub_r":   {"v": 1, "p": {"r": ["sub"]}},
				"node_rw": {"v": 1, "p": {"r": [], "rw": ["node"]}},
				"ad_r":    {"v": 1, "p": {"r": ["ad"]}},
				"hidden":  {"v": 1, "p": {"r": [], "rw": []}}
			}`, map[string][]string{
				"prim": {"ad_r", "hidden", "node_rw", "sec_r", "sec_rw", "sub_r"},
				"sec":  {"sec_r", "sec_rw"},
				"sub":  {"sub_r"},
				"node": {"node_rw"},
				"ad":   {"ad_r"},
			}),
			Entry("on user data: usr and ad", patchUser, userKey, `{
				"ad_r": {"v": 1, "p": {"r": ["ad"]}},
				"own":  {"v": 1}
			}`, map[string][]string{
				"usr": {"ad_r", "own"},
				"ad":  {"ad_r"},
			}),
		)

		It("moves a key to the items its new perms name, keeping the emptied copy as {}", func() {
			seed(subgroupEntity, `{"k": {"v": 1, "p": {"r": ["sec"]}}}`)
			_, err := patchAs(utils.GroupPrimaryAccess, subgroupEntity, `{"k": {"v": 1, "p": {"r": ["sub"]}}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(itemsByRole(subgroupKey)).To(Equal(map[string][]string{"prim": {"k"}, "sec": nil, "sub": {"k"}, "node": nil, "ad": nil}))
		})

		DescribeTable("answers 500 when a copy write fails, and repairs the copy when the same request is sent again",
			func(change func() error, after []string) {
				seed(groupEntity, `{"timer": {"v": 1}, "other": {"v": 1}}`)
				secondaryReads := func() []string {
					ctx, caller := member(utils.GroupSecondaryAccess)
					visible, err := cd.GetCustomData(ctx, groupEntity, caller, nil)
					Expect(err).NotTo(HaveOccurred())
					return slices.Sorted(maps.Keys(visible))
				}
				awscommon.SetDynamoDBClient(&mock.FailingPutItem{DynamoDBMock: mockDB, TableName: custom_data_db.CustomDataTable})
				DeferCleanup(awscommon.SetDynamoDBClient, mockDB)
				expectStatus(change(), http.StatusInternalServerError, "Custom data was saved, but some members may still see the old data. Send it again.")
				awscommon.SetDynamoDBClient(mockDB)
				Expect(secondaryReads()).To(Equal([]string{"other", "timer"}), "the secondary's copy is stale")

				Expect(change()).To(Succeed())
				Expect(secondaryReads()).To(Equal(after))
			},
			Entry("a PATCH that takes a key from the secondary", func() error {
				_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"timer": {"v": 1, "p": {"r": []}}}`)
				return err
			}, []string{"other"}),
			Entry("a PATCH that deletes a key", func() error {
				_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"timer": null}`)
				return err
			}, []string{"other"}),
			Entry("a clear", func() error {
				ctx, caller := member(utils.GroupPrimaryAccess)
				return cd.ClearCustomData(ctx, groupEntity, caller)
			}, []string(nil)),
		)

		It("saves a PATCH that sets a key to the value its read returned, when another write changed it since", func() {
			seed(groupEntity, `{"timer": {"v": 300}}`)
			awscommon.SetDynamoDBClient(&racingRead{DynamoDBMock: mockDB, race: func() {
				_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"timer": {"v": 600}}`)
				Expect(err).NotTo(HaveOccurred())
			}})
			DeferCleanup(awscommon.SetDynamoDBClient, mockDB)
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"timer": {"v": 300}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(storedItem(groupKey)["timer"].Val)).To(MatchJSON(`300`))
		})

		It("removes a deleted key from every item that held it", func() {
			seed(groupEntity, `{"k": {"v": 1, "p": {"r": ["sec", "node", "ad"]}}, "other": {"v": 1}}`)
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"k": null}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(itemsByRole(groupKey)).To(Equal(map[string][]string{"prim": {"other"}, "sec": {"other"}, "node": nil, "ad": nil}))
		})

		It("keeps a product key in the implied role's and ad's items, and in no member's, after a clear rewrites them", func() {
			store(groupKey, map[string]custom_data_db.ValueWithPerms{
				"_ver": {Val: float64(1), Perms: custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}},
				"k":    {Val: float64(1), Perms: custom_data_db.Perms{ReadRoles: []string{"sec"}, ReadWriteRoles: []string{}}},
			})
			ctx, caller := member(utils.GroupPrimaryAccess)
			Expect(cd.ClearCustomData(ctx, groupEntity, caller)).To(Succeed())
			Expect(itemsByRole(groupKey)).To(Equal(map[string][]string{"prim": {"_ver"}, "sec": nil, "ad": {"_ver"}}))
		})

		It("keeps a product key in usr's and ad's items on user data after the user's write rebuilds them", func() {
			store(userKey, map[string]custom_data_db.ValueWithPerms{
				"_plan": {Val: "pro", Perms: custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}},
				"own":   {Val: float64(1), Perms: custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}},
			})
			_, err := patchUser(`{"own": {"v": 2}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(itemsByRole(userKey)).To(Equal(map[string][]string{"usr": {"_plan", "own"}, "ad": {"_plan"}}))
		})

		It("gives a secondary's read only its role's item, never a key only the primary may read", func() {
			seed(groupEntity, `{"shared": {"v": 1, "p": {"r": ["sec"]}}, "mine": {"v": 1, "p": {"r": []}}}`)
			ctx, caller := member(utils.GroupSecondaryAccess)
			mockDB.ProfileReset()
			visible, err := cd.GetCustomData(ctx, groupEntity, caller, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(visible).To(HaveKey("shared"))
			Expect(visible).NotTo(HaveKey("mine"))
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].ReadCount).To(Equal(1))
		})
	})

	Describe("a subgroup member of a sibling subgroup", func() {
		sibling := func() (*rmngctx.RmngContext, cd.Caller) {
			ctx := rmngctx.NewRmngContext(user.NewUser("user-sibling"))
			Expect(ctx.SetAllowMultiple(utils.GetGroupPermissions(utils.GroupSubEntityAccess), groupID)).To(Succeed())
			Expect(ctx.SetScopedConditions(utils.GroupListSubEntities, groupID, []string{"m7p"})).To(Succeed())
			return ctx, cd.Caller{Role: cd.RoleSubgroup}
		}

		BeforeEach(func() {
			seed(subgroupEntity, `{"timer": {"v": 300, "p": {"r": ["sub"], "rw": ["sub"]}}}`)
			seed(newSubgroupEntity("m7p"), `{"own": {"v": 1, "p": {"r": ["sub"]}}}`)
		})

		It("can't read another subgroup's data", func() {
			ctx, caller := sibling()
			_, err := cd.GetCustomData(ctx, subgroupEntity, caller, nil)
			Expect(err).To(HaveOccurred())
		})

		It("can't write another subgroup's data, which stays unchanged", func() {
			ctx, caller := sibling()
			_, err := cd.UpdateCustomData(ctx, subgroupEntity, caller, customDataPatch(`{"timer": {"v": 1}}`))
			Expect(err).To(HaveOccurred())
			Expect(storedItem(subgroupKey)["timer"].Val).To(Equal(float64(300)))
		})

		It("gets only its own subgroup on ?include, though the Query reads the other's sub item", func() {
			ctx, caller := sibling()
			visible, err := cd.ListCustomData(ctx, groupEntity, []string{subGroupID, "m7p"}, caller)
			Expect(err).NotTo(HaveOccurred())
			Expect(visible).To(HaveLen(1))
			Expect(visible["m7p"]).To(HaveKey("own"))
		})
	})

	Describe("who may do what", func() {
		// One readable row per rule; the generated table above covers every key state.
		BeforeEach(func() {
			seed(groupEntity, `{"shared": {"v": 1, "p": {"r": ["sec"], "rw": ["sec"]}}, "locked": {"v": 1, "p": {"r": ["sec"], "rw": []}}}`)
			seed(subgroupEntity, `{"shared": {"v": 1, "p": {"r": ["sec", "sub"], "rw": ["sec", "sub"]}}, "sec_only": {"v": 1, "p": {"r": ["sec", "sub"], "rw": ["sec"]}}}`)
		})

		DescribeTable("a request and its answer",
			func(access utils.GroupAccessType, entityName string, body string, status int) {
				entity := map[string]cd.Entity{"group": groupEntity, "subgroup": subgroupEntity}[entityName]
				key := map[string]custom_data_db.CustomDataEntityKey{"group": groupKey, "subgroup": subgroupKey}[entityName]
				before := storedItem(key)
				_, err := patchAs(access, entity, body)
				if status == http.StatusOK {
					Expect(err).NotTo(HaveOccurred())
					Expect(storedItem(key)).NotTo(Equal(before))
					return
				}
				if status == 0 {
					Expect(err).To(HaveOccurred())
				} else {
					expectStatus(err, status, "")
				}
				Expect(storedItem(key)).To(Equal(before))
			},
			Entry("a secondary deletes a key whose w names sec", utils.GroupSecondaryAccess, "group", `{"shared": null}`, http.StatusOK),
			Entry("a secondary edits a key whose w names sec", utils.GroupSecondaryAccess, "group", `{"shared": {"v": 2}}`, http.StatusOK),
			Entry("a secondary can't delete a key whose w leaves sec out", utils.GroupSecondaryAccess, "group", `{"locked": null}`, http.StatusForbidden),
			Entry("a secondary can't change perms, even on a key it may write", utils.GroupSecondaryAccess, "group", `{"shared": {"v": 1, "p": {"rw": []}}}`, http.StatusForbidden),
			Entry("a secondary creates a new key with any perms", utils.GroupSecondaryAccess, "group", `{"new": {"v": 1, "p": {"r": [], "rw": []}}}`, http.StatusOK),
			Entry("a subgroup member deletes a key whose w names sub", utils.GroupSubEntityAccess, "subgroup", `{"shared": null}`, http.StatusOK),
			Entry("a subgroup member can't delete a key whose w leaves sub out", utils.GroupSubEntityAccess, "subgroup", `{"sec_only": null}`, http.StatusForbidden),
			Entry("a subgroup member can't edit a key whose w leaves sub out", utils.GroupSubEntityAccess, "subgroup", `{"sec_only": {"v": 2}}`, http.StatusForbidden),
			Entry("a subgroup member can't change perms, even on a key it may write", utils.GroupSubEntityAccess, "subgroup", `{"shared": {"v": 1, "p": {"r": ["sub"]}}}`, http.StatusForbidden),
			Entry("a subgroup member creates a new key on its subgroup", utils.GroupSubEntityAccess, "subgroup", `{"new": {"v": 1}}`, http.StatusOK),
			Entry("a subgroup member can't write the group's keys", utils.GroupSubEntityAccess, "group", `{"new": {"v": 1}}`, 0),
			Entry("a secondary can't name a subgroup role on the group", utils.GroupSecondaryAccess, "group", `{"new": {"v": 1, "p": {"r": ["sub"]}}}`, http.StatusBadRequest),
			Entry("the primary changes perms on any key", utils.GroupPrimaryAccess, "group", `{"locked": {"v": 1, "p": {"rw": ["sec"]}}}`, http.StatusOK),
			Entry("the primary deletes a key no list lets anyone else write", utils.GroupPrimaryAccess, "group", `{"locked": null}`, http.StatusOK),
		)

		It("lets a secondary delete a key it may write, then create it again with new perms, which is accepted", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"shared": null}`)
			Expect(err).NotTo(HaveOccurred())
			_, err = patchAs(utils.GroupSecondaryAccess, groupEntity, `{"shared": {"v": 1, "p": {"r": [], "rw": []}}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(groupKey)["shared"].Perms).To(Equal(custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}))
		})
	})

	Describe("value cases", func() {
		BeforeEach(func() {
			seed(groupEntity, `{"k": {"v": {"a": 1}}, "gone": {"v": 1}, "list": {"v": [1, 2]}, "private": {"v": 1, "p": {"r": []}}}`)
		})

		It("stores a new key's val as sent under op replace", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"new": {"v": {"x": null}, "op": "replace"}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(storedItem(groupKey)["new"].Val)).To(MatchJSON(`{"x": null}`))
		})

		It("lets a write land on a map holding a long number and a fraction, which its lock must match exactly", func() {
			seed(groupEntity, `{"long": {"v": 12345678901234567890}, "fraction": {"v": [21.50, 1e30]}}`)
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"new": {"v": 1}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(groupKey)["long"].Val).To(Equal(float64(12345678901234567890)))
			Expect(storedItem(groupKey)["fraction"].Val).To(Equal([]any{21.5, 1e30}))
		})

		It("applies a create, a merge, a replace and a delete from one request", func() {
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"new": {"v": 1}, "k": {"v": {"b": 2}}, "list": {"v": [3], "op": "replace"}, "gone": null}`)
			Expect(err).NotTo(HaveOccurred())
			item := storedItem(groupKey)
			Expect(item).NotTo(HaveKey("gone"))
			Expect(json.Marshal(item["new"].Val)).To(MatchJSON(`1`))
			Expect(json.Marshal(item["k"].Val)).To(MatchJSON(`{"a": 1, "b": 2}`))
			Expect(json.Marshal(item["list"].Val)).To(MatchJSON(`[3]`))
		})

		DescribeTable("stores an empty or falsy val exactly",
			func(body, key, expected string) {
				_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, body)
				Expect(err).NotTo(HaveOccurred())
				Expect(json.Marshal(storedItem(groupKey)[key].Val)).To(MatchJSON(expected))
			},
			Entry(`"" as a new key`, `{"new": {"v": ""}}`, "new", `""`),
			Entry("a number as text, which stays text", `{"new": {"v": "300"}}`, "new", `"300"`),
			Entry("a number longer than a float64 holds, rounded", `{"new": {"v": 12345678901234567890}}`, "new", `12345678901234567000`),
			Entry("0 as a new key", `{"new": {"v": 0}}`, "new", `0`),
			Entry("false as a new key", `{"new": {"v": false}}`, "new", `false`),
			Entry("[] as a new key", `{"new": {"v": []}}`, "new", `[]`),
			Entry("{} as a new key", `{"new": {"v": {}}}`, "new", `{}`),
			Entry(`"" merged onto a scalar`, `{"gone": {"v": ""}}`, "gone", `""`),
			Entry("0 merged onto a scalar", `{"gone": {"v": 0}}`, "gone", `0`),
			Entry("false merged onto a scalar", `{"gone": {"v": false}}`, "gone", `false`),
			Entry("[] merged onto an array", `{"list": {"v": []}}`, "list", `[]`),
			Entry("{} merged onto a scalar, which becomes {}", `{"gone": {"v": {}}}`, "gone", `{}`),
			Entry("{} merged onto an object, which keeps it unchanged", `{"k": {"v": {}}}`, "k", `{"a": 1}`),
		)

		It("writes nothing for a request with no keys", func() {
			ctx, caller := member(utils.GroupPrimaryAccess)
			mockDB.ProfileReset()
			visible, err := cd.UpdateCustomData(ctx, groupEntity, caller, cd.CustomDataPatch{})
			Expect(err).NotTo(HaveOccurred())
			Expect(visible).To(HaveKey("k"))
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].WriteCount).To(BeZero())
		})

		It("leaves a hidden key out even when keys names it", func() {
			ctx, caller := member(utils.GroupSecondaryAccess)
			visible, err := cd.GetCustomData(ctx, groupEntity, caller, []string{"private", "k"})
			Expect(err).NotTo(HaveOccurred())
			Expect(visible).To(HaveLen(1))
			Expect(visible).To(HaveKey("k"))
		})

		It("lets a user read a product key whose r names usr, and never write it", func() {
			product := map[string]custom_data_db.ValueWithPerms{"_plan": {Val: "pro", Perms: custom_data_db.Perms{ReadRoles: []string{"usr"}, ReadWriteRoles: []string{}}}}
			store(userKey, product)
			Expect(cd.GetCustomData(userCtx(userID), userEntity, userCaller, nil)).To(HaveKey("_plan"))
			_, err := patchUser(`{"_plan": {"v": "free"}}`)
			expectStatus(err, http.StatusBadRequest, "reserved")
			Expect(storedItem(userKey)["_plan"].Val).To(Equal("pro"))
		})

		It("hides a product key whose r does not name usr from the user, who also can't delete it", func() {
			store(userKey, map[string]custom_data_db.ValueWithPerms{"_migration_ver": {Val: float64(3), Perms: custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}}})
			Expect(cd.GetCustomData(userCtx(userID), userEntity, userCaller, nil)).NotTo(HaveKey("_migration_ver"))
			_, err := patchUser(`{"_migration_ver": null}`)
			expectStatus(err, http.StatusBadRequest, "reserved")
			Expect(storedItem(userKey)).To(HaveKey("_migration_ver"))
		})
	})

	Describe("size", func() {
		// sized returns a one-key request whose map encodes to exactly n bytes: {"k":{"v":"…","p":{"r":[],"rw":[]}}}.
		sized := func(n int) cd.CustomDataPatch {
			overhead := len(`{"k":{"v":"","p":{"r":[],"rw":[]}}}`)
			return cd.CustomDataPatch{"k": {Val: json.RawMessage(`"` + strings.Repeat("x", n-overhead) + `"`), Perms: cd.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}}}
		}

		It("accepts a map of exactly 64 KB", func() {
			_, err := cd.UpdateCustomData(userCtx(userID), userEntity, userCaller, sized(cd.MaxBytes))
			Expect(err).NotTo(HaveOccurred())
		})

		It("refuses a map one byte over with 413", func() {
			_, err := cd.UpdateCustomData(userCtx(userID), userEntity, userCaller, sized(cd.MaxBytes+1))
			expectStatus(err, http.StatusRequestEntityTooLarge, "64 KB")
			Expect(errors.Is(err, cd.ErrTooLarge)).To(BeTrue())
		})

		It("counts the stored keys a request does not name", func() {
			_, err := cd.UpdateCustomData(userCtx(userID), userEntity, userCaller, sized(cd.MaxBytes-150))
			Expect(err).NotTo(HaveOccurred())
			_, err = patchUser(`{"more": {"v": "` + strings.Repeat("y", 200) + `"}}`)
			expectStatus(err, http.StatusRequestEntityTooLarge, "64 KB")
		})
	})

	Describe("an entity with no item", func() {
		It("reads as {}", func() {
			ctx, caller := member(utils.GroupSecondaryAccess)
			Expect(cd.GetCustomData(ctx, subgroupEntity, caller, nil)).To(BeEmpty())
		})

		It("gets its map on the first PATCH", func() {
			_, err := patchAs(utils.GroupSecondaryAccess, subgroupEntity, `{"k": {"v": 1}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(subgroupKey)).To(HaveKey("k"))
		})

		It("writes nothing when the first PATCH is refused", func() {
			_, err := patchAs(utils.GroupPrimaryAccess, subgroupEntity, `{"_ver": {"v": 1}}`)
			expectStatus(err, http.StatusBadRequest, "_ver")
			Expect(storedItem(subgroupKey)).To(BeEmpty())
		})

		It("refuses a PATCH with no custom_data, before reading anything", func() {
			ctx, caller := member(utils.GroupPrimaryAccess)
			mockDB.ProfileReset()
			_, err := cd.UpdateCustomData(ctx, groupEntity, caller, nil)
			expectStatus(err, http.StatusBadRequest, "custom_data is required")
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].ReadCount).To(BeZero())
		})

		It("writes nothing for an empty first PATCH", func() {
			ctx, caller := member(utils.GroupPrimaryAccess)
			mockDB.ProfileReset()
			Expect(cd.UpdateCustomData(ctx, subgroupEntity, caller, customDataPatch(`{"k": null}`))).To(BeEmpty())
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].WriteCount).To(BeZero())
		})

		It("falls back to setting the named keys when another first write lands between the read and the write", func() {
			ctx, caller := member(utils.GroupPrimaryAccess)
			racer := map[string]custom_data_db.ValueWithPerms{"late": {Val: float64(1), Perms: custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}}}
			awscommon.SetDynamoDBClient(&racingRead{DynamoDBMock: mockDB, race: func() {
				store(subgroupKey, racer)
			}})
			DeferCleanup(awscommon.SetDynamoDBClient, mockDB)
			_, err := cd.UpdateCustomData(ctx, subgroupEntity, caller, customDataPatch(`{"k": {"v": 1}}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(subgroupKey)).To(HaveKey("late"))
			Expect(storedItem(subgroupKey)).To(HaveKey("k"))
		})

		It("clears nothing and writes nothing", func() {
			ctx, caller := member(utils.GroupPrimaryAccess)
			mockDB.ProfileReset()
			Expect(cd.ClearCustomData(ctx, subgroupEntity, caller)).To(Succeed())
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].WriteCount).To(BeZero())
		})
	})

	Describe("racing writes", func() {
		var racer *racingRead

		BeforeEach(func() {
			racer = &racingRead{DynamoDBMock: mockDB}
			awscommon.SetDynamoDBClient(racer)
			DeferCleanup(awscommon.SetDynamoDBClient, mockDB)
		})

		primaryDB := func() *custom_data_db.CustomDataDB {
			ctx, _ := member(utils.GroupPrimaryAccess)
			return custom_data_db.NewCustomDataDB(ctx)
		}
		// otherWrite stores data as another member's write landing between the read and the write would.
		otherWrite := func(key custom_data_db.CustomDataEntityKey, data map[string]custom_data_db.ValueWithPerms) func() {
			return func() { store(key, data) }
		}
		openPerms := custom_data_db.Perms{ReadRoles: []string{"sec"}, ReadWriteRoles: []string{"sec"}}
		locked := custom_data_db.ValueWithPerms{Val: "set", Perms: custom_data_db.Perms{ReadRoles: []string{"sec"}, ReadWriteRoles: []string{}}}

		It("checks again, and refuses, when the primary locks the key between a value write's read and its write", func() {
			seed(groupEntity, `{"scene": {"v": "movie", "p": {"rw": ["sec"]}}}`)
			racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"scene": locked})
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"scene": {"v": "dinner"}}`)
			expectStatus(err, http.StatusForbidden, "scene")
			Expect(storedItem(groupKey)).To(Equal(map[string]custom_data_db.ValueWithPerms{"scene": locked}))
		})

		It("keeps both writes when another key is written between the read and the write", func() {
			seed(groupEntity, `{}`)
			racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"late": {Val: float64(1), Perms: openPerms}})
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"k": {"v": 2}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(groupKey)).To(HaveKey("late"))
			Expect(storedItem(groupKey)).To(HaveKey("k"))
		})

		It("merges into the value another write stores between the read and the write, so neither change is lost", func() {
			seed(groupEntity, `{"cfg": {"v": {"a": 1}, "p": {"rw": ["sec"]}}}`)
			racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"cfg": {Val: map[string]any{"a": float64(1), "b": float64(2)}, Perms: openPerms}})
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"cfg": {"v": {"c": 3}}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(storedItem(groupKey)["cfg"].Val)).To(MatchJSON(`{"a": 1, "b": 2, "c": 3}`))
		})

		It("checks again, and refuses, when the same key is created between the read and the write", func() {
			seed(groupEntity, `{}`)
			racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"scene": locked})
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"scene": {"v": "dinner"}}`)
			expectStatus(err, http.StatusForbidden, "scene")
			Expect(storedItem(groupKey)["scene"]).To(Equal(locked))
		})

		It("checks again, and refuses, when another first write creates the same key", func() {
			racer.race = otherWrite(subgroupKey, map[string]custom_data_db.ValueWithPerms{"scene": locked})
			_, err := patchAs(utils.GroupSecondaryAccess, subgroupEntity, `{"scene": {"v": "dinner"}}`)
			expectStatus(err, http.StatusForbidden, "scene")
			Expect(storedItem(subgroupKey)["scene"]).To(Equal(locked))
		})

		It("lands on the fresh read, not 404, when another write removes every key between the read and the write", func() {
			seed(groupEntity, `{"k": {"v": 1}}`)
			racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{})
			_, err := patchAs(utils.GroupSecondaryAccess, groupEntity, `{"y": {"v": 2}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(storedItem(groupKey)).To(HaveKey("y"))
			Expect(storedItem(groupKey)).NotTo(HaveKey("k"))
		})

		It("reads eventually first and consistently on each retry", func() {
			seed(groupEntity, `{}`)
			racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"other": {Val: float64(1)}})
			racer.consistent = nil
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"scene": {"v": "dinner"}}`)
			Expect(err).NotTo(HaveOccurred())
			Expect(racer.consistent[0]).To(BeFalse())
			Expect(racer.consistent[len(racer.consistent)-1]).To(BeTrue())
			Expect(storedItem(groupKey)).To(HaveKey("scene"))
		})

		It("answers 409 when the map changes again after both retries' reads", func() {
			seed(groupEntity, `{}`)
			racer.race = func() {
				otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"scene": locked})()
				racer.race = func() {
					otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"other": {Val: float64(1)}})()
					racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{})
				}
			}
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"scene": {"v": "dinner"}}`)
			expectStatus(err, http.StatusConflict, "send the request again")
			Expect(errors.Is(err, cd.ErrConflict)).To(BeTrue())
			Expect(storedItem(groupKey)).NotTo(HaveKey("scene"))
		})

		Describe("when its subgroup's items are deleted between the read and the write", func() {
			BeforeEach(func() {
				seed(subgroupEntity, `{"k": {"v": 1}}`)
				racer.race = func() {
					Expect(deleteAsPrimary(subgroupEntity)).To(Succeed())
				}
			})

			It("a PATCH answers 404 and leaves the items gone", func() {
				ctx, caller := member(utils.GroupPrimaryAccess)
				_, err := cd.UpdateCustomData(ctx, subgroupEntity, caller, customDataPatch(`{"k": {"v": 2}}`))
				expectStatus(err, http.StatusNotFound, "Not found or not accessible")
				Expect(storedItem(subgroupKey)).To(BeEmpty())
			})

			It("a clear finds nothing left to clear on its retry, and writes nothing", func() {
				ctx, caller := member(utils.GroupPrimaryAccess)
				Expect(cd.ClearCustomData(ctx, subgroupEntity, caller)).To(Succeed())
				Expect(test_utils.CustomDataItemsByRole(primaryDB(), subgroupKey)).To(BeEmpty())
			})
		})

		It("a clear reads eventually first and consistently on its retry", func() {
			seed(groupEntity, `{"k": {"v": 1}}`)
			racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"other": {Val: float64(1)}})
			racer.consistent = nil
			ctx, caller := member(utils.GroupPrimaryAccess)
			Expect(cd.ClearCustomData(ctx, groupEntity, caller)).To(Succeed())
			Expect(racer.consistent[0]).To(BeFalse())
			Expect(racer.consistent[len(racer.consistent)-1]).To(BeTrue())
			Expect(storedItem(groupKey)).To(BeEmpty())
		})

		It("a clear answers 409 when the map changes again after both retries' reads", func() {
			seed(groupEntity, `{"k": {"v": 1}}`)
			racer.race = func() {
				otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"a": {Val: float64(1)}})()
				racer.race = func() {
					otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"b": {Val: float64(1)}})()
					racer.race = otherWrite(groupKey, map[string]custom_data_db.ValueWithPerms{"c": {Val: float64(1)}})
				}
			}
			ctx, caller := member(utils.GroupPrimaryAccess)
			err := cd.ClearCustomData(ctx, groupEntity, caller)
			expectStatus(err, http.StatusConflict, "send the request again")
			Expect(storedItem(groupKey)).To(HaveKey("c"))
		})
	})

	Describe("GetCustomData", func() {
		BeforeEach(func() {
			store(groupKey, map[string]custom_data_db.ValueWithPerms{"_ver": {Val: float64(1), Perms: custom_data_db.Perms{ReadRoles: []string{"sec"}, ReadWriteRoles: []string{}}}})
			_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"theme": {"v": 1}, "private": {"v": 1, "p": {"r": []}}}`)
			Expect(err).NotTo(HaveOccurred())
		})

		It("shows the entity's own role first in the effective perms", func() {
			ctx, caller := member(utils.GroupPrimaryAccess)
			visible, err := cd.GetCustomData(ctx, groupEntity, caller, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(visible["theme"].Perms).To(Equal(cd.Perms{ReadRoles: []string{"prim", "sec"}, ReadWriteRoles: []string{"prim"}}))
		})

		It("leaves out the keys the caller's role cannot read", func() {
			ctx, caller := member(utils.GroupSecondaryAccess)
			visible, err := cd.GetCustomData(ctx, groupEntity, caller, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(visible).To(HaveKey("theme"))
			Expect(visible).NotTo(HaveKey("private"))
		})

		It("narrows to the named keys", func() {
			ctx, caller := member(utils.GroupPrimaryAccess)
			visible, err := cd.GetCustomData(ctx, groupEntity, caller, []string{"theme", "nope"})
			Expect(err).NotTo(HaveOccurred())
			Expect(visible).To(HaveLen(1))
		})

		It("gives a product key to the roles its r names only", func() {
			ctx, caller := member(utils.GroupSecondaryAccess)
			Expect(cd.GetCustomData(ctx, groupEntity, caller, nil)).To(HaveKey("_ver"))
			ctx, caller = member(utils.GroupPrimaryAccess)
			Expect(cd.GetCustomData(ctx, groupEntity, caller, nil)).NotTo(HaveKey("_ver"))
		})

		It("refuses a subentity member on the main group", func() {
			ctx, caller := member(utils.GroupSubEntityAccess)
			_, err := cd.GetCustomData(ctx, groupEntity, caller, nil)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("CreateInitialCustomData", func() {
		old := custom_data_db.ValueWithPerms{Val: "old", Perms: custom_data_db.Perms{ReadRoles: []string{"sec", "sub"}, ReadWriteRoles: []string{}}}

		DescribeTable("keeps nothing a deleted subgroup left on a reused id", func(deletedRoles []string) {
			store(subgroupKey, map[string]custom_data_db.ValueWithPerms{"old_key": old})
			ctx, _ := member(utils.GroupPrimaryAccess)
			Expect(custom_data_db.NewCustomDataDB(ctx).DeleteEntityCustomData(subgroupKey, deletedRoles)).To(Succeed())
			seed(subgroupEntity, `{"timer": {"v": 300, "p": {"r": ["sub"]}}}`)
			for role, customData := range test_utils.CustomDataItemsByRole(custom_data_db.NewCustomDataDB(ctx), subgroupKey) {
				Expect(customData).NotTo(HaveKey("old_key"), role)
			}
			subCtx, sub := member(utils.GroupSubEntityAccess)
			visible, err := cd.GetCustomData(subCtx, subgroupEntity, sub, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(slices.Collect(maps.Keys(visible))).To(Equal([]string{"timer"}))
		},
			Entry("when the delete removed nothing", nil),
			Entry("when the delete removed only the primary's item", []string{"prim"}),
		)
	})

	Describe("ListCustomData", func() {
		BeforeEach(func() {
			seed(groupEntity, `{"theme": {"v": 1}}`)
			seed(subgroupEntity, `{"timer": {"v": 300}}`)
		})

		It("returns the group's and each subgroup's readable data in one Query of the caller's role items", func() {
			ctx, caller := member(utils.GroupSecondaryAccess)
			mockDB.ProfileReset()
			visible, err := cd.ListCustomData(ctx, groupEntity, []string{subGroupID}, caller)
			Expect(err).NotTo(HaveOccurred())
			Expect(visible[""]).To(HaveKey("theme"))
			Expect(visible[subGroupID]).To(HaveKey("timer"))
			Expect(mockDB.ProfileGet().Accesses[custom_data_db.CustomDataTable].ReadCount).To(Equal(1), "one Query, and no Get")
		})

		It("gives a subentity member only the subgroups of its grant", func() {
			ctx, caller := member(utils.GroupSubEntityAccess)
			visible, err := cd.ListCustomData(ctx, groupEntity, []string{subGroupID}, caller)
			Expect(err).NotTo(HaveOccurred())
			Expect(visible).To(HaveLen(1))
			Expect(visible[subGroupID]).To(HaveKey("timer"))
		})
	})

	Describe("ClearCustomData", func() {
		product := map[string]custom_data_db.ValueWithPerms{"_ver": {Val: float64(1), Perms: custom_data_db.Perms{ReadRoles: []string{}, ReadWriteRoles: []string{}}}}

		BeforeEach(func() {
			store(groupKey, product)
		})

		It("keeps the product's keys when nothing else is stored", func() {
			ctx, caller := member(utils.GroupPrimaryAccess)
			Expect(cd.ClearCustomData(ctx, groupEntity, caller)).To(Succeed())
			Expect(storedItem(groupKey)).To(Equal(product))
		})

		Context("with a member key stored", func() {
			BeforeEach(func() {
				_, err := patchAs(utils.GroupPrimaryAccess, groupEntity, `{"theme": {"v": 1, "p": {"rw": ["sec"]}}}`)
				Expect(err).NotTo(HaveOccurred())
			})

			It("keeps only the product's keys", func() {
				ctx, caller := member(utils.GroupPrimaryAccess)
				Expect(cd.ClearCustomData(ctx, groupEntity, caller)).To(Succeed())
				Expect(storedItem(groupKey)).To(Equal(product))
			})

			It("refuses a caller that does not manage custom data with 403", func() {
				ctx, caller := member(utils.GroupSecondaryAccess)
				expectStatus(cd.ClearCustomData(ctx, groupEntity, caller), http.StatusForbidden, "Only the primary")
				Expect(storedItem(groupKey)).To(HaveKey("theme"))
			})
		})
	})

	Describe("user data", func() {
		It("is out of reach of another user", func() {
			_, err := patchUser(`{"k": {"v": 1}}`)
			Expect(err).NotTo(HaveOccurred())
			_, err = cd.GetCustomData(userCtx("u2"), userEntity, userCaller, nil)
			Expect(err).To(HaveOccurred())
		})
	})
})
