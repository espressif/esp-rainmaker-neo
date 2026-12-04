// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/aws/aws-lambda-go/events"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the WWW-Authenticate challenge (RFC 6750 s3)", func() {
	const metadata = `resource_metadata="https://mcp.example.com/.well-known/oauth-protected-resource"`

	toolsList := func(refusal error, authorization string) events.APIGatewayV2HTTPResponse {
		server := NewServer("test", "1", func(ctx context.Context, req events.APIGatewayV2HTTPRequest) (UserContext, error) {
			return nil, refusal
		}, ProtectedResource{})
		headers := map[string]string{}
		if authorization != "" {
			headers["authorization"] = authorization
		}
		resp, err := server.HandleRequest(context.Background(), events.APIGatewayV2HTTPRequest{
			Headers: headers,
			Body:    `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			RequestContext: events.APIGatewayV2HTTPRequestContext{
				DomainName: "mcp.example.com",
				HTTP:       events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: http.MethodPost},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		return resp
	}

	It("names only the metadata when the request carries no token", func() {
		resp := toolsList(nil, "")
		Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		Expect(resp.Headers["WWW-Authenticate"]).To(Equal("Bearer " + metadata))
	})

	It("says invalid_token when the token fails verification, so the client refreshes or signs in again", func() {
		resp := toolsList(errors.New("invalid token: expired"), "Bearer expired")
		Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		Expect(resp.Headers["WWW-Authenticate"]).To(Equal(`Bearer error="invalid_token", ` + metadata))
	})

	It("keeps the cause of a refused token out of the body", func() {
		resp := toolsList(errors.New("invalid token: signature from key kid-7 failed"), "Bearer forged")
		Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		Expect(resp.Body).NotTo(ContainSubstring("kid-7"))
	})

	It("answers 500 without a challenge when our own key load fails, so the client keeps its token (negative)", func() {
		resp := toolsList(fmt.Errorf("%w: ssm: ParameterNotFound /espuser/jwks", ErrVerifierUnavailable), "Bearer valid")
		Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
		Expect(resp.Headers).NotTo(HaveKey("WWW-Authenticate"))
		Expect(resp.Body).NotTo(ContainSubstring("jwks"))
		Expect(resp.Body).To(ContainSubstring("-32603"))
	})

	It("answers 403 insufficient_scope naming the scope when a valid token lacks it", func() {
		resp := toolsList(&InsufficientScopeError{Scopes: []string{"smarthome"}}, "Bearer valid")
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
		Expect(resp.Headers["WWW-Authenticate"]).To(Equal(`Bearer error="insufficient_scope", scope="smarthome", ` + metadata))
	})
})
