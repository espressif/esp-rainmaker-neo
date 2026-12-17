// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package sharing_request_db_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/sharing_request_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestSharingRequestDB(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "SharingRequestDB Suite")
}

var _ = Describe("SharingRequestDB", func() {
	// A Query returns at most 1 MB regardless of Limit; MaxPageItems stands in for that cap.
	It("returns every sharing request addressed to a user across several DynamoDB pages", func() {
		const (
			userID  = "paginated-user"
			groupID = "grp001"
		)
		test_utils.TestSetup()
		mockDB := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		mockDB.MaxPageItems = 3
		DeferCleanup(func() { mockDB.MaxPageItems = 0 })

		ctx := rmngctx.NewRmngContext(user.NewUser(userID))
		ctx.SetAllowMultiple(utils.GetGroupPermissions(utils.GroupPrimaryAccess), groupID)
		sharingDB := sharing_request_db.NewSharingRequestDB(ctx)
		for range 10 {
			_, err := sharingDB.CreateSharingRequest(userID, "", groupID, "", string(utils.GroupSecondaryAccess), "primary@example.com", "")
			Expect(err).ToNot(HaveOccurred())
		}

		entries, err := sharingDB.GetMySharingRequests()
		Expect(err).ToNot(HaveOccurred())
		Expect(entries).To(HaveLen(10))
	})

	Describe("WithdrawGroupSharingRequest", func() {
		const groupID = "grp-withdraw"
		var sharer *rmngctx.RmngContext

		BeforeEach(func() {
			test_utils.TestSetup()
			sharer = rmngctx.NewRmngContext(user.NewUser("sharer"))
			sharer.SetAllowMultiple(utils.GetGroupPermissions(utils.GroupPrimaryAccess), groupID)
		})

		// The request ID is a filter on the by-group index, not a key, so a match can sit on any page.
		It("finds and withdraws a request on any page of the group's index", func() {
			mockDB := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
			mockDB.MaxPageItems = 3
			DeferCleanup(func() { mockDB.MaxPageItems = 0 })

			sharingDB := sharing_request_db.NewSharingRequestDB(sharer)
			requestIDs := make([]string, 0, 10)
			for i := range 10 {
				id, err := sharingDB.CreateSharingRequest(fmt.Sprintf("invitee-%02d", i), "", groupID, "", string(utils.GroupSecondaryAccess), "sharer@example.com", "")
				Expect(err).ToNot(HaveOccurred())
				requestIDs = append(requestIDs, id)
			}

			// The mock sorts equal index keys by user_id, and the zero-padded invitee IDs make that creation order, so withdrawing the newest first puts the first target past page 1.
			for _, id := range slices.Backward(requestIDs) {
				Expect(sharingDB.WithdrawGroupSharingRequest(groupID, id)).To(Succeed())
			}
			page, err := sharingDB.ListGroupSharingRequests(groupID, "", "", 0, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(page.Entries).To(BeEmpty())
		})

		It("refuses a caller without share permission on the group and leaves the request in place", func() {
			id, err := sharing_request_db.NewSharingRequestDB(sharer).CreateSharingRequest("invitee", "", groupID, "", string(utils.GroupSecondaryAccess), "sharer@example.com", "")
			Expect(err).ToNot(HaveOccurred())

			secondary := rmngctx.NewRmngContext(user.NewUser("secondary"))
			secondary.SetAllowMultiple(utils.GetGroupPermissions(utils.GroupSecondaryAccess), groupID)
			err = sharing_request_db.NewSharingRequestDB(secondary).WithdrawGroupSharingRequest(groupID, id)
			Expect(errors.Is(err, sharing_request_db.ErrWithdrawForbidden)).To(BeTrue(), "got %v", err)

			received, err := sharing_request_db.NewSharingRequestDB(rmngctx.NewRmngContext(user.NewUser("invitee"))).GetMySharingRequests()
			Expect(err).ToNot(HaveOccurred())
			Expect(received).To(HaveLen(1))
		})
	})
})
