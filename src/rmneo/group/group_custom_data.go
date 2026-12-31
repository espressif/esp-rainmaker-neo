// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package group

import (
	"context"
	"errors"
	"net/http"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/custom_data_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/user_group_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/parallel"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var (
	// ErrInvalidInitialCustomData marks a create whose custom data was refused before anything was written.
	ErrInvalidInitialCustomData = errors.New("custom data of a create refused, nothing created")
	// ErrCustomDataNotSaved marks a create whose group or subgroup was written but whose custom data was not.
	ErrCustomDataNotSaved = errors.New("created without its custom data")
)

func GetCustomData(ctx *rmngctx.RmngContext, groupID, subGroupID string, keys []string) (customdata.EntityCustomData, error) {
	entity, caller, err := resolveCustomDataAccess(ctx, groupID, subGroupID)
	if err != nil {
		return nil, err
	}
	return customdata.GetCustomData(ctx, entity, caller, keys)
}

func UpdateCustomData(ctx *rmngctx.RmngContext, groupID, subGroupID string, patch customdata.CustomDataPatch) (customdata.EntityCustomData, error) {
	entity, caller, err := resolveCustomDataAccess(ctx, groupID, subGroupID)
	if err != nil {
		return nil, err
	}
	return customdata.UpdateCustomData(ctx, entity, caller, patch)
}

func ClearCustomData(ctx *rmngctx.RmngContext, groupID, subGroupID string) error {
	entity, caller, err := resolveCustomDataAccess(ctx, groupID, subGroupID)
	if err != nil {
		return err
	}
	return customdata.ClearCustomData(ctx, entity, caller)
}

// LoadCustomData runs one Query per group, in parallel, only for ?include=custom_data.
func LoadCustomData(ctx *rmngctx.RmngContext, groups []Group) error {
	byGroup, _, _, err := parallel.ProcessParallel(ctx.Context, groups, func(_ context.Context, grp Group) (map[string]customdata.EntityCustomData, error) {
		caller, ok := buildCustomDataCaller(ctx, grp.GroupID, grp.AccessType)
		if !ok {
			return nil, nil
		}
		subGroupIDs := make([]string, 0, len(grp.SubGroups))
		for _, subGroup := range grp.SubGroups {
			subGroupIDs = append(subGroupIDs, subGroup.SubGroupID)
		}
		return customdata.ListCustomData(ctx, newGroupCustomDataEntity(grp.GroupID), subGroupIDs, caller)
	})
	if err != nil {
		return err
	}
	for i := range groups {
		groups[i].CustomData = byGroup[i][""]
		for j := range groups[i].SubGroups {
			groups[i].SubGroups[j].CustomData = byGroup[i][groups[i].SubGroups[j].SubGroupID]
		}
	}
	return nil
}

func newGroupCustomDataEntity(groupID string) customdata.Entity {
	key := custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID}
	return customdata.NewEntity(key, customdata.RolePrimary, []string{customdata.RoleSecondary, customdata.RoleNode, customdata.RoleAdmin})
}

func newSubgroupCustomDataEntity(groupID, subGroupID string) customdata.Entity {
	key := custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeGroup, EntityID: groupID, SubEntityID: subGroupID}
	return customdata.NewEntity(key, customdata.RolePrimary, []string{customdata.RoleSecondary, customdata.RoleSubgroup, customdata.RoleNode, customdata.RoleAdmin})
}

// resolveCustomDataAccess answers one 404 for a device, a non-member, a subgroup-only member on the group and "NONE", so a group's existence never leaks.
func resolveCustomDataAccess(ctx *rmngctx.RmngContext, groupID, subGroupID string) (customdata.Entity, customdata.Caller, error) {
	var (
		entity   customdata.Entity
		notFound error
		access   utils.GroupAccessType
		err      error
	)
	switch subGroupID {
	case "":
		entity = newGroupCustomDataEntity(groupID)
		notFound = rmerror.NewRMError(ErrGroupAccessDenied, "no custom data access").WithClientStatus(http.StatusNotFound, "Group not found or not accessible")
		access, err = GetUserGroupAccess(ctx, groupID)
	case "NONE":
		// "NONE" is the group's own sort key, never a subgroup id.
		return customdata.Entity{}, customdata.Caller{}, rmerror.NewRMError(ErrSubGroupAccessDenied, "no custom data access").WithClientStatus(http.StatusNotFound, "Subgroup not found or not accessible")
	default:
		entity = newSubgroupCustomDataEntity(groupID, subGroupID).WithExistsCheck(func() error { return checkSubgroupExists(ctx, groupID, subGroupID) })
		notFound = rmerror.NewRMError(ErrSubGroupAccessDenied, "no custom data access").WithClientStatus(http.StatusNotFound, "Subgroup not found or not accessible")
		access, err = GetUserSubGroupAccess(ctx, groupID, subGroupID)
	}
	if errors.Is(err, user_group_db.ErrUserGroupNotFound) {
		return customdata.Entity{}, customdata.Caller{}, notFound
	}
	if err != nil {
		return customdata.Entity{}, customdata.Caller{}, rmerror.NewRMError(err, "failed to read the caller's membership")
	}
	caller, ok := buildCustomDataCaller(ctx, groupID, access)
	if !ok {
		return customdata.Entity{}, customdata.Caller{}, notFound
	}
	return entity, caller, nil
}

// checkSubgroupExists is needed because a primary's or secondary's membership covers every subgroup id, existing or not.
func checkSubgroupExists(ctx *rmngctx.RmngContext, groupID, subGroupID string) error {
	exists, err := IsSubGroup(ctx, groupID, subGroupID)
	if err != nil {
		return rmerror.NewRMError(err, "failed to check the subgroup")
	}
	if !exists {
		return rmerror.NewRMError(ErrSubGroupAccessDenied, "subgroup not in db").WithClientStatus(http.StatusNotFound, "Subgroup not found or not accessible")
	}
	return nil
}

// customDataRoles has no entry for a device.
var customDataRoles = map[utils.GroupAccessType]string{
	utils.GroupPrimaryAccess:   customdata.RolePrimary,
	utils.GroupSecondaryAccess: customdata.RoleSecondary,
	utils.GroupSubEntityAccess: customdata.RoleSubgroup,
}

// buildCustomDataCaller returns ok false for a device, which has no role.
func buildCustomDataCaller(ctx *rmngctx.RmngContext, groupID string, access utils.GroupAccessType) (customdata.Caller, bool) {
	role, ok := customDataRoles[access]
	return customdata.Caller{Role: role, ManagesCustomData: ctx.IsAuthorized(utils.GroupManageCustomData, groupID) == nil}, ok
}
