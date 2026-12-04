// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/aws/aws-lambda-go/events"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("protected-resource metadata (RFC 9728)", func() {
	const (
		issuer      = "https://sso.example.com"
		domainName  = "https://mcp.example.com/v1/mcp"
		executeName = "https://abc123.execute-api.us-east-1.amazonaws.com/v1/mcp"
	)
	server := NewServer("test", "1", nil, ProtectedResource{
		AuthorizationServer: issuer + "/",
		Resources:           []string{executeName, domainName},
		Scopes:              []string{"openid", "email", "offline_access"},
	})

	get := func(host, path string) events.APIGatewayV2HTTPResponse {
		resp, err := server.HandleRequest(context.Background(), events.APIGatewayV2HTTPRequest{
			RawPath: path,
			RequestContext: events.APIGatewayV2HTTPRequestContext{
				DomainName: host,
				HTTP:       events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: http.MethodGet},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		return resp
	}

	DescribeTable("names ESP User as the authorization server and the resource by the host the client used",
		func(host, path, resource string) {
			resp := get(host, path)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(resp.Headers).To(HaveKeyWithValue("Content-Type", "application/json"))
			Expect(resp.Headers).To(HaveKeyWithValue("Access-Control-Allow-Origin", "*"), "a browser client reads it before it has a token")
			var doc protectedResourceMetadata
			Expect(json.Unmarshal([]byte(resp.Body), &doc)).To(Succeed())
			Expect(doc).To(Equal(protectedResourceMetadata{
				Resource:               resource,
				AuthorizationServers:   []string{issuer},
				BearerMethodsSupported: []string{"header"},
				ScopesSupported:        []string{"openid", "email", "offline_access"},
			}))
		},
		Entry("the root form the 401 challenge names, on the custom domain", "mcp.example.com", "/.well-known/oauth-protected-resource", domainName),
		Entry("the path-inserted form (s3.1)", "mcp.example.com", "/.well-known/oauth-protected-resource/v1/mcp", domainName),
		Entry("the execute-api host, which a strict client checks against the URL it used (s3.3)", "abc123.execute-api.us-east-1.amazonaws.com", "/.well-known/oauth-protected-resource", executeName),
		Entry("an unknown host, which gets the first name", "other.example.com", "/.well-known/oauth-protected-resource", executeName),
	)

	DescribeTable("answers every other GET with the 401 that starts discovery (negative)",
		func(path string) {
			resp := get("mcp.example.com", path)
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
			Expect(resp.Headers["WWW-Authenticate"]).To(Equal(`Bearer resource_metadata="https://mcp.example.com/.well-known/oauth-protected-resource"`))
		},
		Entry("the MCP endpoint", "/v1/mcp"),
		Entry("a path-inserted form naming another path", "/.well-known/oauth-protected-resource/other"),
		Entry("the authorization server's metadata, which ESP User serves", "/.well-known/oauth-authorization-server"),
	)
})
