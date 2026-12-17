// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/assoc_request_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/node"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var _ = Describe("association requests", func() {
	const requestID = "req-1"
	systemCtx := func() *rmngctx.RmngContext { return rmngctx.NewRmngContext(utils.NewSystemActor()) }
	get := func() *node.AssocRequest {
		entry, err := node.GetAssocRequest(systemCtx(), requestID)
		Expect(err).NotTo(HaveOccurred())
		return entry
	}

	BeforeEach(func() {
		test_utils.TestSetup()
	})

	It("takes a request from initiate through verify to its delete", func() {
		Expect(node.CreateAssocRequest(systemCtx(), requestID, "challenge", "u1", "g1", true)).To(Succeed())
		Expect(node.CheckAssocRequestForVerify(get())).To(Succeed())
		Expect(node.CheckAssocRequestForConfirm(get())).NotTo(Succeed())

		Expect(node.MarkAssocRequestVerified(systemCtx(), requestID, "n1", "m1")).To(Succeed())
		verified := get()
		Expect(verified).To(HaveField("NodeID", "n1"))
		Expect(verified).To(HaveField("MatterNodeID", "m1"))
		Expect(node.CheckAssocRequestForConfirm(verified)).To(Succeed())
		Expect(node.CheckAssocRequestForVerify(verified)).NotTo(Succeed())

		Expect(node.DeleteAssocRequest(systemCtx(), requestID)).To(Succeed())
		Expect(get()).To(BeNil())
	})

	It("refuses an expired request and one with no expiry", func() {
		expired := &node.AssocRequest{Status: assoc_request_db.AssocStatusPending, ExpirationTime: time.Now().Add(-time.Second).Unix()}
		Expect(node.CheckAssocRequestForVerify(expired)).NotTo(Succeed())
		Expect(node.CheckAssocRequestForVerify(&node.AssocRequest{Status: assoc_request_db.AssocStatusPending})).NotTo(Succeed())
	})

	It("deletes a request that is already gone", func() {
		Expect(node.DeleteAssocRequest(systemCtx(), requestID)).To(Succeed())
	})
})
