// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package claim

import (
	"context"
	"net/http"

	"github.com/aws/aws-lambda-go/events"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/principal"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// ResolveCaller returns the request context and the caller's ID; a non-zero status means the request is rejected with it. The caller is part of the claim key, so one caller's claim never replaces the certificate on another caller's device.
func ResolveCaller(ctx context.Context, request events.APIGatewayProxyRequest, variant Variant) (*rmngctx.RmngContext, string, int) {
	if !variant.RequiresCaller() {
		return rmngctx.NewRmngContextWithCtx(ctx, user.NewUser("")), "", 0
	}

	rctx := principal.FromAPIRequest(ctx, request)
	callerID := rctx.GetID()
	// An empty ID would share the no-caller variant's claim key.
	if callerID == "" {
		return nil, "", http.StatusUnauthorized
	}
	return rctx, callerID, 0
}
