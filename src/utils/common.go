// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/aws/aws-lambda-go/events"
)

type APIStatus struct {
	Message string `json:"message"`
}

func NewAPIStatus(message string) *APIStatus {
	return &APIStatus{Message: message}
}

// APIErrorRespJSON is the API Gateway response a client sees for err: rmerror.NewRMError(nil, "x").WithClientStatus(403, "No access") -> 403 {"message":"No access"}; any other error -> 500 {"message":"Internal Server Error"}, so internal text never reaches the client.
func APIErrorRespJSON(err error) events.APIGatewayProxyResponse {
	return APIGwRespJSON(apiStatusFromError(err))
}

func apiStatusFromError(err error) (int, *APIStatus) {
	var rmErr *rmerror.RMError
	if !errors.As(err, &rmErr) {
		return http.StatusInternalServerError, NewAPIStatus(http.StatusText(http.StatusInternalServerError))
	}
	status, message := rmErr.ClientError()
	return status, NewAPIStatus(message)
}

// apigwResponse sets the CORS header on every response, a bodiless 204 included, since a browser discards a cross-origin response without it. An empty contentType omits Content-Type.
func apigwResponse(statusCode int, body string, contentType string) events.APIGatewayProxyResponse {
	headers := map[string]string{"Access-Control-Allow-Origin": "*", "X-Content-Type-Options": "nosniff"}
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	return events.APIGatewayProxyResponse{StatusCode: statusCode, Headers: headers, Body: body}
}

func APIGwRespJSON(statusCode int, body interface{}) events.APIGatewayProxyResponse {
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return apigwResponse(http.StatusInternalServerError, `{"error": "Failed to marshal response body"}`, "application/json")
	}
	return apigwResponse(statusCode, string(jsonBody), "application/json")
}

func APIGwRespNoContent() events.APIGatewayProxyResponse {
	return apigwResponse(http.StatusNoContent, "", "")
}

func APIGwRespText(statusCode int, body string) events.APIGatewayProxyResponse {
	return apigwResponse(statusCode, body, "text/plain")
}
