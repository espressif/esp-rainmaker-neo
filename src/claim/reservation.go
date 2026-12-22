// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim

import (
	"errors"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/node_id_reservation_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// ReserveNodeID returns the node ID reserved for claimKey, reserving a new one when there is none; created reports which, so the caller can tell a new reservation from a repeat. It grants only what the reservation checks: this device's reservation (keyed by MAC), and this caller's count and quota override (keyed by claimant).
//
// Every transport reserves through it, so a caller's allowance is one budget whatever its nodes' transport; the node record, not the id, says what kind of node it is.
func ReserveNodeID(rctx *rmngctx.RmngContext, variant ClaimVariant, claimKey ClaimKey) (nodeID string, created bool, err error) {
	if err := errors.Join(
		rctx.SetAllow(utils.NodeAdminReserveID, claimKey.MacAddr),
		rctx.SetAllow(utils.NodeAdminGetReservation, claimKey.MacAddr),
		rctx.SetAllow(utils.NodeAdminCountReservations, claimKey.ClaimantID),
		rctx.SetAllow(utils.NodeAdminGetClaimantQuota, claimKey.ClaimantID),
	); err != nil {
		return "", false, rmerror.NewRMError(err, "failed to grant reservation access")
	}

	reservationsDB := node_id_reservation_db.NewNodeIDReservationsDB(rctx)

	existingReservation, err := reservationsDB.GetReservation(claimKey.ClaimantID, claimKey.MacAddr)
	if err != nil {
		return "", false, rmerror.NewRMError(err, "failed to read reservation")
	}
	if existingReservation != nil {
		// A repeat never counts against the quota, so re-provisioning a reserved device keeps working at the limit.
		return existingReservation.NodeID, false, nil
	}

	if err := variant.EnforceQuota(rctx, claimKey.ClaimantID); err != nil {
		return "", false, err
	}

	nodeID, err = GenerateNodeID()
	if err != nil {
		return "", false, rmerror.NewRMError(err, "failed to generate node id")
	}

	newReservation := node_id_reservation_db.ReservationEntry{
		ClaimantID: claimKey.ClaimantID,
		MacAddr:    claimKey.MacAddr,
		NodeID:     nodeID,
	}
	if err := reservationsDB.CreateReservation(newReservation); err != nil {
		// The create is conditional on the item not existing, so a concurrent request for the same key can win; return its node ID, since both callers asked the same question.
		if winningReservation, lookupErr := reservationsDB.GetReservation(claimKey.ClaimantID, claimKey.MacAddr); lookupErr == nil && winningReservation != nil {
			return winningReservation.NodeID, false, nil
		}
		return "", false, rmerror.NewRMError(err, "failed to create reservation")
	}
	return nodeID, true, nil
}

// LoadReservedNodeID returns the node ID reserved for claimKey, or "" when the device has not been claimed.
func LoadReservedNodeID(rctx *rmngctx.RmngContext, claimKey ClaimKey) (string, error) {
	reservation, err := node_id_reservation_db.NewNodeIDReservationsDB(rctx).GetReservation(claimKey.ClaimantID, claimKey.MacAddr)
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to read reservation")
	}
	if reservation == nil {
		return "", nil
	}
	return reservation.NodeID, nil
}

// RecordIssuingCA records which CA signed the certificate bound to claimKey's node.
func RecordIssuingCA(rctx *rmngctx.RmngContext, claimKey ClaimKey, caID string) error {
	if err := node_id_reservation_db.NewNodeIDReservationsDB(rctx).SetCAID(claimKey.ClaimantID, claimKey.MacAddr, caID); err != nil {
		return rmerror.NewRMError(err, "failed to record the issuing CA on the reservation")
	}
	return nil
}
