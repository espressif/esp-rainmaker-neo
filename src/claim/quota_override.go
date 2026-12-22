// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim

import (
	"errors"
	"net/http"

	ddbu "github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/user_details_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/db/claimant_quota_db"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

const noQuotaOverrideMessage = "no quota override is set for this user"

// QuotaOverride is an admin-set quota override and the user it applies to.
type QuotaOverride struct {
	UserID string
	// UserName is the user's email, else their phone number, and "" once the account is deleted.
	UserName  string
	MaxNodes  int
	UpdatedAt int64
}

// loadQuotaOverride returns the claimant's admin-set quota override, or nil when none is set.
func loadQuotaOverride(rctx *rmngctx.RmngContext, claimantID string) (*claimant_quota_db.ClaimantQuotaEntry, error) {
	return claimant_quota_db.NewClaimantQuotasDB(rctx).GetClaimantQuota(claimantID)
}

// ListQuotaOverrides returns one page of overrides and the key of the next, "" on the last page. An undecodable startKey is a 400.
func ListQuotaOverrides(rctx *rmngctx.RmngContext, pageSize int64, startKey string) ([]QuotaOverride, string, error) {
	if err := rctx.SetAllow(utils.NodeAdminListClaimantQuotas, "*"); err != nil {
		return nil, "", rmerror.NewRMError(err, "failed to grant listing the quota overrides")
	}
	page, err := claimant_quota_db.NewClaimantQuotasDB(rctx).ListClaimantQuotas(pageSize, startKey)
	if errors.Is(err, ddbu.ErrInvalidToken) {
		return nil, "", rmerror.NewRMError(err, "invalid start_key").WithClientStatus(http.StatusBadRequest, "invalid start_key")
	}
	if err != nil {
		return nil, "", rmerror.NewRMError(err, "failed to list the quota overrides")
	}
	quotaOverrides, err := withUserNames(rctx, page.Entries)
	if err != nil {
		return nil, "", err
	}
	return quotaOverrides, page.NextKey, nil
}

// GetQuotaOverride returns the user's override; a user without one is a 404.
func GetQuotaOverride(rctx *rmngctx.RmngContext, userID string) (QuotaOverride, error) {
	if err := rctx.SetAllow(utils.NodeAdminGetClaimantQuota, userID); err != nil {
		return QuotaOverride{}, rmerror.NewRMError(err, "failed to grant reading the quota override")
	}
	entry, err := loadQuotaOverride(rctx, userID)
	if err != nil {
		return QuotaOverride{}, rmerror.NewRMError(err, "failed to read the quota override")
	}
	if entry == nil {
		return QuotaOverride{}, rmerror.NewRMError(nil, "no quota override").WithClientStatus(http.StatusNotFound, noQuotaOverrideMessage)
	}
	quotaOverrides, err := withUserNames(rctx, []claimant_quota_db.ClaimantQuotaEntry{*entry})
	if err != nil {
		return QuotaOverride{}, err
	}
	return quotaOverrides[0], nil
}

// ResolveUserID returns the ID of the user named by userName when it is set, else checks that userID exists. An unknown user is a 404, so a mistyped identifier cannot hold an override that applies to nobody, and a name that is neither an email nor a phone number is a 400.
func ResolveUserID(rctx *rmngctx.RmngContext, userID, userName string) (string, error) {
	var resolvedUser *user.User
	var err error
	if userName != "" {
		resolvedUser, err = user.NewUserFromUserName(rctx, userName)
	} else {
		resolvedUser, err = user.NewUserFromUserID(rctx, userID)
	}
	if errors.Is(err, user.ErrInvalidUserName) {
		return "", rmerror.NewRMError(err, "invalid user name").WithClientStatus(http.StatusBadRequest, "user_name must be an email address or an E.164 phone number")
	}
	if errors.Is(err, user_details_db.ErrUserNotFound) {
		return "", rmerror.NewRMError(err, "user not found").WithClientStatus(http.StatusNotFound, "user not found")
	}
	if err != nil {
		return "", rmerror.NewRMError(err, "failed to find the user")
	}
	return resolvedUser.UserID, nil
}

// CreateQuotaOverride holds the user to maxNodes; a user who already has an override is a 409. Resolve userID with ResolveUserID first.
func CreateQuotaOverride(rctx *rmngctx.RmngContext, userID string, maxNodes int) error {
	if err := rctx.SetAllow(utils.NodeAdminWriteClaimantQuota, userID); err != nil {
		return rmerror.NewRMError(err, "failed to grant setting the quota override")
	}
	_, err := claimant_quota_db.NewClaimantQuotasDB(rctx).CreateClaimantQuota(userID, maxNodes)
	if errors.Is(err, claimant_quota_db.ErrClaimantQuotaExists) {
		return rmerror.NewRMError(err, "quota override exists").WithClientStatus(http.StatusConflict, "a quota override is already set for this user")
	}
	if err != nil {
		return rmerror.NewRMError(err, "failed to set the quota override")
	}
	return nil
}

// UpdateQuotaOverride changes an existing override; a user without one is a 404. It does not read the user, so the result's UserName is empty.
func UpdateQuotaOverride(rctx *rmngctx.RmngContext, userID string, maxNodes int) (QuotaOverride, error) {
	if err := rctx.SetAllow(utils.NodeAdminWriteClaimantQuota, userID); err != nil {
		return QuotaOverride{}, rmerror.NewRMError(err, "failed to grant updating the quota override")
	}
	updated, err := claimant_quota_db.NewClaimantQuotasDB(rctx).UpdateClaimantQuota(userID, maxNodes)
	if errors.Is(err, claimant_quota_db.ErrClaimantQuotaNotFound) {
		return QuotaOverride{}, rmerror.NewRMError(err, "no quota override").WithClientStatus(http.StatusNotFound, noQuotaOverrideMessage)
	}
	if err != nil {
		return QuotaOverride{}, rmerror.NewRMError(err, "failed to update the quota override")
	}
	return QuotaOverride{UserID: updated.ClaimantID, MaxNodes: updated.MaxNodes, UpdatedAt: updated.UpdatedAt}, nil
}

// DeleteQuotaOverride does not require the user to exist, so an override left behind by a deleted account can still be removed; a user without one is a 404.
func DeleteQuotaOverride(rctx *rmngctx.RmngContext, userID string) error {
	if err := rctx.SetAllow(utils.NodeAdminWriteClaimantQuota, userID); err != nil {
		return rmerror.NewRMError(err, "failed to grant removing the quota override")
	}
	err := claimant_quota_db.NewClaimantQuotasDB(rctx).DeleteClaimantQuota(userID)
	if errors.Is(err, claimant_quota_db.ErrClaimantQuotaNotFound) {
		return rmerror.NewRMError(err, "no quota override").WithClientStatus(http.StatusNotFound, noQuotaOverrideMessage)
	}
	if err != nil {
		return rmerror.NewRMError(err, "failed to remove the quota override")
	}
	return nil
}

// withUserNames names each override's user with one batch read.
func withUserNames(rctx *rmngctx.RmngContext, entries []claimant_quota_db.ClaimantQuotaEntry) ([]QuotaOverride, error) {
	userIDs := make([]string, 0, len(entries))
	for _, entry := range entries {
		userIDs = append(userIDs, entry.ClaimantID)
	}
	userDetails, err := user_details_db.NewUserDetailsDB(rctx).BatchGetUserDetailsByIDs(userIDs)
	if err != nil {
		return nil, err
	}
	userNames := make(map[string]string, len(userDetails))
	for _, details := range userDetails {
		userNames[details.UserID] = userNameOf(details)
	}

	quotaOverrides := make([]QuotaOverride, 0, len(entries))
	for _, entry := range entries {
		quotaOverrides = append(quotaOverrides, QuotaOverride{
			UserID:    entry.ClaimantID,
			UserName:  userNames[entry.ClaimantID],
			MaxNodes:  entry.MaxNodes,
			UpdatedAt: entry.UpdatedAt,
		})
	}
	return quotaOverrides, nil
}

// userNameOf is the name the user signs in with: their email, else their phone number.
func userNameOf(details user_details_db.UserDetailsEntry) string {
	if details.Email != "" {
		return details.Email
	}
	return details.PhoneNumber
}
