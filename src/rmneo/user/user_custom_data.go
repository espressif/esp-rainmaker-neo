// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package user

import (
	"net/http"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/custom_data_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func GetCustomData(ctx *rmngctx.RmngContext, keys []string) (customdata.EntityCustomData, error) {
	entity, err := resolveOwnCustomDataAccess(ctx)
	if err != nil {
		return nil, err
	}
	return customdata.GetCustomData(ctx, entity, ownCustomDataCaller, keys)
}

func UpdateCustomData(ctx *rmngctx.RmngContext, patch customdata.CustomDataPatch) (customdata.EntityCustomData, error) {
	entity, err := resolveOwnCustomDataAccess(ctx)
	if err != nil {
		return nil, err
	}
	return customdata.UpdateCustomData(ctx, entity, ownCustomDataCaller, patch)
}

func ClearCustomData(ctx *rmngctx.RmngContext) error {
	entity, err := resolveOwnCustomDataAccess(ctx)
	if err != nil {
		return err
	}
	return customdata.ClearCustomData(ctx, entity, ownCustomDataCaller)
}

// ownCustomDataCaller reads and writes every key of the user's own data.
var ownCustomDataCaller = customdata.Caller{Role: customdata.RoleUser, ManagesCustomData: true}

// resolveOwnCustomDataAccess refuses a device, which also signs API requests and whose id would name an item of its own.
func resolveOwnCustomDataAccess(ctx *rmngctx.RmngContext) (customdata.Entity, error) {
	signedInUser, isUser := ctx.GetAccessor().(*User)
	if !isUser {
		message := "Only a signed-in user has user custom data"
		return customdata.Entity{}, rmerror.NewRMError(nil, "user custom data caller is not a user").WithClientStatus(http.StatusForbidden, message)
	}
	key := custom_data_db.CustomDataEntityKey{EntityType: custom_data_db.EntityTypeUser, EntityID: signedInUser.GetID()}
	return customdata.NewEntity(key, customdata.RoleUser, []string{customdata.RoleAdmin}), nil
}
