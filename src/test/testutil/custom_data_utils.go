// SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package test_utils

import (
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/custom_data_db"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// CustomDataItemsByRole reads every role item of one entity through db; a role with no item is left out.
func CustomDataItemsByRole(db *custom_data_db.CustomDataDB, itemKey custom_data_db.CustomDataEntityKey) custom_data_db.CustomDataByRole {
	GinkgoHelper()
	byRole := custom_data_db.CustomDataByRole{}
	for _, role := range []string{customdata.RolePrimary, customdata.RoleSecondary, customdata.RoleSubgroup, customdata.RoleUser, customdata.RoleNode, customdata.RoleAdmin} {
		customData, err := db.GetRoleCustomData(itemKey, role)
		if errors.Is(err, custom_data_db.ErrNotFound) {
			continue
		}
		Expect(err).NotTo(HaveOccurred())
		byRole[role] = customData
	}
	return byRole
}
