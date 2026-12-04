// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mcpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/utils/oidc"

	"github.com/aws/aws-lambda-go/events"
)

// JSON-RPC types
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  interface{}     `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

type JSONRPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// MCP protocol types.
// External contract — all json tags below must remain camelCase to match the MCP / JSON-RPC spec.
type InitializeResult struct {
	ProtocolVersion string       `json:"protocolVersion"`
	Capabilities    Capabilities `json:"capabilities"`
	ServerInfo      ServerInfo   `json:"serverInfo"`
}

type Capabilities struct {
	Tools *ToolsCapability `json:"tools,omitempty"`
}

type ToolsCapability struct{}

type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type Tool struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema InputSchema `json:"inputSchema"`
}

type InputSchema struct {
	Type       string                 `json:"type"`
	Properties map[string]interface{} `json:"properties,omitempty"`
	Required   []string               `json:"required,omitempty"`
}

type ToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type ToolCallResult struct {
	Content []ToolContent `json:"content"`
	// IsError marks a tool *execution* failure. Per the MCP spec these come back as a
	// successful JSON-RPC result so the model can read the message and retry; JSON-RPC
	// errors stay reserved for protocol-level failures.
	IsError bool `json:"isError,omitempty"`
}

type ToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ToolTextResponse marshals data into the single text content block an MCP tool returns.
// A marshalling failure degrades to a tool error rather than a protocol error, since the
// caller is a model that can act on the message.
func ToolTextResponse(id json.RawMessage, data interface{}) events.APIGatewayV2HTTPResponse {
	jsonData, err := json.Marshal(data)
	if err != nil {
		return ToolErrorResponse(id, "failed to encode tool response: "+err.Error())
	}
	return JSONRPCSuccessResponse(id, ToolCallResult{
		Content: []ToolContent{{Type: "text", Text: string(jsonData)}},
	})
}

// ToolErrorResponse reports a tool execution failure to the model. The message is shown to
// the model verbatim, so it must say what went wrong and what to do instead — never leak
// internal error detail here; log that separately.
//
// "Internal" means anything the model cannot act on: a DynamoDB read, an IoT publish, a shadow
// fetch. An error describing the model's own arguments is the deliberate exception — a
// json.Unmarshal failure names the field it choked on and the shape it wanted ("cannot
// unmarshal string into Go struct field .params of type map[string]interface {}"), which is
// what lets the model fix the call on its next turn, and it says nothing about how the service
// is built. Forward those; substitute guidance for everything else.
func ToolErrorResponse(id json.RawMessage, message string) events.APIGatewayV2HTTPResponse {
	return JSONRPCSuccessResponse(id, ToolCallResult{
		Content: []ToolContent{{Type: "text", Text: message}},
		IsError: true,
	})
}

// ResourceMetadataURL constructs the OAuth Protected Resource Metadata URL
// from the API Gateway request context (RFC 9728).
func ResourceMetadataURL(request events.APIGatewayV2HTTPRequest) string {
	domain := request.RequestContext.DomainName
	if domain == "" {
		return ""
	}
	return fmt.Sprintf("https://%s%s", domain, oidc.OAuthPRMetaPath)
}

func JSONRPCSuccessResponse(id json.RawMessage, result interface{}) events.APIGatewayV2HTTPResponse {
	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
	body, _ := json.Marshal(resp)
	return events.APIGatewayV2HTTPResponse{
		StatusCode: http.StatusOK,
		Headers:    map[string]string{"Access-Control-Allow-Origin": "*", "X-Content-Type-Options": "nosniff", "Content-Type": "application/json"},
		Body:       string(body),
	}
}

func JSONRPCErrorResponse(id json.RawMessage, code int, message string, data interface{}) events.APIGatewayV2HTTPResponse {
	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &JSONRPCError{
			Code:    code,
			Message: message,
			Data:    data,
		},
	}
	body, _ := json.Marshal(resp)

	statusCode := http.StatusOK
	if code == -32001 {
		statusCode = http.StatusUnauthorized
	}

	return events.APIGatewayV2HTTPResponse{
		StatusCode: statusCode,
		Headers:    map[string]string{"Access-Control-Allow-Origin": "*", "X-Content-Type-Options": "nosniff", "Content-Type": "application/json"},
		Body:       string(body),
	}
}

// JSONRPCInternalErrorResponse answers a failure of our own with 500 and JSON-RPC's internal error code, so a client retries rather than discarding its token.
func JSONRPCInternalErrorResponse(id json.RawMessage) events.APIGatewayV2HTTPResponse {
	resp := JSONRPCErrorResponse(id, -32603, "Internal error", nil)
	resp.StatusCode = http.StatusInternalServerError
	return resp
}

// JSONRPCUnauthorizedResponse answers a request that carried no token: 401 with a WWW-Authenticate header naming the protected-resource metadata and no error code (RFC 6750 s3.1).
func JSONRPCUnauthorizedResponse(request events.APIGatewayV2HTTPRequest, id json.RawMessage, message string) events.APIGatewayV2HTTPResponse {
	return bearerChallengeResponse(request, id, message, http.StatusUnauthorized, "")
}

// JSONRPCInvalidTokenResponse answers a token that failed verification: 401 with error="invalid_token", so a client knows to refresh or sign in again.
func JSONRPCInvalidTokenResponse(request events.APIGatewayV2HTTPRequest, id json.RawMessage, message string) events.APIGatewayV2HTTPResponse {
	return bearerChallengeResponse(request, id, message, http.StatusUnauthorized, `error="invalid_token"`)
}

// JSONRPCInsufficientScopeResponse answers a valid token that lacks a required scope: 403 with error="insufficient_scope" and the scopes to ask for, so a client can sign in again for them.
func JSONRPCInsufficientScopeResponse(request events.APIGatewayV2HTTPRequest, id json.RawMessage, scopes []string) events.APIGatewayV2HTTPResponse {
	return bearerChallengeResponse(request, id, "Forbidden: the token lacks the required scope", http.StatusForbidden,
		fmt.Sprintf(`error="insufficient_scope", scope="%s"`, strings.Join(scopes, " ")))
}

// bearerChallengeResponse is a JSON-RPC error whose WWW-Authenticate header names the protected-resource metadata, plus the RFC 6750 error parameters when given.
func bearerChallengeResponse(request events.APIGatewayV2HTTPRequest, id json.RawMessage, message string, status int, errorParams string) events.APIGatewayV2HTTPResponse {
	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &JSONRPCError{
			Code:    -32001,
			Message: message,
		},
	}
	body, _ := json.Marshal(resp)

	headers := map[string]string{
		"Access-Control-Allow-Origin": "*",
		"X-Content-Type-Options":      "nosniff",
		"Content-Type":                "application/json",
	}
	challenge := "Bearer"
	if errorParams != "" {
		challenge += " " + errorParams + ","
	}
	if metaURL := ResourceMetadataURL(request); metaURL != "" {
		challenge += fmt.Sprintf(` resource_metadata="%s"`, metaURL)
	}
	if challenge != "Bearer" {
		headers["WWW-Authenticate"] = strings.TrimSuffix(challenge, ",")
	}

	return events.APIGatewayV2HTTPResponse{
		StatusCode: status,
		Headers:    headers,
		Body:       string(body),
	}
}
