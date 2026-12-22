// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

/*
Claim admin API: admin-only configuration and bootstrap of the claiming CA.

This backs PUT/GET /v1/admin/claiming/config (set/read the certificate
configuration and the default quota), POST/GET /v1/admin/claiming/ca (mint the
CA, or read it) and /v1/admin/claiming/quota-overrides[/{userId}] (per-user
quota overrides). It
mirrors the other admin configuration endpoints: every call is gated on the
caller being an admin, and a regular user is refused.

The claiming configuration (mode, per-claimant quota, subject, CA/leaf validity,
CA common name) is a single JSON document in SSM, shared with leaf issuance and
the initiate/verify handlers — it is the whole claiming feature's runtime
configuration, replacing the former deploy-time rmng-inputs.json block. Minting
is mint-once —
the first POST /ca signs and publishes the CA, a repeat reports it unchanged —
and a rotation is an explicit {"force": true} on that call. The signing key is
provisioned by CDK; this API configures and mints, it never creates the key.

See docs/en/specs/assisted-claiming.md §3.9.
*/
package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/claim"
	"github.com/espressif/esp-rainmaker-neo/src/claim/ca_bootstrap"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/principal"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngrequest"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

// API Gateway resource paths this one Lambda serves; handleRequest dispatches on
// request.Resource. These sit under the shared /v1/admin resource, alongside the
// other admin config APIs (gva/alexa).
const (
	configResource         = "/v1/admin/claiming/config"
	caResource             = "/v1/admin/claiming/ca"
	quotaOverridesResource = "/v1/admin/claiming/quota-overrides"
	quotaOverrideResource  = "/v1/admin/claiming/quota-overrides/{userId}"
)

// caMintRequest is the optional body of POST /ca. force rotates an existing CA.
type caMintRequest struct {
	Force bool `json:"force"`
}

// createQuotaOverrideRequest names the user by exactly one of user_id or user_name. MaxNodes is a pointer so an omitted max_nodes is rejected while an explicit 0, which blocks new claims, is accepted.
type createQuotaOverrideRequest struct {
	UserID   string `json:"user_id"`
	UserName string `json:"user_name"`
	MaxNodes *int   `json:"max_nodes" validate:"required,gte=0,lte=10000"`
}

type createQuotaOverrideResponse struct {
	UserID string `json:"user_id"`
}

type updateQuotaOverrideRequest struct {
	MaxNodes *int `json:"max_nodes" validate:"required,gte=0,lte=10000"`
}

type quotaOverrideListItem struct {
	UserID    string `json:"user_id"`
	UserName  string `json:"user_name"`
	MaxNodes  int    `json:"max_nodes"`
	UpdatedAt int64  `json:"updated_at"`
}

type quotaOverrideListResponse struct {
	Overrides []quotaOverrideListItem `json:"overrides"`
	NextKey   string                  `json:"next_key,omitempty"`
}

type quotaOverrideResponse struct {
	UserName  string `json:"user_name"`
	MaxNodes  int    `json:"max_nodes"`
	UpdatedAt int64  `json:"updated_at"`
}

type updatedQuotaOverrideResponse struct {
	MaxNodes  int   `json:"max_nodes"`
	UpdatedAt int64 `json:"updated_at"`
}

type configResponse struct {
	Config       ca_bootstrap.ClaimingConfig `json:"config"`
	CAMinted     bool                        `json:"ca_minted"`
	CAMatchesKey bool                        `json:"ca_matches_key"`
}

type caResponse struct {
	Minted        bool   `json:"minted"`
	CommonName    string `json:"common_name,omitempty"`
	CACertificate string `json:"ca_certificate,omitempty"`
}

// handleRequest gates on the caller being an admin, then routes on the resource template and method.
func handleRequest(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	rctx := principal.FromAPIRequest(ctx, request)
	if rctx == nil || rctx.GetAccessor() == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}
	admin, ok := rctx.GetAccessor().(*user.User)
	if !ok || !admin.IsAdmin(rctx) {
		return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Forbidden")), nil
	}

	switch request.Resource {
	case configResource:
		switch request.HTTPMethod {
		case http.MethodGet:
			return handleGetClaimingConfig(ctx)
		case http.MethodPut:
			return handlePutClaimingConfig(ctx, request)
		}
	case caResource:
		switch request.HTTPMethod {
		case http.MethodGet:
			return handleGetClaimingCA(ctx)
		case http.MethodPost:
			return handlePostClaimingCA(ctx, request)
		}
	case quotaOverridesResource:
		switch request.HTTPMethod {
		case http.MethodGet:
			return handleListQuotaOverrides(rctx, request)
		case http.MethodPost:
			return handleCreateQuotaOverride(rctx, request)
		}
	case quotaOverrideResource:
		userID := request.PathParameters["userId"]
		if userID == "" {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("missing user ID")), nil
		}
		switch request.HTTPMethod {
		case http.MethodGet:
			return handleGetQuotaOverride(rctx, userID)
		case http.MethodPatch:
			return handleUpdateQuotaOverride(rctx, request, userID)
		case http.MethodDelete:
			return handleDeleteQuotaOverride(rctx, userID)
		}
	default:
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Not found")), nil
	}

	return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
}

func handleGetClaimingConfig(ctx context.Context) (events.APIGatewayProxyResponse, error) {
	cfg, err := ca_bootstrap.LoadClaimingConfig(ctx, ca_bootstrap.ParamConfig, false)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to read configuration")), nil
	}
	return respondWithConfig(ctx, cfg)
}

func handlePutClaimingConfig(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	// Preset so an omitted max_nodes_per_claimant stores the default, while an explicit 0 blocks new claims.
	cfg := ca_bootstrap.ClaimingConfig{MaxNodesPerClaimant: claim.DefaultMaxNodesPerClaimant}
	if err := rmngrequest.ExtractRequestStruct(request, &cfg); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("invalid configuration")), nil
	}
	if err := cfg.Validate(); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err))), nil
	}
	// Mode is validated in the claim package, which owns the ClaimVariant type
	// (ca_bootstrap must not import claim). An empty mode is allowed and
	// leaves claiming configured off.
	if err := claim.ValidateConfiguredMode(cfg.Mode); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err))), nil
	}
	if err := ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, cfg); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to store configuration")), nil
	}
	return respondWithConfig(ctx, cfg)
}

// respondWithConfig answers cfg with the CA's status. A failed key check is a 500, not a mismatch: a false mismatch would prompt the admin to replace a working CA.
func respondWithConfig(ctx context.Context, cfg ca_bootstrap.ClaimingConfig) (events.APIGatewayProxyResponse, error) {
	pem, minted := lookupCACert(ctx)
	matchesKey := false
	if minted {
		var err error
		matchesKey, err = ca_bootstrap.CAMatchesSigningKey(ctx, ca_bootstrap.ParamKeyArn, pem)
		if err != nil {
			rlog.Error(ctx).Err(err).Send()
			return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to check the claiming CA")), nil
		}
	}
	return utils.APIGwRespJSON(http.StatusOK, configResponse{Config: cfg, CAMinted: minted, CAMatchesKey: matchesKey}), nil
}

func handleGetClaimingCA(ctx context.Context) (events.APIGatewayProxyResponse, error) {
	pem, minted := lookupCACert(ctx)
	if !minted {
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("the claiming CA has not been minted")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, caResponse{Minted: true, CACertificate: pem}), nil
}

func handlePostClaimingCA(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	var req caMintRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("invalid request body")), nil
	}

	cc, err := ca_bootstrap.LoadClaimingConfig(ctx, ca_bootstrap.ParamConfig, false)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to read configuration")), nil
	}

	claimingCA, err := ca_bootstrap.BootstrapCA(ctx, ca_bootstrap.Config{
		KeyArnParam:   ca_bootstrap.ParamKeyArn,
		CertPemParam:  ca_bootstrap.ParamCertPem,
		CommonName:    cc.CACommonName,
		Subject:       cc.Subject,
		ValidityYears: cc.CAValidityYears,
		Force:         req.Force,
	})
	if errors.Is(err, ca_bootstrap.ErrCAKeyMismatch) {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusConflict, utils.NewAPIStatus("The published claiming CA does not match the current signing key; "+
			"re-mint it with {\"force\": true}")), nil
	}
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to mint the claiming CA")), nil
	}

	// AlreadyPresent only comes back on the mint-once path; a forced rotation
	// always reports a fresh mint.
	status := http.StatusCreated
	if claimingCA.AlreadyPresent {
		status = http.StatusOK
	}
	return utils.APIGwRespJSON(status, caResponse{
		Minted:        !claimingCA.AlreadyPresent,
		CommonName:    claimingCA.CommonName,
		CACertificate: claimingCA.CertPEM,
	}), nil
}

func handleListQuotaOverrides(rctx *rmngctx.RmngContext, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	pageSize := rmngrequest.ParsePageSize(request.QueryStringParameters)
	quotaOverrides, nextKey, err := claim.ListQuotaOverrides(rctx, pageSize, request.QueryStringParameters["start_key"])
	if err != nil {
		rlog.Error(rctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}

	listItems := make([]quotaOverrideListItem, 0, len(quotaOverrides))
	for _, quotaOverride := range quotaOverrides {
		listItems = append(listItems, quotaOverrideListItem{
			UserID:    quotaOverride.UserID,
			UserName:  quotaOverride.UserName,
			MaxNodes:  quotaOverride.MaxNodes,
			UpdatedAt: quotaOverride.UpdatedAt,
		})
	}
	return utils.APIGwRespJSON(http.StatusOK, quotaOverrideListResponse{Overrides: listItems, NextKey: nextKey}), nil
}

func handleCreateQuotaOverride(rctx *rmngctx.RmngContext, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	var req createQuotaOverrideRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("max_nodes is required and must be between 0 and 10000")), nil
	}
	if (req.UserID == "") == (req.UserName == "") {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("exactly one of user_id or user_name is required")), nil
	}

	userID, err := claim.ResolveUserID(rctx, req.UserID, req.UserName)
	if err == nil {
		err = claim.CreateQuotaOverride(rctx, userID, *req.MaxNodes)
	}
	if err != nil {
		rlog.Error(rctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespJSON(http.StatusCreated, createQuotaOverrideResponse{UserID: userID}), nil
}

func handleGetQuotaOverride(rctx *rmngctx.RmngContext, userID string) (events.APIGatewayProxyResponse, error) {
	quotaOverride, err := claim.GetQuotaOverride(rctx, userID)
	if err != nil {
		rlog.Error(rctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, quotaOverrideResponse{
		UserName:  quotaOverride.UserName,
		MaxNodes:  quotaOverride.MaxNodes,
		UpdatedAt: quotaOverride.UpdatedAt,
	}), nil
}

func handleUpdateQuotaOverride(rctx *rmngctx.RmngContext, request events.APIGatewayProxyRequest, userID string) (events.APIGatewayProxyResponse, error) {
	var req updateQuotaOverrideRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("max_nodes is required and must be between 0 and 10000")), nil
	}

	updated, err := claim.UpdateQuotaOverride(rctx, userID, *req.MaxNodes)
	if err != nil {
		rlog.Error(rctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, updatedQuotaOverrideResponse{MaxNodes: updated.MaxNodes, UpdatedAt: updated.UpdatedAt}), nil
}

func handleDeleteQuotaOverride(rctx *rmngctx.RmngContext, userID string) (events.APIGatewayProxyResponse, error) {
	if err := claim.DeleteQuotaOverride(rctx, userID); err != nil {
		rlog.Error(rctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespNoContent(), nil
}

// lookupCACert returns the claiming CA certificate, and false when none is published. A read error also reports false: callers use it as advisory status or a 404, never as a gate.
func lookupCACert(ctx context.Context) (string, bool) {
	pem, err := ssmutil.GetParameterEnvCached(ctx, ca_bootstrap.ParamCertPem, false, false)
	return pem, err == nil && pem != ""
}

func main() {
	lambda.Start(handleRequest)
}
