// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

/*
Package custom_data_db holds the small key-value data that members store on a group or a subgroup, and that a user stores on their own account (see docs/en/specs/custom-data.md).

Table Name: rmng-custom-data
Primary Key: entity_id (Partition Key), sub_entity_id (Sort Key)

Each entity keeps one item per role, holding the keys that role may read, so a reader gets its keys in one small read with no filtering. The implied role's item ("prim", or "usr" for a user) holds the whole map and is the source of truth: a write updates it locked on its map as read, then replaces each other role's copy, which holds the keys whose lists name that role ("_" keys also in "ad"'s). Every item carries the rev of the write that produced it, and a copy is written only over an older rev, so a late write never overwrites a newer copy; a write whose copy fails answers an error, and the same write sent again repairs the copy. A group and its subgroups share one partition.

Schema:
- entity_id (String): Partition key, "group#<groupId>" or "user#<userId>".
- sub_entity_id (String): Sort key, "<role>#<sub entity>": "sec#NONE" for a group's secondary members or a user's own ("usr#NONE"), "sub#k3x" for a subgroup's subgroup members. One role's items on a group and its subgroups share the "<role>#" prefix.
- custom_data (Map): key -> {v, p{r, rw}}, short names because every stored key repeats them.
  - v (Any): The value in DynamoDB's own type: String, Number, Boolean, Null, List or Map.
  - p.r, p.rw (Lists of Strings): The roles that may read, and the roles that may read and write, the key. The implied "prim" and "usr" are never stored.

- rev (Number): The write that produced the item, counted on the implied role's item.

The table has no GSIs.

Example Records:
  - Subgroup, read by sub: {"entity_id": "group#g1", "sub_entity_id": "sub#k3x", "custom_data": {"timer": {"v": 300, "p": {"r": ["sec", "sub"], "rw": ["sub"]}}}}
  - User, own: {"entity_id": "user#u1", "sub_entity_id": "usr#NONE", "custom_data": {"last_home": {"v": "g1"}}}

Query Patterns:
1. Get by entity_id and sub_entity_id: what one role may read on one entity, or the whole map for a write.
2. Query by entity_id and a sub_entity_id prefix "<role>#": one role's items on a group and its subgroups, for ?include=custom_data, charged on their summed size.
3. BatchPut of an entity's role items when it is created with custom data, and BatchDelete of them when it is deleted, by their known keys.

Access Control:
- GroupGetGroupCustomData, GroupUpdateGroupCustomData to read or write a group's item. Resource: group_id.
- GroupGetSubGroupCustomData, GroupUpdateSubGroupCustomData to read or write a subgroup's item, which must also be in the caller's subgroup scope. Resource: group_id.
- GroupManageCustomData to clear a group's or subgroup's map. Resource: group_id.
- GroupDelete, GroupDeleteSubGroup to delete the items with their group or subgroup. Resource: group_id.
- A user's items are open only to that user.
- The perms of each key are checked by the customdata service package, not here.
*/
package custom_data_db

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	ddbu "github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

const CustomDataTable = "rmng-custom-data"

const (
	hashKey        = "entity_id"
	rangeKey       = "sub_entity_id"
	customDataAttr = "custom_data"
	revAttr        = "rev"
	noSubEntity    = "NONE"
	keySeparator   = "#"
)

var ErrNotFound = errors.New("custom data item not found")

// ErrWriteConflict means one of the entity's items changed since the read.
var ErrWriteConflict = errors.New("custom data changed since the read")

// ErrCopyNotWritten means the implied role's item was saved but another role's copy was not; the same write sent again repairs it.
var ErrCopyNotWritten = errors.New("custom data copy not written")

type entityActions struct {
	group, subGroup utils.GroupActions
}

var (
	readActions   = entityActions{group: utils.GroupGetGroupCustomData, subGroup: utils.GroupGetSubGroupCustomData}
	writeActions  = entityActions{group: utils.GroupUpdateGroupCustomData, subGroup: utils.GroupUpdateSubGroupCustomData}
	manageActions = entityActions{group: utils.GroupManageCustomData, subGroup: utils.GroupManageCustomData}
	deleteActions = entityActions{group: utils.GroupDelete, subGroup: utils.GroupDeleteSubGroup}
)

// EntityType is stored as the prefix of entity_id.
type EntityType string

const (
	EntityTypeGroup EntityType = "group"
	EntityTypeUser  EntityType = "user"
)

// CustomDataEntityKey names one entity; SubEntityID is "" for the entity itself: {group, g1, k3x} is subgroup k3x of group g1.
type CustomDataEntityKey struct {
	EntityType  EntityType
	EntityID    string
	SubEntityID string
}

type EntityCustomData map[string]ValueWithPerms

// CustomDataByRole maps a role to the keys it may read: {"prim": {...}, "sec": {...}}.
type CustomDataByRole map[string]EntityCustomData

// ValueWithPerms holds Val as decoded JSON (nil, bool, float64, string, []any or map[string]any), which the SDK stores in DynamoDB's own type: float64 300 -> N, "300" -> S.
type ValueWithPerms struct {
	Val   any   `dynamodbav:"v"`
	Perms Perms `dynamodbav:"p"`
}

// MarshalDynamoDBAttributeValue leaves p out when both lists are empty, as they usually are on user data, to keep items small; a read gives the missing lists back as empty ones: {Val: 1} -> {"v": 1}.
func (valueWithPerms ValueWithPerms) MarshalDynamoDBAttributeValue() (ddbtypes.AttributeValue, error) {
	stored := map[string]any{"v": valueWithPerms.Val}
	if len(valueWithPerms.Perms.ReadRoles) > 0 || len(valueWithPerms.Perms.ReadWriteRoles) > 0 {
		stored["p"] = valueWithPerms.Perms
	}
	return attributevalue.Marshal(stored)
}

type Perms struct {
	ReadRoles      []string `dynamodbav:"r"`
	ReadWriteRoles []string `dynamodbav:"rw"`
}

type item struct {
	EntityID    string           `dynamodbav:"entity_id"`
	SubEntityID string           `dynamodbav:"sub_entity_id"`
	CustomData  EntityCustomData `dynamodbav:"custom_data"`
	Rev         int64            `dynamodbav:"rev"`
}

type CustomDataDB struct {
	Ctx   *rmngctx.RmngContext
	items *ddbu.Table[item]
}

func NewCustomDataDB(ctx *rmngctx.RmngContext) *CustomDataDB {
	return &CustomDataDB{
		Ctx: ctx,
		items: ddbu.NewTable[item](awscommon.GetDynamoDBClient(), ddbu.Schema{
			Name:     CustomDataTable,
			HashKey:  hashKey,
			RangeKey: rangeKey,
		}),
	}
}

// GetRoleCustomData returns ErrNotFound when the role may read no key of the entity, or the entity has no data.
func (db *CustomDataDB) GetRoleCustomData(itemKey CustomDataEntityKey, role string) (EntityCustomData, error) {
	return db.getRoleCustomData(itemKey, role, ddbu.ReadOpts{})
}

// GetRoleCustomDataConsistent is GetRoleCustomData with a consistent read, which sees every write that landed before it, at twice the read cost.
// Example: ({group, g1, k3x}, "prim") right after a write of timer 600 -> {"timer": {Val: 600, ...}}, never the old 300
func (db *CustomDataDB) GetRoleCustomDataConsistent(itemKey CustomDataEntityKey, role string) (EntityCustomData, error) {
	return db.getRoleCustomData(itemKey, role, ddbu.ReadOpts{Consistent: true})
}

func (db *CustomDataDB) getRoleCustomData(itemKey CustomDataEntityKey, role string, opts ddbu.ReadOpts) (EntityCustomData, error) {
	if err := db.IsAuthorized(itemKey, readActions); err != nil {
		return nil, err
	}
	stored, found, err := db.items.Get(db.Ctx.Context, db.key(itemKey, role), opts)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get custom data from DynamoDB")
	}
	if !found {
		return nil, ErrNotFound
	}
	return validateAndNormalizeEntityCustomData(stored.CustomData)
}

// ListCustomData keys each map by sub-entity id, "" for the entity itself, from one Query of role's items in the entity's partition; a sub-entity not listed in subEntityIDs, that the caller cannot read, or with no item for role, is left out.
func (db *CustomDataDB) ListCustomData(entityType EntityType, entityID string, subEntityIDs []string, role string) (map[string]EntityCustomData, error) {
	readable := map[string]string{} // sort key -> sub-entity id
	for _, subEntityID := range append([]string{""}, subEntityIDs...) {
		if db.IsAuthorized(CustomDataEntityKey{EntityType: entityType, EntityID: entityID, SubEntityID: subEntityID}, readActions) == nil {
			readable[buildSortKey(role, subEntityID)] = subEntityID
		}
	}
	// The caller may read none of them, so the Query would only cost.
	if len(readable) == 0 {
		return map[string]EntityCustomData{}, nil
	}
	keyCond := expression.Key(hashKey).Equal(expression.Value(buildPartitionKey(entityType, entityID))).And(expression.Key(rangeKey).BeginsWith(role + keySeparator))
	page, err := db.items.Query(db.Ctx.Context, keyCond)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to query custom data in DynamoDB")
	}
	customDataBySubEntityID := map[string]EntityCustomData{}
	for _, stored := range page.Items {
		subEntityID, found := readable[stored.SubEntityID]
		// The Query returns role's items of every sub-entity, also what the caller may not read or did not list.
		if !found {
			continue
		}
		customData, err := validateAndNormalizeEntityCustomData(stored.CustomData)
		if err != nil {
			return nil, err
		}
		customDataBySubEntityID[subEntityID] = customData
	}
	return customDataBySubEntityID, nil
}

// CreateOrReplaceEntityCustomData writes each role's item at rev 1 whatever is stored: a failed delete can leave items on a subgroup id that is used again. newByRole names every role the entity can have.
// Example: sec#k3x left at rev 9, new {"prim": {timer}, "sec": {}, ...} -> prim#k3x holds timer, sec#k3x holds {}, both at rev 1
func (db *CustomDataDB) CreateOrReplaceEntityCustomData(itemKey CustomDataEntityKey, newByRole CustomDataByRole) error {
	if err := db.IsAuthorized(itemKey, writeActions); err != nil {
		return err
	}
	items := make([]item, 0, len(newByRole))
	for role, newCustomData := range newByRole {
		customData, err := validateAndNormalizeEntityCustomData(newCustomData)
		if err != nil {
			return err
		}
		items = append(items, db.newItem(itemKey, role, customData, 1))
	}
	if err := db.items.BatchPut(db.Ctx.Context, items); err != nil {
		return rmerror.NewRMError(err, "failed to create custom data in DynamoDB")
	}
	return nil
}

// UpdateEntityCustomDataByRole writes impliedRole's item, which holds the whole map, then every other role's copy that differs from what was read; ErrWriteConflict when that map changed since the read.
func (db *CustomDataDB) UpdateEntityCustomDataByRole(itemKey CustomDataEntityKey, impliedRole string, oldByRole, newByRole CustomDataByRole) error {
	if err := db.IsAuthorized(itemKey, writeActions); err != nil {
		return err
	}
	return db.writeEntityCustomDataByRoleAuthorized(itemKey, impliedRole, buildChangedKeysUpdate, oldByRole, newByRole)
}

// ClearEntityCustomDataByRole is UpdateEntityCustomDataByRole for the primary's clear, which members' write access does not grant; it replaces the whole map.
func (db *CustomDataDB) ClearEntityCustomDataByRole(itemKey CustomDataEntityKey, impliedRole string, oldByRole, keptByRole CustomDataByRole) error {
	if err := db.IsAuthorized(itemKey, manageActions); err != nil {
		return err
	}
	return db.writeEntityCustomDataByRoleAuthorized(itemKey, impliedRole, buildWholeMapUpdate, oldByRole, keptByRole)
}

func (db *CustomDataDB) writeEntityCustomDataByRoleAuthorized(itemKey CustomDataEntityKey, impliedRole string, buildUpdate func(oldCustomData, newCustomData EntityCustomData) expression.UpdateBuilder, oldByRole, newByRole CustomDataByRole) error {
	roles := collections.Union([]string{impliedRole}, slices.Collect(maps.Keys(oldByRole)), slices.Collect(maps.Keys(newByRole)))
	normalizedByRole := CustomDataByRole{}
	for _, role := range roles {
		customData, err := validateAndNormalizeEntityCustomData(newByRole[role])
		if err != nil {
			return err
		}
		normalizedByRole[role] = customData
	}
	rev, err := db.writeImpliedRoleCustomDataAuthorized(itemKey, impliedRole, buildUpdate, oldByRole, normalizedByRole[impliedRole])
	// rev 0: the entity has no data and gets none, so it has no copies either.
	if err != nil || rev == 0 {
		return err
	}
	// An unchanged map may be a resend after a copy write failed, so every copy is written again.
	oldImplied, existed := oldByRole[impliedRole]
	isResend := existed && reflect.DeepEqual(oldImplied, normalizedByRole[impliedRole])
	var copies []item
	for role, newCustomData := range normalizedByRole {
		oldCustomData, existed := oldByRole[role]
		isUnchanged := (existed && reflect.DeepEqual(oldCustomData, newCustomData)) || (!existed && len(newCustomData) == 0)
		// The implied role's item is written above, and an unchanged copy needs no write.
		if role == impliedRole || (isUnchanged && !isResend) {
			continue
		}
		copies = append(copies, db.newItem(itemKey, role, newCustomData, rev))
	}
	// A copy is replaced whole, so a copy a failed write left stale is repaired; it is kept as {} rather than deleted, so a late write can't recreate it.
	storedCopyIsOlder := expression.AttributeNotExists(expression.Name(revAttr)).Or(expression.Name(revAttr).LessThan(expression.Value(rev)))
	_, failed, _, err := parallel.ProcessParallel(db.Ctx.Context, copies, func(ctx context.Context, roleCopy item) (struct{}, error) {
		err := db.items.Put(ctx, roleCopy, ddbu.WriteOpts{If: storedCopyIsOlder})
		// A failed condition means a newer write already replaced this copy.
		if ddbu.IsConditionFailed(err) {
			return struct{}{}, nil
		}
		return struct{}{}, err
	})
	// A stale copy can still show a key to a role that just lost it, so the caller must know.
	if err != nil {
		return rmerror.NewRMError(errors.Join(ErrCopyNotWritten, err), fmt.Sprintf("%d custom data copies not written", len(failed)))
	}
	return nil
}

// writeImpliedRoleCustomDataAuthorized returns the item's new rev, or 0 when there is no item and nothing to store. An unchanged map still takes the lock and a new rev, so a stale read is caught and the copies can be written again.
func (db *CustomDataDB) writeImpliedRoleCustomDataAuthorized(itemKey CustomDataEntityKey, impliedRole string, buildUpdate func(oldCustomData, newCustomData EntityCustomData) expression.UpdateBuilder, oldByRole CustomDataByRole, newCustomData EntityCustomData) (int64, error) {
	oldCustomData, existed := oldByRole[impliedRole]
	var err error
	switch {
	case !existed && len(newCustomData) == 0:
		return 0, nil
	case !existed:
		err = db.items.Create(db.Ctx.Context, db.newItem(itemKey, impliedRole, newCustomData, 1))
		if err == nil {
			return 1, nil
		}
	default:
		update := buildUpdate(oldCustomData, newCustomData).Add(expression.Name(revAttr), expression.Value(1))
		var stored item
		stored, err = db.items.Update(db.Ctx.Context, db.key(itemKey, impliedRole), update, ddbu.WriteOpts{Lock: &ddbu.Lock{AttrName: customDataAttr, ReadAttr: oldCustomData}})
		if err == nil {
			return stored.Rev, nil
		}
	}
	if ddbu.IsConditionFailed(err) {
		return 0, rmerror.NewRMError(ErrWriteConflict, "custom data changed before the write")
	}
	return 0, rmerror.NewRMError(err, "failed to write custom data in DynamoDB")
}

// buildChangedKeysUpdate sets only the keys whose value differs and removes those that are gone, so a PATCH never rewrites the whole map.
func buildChangedKeysUpdate(oldCustomData, newCustomData EntityCustomData) expression.UpdateBuilder {
	var update expression.UpdateBuilder
	for key, valueWithPerms := range newCustomData {
		if oldValue, found := oldCustomData[key]; !found || !reflect.DeepEqual(oldValue, valueWithPerms) {
			update = update.Set(expression.Name(customDataAttr).AppendName(expression.Name(key)), expression.Value(valueWithPerms))
		}
	}
	for key := range oldCustomData {
		if _, kept := newCustomData[key]; !kept {
			update = update.Remove(expression.Name(customDataAttr).AppendName(expression.Name(key)))
		}
	}
	return update
}

// buildWholeMapUpdate names no key, so a clear of any size stays under DynamoDB's 4 KB expression limit.
func buildWholeMapUpdate(_, newCustomData EntityCustomData) expression.UpdateBuilder {
	return expression.Set(expression.Name(customDataAttr), expression.Value(newCustomData))
}

// DeleteEntityCustomData deletes the entity's item of each of roles, every role that can hold one; its sub-entities keep theirs, and a missing item is not an error.
func (db *CustomDataDB) DeleteEntityCustomData(itemKey CustomDataEntityKey, roles []string) error {
	if err := db.IsAuthorized(itemKey, deleteActions); err != nil {
		return err
	}
	keys := make([]ddbu.Key, 0, len(roles))
	for _, role := range roles {
		keys = append(keys, db.key(itemKey, role))
	}
	if err := db.items.BatchDelete(db.Ctx.Context, keys); err != nil {
		return rmerror.NewRMError(err, "failed to delete custom data in DynamoDB")
	}
	return nil
}

// IsAuthorized: user data has no group actions, so a user item is checked by being the caller's own.
func (db *CustomDataDB) IsAuthorized(itemKey CustomDataEntityKey, actions entityActions) error {
	switch itemKey.EntityType {
	case EntityTypeUser:
		// A user's data is open only to that user.
		if itemKey.EntityID != db.Ctx.Accessor.GetID() {
			return rmerror.NewRMError(nil, "custom data of another user")
		}
		return nil
	case EntityTypeGroup:
		// The group itself has no subgroup scope to check.
		if itemKey.SubEntityID == "" {
			return db.Ctx.IsAuthorized(actions.group, itemKey.EntityID)
		}
	default:
		// Fail closed on a type with no rule here.
		return rmerror.NewRMError(nil, fmt.Sprintf("unknown custom data entity type %q", itemKey.EntityType))
	}
	if err := db.Ctx.IsAuthorized(actions.subGroup, itemKey.EntityID); err != nil {
		return err
	}
	match, err := db.Ctx.IsConditionMatch(utils.GroupListSubEntities, itemKey.EntityID, itemKey.SubEntityID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to check subgroup scope")
	}
	if !match {
		return rmerror.NewRMError(nil, "subgroup outside the caller's scope")
	}
	return nil
}

// Example: ({group, g1, k3x}, "sub") -> {entity_id: "group#g1", sub_entity_id: "sub#k3x"}
func (db *CustomDataDB) key(itemKey CustomDataEntityKey, role string) ddbu.Key {
	return db.items.Key(buildPartitionKey(itemKey.EntityType, itemKey.EntityID), buildSortKey(role, itemKey.SubEntityID))
}

func (db *CustomDataDB) newItem(itemKey CustomDataEntityKey, role string, data EntityCustomData, rev int64) item {
	return item{EntityID: buildPartitionKey(itemKey.EntityType, itemKey.EntityID), SubEntityID: buildSortKey(role, itemKey.SubEntityID), CustomData: data, Rev: rev}
}

// Example: ("group", "g1") -> "group#g1"
func buildPartitionKey(entityType EntityType, entityID string) string {
	return string(entityType) + keySeparator + entityID
}

// Example: ("sub", "k3x") -> "sub#k3x"; ("sec", "") -> "sec#NONE"
func buildSortKey(role, subEntityID string) string {
	// The entity itself has no sub-entity id, so its items are stored as NONE.
	if subEntityID == "" {
		subEntityID = noSubEntity
	}
	return role + keySeparator + subEntityID
}

// validateAndNormalizeEntityCustomData refuses a corrupt val, and stores nil lists as [] instead of NULL.
// Example: {"timer": {Val: 300, ReadRoles: nil}} -> the same with ReadRoles []; {"timer": {Val: []byte}} -> error
func validateAndNormalizeEntityCustomData(data EntityCustomData) (EntityCustomData, error) {
	normalized := make(EntityCustomData, len(data))
	for key, valueWithPerms := range data {
		if err := ddbu.CheckJSONValue(valueWithPerms.Val); err != nil {
			return nil, rmerror.NewRMError(err, fmt.Sprintf("malformed custom data value for key %q", key))
		}
		normalized[key] = ValueWithPerms{Val: valueWithPerms.Val, Perms: Perms{ReadRoles: append([]string{}, valueWithPerms.Perms.ReadRoles...), ReadWriteRoles: append([]string{}, valueWithPerms.Perms.ReadWriteRoles...)}}
	}
	return normalized, nil
}
