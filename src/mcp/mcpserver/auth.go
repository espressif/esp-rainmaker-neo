// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/espressif/esp-rainmaker-neo/src/awsutils/ssmutil"
	"github.com/espressif/esp-rainmaker-neo/src/utils/jwtutil"

	"github.com/aws/aws-lambda-go/events"
	"github.com/lestrrat-go/jwx/v2/jwk"
)

// UserContext is implemented by each project to carry authenticated user info.
type UserContext interface {
	GetUserID() string
	GoContext() context.Context
}

// Authenticator validates an API Gateway request and returns a UserContext.
type Authenticator func(ctx context.Context, req events.APIGatewayV2HTTPRequest) (UserContext, error)

// UserResolver looks up a project-specific user by their user_id (the token sub).
type UserResolver func(ctx context.Context, userID string) (UserContext, error)

// InsufficientScopeError is a valid token that lacks a scope the server requires; the server answers 403 naming the scopes to ask for (RFC 6750 s3.1).
type InsufficientScopeError struct {
	Scopes []string
}

func (e *InsufficientScopeError) Error() string {
	return "the token lacks the required scope " + strings.Join(e.Scopes, " ")
}

// ErrVerifierUnavailable is our own failure to load the keys that verify tokens; the token itself may be valid, so it is answered 500, not invalid_token.
var ErrVerifierUnavailable = errors.New("token verification is unavailable")

// oidcAuthState holds the ESP User OIDC issuer, the audiences it accepts, the JWKS param, and the resolver.
type oidcAuthState struct {
	issuer string
	// audiences are this server's RFC 8707 names, its /v1/mcp URL on each host it answers on; a client id is never one (RFC 9068 s4).
	audiences    []string
	jwksParaName string
	resolver     UserResolver
	// requiredScopes must all be in a token's scope claim, since the scope is what the person consented to.
	requiredScopes []string

	mu   sync.Mutex
	jwks jwk.Set
}

// NewOIDCAuthenticator creates an Authenticator that validates ESP User OIDC JWTs (iss==issuer, aud one of audiences) against the JWKS in jwksParamName and resolves the token's sub (== opaque user_id) to a user via the provided UserResolver. No audiences refuses every token; a token missing any requiredScopes is an InsufficientScopeError.
func NewOIDCAuthenticator(issuer string, audiences []string, jwksParamName string, resolver UserResolver, requiredScopes ...string) Authenticator {
	state := &oidcAuthState{
		issuer:         strings.TrimRight(issuer, "/"),
		audiences:      audiences,
		jwksParaName:   jwksParamName,
		resolver:       resolver,
		requiredScopes: requiredScopes,
	}

	return state.authenticate
}

func (s *oidcAuthState) getJWKS(ctx context.Context) (jwk.Set, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.jwks != nil {
		return s.jwks, nil
	}

	jwksJSON, err := ssmutil.GetParameterWithCaching(ctx, s.jwksParaName, false)
	if err != nil {
		return nil, fmt.Errorf("failed to get JWKS: %w", err)
	}
	if jwksJSON == "" {
		return nil, fmt.Errorf("JWKS value is empty for parameter %s", s.jwksParaName)
	}

	keySet, err := jwtutil.ParseJWKS(jwksJSON)
	if err != nil {
		return nil, err
	}

	s.jwks = keySet
	return keySet, nil
}

func (s *oidcAuthState) authenticate(ctx context.Context, request events.APIGatewayV2HTTPRequest) (UserContext, error) {
	authHeader := request.Headers["Authorization"]
	if authHeader == "" {
		authHeader = request.Headers["authorization"]
	}
	if authHeader == "" {
		return nil, fmt.Errorf("missing Authorization header")
	}

	token := strings.TrimPrefix(authHeader, "Bearer ")
	if token == authHeader {
		return nil, fmt.Errorf("invalid Authorization header format")
	}

	keySet, err := s.getJWKS(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrVerifierUnavailable, err)
	}

	claims, err := jwtutil.VerifyJWT(token, keySet)
	if err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	if err := jwtutil.AssertOIDCClaims(claims, s.issuer); err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	// Resource-server path: only an access token is accepted (an id token must not authorize
	// MCP calls). RFC 9700 token substitution.
	if err := jwtutil.AssertTokenUse(claims, jwtutil.TokenUseAccess); err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	if err := jwtutil.AssertAudience(claims, s.audiences...); err != nil {
		return nil, err
	}
	granted, _ := claims["scope"].(string)
	for _, required := range s.requiredScopes {
		if !slices.Contains(strings.Fields(granted), required) {
			return nil, &InsufficientScopeError{Scopes: s.requiredScopes}
		}
	}

	userID, _ := claims["sub"].(string)
	return s.resolver(ctx, userID)
}
