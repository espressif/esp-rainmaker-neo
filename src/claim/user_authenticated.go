// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim

import (
	"context"

	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_id_reservation_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// DefaultMaxNodesPerClaimant bounds how many node IDs one caller can mint over its lifetime: reservations are never deleted, so removing a node does not free its slot. A reclaimable quota would be no bound, since a caller could mint, release and mint again (Req 14).
const DefaultMaxNodesPerClaimant = 20

// userAuthenticated cannot prove possession, so its claim key carries the caller and a quota bounds how many node IDs that caller can mint.
type userAuthenticated struct{}

const registeredFromUserAuthenticated = "claim"

func (userAuthenticated) Mode() string { return "user_authenticated" }

func (userAuthenticated) RegisteredFrom() string { return registeredFromUserAuthenticated }

// NewClaimKey keys the claim on {mac_addr, caller}; callerID is the authenticated caller's resolved internal user ID.
func (userAuthenticated) NewClaimKey(macAddr, callerID string) (ClaimKey, error) {
	normalizedMac, err := NormalizeMacAddr(macAddr)
	if err != nil {
		return ClaimKey{}, err
	}
	if callerID == "" {
		return ClaimKey{}, rmerror.NewRMError(nil, "claim requires an authenticated caller")
	}
	return ClaimKey{ClaimantID: callerID, MacAddr: normalizedMac}, nil
}

// EnforceQuota refuses a claimant already holding as many reservations as their limit allows.
func (u userAuthenticated) EnforceQuota(rctx *rmngctx.RmngContext, claimantID string) error {
	maxNodes, err := u.loadMaxNodes(rctx, claimantID)
	if err != nil {
		return err
	}
	reservationCount, err := node_id_reservation_db.NewNodeIDReservationsDB(rctx).CountReservationsForClaimant(claimantID)
	if err != nil {
		return err
	}
	if reservationCount >= maxNodes {
		return QuotaExceededError{Max: maxNodes}
	}
	return nil
}

// loadMaxNodes reads the claimant's admin-set override when there is one, else the default quota.
//
// 0 blocks new claims; deleting the override restores the default. A failed override read is an error rather than a fallback: falling back would let a claimant an admin blocked with 0 claim up to the default.
func (u userAuthenticated) loadMaxNodes(rctx *rmngctx.RmngContext, claimantID string) (int, error) {
	quotaOverride, err := loadQuotaOverride(rctx, claimantID)
	if err != nil {
		return 0, err
	}
	if quotaOverride != nil {
		return quotaOverride.MaxNodes, nil
	}
	return u.loadDefaultMaxNodes(rctx), nil
}

// loadDefaultMaxNodes reads the quota for a claimant without an override.
func (u userAuthenticated) loadDefaultMaxNodes(ctx context.Context) int {
	// Cached, like LoadActiveClaimVariant's read on the same hot path. An unreadable configuration falls back to the built-in default: the quota is an abuse control, so it must never fail to "no limit".
	claimingConfig, err := ca_bootstrap.LoadClaimingConfig(ctx, ca_bootstrap.ParamConfig, true)
	if err != nil {
		return DefaultMaxNodesPerClaimant
	}
	return claimingConfig.MaxNodesPerClaimant
}
