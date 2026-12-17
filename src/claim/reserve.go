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
func Reserve(rctx *rmngctx.RmngContext, variant Variant, key Key) (string, bool, error) {
	if err := errors.Join(
		rctx.SetAllow(utils.NodeAdminReserveID, key.MacAddr),
		rctx.SetAllow(utils.NodeAdminGetReservation, key.MacAddr),
		rctx.SetAllow(utils.NodeAdminCountReservations, key.ClaimantID),
	); err != nil {
		return "", false, rmerror.NewRMError(err, "failed to grant reservation access")
	}

	db := node_id_reservation_db.NewNodeIDReservationsDB(rctx)

	existing, err := db.GetReservation(key.MacAddr, key.ClaimantID)
	if err != nil {
		return "", false, rmerror.NewRMError(err, "failed to read reservation")
	}
	if existing != nil {
		// Never counts against quota, so re-claiming an already-reserved device keeps working at the limit.
		return existing.NodeID, false, nil
	}

	if max, applies := Quota(rctx, variant); applies {
		count, err := db.CountReservationsForClaimant(key.ClaimantID)
		if err != nil {
			return "", false, rmerror.NewRMError(err, "failed to count reservations")
		}
		if count >= max {
			return "", false, ErrQuotaExceeded
		}
	}

	nodeID, err := GenerateNodeID()
	if err != nil {
		return "", false, rmerror.NewRMError(err, "failed to generate node id")
	}

	entry := node_id_reservation_db.ReservationEntry{
		MacAddr:    key.MacAddr,
		ClaimantID: key.ClaimantID,
		NodeID:     nodeID,
	}
	if err := db.CreateReservation(entry); err != nil {
		// The create is conditional, so a concurrent request for the same key can win; both asked the same question and get the winner's node id.
		if winner, getErr := db.GetReservation(key.MacAddr, key.ClaimantID); getErr == nil && winner != nil {
			return winner.NodeID, false, nil
		}
		return "", false, rmerror.NewRMError(err, "failed to create reservation")
	}
	return nodeID, true, nil
}

func RecordIssuingCA(rctx *rmngctx.RmngContext, key Key, caID string) error {
	if err := node_id_reservation_db.NewNodeIDReservationsDB(rctx).SetCAID(key.MacAddr, key.ClaimantID, caID); err != nil {
		return rmerror.NewRMError(err, "failed to record the issuing CA on the reservation")
	}
	return nil
}
