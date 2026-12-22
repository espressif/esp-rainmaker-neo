// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

/*
The claimant_quotas table holds admin-set quota overrides for assisted
claiming (see docs/en/specs/assisted-claiming.md). A claimant with a row here
is held to its max_nodes instead of the configured max_nodes_per_claimant; a
claimant without one gets the configured quota.

Table Name: rmng-claimant-quotas
Primary Key: claimant_id (Partition Key)

The key matches the node_id_reservations partition key, so the override for
the claimant being counted is a single point read.

Schema:
- claimant_id (String): Partition key, the claimant's internal user ID — the
  same value as node_id_reservations.claimant_id.
- max_nodes (Number): The claimant's lifetime reservation quota.
- updated_at (Number): Unix timestamp of the last write.

The table has no GSIs.

Query Patterns:
1. Get by claimant_id: quota lookup at claim-initiate, and the admin read.
2. Scan, one page at a time: the admin list. The table holds only the claimants an admin chose, so a scan stays small.

Access Control:
- NodeAdminListClaimantQuotas to list every override. Resource: "*".
- NodeAdminGetClaimantQuota to read an override. Resource: claimant_id.
- NodeAdminWriteClaimantQuota to create, change or remove an override. Resource: claimant_id.
*/

package claimant_quota_db

import (
	"errors"
	"fmt"
	"time"

	ddbu "github.com/espressif/esp-rainmaker-neo/src/awsutils/dynamodbutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/awscommon"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

const (
	ClaimantQuotasTable = "rmng-claimant-quotas"

	claimantQuotasHashKey = "claimant_id"

	// MaxNodesLimit is the largest quota an admin can set, so a typo cannot make a claimant effectively unlimited.
	MaxNodesLimit = 10000
)

var (
	ErrClaimantQuotaNotFound = errors.New("claimant quota not found")
	ErrClaimantQuotaExists   = errors.New("claimant quota already exists")
)

type ClaimantQuotaEntry struct {
	ClaimantID string `dynamodbav:"claimant_id"`
	MaxNodes   int    `dynamodbav:"max_nodes"`
	UpdatedAt  int64  `dynamodbav:"updated_at,omitempty"`
}

type ClaimantQuotasDB struct {
	Ctx    *rmngctx.RmngContext
	quotas *ddbu.Table[ClaimantQuotaEntry]
}

func NewClaimantQuotasDB(ctx *rmngctx.RmngContext) *ClaimantQuotasDB {
	return &ClaimantQuotasDB{
		Ctx: ctx,
		quotas: ddbu.NewTable[ClaimantQuotaEntry](awscommon.GetDynamoDBClient(), ddbu.Schema{
			Name:    ClaimantQuotasTable,
			HashKey: claimantQuotasHashKey,
		}),
	}
}

// GetClaimantQuota returns the claimant's override, or nil when none is set.
func (db *ClaimantQuotasDB) GetClaimantQuota(claimantID string) (*ClaimantQuotaEntry, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminGetClaimantQuota, claimantID); err != nil {
		return nil, err
	}

	entry, found, err := db.quotas.Get(db.Ctx.Context, db.quotas.Key(claimantID))
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to get claimant quota")
	}
	if !found {
		return nil, nil
	}
	return &entry, nil
}

// ListClaimantQuotasOutput is one page of overrides; NextKey is "" on the last page.
type ListClaimantQuotasOutput struct {
	Entries []ClaimantQuotaEntry
	NextKey string
}

// ListClaimantQuotas returns up to limit overrides in scan order, resuming after startKey. An undecodable startKey wraps ddbu.ErrInvalidToken.
func (db *ClaimantQuotasDB) ListClaimantQuotas(limit int64, startKey string) (*ListClaimantQuotasOutput, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminListClaimantQuotas, "*"); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, rmerror.NewRMError(nil, "limit must be positive")
	}

	page, err := db.quotas.Scan(db.Ctx.Context, ddbu.ScanOpts{Limit: int(limit), StartToken: startKey})
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to list claimant quotas")
	}
	return &ListClaimantQuotasOutput{Entries: page.Items, NextKey: page.NextToken}, nil
}

// CreateClaimantQuota stores a new override, returning an error wrapping ErrClaimantQuotaExists when the claimant already has one.
func (db *ClaimantQuotasDB) CreateClaimantQuota(claimantID string, maxNodes int) (*ClaimantQuotaEntry, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminWriteClaimantQuota, claimantID); err != nil {
		return nil, err
	}
	entry, err := newClaimantQuotaEntry(claimantID, maxNodes)
	if err != nil {
		return nil, err
	}

	if err := db.quotas.Create(db.Ctx.Context, entry); err != nil {
		if ddbu.IsConditionFailed(err) {
			return nil, rmerror.NewRMError(ErrClaimantQuotaExists, "claimant quota already exists")
		}
		return nil, rmerror.NewRMError(err, "failed to create claimant quota")
	}
	return &entry, nil
}

// UpdateClaimantQuota changes an existing override, returning an error wrapping ErrClaimantQuotaNotFound when there is none.
func (db *ClaimantQuotasDB) UpdateClaimantQuota(claimantID string, maxNodes int) (*ClaimantQuotaEntry, error) {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminWriteClaimantQuota, claimantID); err != nil {
		return nil, err
	}
	entry, err := newClaimantQuotaEntry(claimantID, maxNodes)
	if err != nil {
		return nil, err
	}

	updated, err := db.quotas.UpdateFrom(db.Ctx.Context, entry)
	if err != nil {
		if ddbu.IsConditionFailed(err) {
			return nil, rmerror.NewRMError(ErrClaimantQuotaNotFound, "claimant quota not found")
		}
		return nil, rmerror.NewRMError(err, "failed to update claimant quota")
	}
	return &updated, nil
}

// newClaimantQuotaEntry validates an override and stamps updated_at.
func newClaimantQuotaEntry(claimantID string, maxNodes int) (ClaimantQuotaEntry, error) {
	if claimantID == "" {
		return ClaimantQuotaEntry{}, rmerror.NewRMError(nil, "claimant_id is empty")
	}
	if maxNodes < 0 || maxNodes > MaxNodesLimit {
		return ClaimantQuotaEntry{}, rmerror.NewRMError(nil, fmt.Sprintf("max_nodes must be between 0 and %d", MaxNodesLimit))
	}
	return ClaimantQuotaEntry{
		ClaimantID: claimantID,
		MaxNodes:   maxNodes,
		UpdatedAt:  time.Now().Unix(),
	}, nil
}

// DeleteClaimantQuota removes the claimant's override, returning an error wrapping ErrClaimantQuotaNotFound when there is none.
func (db *ClaimantQuotasDB) DeleteClaimantQuota(claimantID string) error {
	if err := db.Ctx.IsAuthorized(utils.NodeAdminWriteClaimantQuota, claimantID); err != nil {
		return err
	}

	if err := db.quotas.Delete(db.Ctx.Context, db.quotas.Key(claimantID)); err != nil {
		if ddbu.IsConditionFailed(err) {
			return rmerror.NewRMError(ErrClaimantQuotaNotFound, "claimant quota not found")
		}
		return rmerror.NewRMError(err, "failed to delete claimant quota")
	}
	return nil
}
