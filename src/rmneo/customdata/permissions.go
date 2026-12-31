// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package customdata

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
)

// Role strings are short because every stored key carries them.
const (
	RolePrimary   = "prim"
	RoleSecondary = "sec"
	RoleSubgroup  = "sub"
	RoleUser      = "usr"
	RoleNode      = "node"
	RoleAdmin     = "ad"
)

// Caller.ManagesCustomData reads and writes every key, changes perms and clears the map.
type Caller struct {
	Role              string
	ManagesCustomData bool
}

// filterReadableEntityCustomData shows effective perms: stored {"r": ["sec"], "rw": []} on a group reads as {"r": ["prim", "sec"], "rw": ["prim"]}; a product key shows them as stored.
func filterReadableEntityCustomData(entity Entity, caller Caller, oldCustomData EntityCustomData) EntityCustomData {
	readable := EntityCustomData{}
	for key, valueWithPerms := range oldCustomData {
		if !caller.canRead(key, valueWithPerms) {
			continue
		}
		if !isReservedKey(key) {
			valueWithPerms.Perms = Perms{
				ReadRoles:      append([]string{entity.impliedRole}, valueWithPerms.Perms.ReadRoles...),
				ReadWriteRoles: append([]string{entity.impliedRole}, valueWithPerms.Perms.ReadWriteRoles...),
			}
		}
		readable[key] = valueWithPerms
	}
	return readable
}

// canRead: a role in r or rw reads; a product key is read only by the roles its lists name, even by a caller that manages custom data.
func (caller Caller) canRead(key string, valueWithPerms ValueWithPerms) bool {
	named := slices.Contains(valueWithPerms.Perms.ReadRoles, caller.Role) || slices.Contains(valueWithPerms.Perms.ReadWriteRoles, caller.Role)
	if isReservedKey(key) {
		return named
	}
	return caller.ManagesCustomData || named
}

func (caller Caller) canWrite(valueWithPerms ValueWithPerms) bool {
	return caller.ManagesCustomData || slices.Contains(valueWithPerms.Perms.ReadWriteRoles, caller.Role)
}

func (caller Caller) canManagePerms() bool {
	return caller.ManagesCustomData
}

// checkKeyChangesAllowed checks only existing keys, since any member may create a key.
func (en Entity) checkKeyChangesAllowed(caller Caller, oldCustomData EntityCustomData, patch CustomDataPatch) error {
	var denied, permsDenied []string
	for _, key := range slices.Sorted(maps.Keys(patch)) {
		existing, found := oldCustomData[key]
		if !found {
			continue
		}
		if !caller.canRead(key, existing) || !caller.canWrite(existing) {
			denied = append(denied, key)
			continue
		}
		patchKey := patch[key]
		if patchKey == nil || caller.canManagePerms() {
			continue
		}
		// Resending the stored lists, in any order, is not a change.
		oldPerms := existing.Perms
		newPerms := en.mergePatchPerms(oldPerms, patchKey.Perms)
		if !slices.Equal(newPerms.ReadRoles, oldPerms.ReadRoles) || !slices.Equal(newPerms.ReadWriteRoles, oldPerms.ReadWriteRoles) {
			permsDenied = append(permsDenied, key)
		}
	}
	if len(denied) > 0 {
		message := "Not allowed to change or delete custom data keys: " + strings.Join(denied, ", ")
		return rmerror.NewRMError(ErrWriteDenied, message).WithClientStatus(http.StatusForbidden, message)
	}
	if len(permsDenied) > 0 {
		message := "Only the primary member may change the perms of custom data keys: " + strings.Join(permsDenied, ", ")
		return rmerror.NewRMError(ErrWriteDenied, message).WithClientStatus(http.StatusForbidden, message)
	}
	return nil
}

// mergePatchPerms: an omitted list keeps base's.
func (en Entity) mergePatchPerms(base, patchPerms Perms) Perms {
	if patchPerms.ReadRoles != nil {
		base.ReadRoles = en.normalizeRoleList(patchPerms.ReadRoles)
	}
	if patchPerms.ReadWriteRoles != nil {
		base.ReadWriteRoles = en.normalizeRoleList(patchPerms.ReadWriteRoles)
	}
	return base
}

// normalizeRoleList drops the implied role and duplicates, in allowedRoles order: ["prim", "sec", "sec"] on a group -> ["sec"].
func (en Entity) normalizeRoleList(roles []string) []string {
	kept := []string{}
	for _, role := range en.allowedRoles {
		if slices.Contains(roles, role) {
			kept = append(kept, role)
		}
	}
	return kept
}
