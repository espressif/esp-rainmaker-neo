// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/utils/oidc"

	"github.com/aws/aws-lambda-go/events"
)

// ProtectedResource is what the server tells a client before it holds a token (RFC 9728): who issues its tokens, the names a token may be addressed to, and the scopes worth asking for.
type ProtectedResource struct {
	AuthorizationServer string
	// Resources are every name the server answers on, such as its execute-api URL and its custom domain's, each with the server's path.
	Resources []string
	Scopes    []string
}

// protectedResourceMetadata is the RFC 9728 s2 document.
type protectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ScopesSupported        []string `json:"scopes_supported,omitempty"`
}

// resourceForHost is the server's name on the host a client reached it on, since a client must find the URL it used in the document (RFC 9728 s3.3): host "mcp.example.com" picks "https://mcp.example.com/v1/mcp" over the execute-api name; an unknown host gets the first name.
func (p ProtectedResource) resourceForHost(host string) string {
	for _, name := range p.Resources {
		if u, err := url.Parse(name); err == nil && strings.EqualFold(u.Host, host) {
			return name
		}
	}
	if len(p.Resources) == 0 {
		return ""
	}
	return p.Resources[0]
}

// isMetadataPath accepts the root form the 401 challenge names and the path-inserted form RFC 9728 s3.1 defines for a resource with a path: "/.well-known/oauth-protected-resource" and "/.well-known/oauth-protected-resource/v1/mcp".
func (p ProtectedResource) isMetadataPath(path string) bool {
	if path == oidc.OAuthPRMetaPath {
		return true
	}
	return slices.ContainsFunc(p.Resources, func(name string) bool {
		u, err := url.Parse(name)
		return err == nil && u.Path != "" && path == oidc.OAuthPRMetaPath+u.Path
	})
}

func (p ProtectedResource) metadataResponse(host string) events.APIGatewayV2HTTPResponse {
	// Cannot fail: the document holds only strings.
	body, _ := json.Marshal(protectedResourceMetadata{
		Resource:               p.resourceForHost(host),
		AuthorizationServers:   []string{strings.TrimRight(p.AuthorizationServer, "/")},
		BearerMethodsSupported: []string{"header"},
		ScopesSupported:        p.Scopes,
	})
	return events.APIGatewayV2HTTPResponse{
		StatusCode: http.StatusOK,
		Headers: map[string]string{
			"Content-Type":                "application/json",
			"Cache-Control":               "no-store",
			"Access-Control-Allow-Origin": "*",
			"X-Content-Type-Options":      "nosniff",
		},
		Body: string(body),
	}
}
