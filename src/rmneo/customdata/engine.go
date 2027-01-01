// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package customdata is custom data: small keys on a group, a subgroup or a user, each holding a value with perms naming the roles that may read and write it. The group and user services decide who the Caller is and call the operations here, which run the perms checks (permissions.go) and read and write rmng-custom-data. See docs/en/specs/custom-data.md.
package customdata

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/custom_data_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/jsonutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// MaxBytes caps a request body and the stored map a request would produce.
const MaxBytes = 64 * 1024

// maxWriteAttempts is one eventual read and two consistent retries: one for a stale first read, one for a racing write.
const maxWriteAttempts = 3

// reservedPrefix marks the product's keys, which members never create, change or delete.
const reservedPrefix = "_"

// maxKeysPerRequest keeps an update expression under DynamoDB's 4 KB limit.
const (
	maxKeysPerRequest = 200
	maxValDepth       = 28 // DynamoDB nests an item 32 levels deep, and custom_data, the key and v take some of them
)

const (
	opMerge   = "merge"
	opReplace = "replace"
)

var validKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var (
	errInvalidCustomData = errors.New("invalid custom data")
	ErrWriteDenied       = errors.New("custom data write denied")
	ErrTooLarge          = errors.New("custom data exceeds the size limit")
	ErrConflict          = errors.New("custom data kept changing while saving")
)

type Entity struct {
	key          custom_data_db.CustomDataEntityKey
	impliedRole  string   // always allowed, never stored
	allowedRoles []string // roles r and rw may name
	existsCheck  func() error
}

// NewEntity is called by the service that owns the entity type (group, user), which knows its roles.
func NewEntity(key custom_data_db.CustomDataEntityKey, impliedRole string, allowedRoles []string) Entity {
	return Entity{key: key, impliedRole: impliedRole, allowedRoles: allowedRoles}
}

// WithExistsCheck adds a check run only when the entity has no item, so a missing entity answers 404 instead of reading as {}.
func (en Entity) WithExistsCheck(check func() error) Entity {
	en.existsCheck = check
	return en
}

type Perms struct {
	ReadRoles      []string `json:"r"`
	ReadWriteRoles []string `json:"rw"`
}

// Op is request-only and never stored.
type ValueWithPerms struct {
	Val   json.RawMessage `json:"v"`
	Perms Perms           `json:"p"`
	Op    string          `json:"op,omitempty"`
}

type EntityCustomData map[string]ValueWithPerms

// A nil patch key deletes its key.
type CustomDataPatch map[string]*ValueWithPerms

// UnmarshalJSON refuses unknown fields in a patch key and in its p, since the request body itself is decoded leniently.
// Example: {"v": 300, "p": {"r": ["sec"]}} -> {Val: 300, Perms: {ReadRoles: [sec]}}; {"v": 300, "x": 1} -> error
func (v *ValueWithPerms) UnmarshalJSON(data []byte) error {
	type plain ValueWithPerms
	return jsonutil.DecodeStrict(data, (*plain)(v))
}

func CheckRequestBodySize(body string) error {
	if len(body) <= MaxBytes {
		return nil
	}
	message := fmt.Sprintf("Request body is %d bytes, over the %d KB limit", len(body), MaxBytes/1024)
	return rmerror.NewRMError(nil, "custom data request too large").WithClientStatus(http.StatusRequestEntityTooLarge, message)
}

// GetCustomData reads only the caller's role item, only keys when given; no item reads as {}.
func GetCustomData(ctx *rmngctx.RmngContext, entity Entity, caller Caller, keys []string) (EntityCustomData, error) {
	roleCustomData, err := custom_data_db.NewCustomDataDB(ctx).GetRoleCustomData(entity.key, caller.Role)
	if errors.Is(err, custom_data_db.ErrNotFound) {
		err = entity.checkExists()
	}
	if err != nil {
		return nil, rmerror.NewRMError(err, "Failed to read custom data")
	}
	customData, err := fromDBEntityCustomData(roleCustomData)
	if err != nil {
		return nil, err
	}
	// The implied role's item also holds the _ keys that role may not read.
	readable := filterReadableEntityCustomData(entity, caller, customData)
	if len(keys) > 0 {
		maps.DeleteFunc(readable, func(key string, _ ValueWithPerms) bool { return !slices.Contains(keys, key) })
	}
	return readable, nil
}

// ListCustomData returns what caller may read by sub-entity id, "" for the entity itself, from one Query of its role's items.
func ListCustomData(ctx *rmngctx.RmngContext, entity Entity, subEntityIDs []string, caller Caller) (map[string]EntityCustomData, error) {
	customDataBySubEntityID, err := custom_data_db.NewCustomDataDB(ctx).ListCustomData(entity.key.EntityType, entity.key.EntityID, subEntityIDs, caller.Role)
	if err != nil {
		return nil, rmerror.NewRMError(err, "Failed to list custom data")
	}
	readable := map[string]EntityCustomData{}
	for subEntityID, roleCustomData := range customDataBySubEntityID {
		customData, err := fromDBEntityCustomData(roleCustomData)
		if err != nil {
			return nil, err
		}
		// An entity and its sub-entities share the implied role, the only part of entity the filter uses.
		readable[subEntityID] = filterReadableEntityCustomData(entity, caller, customData)
	}
	return readable, nil
}

// ValidateInitialCustomData reads nothing, so a create runs it before writing its row.
// Example: {"theme": {"v": "dark"}} -> nil; {"_plan": {"v": "pro"}} -> 400
func ValidateInitialCustomData(entity Entity, creator Caller, patch CustomDataPatch) error {
	if err := validatePatch(entity, creator, nil, patch); err != nil {
		return rmerror.NewRMError(err, "initial custom data refused")
	}
	return checkEntityCustomDataSize(applyPatch(entity, creator, nil, patch))
}

// CreateInitialCustomData writes every role's item, {} for a role that reads no key, so a subgroup on a reused id keeps nothing a failed delete left.
// Example: (g1, prim, {"theme": {"v": "dark"}}) -> prim#NONE and sec#NONE hold theme, node#NONE and ad#NONE hold {}
func CreateInitialCustomData(ctx *rmngctx.RmngContext, entity Entity, creator Caller, patch CustomDataPatch) error {
	newCustomDataByRole, err := entity.splitByRole(applyPatch(entity, creator, nil, patch))
	if err != nil {
		return err
	}
	if err := custom_data_db.NewCustomDataDB(ctx).CreateOrReplaceEntityCustomData(entity.key, newCustomDataByRole); err != nil {
		return rmerror.NewRMError(err, "Failed to create custom data")
	}
	return nil
}

// UpdateCustomData writes the implied role's item, locked on its map as read, then each role copy the patch changes.
func UpdateCustomData(ctx *rmngctx.RmngContext, entity Entity, caller Caller, patch CustomDataPatch) (EntityCustomData, error) {
	if patch == nil {
		message := "custom_data is required"
		return nil, rmerror.NewRMError(errInvalidCustomData, message).WithClientStatus(http.StatusBadRequest, message)
	}
	db := custom_data_db.NewCustomDataDB(ctx)
	var newCustomData EntityCustomData
	err := retryOnWriteConflict(db, "saving", func(read readRoleCustomData, attempt int) error {
		oldCustomDataByRole, changed, err := prepareChange(entity, caller, patch, read)
		if err != nil {
			return err
		}
		// A conflict, then no item: the entity's data was deleted meanwhile, so the write must not recreate it.
		if _, found := oldCustomDataByRole[entity.impliedRole]; !found && attempt > 1 {
			return rmerror.NewRMError(custom_data_db.ErrNotFound, "custom data item gone before the write").WithClientStatus(http.StatusNotFound, "Not found or not accessible")
		}
		newCustomData = changed
		// A request that names no key has nothing to save.
		if len(patch) == 0 {
			return nil
		}
		newCustomDataByRole, err := entity.splitByRole(newCustomData)
		if err != nil {
			return err
		}
		return db.UpdateEntityCustomDataByRole(entity.key, entity.impliedRole, oldCustomDataByRole, newCustomDataByRole)
	})
	if err != nil {
		return nil, rmerror.NewRMError(err, "Failed to update custom data")
	}
	return filterReadableEntityCustomData(entity, caller, newCustomData), nil
}

// ClearCustomData keeps the product's keys.
func ClearCustomData(ctx *rmngctx.RmngContext, entity Entity, caller Caller) error {
	if !caller.ManagesCustomData {
		message := "Only the primary member may clear custom data"
		return rmerror.NewRMError(ErrWriteDenied, message).WithClientStatus(http.StatusForbidden, message)
	}
	db := custom_data_db.NewCustomDataDB(ctx)
	// Clear locks too, so it keeps a _ key that admin adds meanwhile.
	err := retryOnWriteConflict(db, "clearing", func(read readRoleCustomData, _ int) error {
		oldCustomDataByRole, oldCustomData, err := loadEntityCustomData(entity, read)
		if err != nil {
			return err
		}
		kept := EntityCustomData{}
		for key, valueWithPerms := range oldCustomData {
			// The product's keys survive a clear.
			if isReservedKey(key) {
				kept[key] = valueWithPerms
			}
		}
		keptByRole, err := entity.splitByRole(kept)
		if err != nil {
			return err
		}
		return db.ClearEntityCustomDataByRole(entity.key, entity.impliedRole, oldCustomDataByRole, keptByRole)
	})
	if err != nil {
		return rmerror.NewRMError(err, "Failed to clear custom data")
	}
	return nil
}

type readRoleCustomData func(itemKey custom_data_db.CustomDataEntityKey, role string) (custom_data_db.EntityCustomData, error)

// retryOnWriteConflict reads eventually first, at half the cost: a stale map fails the write's lock like a racing write does.
// Example: tryWrite conflicts once -> runs again and returns nil; conflicts 3 times -> 409
func retryOnWriteConflict(db *custom_data_db.CustomDataDB, action string, tryWrite func(read readRoleCustomData, attempt int) error) error {
	var err error
	for attempt := 1; attempt <= maxWriteAttempts; attempt++ {
		read := db.GetRoleCustomData
		// A retry must see the write it conflicted with.
		if attempt > 1 {
			read = db.GetRoleCustomDataConsistent
		}
		err = tryWrite(read, attempt)
		// The implied role's item is saved, so the client must send it again to repair the copies.
		if errors.Is(err, custom_data_db.ErrCopyNotWritten) {
			return rmerror.NewRMError(err, "custom data copy left stale").WithClientStatus(http.StatusInternalServerError, "Custom data was saved, but some members may still see the old data. Send it again.")
		}
		// Saved, or an error a retry cannot fix.
		if !errors.Is(err, custom_data_db.ErrWriteConflict) {
			return err
		}
	}
	message := fmt.Sprintf("Custom data changed while %s; send the request again", action)
	return rmerror.NewRMError(errors.Join(ErrConflict, err), "custom data changed on every try").WithClientStatus(http.StatusConflict, message)
}

// DeleteCustomData deletes the item of every role the entity can have, with the entity itself.
func DeleteCustomData(ctx *rmngctx.RmngContext, entity Entity) error {
	return custom_data_db.NewCustomDataDB(ctx).DeleteEntityCustomData(entity.key, entity.roles())
}

// loadEntityCustomData builds the old copies from the implied role's map, so a write reads one item.
func loadEntityCustomData(entity Entity, read readRoleCustomData) (oldCustomDataByRole custom_data_db.CustomDataByRole, oldCustomData EntityCustomData, err error) {
	stored, err := read(entity.key, entity.impliedRole)
	if errors.Is(err, custom_data_db.ErrNotFound) {
		return custom_data_db.CustomDataByRole{}, EntityCustomData{}, entity.checkExists()
	}
	if err != nil {
		return nil, nil, rmerror.NewRMError(err, "Failed to read custom data")
	}
	oldCustomData, err = fromDBEntityCustomData(stored)
	if err != nil {
		return nil, nil, err
	}
	oldCustomDataByRole, err = entity.splitByRole(oldCustomData)
	return oldCustomDataByRole, oldCustomData, err
}

func (en Entity) checkExists() error {
	if en.existsCheck == nil {
		return nil
	}
	if err := en.existsCheck(); err != nil {
		return rmerror.NewRMError(err, "custom data entity does not exist")
	}
	return nil
}

// roles is every role that can hold an item of the entity.
// Example: a group -> ["prim", "sec", "node", "ad"]
func (en Entity) roles() []string {
	return append([]string{en.impliedRole}, en.allowedRoles...)
}

// splitByRole gives the implied role the whole map, every other role the keys whose lists name it, and ad also the _ keys.
// Example: {"a": r [sec], "_b": r []} on a group -> {"prim": {"a", "_b"}, "sec": {"a"}, "node": {}, "ad": {"_b"}}
func (en Entity) splitByRole(customData EntityCustomData) (custom_data_db.CustomDataByRole, error) {
	stored, err := toDBEntityCustomData(customData)
	if err != nil {
		return nil, err
	}
	customDataByRole := custom_data_db.CustomDataByRole{}
	for _, role := range en.roles() {
		roleCustomData := custom_data_db.EntityCustomData{}
		for key, valueWithPerms := range customData {
			named := slices.Contains(valueWithPerms.Perms.ReadRoles, role) || slices.Contains(valueWithPerms.Perms.ReadWriteRoles, role)
			if role == en.impliedRole || named || (role == RoleAdmin && isReservedKey(key)) {
				roleCustomData[key] = stored[key]
			}
		}
		customDataByRole[role] = roleCustomData
	}
	return customDataByRole, nil
}

// Example: {"timer": {Val: 300}} with Val a float64 -> {"timer": {Val: 300}} with Val raw JSON
func fromDBEntityCustomData(stored custom_data_db.EntityCustomData) (EntityCustomData, error) {
	data := make(EntityCustomData, len(stored))
	for key, valueWithPerms := range stored {
		val, err := json.Marshal(valueWithPerms.Val)
		if err != nil {
			return nil, rmerror.NewRMError(err, fmt.Sprintf("Failed to encode custom data key %q", key))
		}
		data[key] = ValueWithPerms{Val: val, Perms: Perms(valueWithPerms.Perms)}
	}
	return data, nil
}

// Example: {"timer": {Val: 300}} with Val raw JSON -> {"timer": {Val: 300}} with Val a float64
func toDBEntityCustomData(data EntityCustomData) (custom_data_db.EntityCustomData, error) {
	stored := make(custom_data_db.EntityCustomData, len(data))
	for key, valueWithPerms := range data {
		var val any
		if err := json.Unmarshal(valueWithPerms.Val, &val); err != nil {
			return nil, rmerror.NewRMError(err, fmt.Sprintf("Failed to decode custom data key %q", key))
		}
		stored[key] = custom_data_db.ValueWithPerms{Val: val, Perms: custom_data_db.Perms(valueWithPerms.Perms)}
	}
	return stored, nil
}

// prepareChange reads the map and runs every check on it, so a refused request writes nothing.
func prepareChange(entity Entity, caller Caller, patch CustomDataPatch, read readRoleCustomData) (oldCustomDataByRole custom_data_db.CustomDataByRole, newCustomData EntityCustomData, err error) {
	oldCustomDataByRole, oldCustomData, err := loadEntityCustomData(entity, read)
	if err != nil {
		return nil, nil, err
	}
	if err := validatePatch(entity, caller, oldCustomData, patch); err != nil {
		return nil, nil, rmerror.NewRMError(err, "custom data patch refused")
	}
	newCustomData = applyPatch(entity, caller, oldCustomData, patch)
	if err := checkEntityCustomDataSize(newCustomData); err != nil {
		return nil, nil, rmerror.NewRMError(err, "custom data too large")
	}
	return oldCustomDataByRole, newCustomData, nil
}

// validatePatch rejects the whole request on one failure; oldCustomData is empty when the entity has no item.
func validatePatch(entity Entity, caller Caller, oldCustomData EntityCustomData, patch CustomDataPatch) error {
	if err := entity.validatePatchKeys(patch); err != nil {
		return rmerror.NewRMError(err, "invalid custom data patch")
	}
	return entity.checkKeyChangesAllowed(caller, oldCustomData, patch)
}

func (en Entity) validatePatchKeys(patch CustomDataPatch) error {
	if len(patch) > maxKeysPerRequest {
		message := fmt.Sprintf("A request may name at most %d keys; send the rest in another request", maxKeysPerRequest)
		return rmerror.NewRMError(errInvalidCustomData, message).WithClientStatus(http.StatusBadRequest, message)
	}
	for key, patchKey := range patch {
		if !validKeyPattern.MatchString(key) {
			message := fmt.Sprintf("key %q must match %s", key, validKeyPattern)
			return rmerror.NewRMError(errInvalidCustomData, message).WithClientStatus(http.StatusBadRequest, message)
		}
		if isReservedKey(key) {
			message := fmt.Sprintf("key %q is reserved: keys starting with %q belong to the product", key, reservedPrefix)
			return rmerror.NewRMError(errInvalidCustomData, message).WithClientStatus(http.StatusBadRequest, message)
		}
		if patchKey == nil {
			continue
		}
		if patchKey.Val == nil {
			message := fmt.Sprintf("key %q has no v", key)
			return rmerror.NewRMError(errInvalidCustomData, message).WithClientStatus(http.StatusBadRequest, message)
		}
		if jsonutil.MeasureNestingDepth(patchKey.Val) > maxValDepth {
			message := fmt.Sprintf("key %q has a value nested deeper than %d levels", key, maxValDepth)
			return rmerror.NewRMError(errInvalidCustomData, message).WithClientStatus(http.StatusBadRequest, message)
		}
		var decoded any
		err := json.Unmarshal(patchKey.Val, &decoded)
		if err == nil {
			err = dynamodbutil.CheckJSONValue(decoded)
		}
		// Checked here so the client gets a 400, not a failed write.
		if err != nil {
			message := fmt.Sprintf("key %q has a value that cannot be stored: a number must be from 1e-130 to below 1e126, and a field name may not be empty", key)
			return rmerror.NewRMError(errors.Join(errInvalidCustomData, err), message).WithClientStatus(http.StatusBadRequest, message)
		}
		if patchKey.Op != "" && patchKey.Op != opMerge && patchKey.Op != opReplace {
			message := fmt.Sprintf("key %q has op %q; use %q or %q", key, patchKey.Op, opMerge, opReplace)
			return rmerror.NewRMError(errInvalidCustomData, message).WithClientStatus(http.StatusBadRequest, message)
		}
		for _, role := range slices.Concat(patchKey.Perms.ReadRoles, patchKey.Perms.ReadWriteRoles) {
			if role != en.impliedRole && !slices.Contains(en.allowedRoles, role) {
				message := fmt.Sprintf("key %q: role %q may not be named here", key, role)
				return rmerror.NewRMError(errInvalidCustomData, message).WithClientStatus(http.StatusBadRequest, message)
			}
		}
	}
	return nil
}

// Example: "_plan" -> true; "timer" -> false
func isReservedKey(key string) bool {
	return strings.HasPrefix(key, reservedPrefix)
}

// applyPatch assumes validatePatch passed; a named key missing from the result was deleted.
func applyPatch(entity Entity, caller Caller, oldCustomData EntityCustomData, patch CustomDataPatch) EntityCustomData {
	newCustomData := make(EntityCustomData, len(oldCustomData)+len(patch))
	maps.Copy(newCustomData, oldCustomData)
	for key, patchKey := range patch {
		oldValue, found := oldCustomData[key]
		switch {
		case patchKey == nil:
			delete(newCustomData, key)
		case !found:
			// A new key: an omitted r is every allowed role but node and ad, which a writer must name; an omitted rw is the writer's role.
			memberRoles := slices.DeleteFunc(slices.Clone(entity.allowedRoles), func(role string) bool { return role == RoleNode || role == RoleAdmin })
			defaults := Perms{ReadRoles: entity.normalizeRoleList(memberRoles), ReadWriteRoles: entity.normalizeRoleList([]string{caller.Role})}
			newCustomData[key] = ValueWithPerms{Val: patchKey.Val, Perms: entity.mergePatchPerms(defaults, patchKey.Perms)}
		case patchKey.Op == opReplace:
			newCustomData[key] = ValueWithPerms{Val: patchKey.Val, Perms: entity.mergePatchPerms(oldValue.Perms, patchKey.Perms)}
		default:
			newCustomData[key] = ValueWithPerms{Val: jsonutil.MergePatch(oldValue.Val, patchKey.Val), Perms: entity.mergePatchPerms(oldValue.Perms, patchKey.Perms)}
		}
	}
	return newCustomData
}

// checkEntityCustomDataSize caps the whole map, which the implied role's item holds, so every other role's item, a part of it, stays under the cap too.
func checkEntityCustomDataSize(newCustomData EntityCustomData) error {
	encoded, err := json.Marshal(newCustomData)
	if err != nil {
		return rmerror.NewRMError(err, "Failed to encode custom data")
	}
	if len(encoded) <= MaxBytes {
		return nil
	}
	message := fmt.Sprintf("Custom data is over the %d KB limit", MaxBytes/1024)
	return rmerror.NewRMError(ErrTooLarge, message).WithClientStatus(http.StatusRequestEntityTooLarge, message)
}
