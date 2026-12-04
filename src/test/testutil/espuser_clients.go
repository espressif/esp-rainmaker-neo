// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package test_utils

import (
	"context"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/clients"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/oauth_clients_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/onsi/gomega"
)

// SeedCIMDClientSettings writes the shared settings row every metadata-document client gets, allowing scopes and resource, which is also its default.
func SeedCIMDClientSettings(scopes []string, resource string) {
	db := oauth_clients_db.NewOAuthClientsDB(rmngctx.NewRmngContextWithCtx(context.Background(), nil))
	gomega.Expect(db.CreateClient(&oauth_clients_db.OAuthClientEntry{
		ClientID: clients.CIMDClientSettingsID, ClientName: "CIMD client settings", ClientType: oauth_clients_db.ClientTypePublic,
		Scopes: scopes, RequirePKCE: utils.Ptr(true), AllowedResources: []string{resource}, DefaultResource: resource,
	})).To(gomega.Succeed())
}
