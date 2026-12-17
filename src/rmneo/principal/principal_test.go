// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package principal_test

import (
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/principal"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = DescribeTable("IsNode",
	func(ctx *rmngctx.RmngContext, want bool) {
		Expect(principal.IsNode(ctx)).To(Equal(want))
	},
	Entry("a node on its own session", rmngctx.NewRmngContext(node.NewNode("is-node-1")), true),
	Entry("a user", rmngctx.NewRmngContext(user.NewUser("is-node-user")), false),
	Entry("the system", rmngctx.NewRmngContext(utils.NewSystemActor()), false),
	Entry("no caller", rmngctx.NewRmngContext(nil), false),
)
