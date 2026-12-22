// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_id_reservation_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

var _ = Describe("Reserve", func() {
	const (
		caller   = "reserve-caller"
		otherMac = "112233445566"
	)
	var (
		ctx      context.Context
		rctx     *rmngctx.RmngContext
		claimKey claim.ClaimKey
	)

	BeforeEach(func() {
		ctx = context.Background()
		test_utils.TestSetup()
		rctx = rmngctx.NewRmngContextWithCtx(ctx, user.NewUser(caller))
		var err error
		claimKey, err = claim.NewClaimKey(claim.VariantUserAuthenticated, "AA:BB:CC:DD:EE:FF", caller)
		Expect(err).To(BeNil())
	})

	It("should create a node id once and return it on a repeat, reading and writing as little as it can", func() {
		db := awscommon.GetDynamoDBClient().(*mock.DynamoDBMock)
		counts := func() (int, int) {
			profile := db.ProfileGet()
			return profile.TotalCounts()
		}
		db.ProfileReset()

		nodeID, created, err := claim.Reserve(rctx, claim.VariantUserAuthenticated, claimKey)
		Expect(err).To(BeNil())
		Expect(created).To(BeTrue())
		reads, writes := counts()
		Expect(reads).To(Equal(2), "the reservation and the caller's count")
		Expect(writes).To(Equal(1))

		db.ProfileReset()
		again, created, err := claim.Reserve(rctx, claim.VariantUserAuthenticated, claimKey)
		Expect(err).To(BeNil())
		Expect(created).To(BeFalse())
		Expect(again).To(Equal(nodeID))
		reads, writes = counts()
		Expect(reads).To(Equal(1))
		Expect(writes).To(BeZero())
	})

	It("should return ErrQuotaExceeded unchanged past the quota, and still answer a repeat", func() {
		Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, ca_bootstrap.ClaimingConfig{
			Mode: string(claim.VariantUserAuthenticated), MaxNodesPerClaimant: 1})).To(Succeed())
		nodeID, _, err := claim.Reserve(rctx, claim.VariantUserAuthenticated, claimKey)
		Expect(err).To(BeNil())

		other, err := claim.NewClaimKey(claim.VariantUserAuthenticated, otherMac, caller)
		Expect(err).To(BeNil())
		_, _, err = claim.Reserve(rctx, claim.VariantUserAuthenticated, other)
		Expect(err).To(BeIdenticalTo(claim.ErrQuotaExceeded))

		Expect(claim.Reserve(rctx, claim.VariantUserAuthenticated, claimKey)).To(Equal(nodeID))
	})

	It("should grant only this device's reservation and this caller's count", func() {
		_, _, err := claim.Reserve(rctx, claim.VariantUserAuthenticated, claimKey)
		Expect(err).To(BeNil())

		reservations := node_id_reservation_db.NewNodeIDReservationsDB(rctx)
		_, err = reservations.GetReservation(caller, otherMac)
		Expect(err).To(HaveOccurred())
		_, err = reservations.CountReservationsForClaimant("another-caller")
		Expect(err).To(HaveOccurred())
		Expect(reservations.CreateReservation(node_id_reservation_db.ReservationEntry{
			MacAddr: otherMac, ClaimantID: caller, NodeID: "n"})).NotTo(Succeed())
	})

	It("should fail, reserving nothing, when the reservation cannot be read", func() {
		original := awscommon.GetDynamoDBClient()
		awscommon.SetDynamoDBClient(mock.TableReadFailure{
			DynamoDBClientInterface: original, Table: node_id_reservation_db.NodeIDReservationsTable,
			Err: errors.New("ProvisionedThroughputExceededException"),
		})
		_, _, err := claim.Reserve(rctx, claim.VariantUserAuthenticated, claimKey)
		awscommon.SetDynamoDBClient(original)

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, claim.ErrQuotaExceeded)).To(BeFalse())
		readCtx := rmngctx.NewRmngContext(user.NewUser("reader"))
		readCtx.SetAllow(utils.NodeAdminGetReservation, claimKey.MacAddr)
		Expect(node_id_reservation_db.NewNodeIDReservationsDB(readCtx).GetReservation(caller, claimKey.MacAddr)).To(BeNil())
	})
})

var _ = Describe("RecordIssuingCA", func() {
	const caller = "ca-caller"
	var (
		rctx     *rmngctx.RmngContext
		claimKey claim.ClaimKey
	)

	BeforeEach(func() {
		test_utils.TestSetup()
		rctx = rmngctx.NewRmngContext(user.NewUser(caller))
		var err error
		claimKey, err = claim.NewClaimKey(claim.VariantUserAuthenticated, "AA:BB:CC:DD:EE:FF", caller)
		Expect(err).To(BeNil())
	})

	It("names the CA on the caller's reservation", func() {
		_, _, err := claim.Reserve(rctx, claim.VariantUserAuthenticated, claimKey)
		Expect(err).To(BeNil())
		Expect(claim.RecordIssuingCA(rctx, claimKey, "ca-1")).To(Succeed())
		reservation, err := node_id_reservation_db.NewNodeIDReservationsDB(rctx).GetReservation(caller, claimKey.MacAddr)
		Expect(err).To(BeNil())
		Expect(reservation.CAID).To(Equal("ca-1"))
	})

	It("refuses a caller with no grant on the reservation", func() {
		Expect(claim.RecordIssuingCA(rctx, claimKey, "ca-1")).NotTo(Succeed())
	})
})
