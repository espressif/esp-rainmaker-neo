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

// ErrQuotaExceeded is returned when the caller holds as many reservations as their allowance permits. Callers map it to 403.
var ErrQuotaExceeded = errors.New("node quota exceeded")

// Reserve gets or creates the caller's node id for key, spending quota only on a new one; the bool reports a new reservation. It grants only what the reservation checks: this device's reservation (keyed by MAC) and this caller's count (keyed by claimant).
//
// Every transport reserves through it, so a caller's allowance is one budget whatever its nodes' transport; the node record, not the id, says what kind of node it is.
func Reserve(rctx *rmngctx.RmngContext, variant Variant, claimKey ClaimKey) (string, bool, error) {
	if err := errors.Join(
		rctx.SetAllow(utils.NodeAdminReserveID, claimKey.MacAddr),
		rctx.SetAllow(utils.NodeAdminGetReservation, claimKey.MacAddr),
		rctx.SetAllow(utils.NodeAdminCountReservations, claimKey.ClaimantID),
	); err != nil {
		return "", false, rmerror.NewRMError(err, "failed to grant reservation access")
	}

	reservationsDB := node_id_reservation_db.NewNodeIDReservationsDB(rctx)

	existingReservation, err := reservationsDB.GetReservation(claimKey.ClaimantID, claimKey.MacAddr)
	if err != nil {
		return "", false, rmerror.NewRMError(err, "failed to read reservation")
	}
	if existingReservation != nil {
		// Never counts against quota, so re-claiming an already-reserved device keeps working at the limit.
		return existingReservation.NodeID, false, nil
	}

	if max, applies := Quota(rctx, variant); applies {
		reservationCount, err := reservationsDB.CountReservationsForClaimant(claimKey.ClaimantID)
		if err != nil {
			return "", false, rmerror.NewRMError(err, "failed to count reservations")
		}
		if reservationCount >= max {
			return "", false, ErrQuotaExceeded
		}
	}

	nodeID, err := GenerateNodeID()
	if err != nil {
		return "", false, rmerror.NewRMError(err, "failed to generate node id")
	}

	newReservation := node_id_reservation_db.ReservationEntry{
		ClaimantID: claimKey.ClaimantID,
		MacAddr:    claimKey.MacAddr,
		NodeID:     nodeID,
	}
	if err := reservationsDB.CreateReservation(newReservation); err != nil {
		// The create is conditional, so a concurrent request for the same key can win; both asked the same question and get the winner's node id.
		if winningReservation, lookupErr := reservationsDB.GetReservation(claimKey.ClaimantID, claimKey.MacAddr); lookupErr == nil && winningReservation != nil {
			return winningReservation.NodeID, false, nil
		}
		return "", false, rmerror.NewRMError(err, "failed to create reservation")
	}
	return nodeID, true, nil
}

func RecordIssuingCA(rctx *rmngctx.RmngContext, claimKey ClaimKey, caID string) error {
	if err := node_id_reservation_db.NewNodeIDReservationsDB(rctx).SetCAID(claimKey.ClaimantID, claimKey.MacAddr, caID); err != nil {
		return rmerror.NewRMError(err, "failed to record the issuing CA on the reservation")
	}
	return nil
}
