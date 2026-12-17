// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"fmt"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/assoc_request_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// AssocRequest is a user's request to associate a node with a group, from its initiate to its confirm.
type AssocRequest = assoc_request_db.AssocRequestEntry

func CreateAssocRequest(rmngCtx *rmngctx.RmngContext, requestID, challenge, userID, groupID string, isMatterGroup bool) error {
	err := assoc_request_db.NewAssocRequestDB(rmngCtx).StoreAssocRequest(&AssocRequest{
		RequestID:     requestID,
		Challenge:     challenge,
		UserID:        userID,
		GroupID:       groupID,
		IsMatterGroup: isMatterGroup,
		Status:        assoc_request_db.AssocStatusPending,
	})
	if err != nil {
		return rmerror.NewRMError(err, "failed to store the association request")
	}
	return nil
}

// GetAssocRequest reads the request; nil, nil when there is none.
func GetAssocRequest(rmngCtx *rmngctx.RmngContext, requestID string) (*AssocRequest, error) {
	entry, err := assoc_request_db.NewAssocRequestDB(rmngCtx).GetAssocRequestByID(requestID)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read the association request")
	}
	return entry, nil
}

// MarkAssocRequestVerified keeps a Matter request, now verified for the node, for confirm.
func MarkAssocRequestVerified(rmngCtx *rmngctx.RmngContext, requestID, nodeID, matterNodeID string) error {
	if err := assoc_request_db.NewAssocRequestDB(rmngCtx).UpdateAssocRequestStatus(requestID, assoc_request_db.AssocStatusVerified, nodeID, matterNodeID); err != nil {
		return rmerror.NewRMError(err, "failed to mark the association request verified")
	}
	return nil
}

// DeleteAssocRequest deletes the request so its challenge cannot be replayed.
func DeleteAssocRequest(rmngCtx *rmngctx.RmngContext, requestID string) error {
	if err := assoc_request_db.NewAssocRequestDB(rmngCtx).DeleteAssocRequest(requestID); err != nil {
		return rmerror.NewRMError(err, "failed to delete the association request")
	}
	return nil
}

// CheckAssocRequestForVerify refuses a request verify must not consume: one not pending, or expired.
func CheckAssocRequestForVerify(entry *AssocRequest) error {
	return checkAssocRequest(entry, assoc_request_db.AssocStatusPending)
}

// CheckAssocRequestForConfirm refuses a request confirm must not consume: one not verified, or expired.
func CheckAssocRequestForConfirm(entry *AssocRequest) error {
	return checkAssocRequest(entry, assoc_request_db.AssocStatusVerified)
}

// checkAssocRequest rejects replayed and stale requests. A missing expiry is treated as expired, not eternal: every write path sets it, so its absence means the row is not one we produced.
func checkAssocRequest(entry *AssocRequest, wantStatus string) error {
	if entry.Status != wantStatus {
		return fmt.Errorf("assoc request status is %q, want %q", entry.Status, wantStatus)
	}
	if entry.ExpirationTime <= 0 || time.Now().Unix() > entry.ExpirationTime {
		return fmt.Errorf("assoc request expired at %d", entry.ExpirationTime)
	}
	return nil
}
