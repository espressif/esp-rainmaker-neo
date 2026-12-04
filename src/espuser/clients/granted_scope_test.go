// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package clients_test

import (
	"github.com/espressif/esp-rainmaker-neo/src/espuser/clients"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = DescribeTable("GrantedScope narrows a metadata-document client's request and keeps every other client's whole",
	func(clientID string, allowed []string, requested, want string, wantOK bool) {
		client := clients.ClientResponse{ClientID: clientID, Scopes: allowed}
		got, ok := client.GrantedScope(requested)
		Expect(ok).To(Equal(wantOK))
		Expect(got).To(Equal(want))
	},
	Entry("a registered client's allowed request", "rm_app", []string{"openid", "email"}, "openid email", "openid email", true),
	Entry("a registered client's request with a scope it lacks (negative)", "rm_app", []string{"openid"}, "openid email", "", false),
	Entry("a registered client is never given offline_access", "rm_app", []string{"openid", "offline_access"}, "openid", "openid", true),
	Entry("a connector's scope the shared settings lack is dropped", documentURL, []string{"openid", "offline_access"}, "openid account:sessions", "openid offline_access", true),
	Entry("a connector asking nothing still gets offline_access", documentURL, []string{"openid", "offline_access"}, "", "offline_access", true),
	Entry("offline_access is not repeated", documentURL, []string{"openid", "offline_access"}, "offline_access openid", "offline_access openid", true),
	Entry("no offline_access when the shared settings withdraw it", documentURL, []string{"openid"}, "openid offline_access", "openid", true),
	Entry("nothing left to grant (negative)", documentURL, []string{"openid"}, "account:sessions", "", false),
	Entry("a connector always gets smarthome when the shared settings hold it, so consent says it controls devices", documentURL, []string{"openid", "offline_access", "smarthome"}, "openid", "openid offline_access smarthome", true),
	Entry("no smarthome when the shared settings withdraw it", documentURL, []string{"openid", "offline_access"}, "openid smarthome", "openid offline_access", true),
	Entry("a registered client is never given smarthome", "rm_app", []string{"openid", "smarthome"}, "openid", "openid", true),
)
