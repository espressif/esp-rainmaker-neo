// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"strings"

	_ "github.com/espressif/esp-rainmaker-neo/src/rmneo/node/transport/all"

	mcpserver "mcp-server"

	scopepkg "github.com/espressif/esp-rainmaker-neo/src/espuser/scope"
	"github.com/espressif/esp-rainmaker-neo/src/rmneo/user"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"

	"github.com/aws/aws-lambda-go/lambda"
)

const (
	serverName    = "rainmaker-mcp"
	serverVersion = "1.0.0"
)

// rmngUserContext adapts rmngctx.RmngContext to the mcpserver.UserContext interface.
type rmngUserContext struct {
	rmngCtx *rmngctx.RmngContext
}

func (u *rmngUserContext) GetUserID() string {
	return u.rmngCtx.GetID()
}

func (u *rmngUserContext) GoContext() context.Context {
	return u.rmngCtx.Context
}

func resolveRmngUser(ctx context.Context, userID string) (mcpserver.UserContext, error) {
	newUser := user.NewUser(userID)
	rmngCtx := rmngctx.NewRmngContextWithCtx(ctx, newUser)
	return &rmngUserContext{rmngCtx}, nil
}

// acceptedAudiences are this server's own names, the only audiences a token for it may carry.
func acceptedAudiences() []string {
	return strings.FieldsFunc(os.Getenv("ACCEPTED_AUDIENCES"), func(r rune) bool { return r == ',' })
}

// createServerAuth is a var so tests can override the authenticator. Every tool reads or changes the person's devices, so a token must carry smarthome, the scope consent names as "control your devices".
var createServerAuth = func() mcpserver.Authenticator {
	return mcpserver.NewOIDCAuthenticator(os.Getenv("USER_ISSUER"), acceptedAudiences(), os.Getenv("USER_JWKS_PARA_NAME"), resolveRmngUser, scopepkg.SmartHome)
}

// protectedResource names ESP User as the server's authorization server; offline_access is listed because a connector acts while the person is away, and smarthome because every tool needs it.
func protectedResource() mcpserver.ProtectedResource {
	return mcpserver.ProtectedResource{
		AuthorizationServer: os.Getenv("USER_ISSUER"),
		Resources:           acceptedAudiences(),
		Scopes:              []string{scopepkg.OpenID, scopepkg.Email, scopepkg.OfflineAccess, scopepkg.SmartHome},
	}
}

func createServer() *mcpserver.Server {
	server := mcpserver.NewServer(serverName, serverVersion, createServerAuth(), protectedResource())
	registerTools(server)
	return server
}

func main() {
	lambda.Start(createServer().HandleRequest)
}
