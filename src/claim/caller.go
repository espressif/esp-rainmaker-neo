// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim

import (
	"context"
	"net/http"

	"github.com/aws/aws-lambda-go/events"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/principal"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// ResolveCaller returns the request context and the caller's ID; a non-zero status means the request is rejected with it. Every implemented variant needs an authenticated user, and the caller is part of the claim key, so one caller's claim never replaces the certificate on another caller's device.
func ResolveCaller(ctx context.Context, request events.APIGatewayProxyRequest) (*rmngctx.RmngContext, string, int) {
	rctx := principal.FromAPIRequest(ctx, request)
	callerID := rctx.GetID()
	if callerID == "" {
		return nil, "", http.StatusUnauthorized
	}
	return rctx, callerID, 0
}
