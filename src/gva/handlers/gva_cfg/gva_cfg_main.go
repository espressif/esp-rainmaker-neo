// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/espuser/clients"
	"github.com/espressif/esp-rainmaker-neo/src/gva"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/principal"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngrequest"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

type GVACfgStoreResponse struct {
	ProjectID    string   `json:"project_id"`
	RedirectURIs []string `json:"redirect_uris"`
	Message      string   `json:"message"`
}

type GVACfgResponse struct {
	Message string `json:"message"`
}

func handler(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	rlog.Info(ctx).Interface("request", request).Send()

	rctx := principal.FromAPIRequest(ctx, request)

	isAuthorized := rctx.GetAccessor().(*user.User).IsAdmin(rctx)
	if !isAuthorized {
		rlog.Error(rctx).Bool("isAuthorized", isAuthorized).Msg("User is not authorized")
		return utils.APIGwRespJSON(http.StatusForbidden, utils.NewAPIStatus("Forbidden")), nil
	}

	var response events.APIGatewayProxyResponse
	switch request.HTTPMethod {
	case "POST":
		response = handleStoreConfig(rctx, request)
	case "GET":
		response = handleGetConfig(rctx, request)
	case "DELETE":
		response = handleDeleteConfig(rctx, request)
	default:
		response = utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed"))
	}

	return response, nil
}

func handleStoreConfig(ctx context.Context, request events.APIGatewayProxyRequest) events.APIGatewayProxyResponse {
	var configRequest gva.ServiceAccount
	if err := rmngrequest.ExtractRequestStruct(request, &configRequest); err != nil {
		rlog.Error(ctx).Err(err).Msg("failed to parse/validate config request")
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err)))
	}

	// Calculate redirect URI from project ID
	redirectURI := "https://oauth-redirect.googleusercontent.com/r/" + configRequest.ProjectID
	redirectURIs := []string{redirectURI}

	vaClientID := os.Getenv("OIDC_VA_CLIENT_ID")
	if vaClientID == "" {
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("OIDC_VA_CLIENT_ID not configured"))
	}
	svc := clients.NewService(rmngctx.NewRmngContextWithCtx(ctx, nil))
	_, err := svc.AddRedirectURIs(vaClientID, redirectURIs)
	switch {
	case errors.Is(err, clients.ErrInvalidRedirectURI):
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus(rmerror.TopMessage(err)))
	case err != nil:
		rlog.Error(ctx).Err(err).Msg("failed to update the OIDC client")
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to update the OIDC client"))
	}

	// Store the entire service account JSON as a single SSM parameter
	err = ssmutil.StoreParameterSecure(ctx, gva.GVASSMServiceAccountJSONParam, request.Body)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("failed to store GVA service account config")
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to store service account configuration"))
	}

	return utils.APIGwRespJSON(http.StatusOK, GVACfgStoreResponse{
		ProjectID:    configRequest.ProjectID,
		RedirectURIs: redirectURIs,
		Message:      "GVA client configuration stored successfully",
	})
}

// GVAGetCfgResponse deliberately carries no private_key field: the stored secret is write-only and must never leave the backend via GET (M-13).
type GVAGetCfgResponse struct {
	Type                    string   `json:"type"`
	ProjectID               string   `json:"project_id"`
	PrivateKeyID            string   `json:"private_key_id"`
	ClientEmail             string   `json:"client_email"`
	ClientID                string   `json:"client_id"`
	AuthURI                 string   `json:"auth_uri"`
	TokenURI                string   `json:"token_uri"`
	AuthProviderX509CertURL string   `json:"auth_provider_x509_cert_url"`
	ClientX509CertURL       string   `json:"client_x509_cert_url"`
	UniverseDomain          string   `json:"universe_domain"`
	RedirectURIs            []string `json:"redirect_uris"`
}

func handleGetConfig(ctx context.Context, request events.APIGatewayProxyRequest) events.APIGatewayProxyResponse {
	// Get GVA service account JSON from SSM
	serviceAccountJSON, err := ssmutil.GetParameterEnvCached(ctx, gva.GVASSMServiceAccountJSONParam, true, false)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("failed to get GVA service account config")
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("GVA configuration not found"))
	}

	var saCfg GVAGetCfgResponse
	if err := json.Unmarshal([]byte(serviceAccountJSON), &saCfg); err != nil {
		rlog.Error(ctx).Err(err).Msg("failed to parse stored service account config")
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to parse stored configuration"))
	}

	vaClientID := os.Getenv("OIDC_VA_CLIENT_ID")
	if vaClientID == "" {
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("OIDC_VA_CLIENT_ID not configured"))
	}
	// Read from the client row, not rebuilt from project_id: POST only ever adds URIs, so the row can hold a previous project's URI or none at all after the va-client upgrade.
	vaClient, err := clients.NewService(rmngctx.NewRmngContextWithCtx(ctx, nil)).Get(vaClientID)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("failed to get the OIDC client")
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to get the OIDC client's redirect URIs"))
	}
	saCfg.RedirectURIs = vaClient.RedirectURIs

	return utils.APIGwRespJSON(http.StatusOK, saCfg)
}

func handleDeleteConfig(ctx context.Context, request events.APIGatewayProxyRequest) events.APIGatewayProxyResponse {
	// Delete GVA client details from SSM
	err := deleteGVAClientDetails(ctx)
	if err != nil {
		rlog.Error(ctx).Err(err).Msg("failed to delete GVA client details")
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("failed to delete configuration"))
	}

	return utils.APIGwRespJSON(http.StatusOK, GVACfgResponse{Message: "GVA client configuration deleted successfully"})
}

func deleteGVAClientDetails(ctx context.Context) error {
	err := ssmutil.DeleteParameter(ctx, gva.GVASSMServiceAccountJSONParam)
	if err != nil {
		return rmerror.NewRMError(err, "failed to delete GVA service account config")
	}
	return nil
}

func main() {
	lambda.Start(handler)
}
