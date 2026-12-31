// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package main serves GET, PATCH and DELETE on /v1/user/custom-data: the signed-in user's own custom data, under the rules in docs/en/specs/custom-data.md.
package main

import (
	"context"
	"net/http"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	"github.com/espressif/esp-rainmaker-neo/src/rmneo/customdata"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/principal"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngrequest"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

type customDataRequest struct {
	CustomData customdata.CustomDataPatch `json:"custom_data"`
}

func handleRequest(context context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	ctx := principal.FromAPIRequest(context, request)
	if ctx == nil {
		return utils.APIGwRespJSON(http.StatusUnauthorized, utils.NewAPIStatus("Unauthorized")), nil
	}

	switch request.HTTPMethod {
	case http.MethodGet:
		return handleGetUserCustomData(ctx, request)
	case http.MethodPatch:
		return handlePatchUserCustomData(ctx, request)
	case http.MethodDelete:
		return handleDeleteUserCustomData(ctx)
	}
	return utils.APIGwRespJSON(http.StatusMethodNotAllowed, utils.NewAPIStatus("Method not allowed")), nil
}

func handleGetUserCustomData(ctx *rmngctx.RmngContext, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	data, err := user.GetCustomData(ctx, rmngrequest.ParseQueryList(request.QueryStringParameters, "keys"))
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, data), nil
}

func handlePatchUserCustomData(ctx *rmngctx.RmngContext, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	if err := customdata.CheckRequestBodySize(request.Body); err != nil {
		return utils.APIErrorRespJSON(err), nil
	}
	var req customDataRequest
	if err := rmngrequest.ExtractRequestStruct(request, &req); err != nil {
		return utils.APIGwRespJSON(http.StatusBadRequest, utils.NewAPIStatus("Invalid request body")), nil
	}
	data, err := user.UpdateCustomData(ctx, req.CustomData)
	if err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespJSON(http.StatusOK, data), nil
}

func handleDeleteUserCustomData(ctx *rmngctx.RmngContext) (events.APIGatewayProxyResponse, error) {
	if err := user.ClearCustomData(ctx); err != nil {
		rlog.Error(ctx).Err(err).Send()
		return utils.APIErrorRespJSON(err), nil
	}
	return utils.APIGwRespNoContent(), nil
}

func main() {
	lambda.Start(handleRequest)
}
