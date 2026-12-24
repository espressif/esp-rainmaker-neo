// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/claimant_quota_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_id_reservation_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/test/mock"
	test_utils "github.com/espressif/esp-rainmaker-neo/src/test/testutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// clearConfigCache drops the cached claiming config, so a cached read after a
// fresh Store in a test reflects the stored value rather than an earlier case's.
func clearConfigCache() {
	Expect(ssmutil.ClearCachedParameter(ca_bootstrap.ParamConfig)).To(Succeed())
}

// storeClaimingConfig writes a claiming configuration to the mocked SSM.
func storeClaimingConfig(ctx context.Context, cfg ca_bootstrap.ClaimingConfig) {
	Expect(ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, cfg)).To(BeNil())
}

func TestClaim(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Claim Suite")
}

var _ = Describe("Claim", func() {
	const (
		callerA = "user-aaa"
		callerB = "user-bbb"
	)

	Describe("MAC normalization", func() {
		// The property that matters: every way a client might write one
		// device's MAC has to land on one reservation. If these diverge, the
		// same device gets several node IDs, several certificates, and several
		// quota slots.
		It("maps every separator and case convention for one device to one value", func() {
			forms := []string{
				"AA:BB:CC:DD:EE:FF",
				"aa:bb:cc:dd:ee:ff",
				"aa-bb-cc-dd-ee-ff",
				"AABB.CCDD.EEFF",
				"aabbccddeeff",
				"  AA:BB:CC:DD:EE:FF  ",
			}
			var canonical string
			for i, f := range forms {
				got, err := claim.NormalizeMacAddr(f)
				Expect(err).To(BeNil(), "form %q should normalize", f)
				if i == 0 {
					canonical = got
					continue
				}
				Expect(got).To(Equal(canonical), "form %q diverged", f)
			}
			Expect(canonical).To(Equal("AABBCCDDEEFF"))
		})

		It("accepts a 16-character extended address", func() {
			got, err := claim.NormalizeMacAddr("00:11:22:33:44:55:66:77")
			Expect(err).To(BeNil())
			Expect(got).To(Equal("0011223344556677"))
		})

		DescribeTable("rejects anything that is not a 12- or 16-char hex address",
			func(in string) {
				_, err := claim.NormalizeMacAddr(in)
				Expect(err).NotTo(BeNil())
			},
			Entry("empty", ""),
			Entry("whitespace only", "   "),
			Entry("too short", "AABBCCDDEE"),
			Entry("too long", "AABBCCDDEEFF00"),
			Entry("non-hex characters", "GGBBCCDDEEFF"),
			Entry("separators only", "::::::"),
			Entry("hex with embedded space", "AABB CCDDEEFF"),
		)
	})

	Describe("claim keys", func() {
		It("keys the user_authenticated variant on {mac, caller}", func() {
			claimKey, err := claim.VariantUserAuthenticated.NewClaimKey("AA:BB:CC:DD:EE:FF", callerA)
			Expect(err).To(BeNil())
			Expect(claimKey.MacAddr).To(Equal("AABBCCDDEEFF"))
			Expect(claimKey.ClaimantID).To(Equal(callerA))
		})

		// The isolation property. Two callers claiming one MAC must not
		// collide, or the second claim would replace the certificate on the
		// first caller's in-service device.
		It("gives different callers different keys for the same MAC", func() {
			a, err := claim.VariantUserAuthenticated.NewClaimKey("AABBCCDDEEFF", callerA)
			Expect(err).To(BeNil())
			b, err := claim.VariantUserAuthenticated.NewClaimKey("AABBCCDDEEFF", callerB)
			Expect(err).To(BeNil())
			Expect(a).NotTo(Equal(b))
			Expect(a.MacAddr).To(Equal(b.MacAddr))
		})

		// Possession is proven in this variant, so one device is one identity
		// regardless of who is holding it.
		It("keys device_attested on the MAC alone, ignoring the caller", func() {
			a, err := claim.VariantDeviceAttested.NewClaimKey("AABBCCDDEEFF", callerA)
			Expect(err).To(BeNil())
			b, err := claim.VariantDeviceAttested.NewClaimKey("aa:bb:cc:dd:ee:ff", callerB)
			Expect(err).To(BeNil())
			Expect(a).To(Equal(b))
		})

		It("never lets a caller ID collide with the device_attested sentinel", func() {
			device, err := claim.VariantDeviceAttested.NewClaimKey("AABBCCDDEEFF", "")
			Expect(err).To(BeNil())
			// A caller would have to authenticate as this literal ID to collide.
			impostor, err := claim.VariantUserAuthenticated.NewClaimKey("AABBCCDDEEFF", device.ClaimantID)
			Expect(err).To(BeNil())
			Expect(impostor.ClaimantID).To(Equal(device.ClaimantID))
			Expect(device.ClaimantID).To(HavePrefix("__"), "sentinel should be syntactically reserved")
		})

		It("requires an authenticated caller where the variant has no other proof", func() {
			_, err := claim.VariantUserAuthenticated.NewClaimKey("AABBCCDDEEFF", "")
			Expect(err).NotTo(BeNil())
		})

		It("rejects a malformed MAC before considering the caller", func() {
			_, err := claim.VariantUserAuthenticated.NewClaimKey("nope", callerA)
			Expect(err).NotTo(BeNil())
		})
	})

	Describe("variant properties", func() {
		It("parses known modes only", func() {
			Expect(claim.ParseVariant("user_authenticated")).To(Equal(claim.VariantUserAuthenticated))
			Expect(claim.ParseVariant(" device_attested ")).To(Equal(claim.VariantDeviceAttested))
			// Retired names must not quietly resolve to anything.
			for _, mode := range []string{"", "nonsense", "owner", "convenience"} {
				_, err := claim.ParseVariant(mode)
				Expect(err).To(MatchError(claim.ErrUnknownVariant))
			}
		})

		It("round-trips every variant through its mode", func() {
			for _, v := range []claim.ClaimVariant{claim.VariantUserAuthenticated, claim.VariantDeviceAttested} {
				Expect(claim.ParseVariant(v.Mode())).To(Equal(v))
			}
		})
	})

	Describe("quota", func() {
		const (
			claimantID      = "quota-claimant"
			otherClaimantID = "quota-other-claimant"
		)

		var (
			rctx             *rmngctx.RmngContext
			reservationCount int
		)

		setOverride := func(id string, maxNodes int) {
			adminCtx := rmngctx.NewRmngContext(user.NewUser("quota-admin"))
			adminCtx.SetAllow(utils.NodeAdminWriteClaimantQuota, id)
			_, err := claimant_quota_db.NewClaimantQuotasDB(adminCtx).CreateClaimantQuota(id, maxNodes)
			Expect(err).NotTo(HaveOccurred())
		}

		// reserve gives the claimant n more reservations, each for a distinct MAC.
		reserve := func(n int) {
			for i := 0; i < n; i++ {
				macAddr := fmt.Sprintf("AABBCCDD%04X", reservationCount)
				seedCtx := rmngctx.NewRmngContext(user.NewUser("quota-seeder"))
				seedCtx.SetAllow(utils.NodeAdminReserveID, macAddr)
				entry := node_id_reservation_db.ReservationEntry{MacAddr: macAddr, ClaimantID: claimantID, NodeID: fmt.Sprintf("node-%d", reservationCount)}
				Expect(node_id_reservation_db.NewNodeIDReservationsDB(seedCtx).CreateReservation(entry)).To(Succeed())
				reservationCount++
			}
		}

		enforce := func() error {
			return claim.VariantUserAuthenticated.EnforceQuota(rctx, claimantID)
		}

		// expectLimit asserts the claimant may hold limit reservations and no more.
		expectLimit := func(limit int) {
			if limit > 0 {
				reserve(limit - 1)
				Expect(enforce()).To(Succeed())
				reserve(1)
			}
			Expect(enforce()).To(MatchError(claim.QuotaExceededError{Max: limit}))
		}

		BeforeEach(func() {
			test_utils.TestSetup()
			reservationCount = 0
			rctx = rmngctx.NewRmngContext(user.NewUser(claimantID))
			rctx.SetAllow(utils.NodeAdminGetClaimantQuota, claimantID)
			rctx.SetAllow(utils.NodeAdminCountReservations, claimantID)
		})

		It("honours a configured quota", func() {
			storeClaimingConfig(context.Background(), ca_bootstrap.ClaimingConfig{MaxNodesPerClaimant: 3})
			expectLimit(3)
		})

		It("blocks new claims when the configured quota is zero", func() {
			storeClaimingConfig(context.Background(), ca_bootstrap.ClaimingConfig{MaxNodesPerClaimant: 0})
			expectLimit(0)
		})

		It("prefers a higher override to the configured quota", func() {
			storeClaimingConfig(context.Background(), ca_bootstrap.ClaimingConfig{MaxNodesPerClaimant: 3})
			setOverride(claimantID, 5)
			expectLimit(5)
		})

		It("prefers a lower override to the configured quota", func() {
			storeClaimingConfig(context.Background(), ca_bootstrap.ClaimingConfig{MaxNodesPerClaimant: 3})
			setOverride(claimantID, 1)
			expectLimit(1)
		})

		It("holds a claimant overridden to zero at zero, not the default", func() {
			setOverride(claimantID, 0)
			expectLimit(0)
		})

		It("applies an override only to its own claimant", func() {
			storeClaimingConfig(context.Background(), ca_bootstrap.ClaimingConfig{MaxNodesPerClaimant: 3})
			setOverride(otherClaimantID, 1)
			expectLimit(3)
		})

		It("fails rather than falling back when the override cannot be read", func() {
			setOverride(claimantID, 0)
			unauthorized := rmngctx.NewRmngContext(user.NewUser(claimantID))
			err := claim.VariantUserAuthenticated.EnforceQuota(unauthorized, claimantID)
			Expect(err).To(HaveOccurred())
			var exceeded claim.QuotaExceededError
			Expect(errors.As(err, &exceeded)).To(BeFalse())
		})

		// device_attested has no caller to count against, and needs no count: the secrets service bounds issuance to real manufactured devices.
		It("never refuses device_attested, whatever the configuration, override or count", func() {
			storeClaimingConfig(context.Background(), ca_bootstrap.ClaimingConfig{MaxNodesPerClaimant: 1})
			setOverride(claimantID, 0)
			reserve(3)
			unauthorized := rmngctx.NewRmngContext(user.NewUser(claimantID))
			Expect(claim.VariantDeviceAttested.EnforceQuota(unauthorized, claimantID)).To(Succeed())
		})
	})

	Describe("active variant", func() {
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
			awscommon.SetSSMClient(mock.NewMockSSM())
			clearConfigCache()
		})

		It("reads the variant from the claiming configuration", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: "user_authenticated"})
			Expect(claim.LoadActiveClaimVariant(ctx)).To(Equal(claim.VariantUserAuthenticated))
		})

		It("reports no variant when no mode is configured", func() {
			Expect(claim.LoadActiveClaimVariant(ctx)).To(BeNil())
		})

		It("reports no variant for a recognized but unimplemented mode", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: "device_attested"})
			Expect(claim.LoadActiveClaimVariant(ctx)).To(BeNil())
		})

		It("serves a changed mode from the cache, while an uncached read sees the change", func() {
			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: "user_authenticated"})
			Expect(claim.LoadActiveClaimVariant(ctx)).To(Equal(claim.VariantUserAuthenticated))

			storeClaimingConfig(ctx, ca_bootstrap.ClaimingConfig{Mode: "device_attested"})
			Expect(claim.LoadActiveClaimVariant(ctx)).To(Equal(claim.VariantUserAuthenticated))

			uncached, err := ca_bootstrap.LoadClaimingConfig(ctx, ca_bootstrap.ParamConfig, false)
			Expect(err).To(BeNil())
			Expect(uncached.Mode).To(Equal("device_attested"))

			clearConfigCache()
			Expect(claim.LoadActiveClaimVariant(ctx)).To(BeNil())
		})
	})

	Describe("ValidateConfiguredMode", func() {
		It("accepts an empty mode (claiming configured off)", func() {
			Expect(claim.ValidateConfiguredMode("")).To(BeNil())
			Expect(claim.ValidateConfiguredMode("   ")).To(BeNil())
		})

		It("accepts an implemented variant", func() {
			Expect(claim.ValidateConfiguredMode("user_authenticated")).To(BeNil())
		})

		It("rejects a recognized but unimplemented variant", func() {
			Expect(claim.ValidateConfiguredMode("device_attested")).NotTo(BeNil())
		})

		It("rejects an unknown mode", func() {
			Expect(claim.ValidateConfiguredMode("owner")).NotTo(BeNil())
			Expect(claim.ValidateConfiguredMode("nonsense")).NotTo(BeNil())
		})
	})
})

var _ = Describe("Provenance tags", func() {
	const callerID = "user-aaa"

	It("stamps registered_from and created_by for a user-authenticated claim", func() {
		tags := claim.ProvenanceTags(claim.VariantUserAuthenticated, callerID)
		Expect(tags).To(ConsistOf("registered_from:claim", "created_by:"+callerID))
	})

	// The dashboard registers created_by as a searchable fleet index, so the
	// admin can find who claimed a node with the same filter used for nodes
	// registered through the dashboard.
	It("uses the key the dashboard already indexes", func() {
		Expect(claim.TagKeyRegisteredFrom).To(Equal("registered_from"))
		Expect(claim.TagKeyCreatedBy).To(Equal("created_by"))
	})

	// Distinct provenance: one node was asked for by a user, the other was
	// proven by hardware. They must not be indistinguishable after the fact.
	It("distinguishes device-attested claims", func() {
		tags := claim.ProvenanceTags(claim.VariantDeviceAttested, "")
		Expect(tags).To(ConsistOf("registered_from:self-claim"))
	})

	// The device_attested claim key is the MAC alone, but a user may still
	// have driven the claim — record who, without putting them in the key.
	It("records the creator for a device-attested claim when a user drove it", func() {
		tags := claim.ProvenanceTags(claim.VariantDeviceAttested, callerID)
		Expect(tags).To(ConsistOf("registered_from:self-claim", "created_by:"+callerID))
	})

	// The key's claimant under device_attested is a sentinel, not a person.
	It("never surfaces the device sentinel as a creator", func() {
		sentinelKey, err := claim.VariantDeviceAttested.NewClaimKey("AABBCCDDEEFF", "")
		Expect(err).To(BeNil())
		tags := claim.ProvenanceTags(claim.VariantDeviceAttested, sentinelKey.ClaimantID)
		Expect(tags).To(ConsistOf("registered_from:self-claim"))
		for _, t := range tags {
			Expect(t).NotTo(ContainSubstring("__"))
		}
	})

	It("never labels a claimed node as dashboard-registered", func() {
		for _, v := range []claim.ClaimVariant{claim.VariantUserAuthenticated, claim.VariantDeviceAttested} {
			for _, t := range claim.ProvenanceTags(v, callerID) {
				Expect(t).NotTo(Equal("registered_from:dashboard"))
			}
		}
	})

	It("records when a node entered the fleet, sortably", func() {
		tag := claim.RegisteredAtTag(time.Date(2026, 7, 29, 2, 15, 30, 0, time.UTC))
		Expect(tag).To(Equal("registered_at:2026-07-29T02:15:30Z"))

		// Tags split on the first colon only, so the RFC 3339 value survives.
		parts := strings.SplitN(tag, ":", 2)
		Expect(parts[0]).To(Equal(claim.TagKeyRegisteredAt))
		Expect(parts[1]).To(Equal("2026-07-29T02:15:30Z"))
	})

	It("emits timestamps that sort in chronological order", func() {
		early := claim.RegisteredAtTag(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		late := claim.RegisteredAtTag(time.Date(2026, 11, 2, 3, 4, 5, 0, time.UTC))
		Expect(early < late).To(BeTrue(), "lexical order must match chronological order")
	})

	It("normalizes to UTC regardless of the input zone", func() {
		zone := time.FixedZone("IST", 5*3600+1800)
		local := claim.RegisteredAtTag(time.Date(2026, 7, 29, 7, 45, 30, 0, zone))
		Expect(local).To(Equal("registered_at:2026-07-29T02:15:30Z"))
	})

	It("emits well-formed key:value tags", func() {
		for _, t := range claim.ProvenanceTags(claim.VariantUserAuthenticated, callerID) {
			parts := strings.SplitN(t, ":", 2)
			Expect(parts).To(HaveLen(2))
			Expect(parts[0]).NotTo(BeEmpty())
			Expect(parts[1]).NotTo(BeEmpty())
		}
	})
})
