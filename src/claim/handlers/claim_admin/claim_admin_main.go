// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

/*
Claim admin API: admin-only configuration and bootstrap of the claiming CA.

This backs POST/GET /v1/admin/claiming/config (set/read the certificate
configuration) and POST/GET /v1/admin/claiming/ca (mint the CA, or read it). It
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
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngrequest"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

// API Gateway resource paths this one Lambda serves; handleRequest dispatches on
// request.Resource. These sit under the shared /v1/admin resource, alongside the
// other admin config APIs (gva/alexa).
const (
	configResource = "/v1/admin/claiming/config"
	caResource     = "/v1/admin/claiming/ca"
)

// caMintRequest is the optional body of POST /ca. force rotates an existing CA.
type caMintRequest struct {
	Force bool `json:"force"`
}

type configResponse struct {
	Config   ca_bootstrap.ClaimingConfig `json:"config"`
	CAMinted bool                        `json:"ca_minted"`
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
		case http.MethodPost:
			return handlePostClaimingConfig(ctx, request)
		}
	case caResource:
		switch request.HTTPMethod {
		case http.MethodGet:
			return handleGetClaimingCA(ctx)
		case http.MethodPost:
			return handlePostClaimingCA(ctx, request)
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
	_, minted := lookupCACert(ctx)
	return utils.APIGwRespJSON(http.StatusOK, configResponse{Config: cfg, CAMinted: minted}), nil
}

func handlePostClaimingConfig(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	var cfg ca_bootstrap.ClaimingConfig
	if err := rmngrequest.ExtractRequestStruct(request, &cfg); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("invalid configuration")), nil
	}
	if err := cfg.Validate(); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err))), nil
	}
	// Mode is validated in the claim package, which owns the Variant type
	// (ca_bootstrap must not import claim). An empty mode is allowed and
	// leaves claiming configured off.
	if err := claim.ValidateConfiguredMode(cfg.Mode); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err))), nil
	}
	if err := ca_bootstrap.StoreClaimingConfig(ctx, ca_bootstrap.ParamConfig, cfg); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to store configuration")), nil
	}
	_, minted := lookupCACert(ctx)
	return utils.APIGwRespJSON(http.StatusOK, configResponse{Config: cfg, CAMinted: minted}), nil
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

// lookupCACert returns the claiming CA certificate, and false when none is published. A read error also reports false: callers use it as advisory status or a 404, never as a gate.
func lookupCACert(ctx context.Context) (string, bool) {
	pem, err := ssmutil.GetParameterEnvCached(ctx, ca_bootstrap.ParamCertPem, false, false)
	return pem, err == nil && pem != ""
}

func main() {
	lambda.Start(handleRequest)
}
