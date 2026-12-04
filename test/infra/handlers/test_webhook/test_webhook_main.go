// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	"github.com/espressif/esp-rainmaker-neo/test/infra/webhook"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

// The two token interactions post to the same oauthToken URL and are told apart only by headers.interactionType, each admitting exactly one grant type.
const (
	stAccessTokenRequest     = "accessTokenRequest"
	stRefreshAccessTokens    = "refreshAccessTokens"
	stGrantAuthorizationCode = "authorization_code"
	stGrantRefreshToken      = "refresh_token"
)

type tokenRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type pairRequest struct {
	FabricID      string `json:"fabricId"`
	DeviceNodeID  string `json:"deviceNodeId"`
	AdminVendorID string `json:"adminVendorId"`
	CSRNonce      string `json:"csrNonce"`
}

type pairResponse struct {
	EndpointID string `json:"endpointId"`
}

type commandRequest struct {
	Payload     string `json:"payload"`
	PayloadType int    `json:"payloadType"`
}

func newContext(ctx context.Context) *rmngctx.RmngContext {
	// The mock has no end user; run every request as the system actor.
	return rmngctx.NewRmngContextWithCtx(ctx, utils.NewSystemActor())
}

// bearerToken returns the token from the Authorization header, tolerating either
// header casing API Gateway may deliver. Empty when absent.
func bearerToken(request events.APIGatewayProxyRequest) string {
	const prefix = "Bearer "
	for k, v := range request.Headers {
		if http.CanonicalHeaderKey(k) == "Authorization" {
			if len(v) > len(prefix) && v[:len(prefix)] == prefix {
				return v[len(prefix):]
			}
		}
	}
	return ""
}

// header does a case-insensitive header lookup.
func header(request events.APIGatewayProxyRequest, name string) string {
	for k, v := range request.Headers {
		if http.CanonicalHeaderKey(k) == http.CanonicalHeaderKey(name) {
			return v
		}
	}
	return ""
}

// parseBody unmarshals the JSON request body into a generic map.
func parseBody(request events.APIGatewayProxyRequest) (map[string]interface{}, error) {
	body := map[string]interface{}{}
	if request.Body == "" {
		return body, nil
	}
	if err := json.Unmarshal([]byte(request.Body), &body); err != nil {
		return nil, err
	}
	return body, nil
}

// --- Token endpoints -------------------------------------------------------

func handleToken(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	refreshToken := extractRefreshToken(request)
	if refreshToken == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("refresh_token required")), nil
	}
	resp, err := webhook.IssueToken(refreshToken)
	if err != nil {
		rlog.Error(newContext(ctx)).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to issue token")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, resp), nil
}

// extractRefreshToken reads refresh_token from either a JSON body (generic/core
// flow) or a form-urlencoded body (Alexa's OAuth refresh sends the latter).
func extractRefreshToken(request events.APIGatewayProxyRequest) string {
	var req tokenRequest
	if json.Unmarshal([]byte(request.Body), &req) == nil && req.RefreshToken != "" {
		return req.RefreshToken
	}
	if form, err := url.ParseQuery(request.Body); err == nil {
		return form.Get("refresh_token")
	}
	return ""
}

func handleGVAToken(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	resp, err := webhook.IssueGVAToken()
	if err != nil {
		rlog.Error(newContext(ctx)).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to issue token")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, resp), nil
}

// The code/refresh value is echoed back as the access token so a test can predict what the state callback will present, which is the key the capture endpoint stores under.
// The interactionType/grantType pairing is enforced because SmartThings enforces it: only "authorization_code" under accessTokenRequest and only "refresh_token" under refreshAccessTokens.
func handleSTToken(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	body, err := parseBody(request)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	auth, _ := body["callbackAuthentication"].(map[string]interface{})
	if auth == nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("callbackAuthentication is required")), nil
	}

	requestID, interactionType := "", ""
	if headers, ok := body["headers"].(map[string]interface{}); ok {
		requestID, _ = headers["requestId"].(string)
		interactionType, _ = headers["interactionType"].(string)
	}

	grantType, _ := auth["grantType"].(string)
	code, _ := auth["code"].(string)
	refreshToken, _ := auth["refreshToken"].(string)

	var grant string
	switch interactionType {
	case stAccessTokenRequest:
		if grantType != stGrantAuthorizationCode {
			return stUnsupportedGrantType(requestID, interactionType, grantType), nil
		}
		grant = code
	case stRefreshAccessTokens:
		if grantType != stGrantRefreshToken {
			return stUnsupportedGrantType(requestID, interactionType, grantType), nil
		}
		grant = refreshToken
	default:
		return stUnsupportedGrantType(requestID, interactionType, grantType), nil
	}

	if grant == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("code or refreshToken is required")), nil
	}

	return utils.APIGwRespJSON(http.StatusOK, webhook.IssueSTToken(requestID, grant, grant)), nil
}

// Mirrors the body SmartThings returns for a grant it will not honour, so a caller that mishandles it fails here as it would against the real platform.
func stUnsupportedGrantType(requestID, interactionType, grantType string) events.APIGatewayProxyResponse {
	return utils.APIGwRespJSON(http.StatusBadRequest, map[string]interface{}{
		"headers": map[string]string{
			"schema":          "st-schema",
			"version":         "1.0",
			"interactionType": interactionType,
			"requestId":       requestID,
		},
		"globalError": map[string]string{
			"errorEnum": "UNSUPPORTED-GRANT-TYPE",
			"detail":    fmt.Sprintf("grant type: %s is not supported", grantType),
		},
	})
}

// --- Capture (data) endpoints ---------------------------------------------

func handleCoreData(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	if err := webhook.VerifyToken(bearerToken(request)); err != nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Invalid or expired token")), nil
	}
	rmngCtx := newContext(ctx)

	body, err := parseBody(request)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}
	uuid, _ := body["uuid"].(string)
	if uuid == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("uuid is required")), nil
	}
	delete(body, "uuid")

	if err := webhook.StoreCoreData(rmngCtx, uuid, body); err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to store data")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, nil), nil
}

func handleAlexaData(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	if err := webhook.VerifyToken(bearerToken(request)); err != nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Invalid or expired token")), nil
	}
	rmngCtx := newContext(ctx)

	uuid := header(request, "X-Alexa-UUID")
	if uuid == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("X-Alexa-UUID header is required")), nil
	}
	body, err := parseBody(request)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	if err := webhook.StoreAlexaData(rmngCtx, uuid, body); err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to store data")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, nil), nil
}

func handleGVAData(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	if err := webhook.VerifyToken(bearerToken(request)); err != nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Invalid or expired token")), nil
	}
	rmngCtx := newContext(ctx)

	body, err := parseBody(request)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}
	uuid, _ := body["agentUserId"].(string)
	if uuid == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("agentUserId is required in body")), nil
	}

	if err := webhook.StoreGVAData(rmngCtx, uuid, body); err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to store data")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, nil), nil
}

// handleSTData captures a SmartThings state callback. Unlike Alexa (uuid header)
// and GVA (agentUserId in the body), the ST envelope names no user: the callback
// URL and bearer token are what identify the recipient. The token is therefore
// the capture key, and the test reads back with the same value it seeded on the
// user's callback row.
func handleSTData(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	token := bearerToken(request)
	if token == "" {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Bearer token is required")), nil
	}
	rmngCtx := newContext(ctx)

	body, err := parseBody(request)
	if err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}

	if err := webhook.StoreSTData(rmngCtx, token, body); err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to store data")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, nil), nil
}

// --- Validate (read-back) endpoints ---------------------------------------

func handleValidate(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	rmngCtx := newContext(ctx)

	uuid := request.QueryStringParameters["uuid"]
	if uuid == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("uuid is required")), nil
	}

	var (
		payload json.RawMessage
		err     error
	)
	switch request.Resource {
	case "/v1/alexa/validate":
		payload, err = webhook.ValidateAlexaData(rmngCtx, uuid)
	case "/v1/gva/validate":
		payload, err = webhook.ValidateGVAData(rmngCtx, uuid)
	case "/v1/smartthings/validate":
		payload, err = webhook.ValidateSTData(rmngCtx, uuid)
	default:
		payload, err = webhook.ValidateCoreData(rmngCtx, uuid)
	}

	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		if errors.Is(err, webhook.ErrGone) {
			return utils.APIGwRespJSON(http.StatusGone, utils.NewAPIStatus("data expired or not found")), nil
		}
		if errors.Is(err, webhook.ErrInvalidChannel) {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("invalid data format")), nil
		}
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to read data")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, payload), nil
}

// clientMetadataPrefix marks the captures stored as metadata documents, the only ones the keyless route serves.
const clientMetadataPrefix = "client-metadata-"

// handleClientMetadata serves a document a test stored through POST /v1/data, with no credential, as a client serves its metadata document (draft-ietf-oauth-client-id-metadata-document s6). Only ids under clientMetadataPrefix are served, so the route cannot read other captures.
func handleClientMetadata(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	rmngCtx := newContext(ctx)
	documentID := request.PathParameters["documentId"]
	if !strings.HasPrefix(documentID, clientMetadataPrefix) {
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("No such document")), nil
	}
	document, err := webhook.ValidateCoreData(rmngCtx, documentID)
	if errors.Is(err, webhook.ErrGone) {
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("No such document")), nil
	}
	if err != nil {
		rlog.Error(rmngCtx).Err(err).Send()
		return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to read the document")), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, document), nil
}

// --- Matter pair / command relay ------------------------------------------

func handlePair(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	var req pairRequest
	if err := json.Unmarshal([]byte(request.Body), &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}
	if req.FabricID == "" || req.DeviceNodeID == "" || req.AdminVendorID == "" || req.CSRNonce == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("fabricId, deviceNodeId, adminVendorId, and csrNonce are required")), nil
	}
	endpointID := webhook.Pair(req.FabricID, req.DeviceNodeID, req.AdminVendorID, req.CSRNonce)
	return utils.APIGwRespJSON(http.StatusOK, pairResponse{EndpointID: endpointID}), nil
}

func handleCommand(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	endpointID := request.PathParameters["endpointId"]
	if endpointID == "" {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("endpointId is required")), nil
	}
	rmngCtx := newContext(ctx)

	switch request.HTTPMethod {
	case "POST":
		var req commandRequest
		if err := json.Unmarshal([]byte(request.Body), &req); err != nil {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("payload must be valid JSON")), nil
		}
		if req.Payload == "" {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("payload is required")), nil
		}
		record, err := webhook.EnqueueCommand(rmngCtx, endpointID, req.Payload, req.PayloadType)
		if err != nil {
			rlog.Error(rmngCtx).Err(err).Send()
			if errors.Is(err, webhook.ErrInvalidPayload) || errors.Is(err, webhook.ErrMissingTopic) {
				return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("payload must contain a topic")), nil
			}
			return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to enqueue command")), nil
		}
		return utils.APIGwRespJSON(http.StatusOK, record), nil

	case "GET":
		topic := request.QueryStringParameters["topic"]
		if topic == "" {
			return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("topic query parameter is required")), nil
		}
		record, err := webhook.DequeueCommand(rmngCtx, endpointID, topic)
		if err != nil {
			rlog.Error(rmngCtx).Err(err).Send()
			if errors.Is(err, webhook.ErrCommandNotFound) {
				return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("no command found for this endpoint and topic")), nil
			}
			return utils.APIGwRespJSON(http.StatusInternalServerError, utils.NewAPIStatus("Failed to read command")), nil
		}
		return utils.APIGwRespJSON(http.StatusOK, record), nil
	}
	return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
}

// --- LWA + SMAPI (Alexa auto-configuration) --------------------------------
// Stateless stand-ins for the calls the alexa_auto_cfg Lambda makes with the itest's LWA profile (ITEST_LWA_CLIENT_ID), so its end-to-end itest never creates or changes anything at Amazon. Every build succeeds and every skill gets the same fixed messaging credentials.

const mockVendorID = "MOCKVENDOR"

func newMockSkillID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	h := hex.EncodeToString(b)
	return fmt.Sprintf("amzn1.ask.skill.%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

func handleSMAPI(request events.APIGatewayProxyRequest) events.APIGatewayProxyResponse {
	json200 := func(body interface{}) events.APIGatewayProxyResponse { return utils.APIGwRespJSON(http.StatusOK, body) }
	switch request.Resource {
	case "/v1/lwa/token":
		return json200(map[string]interface{}{"access_token": "Atza|itest-mock", "refresh_token": "Atzr|itest-mock", "token_type": "bearer", "expires_in": 3600})
	case "/v1/smapi/v1/vendors":
		return json200(map[string]interface{}{"vendors": []map[string]string{{"id": mockVendorID, "name": "itest mock vendor"}}})
	case "/v1/smapi/v1/skills":
		return json200(map[string]string{"skillId": newMockSkillID()})
	case "/v1/smapi/v1/skills/{skillId}/status":
		return json200(map[string]interface{}{"manifest": map[string]interface{}{"lastUpdateRequest": map[string]string{"status": "SUCCEEDED"}}})
	case "/v1/smapi/v1/skills/{skillId}/credentials":
		return json200(map[string]interface{}{"skillMessagingCredentials": map[string]string{
			"clientId": "amzn1.application-oa2-client.itest-mock", "clientSecret": "itest-mock-secret"}})
	case "/v1/smapi/v1/skills/{skillId}/stages/{stage}/manifest", "/v1/smapi/v1/skills/{skillId}/stages/{stage}/accountLinkingClient":
		return events.APIGatewayProxyResponse{StatusCode: http.StatusNoContent}
	}
	return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Not found"))
}

// smapiRoutes maps each mocked LWA/SMAPI resource to the one method SMAPI serves it with.
var smapiRoutes = map[string]string{
	"/v1/lwa/token":                                                     "POST",
	"/v1/smapi/v1/vendors":                                              "GET",
	"/v1/smapi/v1/skills":                                               "POST",
	"/v1/smapi/v1/skills/{skillId}/status":                              "GET",
	"/v1/smapi/v1/skills/{skillId}/credentials":                         "GET",
	"/v1/smapi/v1/skills/{skillId}/stages/{stage}/manifest":             "PUT",
	"/v1/smapi/v1/skills/{skillId}/stages/{stage}/accountLinkingClient": "PUT",
}

func handler(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	if method, ok := smapiRoutes[request.Resource]; ok {
		if request.HTTPMethod != method {
			return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
		}
		return handleSMAPI(request), nil
	}
	switch request.Resource {
	case "/v1/token", "/v1/alexa/token":
		if request.HTTPMethod == "POST" {
			return handleToken(ctx, request)
		}
	case "/v1/validate", "/v1/alexa/validate", "/v1/gva/validate", "/v1/smartthings/validate":
		if request.HTTPMethod == "GET" {
			return handleValidate(ctx, request)
		}
	case "/v1/data":
		if request.HTTPMethod == "POST" {
			return handleCoreData(ctx, request)
		}
	case "/v1/alexa/data":
		if request.HTTPMethod == "POST" {
			return handleAlexaData(ctx, request)
		}
	case "/v1/gva/token":
		if request.HTTPMethod == "POST" {
			return handleGVAToken(ctx, request)
		}
	case "/v1/gva/data":
		if request.HTTPMethod == "POST" {
			return handleGVAData(ctx, request)
		}
	case "/v1/smartthings/token":
		if request.HTTPMethod == "POST" {
			return handleSTToken(ctx, request)
		}
	case "/v1/smartthings/data":
		if request.HTTPMethod == "POST" {
			return handleSTData(ctx, request)
		}
	case "/v1/pair":
		if request.HTTPMethod == "POST" {
			return handlePair(ctx, request)
		}
	case "/v1/client-metadata/{documentId}":
		if request.HTTPMethod == "GET" {
			return handleClientMetadata(ctx, request)
		}
	case "/v1/{endpointId}/command":
		if request.HTTPMethod == "GET" || request.HTTPMethod == "POST" {
			return handleCommand(ctx, request)
		}
	default:
		return utils.APIGwRespJSON(http.StatusNotFound, utils.NewAPIStatus("Not found")), nil
	}
	return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
}

func main() {
	lambda.Start(handler)
}
