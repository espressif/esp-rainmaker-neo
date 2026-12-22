// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claimant_quota_db_test

import (
	"errors"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ddbu "github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/claimant_quota_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

func TestClaimantQuotasDB(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ClaimantQuotasDB Suite")
}

var _ = Describe("ClaimantQuotasDB", func() {
	var quotaDB *claimant_quota_db.ClaimantQuotasDB

	const (
		testClaimantID  = "claimant-user-1"
		otherClaimantID = "claimant-user-2"
	)

	deniedDB := func() *claimant_quota_db.ClaimantQuotasDB {
		return claimant_quota_db.NewClaimantQuotasDB(rmngctx.NewRmngContext(user.NewUser(testClaimantID)))
	}

	BeforeEach(func() {
		testCtx := rmngctx.NewRmngContext(user.NewUser(testClaimantID))
		testCtx.SetAllow(utils.NodeAdminListClaimantQuotas, "*")
		testCtx.SetAllow(utils.NodeAdminGetClaimantQuota, "*")
		testCtx.SetAllow(utils.NodeAdminWriteClaimantQuota, "*")

		test_utils.TestSetup()
		quotaDB = claimant_quota_db.NewClaimantQuotasDB(testCtx)
	})

	Describe("GetClaimantQuota", func() {
		It("should return nil when no override is set", func() {
			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).To(BeNil())
		})

		It("should fail without NodeAdminGetClaimantQuota permission", func() {
			_, err := deniedDB().GetClaimantQuota(testClaimantID)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("CreateClaimantQuota", func() {
		It("should store the override and stamp updated_at", func() {
			created, err := quotaDB.CreateClaimantQuota(testClaimantID, 50)
			Expect(err).NotTo(HaveOccurred())
			Expect(created.UpdatedAt).NotTo(BeZero())
			Expect(created.ClaimantID).To(Equal(testClaimantID))
			Expect(created.MaxNodes).To(Equal(50))

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			test_utils.AssertNormalizedEqual(created, entry)
		})

		It("should report ErrClaimantQuotaExists and keep the existing override", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, 50)
			Expect(err).NotTo(HaveOccurred())

			_, err = quotaDB.CreateClaimantQuota(testClaimantID, 5)
			Expect(errors.Is(err, claimant_quota_db.ErrClaimantQuotaExists)).To(BeTrue())

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry.MaxNodes).To(Equal(50))
		})

		It("should keep overrides isolated per claimant", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, 50)
			Expect(err).NotTo(HaveOccurred())

			entry, err := quotaDB.GetClaimantQuota(otherClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).To(BeNil())
		})

		It("should store a zero override", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, 0)
			Expect(err).NotTo(HaveOccurred())

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).NotTo(BeNil())
			Expect(entry.MaxNodes).To(BeZero())
		})

		It("should accept a max_nodes at the limit and reject one above it", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, claimant_quota_db.MaxNodesLimit+1)
			Expect(err).To(HaveOccurred())

			entry, err := quotaDB.CreateClaimantQuota(testClaimantID, claimant_quota_db.MaxNodesLimit)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry.MaxNodes).To(Equal(claimant_quota_db.MaxNodesLimit))
		})

		It("should reject a negative max_nodes", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, -1)
			Expect(err).To(HaveOccurred())

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).To(BeNil())
		})

		It("should reject an empty claimant_id", func() {
			_, err := quotaDB.CreateClaimantQuota("", 10)
			Expect(err).To(HaveOccurred())
		})

		It("should fail without NodeAdminWriteClaimantQuota permission", func() {
			_, err := deniedDB().CreateClaimantQuota(testClaimantID, 10)
			Expect(err).To(HaveOccurred())

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).To(BeNil())
		})
	})

	Describe("UpdateClaimantQuota", func() {
		It("should change an existing override", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, 50)
			Expect(err).NotTo(HaveOccurred())

			updated, err := quotaDB.UpdateClaimantQuota(testClaimantID, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.UpdatedAt).NotTo(BeZero())
			Expect(updated.MaxNodes).To(BeZero())

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			test_utils.AssertNormalizedEqual(updated, entry)
		})

		It("should report ErrClaimantQuotaNotFound without creating an override", func() {
			_, err := quotaDB.UpdateClaimantQuota(testClaimantID, 5)
			Expect(errors.Is(err, claimant_quota_db.ErrClaimantQuotaNotFound)).To(BeTrue())

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).To(BeNil())
		})

		It("should reject a negative max_nodes", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, 50)
			Expect(err).NotTo(HaveOccurred())

			_, err = quotaDB.UpdateClaimantQuota(testClaimantID, -1)
			Expect(err).To(HaveOccurred())
		})

		It("should fail without NodeAdminWriteClaimantQuota permission", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, 50)
			Expect(err).NotTo(HaveOccurred())

			_, err = deniedDB().UpdateClaimantQuota(testClaimantID, 5)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("ListClaimantQuotas", func() {
		It("should return an empty page when no override is set", func() {
			out, err := quotaDB.ListClaimantQuotas(20, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(out.Entries).To(BeEmpty())
			Expect(out.NextKey).To(BeEmpty())
		})

		It("should page through every override", func() {
			for _, claimantID := range []string{"claimant-a", "claimant-b", "claimant-c"} {
				_, err := quotaDB.CreateClaimantQuota(claimantID, 5)
				Expect(err).NotTo(HaveOccurred())
			}

			first, err := quotaDB.ListClaimantQuotas(2, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(first.Entries).To(HaveLen(2))
			Expect(first.NextKey).NotTo(BeEmpty())

			second, err := quotaDB.ListClaimantQuotas(2, first.NextKey)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Entries).To(HaveLen(1))
			Expect(second.NextKey).To(BeEmpty())

			var claimantIDs []string
			for _, entry := range append(first.Entries, second.Entries...) {
				claimantIDs = append(claimantIDs, entry.ClaimantID)
			}
			Expect(claimantIDs).To(ConsistOf("claimant-a", "claimant-b", "claimant-c"))
		})

		It("should reject an undecodable start key", func() {
			_, err := quotaDB.ListClaimantQuotas(20, "not-a-token")
			Expect(errors.Is(err, ddbu.ErrInvalidToken)).To(BeTrue())
		})

		It("should fail without NodeAdminListClaimantQuotas permission", func() {
			_, err := deniedDB().ListClaimantQuotas(20, "")
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("DeleteClaimantQuota", func() {
		It("should remove an existing override", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, 50)
			Expect(err).NotTo(HaveOccurred())
			Expect(quotaDB.DeleteClaimantQuota(testClaimantID)).To(Succeed())

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).To(BeNil())
		})

		It("should report ErrClaimantQuotaNotFound when no override is set", func() {
			err := quotaDB.DeleteClaimantQuota(testClaimantID)
			Expect(errors.Is(err, claimant_quota_db.ErrClaimantQuotaNotFound)).To(BeTrue())
		})

		It("should fail without NodeAdminWriteClaimantQuota permission", func() {
			_, err := quotaDB.CreateClaimantQuota(testClaimantID, 50)
			Expect(err).NotTo(HaveOccurred())
			Expect(deniedDB().DeleteClaimantQuota(testClaimantID)).NotTo(Succeed())

			entry, err := quotaDB.GetClaimantQuota(testClaimantID)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).NotTo(BeNil())
		})
	})
})
