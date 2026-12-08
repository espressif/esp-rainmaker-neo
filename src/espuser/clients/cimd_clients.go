// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/oauth_clients_db"
	scopepkg "github.com/espressif/esp-rainmaker-neo/src/espuser/scope"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
	"github.com/espressif/esp-rainmaker-neo/src/utils/httpclient"
	"github.com/espressif/esp-rainmaker-neo/src/utils/oidc"
)

// A client may name itself by the https URL of its Client ID Metadata Document (draft-ietf-oauth-client-id-metadata-document-03) instead of registering. Spec: espuser/docs/specs/metadata-document-clients.md.

// CIMDClientSettingsID is the registry row holding the shared settings every client ID metadata document (CIMD) client gets; it is never a client itself.
const CIMDClientSettingsID = "cimd-client-settings"

// metadataDocumentHost is how a metadata-document client is named to a person: the host that serves its document, which the fetch proves, rather than a name the document asserts. "https://app.example.com/client.json" -> "app.example.com".
func metadataDocumentHost(clientID string) string {
	u, err := url.Parse(clientID)
	if err != nil {
		return ""
	}
	return u.Host
}

// clientFromSharedSettings builds one metadata-document client from the shared settings row: whatever the row says, the client is public, PKCE-bound and third-party.
func clientFromSharedSettings(clientID string, settings *oauth_clients_db.OAuthClientEntry) *oauth_clients_db.OAuthClientEntry {
	return &oauth_clients_db.OAuthClientEntry{
		ClientID:         clientID,
		ClientName:       metadataDocumentHost(clientID),
		ClientType:       oauth_clients_db.ClientTypePublic,
		ApplicationType:  oauth_clients_db.ApplicationTypeWeb,
		GrantTypes:       []string{oidc.GrantAuthorizationCode, oidc.GrantRefreshToken},
		Scopes:           settings.Scopes,
		AllowedResources: settings.AllowedResources,
		DefaultResource:  settings.DefaultResource,
		AllowedProviders: settings.AllowedProviders,
		AllowSignUp:      settings.AllowSignUp,
		RequirePKCE:      utils.Ptr(true),
	}
}

// readCIMDClient builds a metadata-document client from the shared settings row; it has no row of its own.
func (s *Service) readCIMDClient(clientID string) (*oauth_clients_db.OAuthClientEntry, error) {
	if !isValidMetadataDocumentURL(clientID) {
		return nil, ErrClientNotFound
	}
	settings, err := s.readEntry(CIMDClientSettingsID)
	if err != nil {
		return nil, err
	}
	return clientFromSharedSettings(clientID, settings), nil
}

// cimdAllowsRedirectURI also lets a loopback redirect differ from the document's in its port, since a native app listens on whatever port is free (RFC 8252 s7.3).
func cimdAllowsRedirectURI(c *ClientResponse, uri string) bool {
	return slices.ContainsFunc(c.RedirectURIs, func(documented string) bool {
		return documented == uri || sameRedirectExceptPort(documented, uri)
	})
}

// connectorGrantScopes are given to every metadata-document client whose shared settings hold them, asked for or not: they describe the grant itself (it outlives sign-outs; it controls the person's devices), which the consent screen must state whatever the client asked.
var connectorGrantScopes = []string{scopepkg.OfflineAccess, scopepkg.SmartHome}

// cimdGrantedScope narrows the request to what the shared settings allow (RFC 6749 s3.3) and adds connectorGrantScopes: "openid account:sessions" with settings allowing openid and offline_access -> "openid offline_access".
func cimdGrantedScope(c *ClientResponse, requested string) (string, bool) {
	scopes := slices.DeleteFunc(strings.Fields(requested), func(scope string) bool { return !collections.Contains(c.Scopes, scope) })
	for _, always := range connectorGrantScopes {
		if collections.Contains(c.Scopes, always) && !slices.Contains(scopes, always) {
			scopes = append(scopes, always)
		}
	}
	return strings.Join(scopes, " "), len(scopes) > 0
}

// cimdDisplay names the client by the host serving its document, which the fetch proves, never by the name the document claims.
func cimdDisplay(c *ClientResponse) Display {
	host := metadataDocumentHost(c.ClientID)
	return Display{Name: host, Host: host, ClientID: c.ClientID}
}

// loadCIMDDocument fetches the document, so the client's redirect URIs are as the document states them now.
func loadCIMDDocument(ctx context.Context, c *ClientResponse) error {
	doc, err := fetchMetadataDocument(ctx, c.ClientID)
	if err != nil {
		return err
	}
	c.RedirectURIs = doc.RedirectURIs
	return nil
}

// sameRedirectExceptPort reports whether a requested loopback redirect is the document's own, differing only in its port, since a native app listens on whatever port is free (RFC 8252 s7.3): document "http://127.0.0.1/cb" matches "http://127.0.0.1:53127/cb", not "http://localhost:53127/cb".
func sameRedirectExceptPort(documented, requested string) bool {
	d, err := url.Parse(documented)
	if err != nil || d.Scheme != "http" || !loopbackHosts[d.Hostname()] {
		return false
	}
	r, err := url.Parse(requested)
	if err != nil || r.Hostname() != d.Hostname() {
		return false
	}
	samePort := *r
	samePort.Host = d.Host
	return samePort.String() == d.String()
}

// maxMetadataDocumentBytes is the document size limit draft s10.11 suggests.
const maxMetadataDocumentBytes = 5 * 1024

// ErrInvalidMetadataDocument is a client's document that cannot be fetched or breaks a rule of the draft.
var ErrInvalidMetadataDocument = errors.New("invalid client metadata document")

// isMetadataDocumentClientID reports whether a client id is a metadata document URL: "https://app.example.com/oauth/client.json" -> true, "rm_abc" -> false. Registration refuses an https:// id, so the prefix alone decides.
func isMetadataDocumentClientID(clientID string) bool {
	return strings.HasPrefix(clientID, "https://")
}

// isValidMetadataDocumentURL applies draft s3: "https://app.example.com/client.json" passes; a bare host, a "." or ".." segment, credentials or a fragment fail. A non-ASCII host ("https://chаtgpt.com/...", Cyrillic а) fails too, since consent prints the host and a homograph would pass for a real one.
func isValidMetadataDocumentURL(clientID string) bool {
	u, err := url.Parse(clientID)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.Contains(clientID, "#") {
		return false
	}
	if strings.ContainsFunc(u.Host, func(r rune) bool { return r > unicode.MaxASCII }) {
		return false
	}
	if u.Path == "" || u.Path == "/" {
		return false
	}
	return !slices.ContainsFunc(strings.Split(u.Path, "/"), func(segment string) bool {
		return segment == "." || segment == ".."
	})
}

// metadataDocument is the part of a client's document this server reads; the two secret fields are kept raw only to detect them.
type metadataDocument struct {
	ClientID                 string          `json:"client_id"`
	RedirectURIs             []string        `json:"redirect_uris"`
	TokenEndpointAuthMethod  string          `json:"token_endpoint_auth_method"`
	TokenEndpointAuthMethods []string        `json:"token_endpoint_auth_methods_supported"`
	GrantTypes               []string        `json:"grant_types"`
	ResponseTypes            []string        `json:"response_types"`
	ClientSecret             json.RawMessage `json:"client_secret"`
	ClientSecretExpiresAt    json.RawMessage `json:"client_secret_expires_at"`
}

// offersPublicAuth reports whether the client can sign in as a public client. A client that lists none beside other methods uses none here, because discovery advertises none alone: {"token_endpoint_auth_method": "private_key_jwt", "token_endpoint_auth_methods_supported": ["none", "private_key_jwt"]} -> true.
func (doc *metadataDocument) offersPublicAuth() bool {
	if len(doc.TokenEndpointAuthMethods) > 0 {
		return slices.Contains(doc.TokenEndpointAuthMethods, oidc.TokenAuthNone)
	}
	return doc.TokenEndpointAuthMethod == "" || doc.TokenEndpointAuthMethod == oidc.TokenAuthNone
}

// fetchMetadataDocument reads the document over the SSRF-safe client, which follows no redirect and dials no private address, since the URL comes from an unauthenticated request (draft s6, s10.7). It makes one attempt: a second 10 s attempt would not fit API Gateway's 29 s, and the person can reload the sign-in.
func fetchMetadataDocument(ctx context.Context, clientID string) (*metadataDocument, error) {
	body, err := httpclient.FetchBounded(ctx, clientID, httpclient.GetSSRFSafe(), maxMetadataDocumentBytes+1)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidMetadataDocument, err)
	}
	return parseMetadataDocument(clientID, body)
}

// parseMetadataDocument enforces what the draft requires of a document this server accepts, and the registration rules for each redirect URI.
func parseMetadataDocument(clientID string, body []byte) (*metadataDocument, error) {
	invalid := func(why string) error {
		return fmt.Errorf("%w: %s", ErrInvalidMetadataDocument, why)
	}
	if len(body) > maxMetadataDocumentBytes {
		return nil, invalid(fmt.Sprintf("larger than %d bytes", maxMetadataDocumentBytes))
	}
	var doc metadataDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, invalid("not a JSON object")
	}
	switch {
	case doc.ClientID != clientID:
		return nil, invalid("client_id is not the document's URL")
	case doc.ClientSecret != nil || doc.ClientSecretExpiresAt != nil:
		return nil, invalid("a document may not carry a client secret")
	case !doc.offersPublicAuth():
		return nil, invalid("only a public client, token_endpoint_auth_method none, is supported")
	case len(doc.GrantTypes) > 0 && !slices.Contains(doc.GrantTypes, oidc.GrantAuthorizationCode):
		return nil, invalid("grant_types lacks authorization_code")
	case len(doc.ResponseTypes) > 0 && !slices.Contains(doc.ResponseTypes, oidc.ResponseTypeCode):
		return nil, invalid("response_types lacks code")
	case len(doc.RedirectURIs) == 0:
		return nil, invalid("redirect_uris is empty")
	}
	for _, uri := range doc.RedirectURIs {
		if err := validateRedirectURI("redirect_uris", uri); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidMetadataDocument, err)
		}
	}
	return &doc, nil
}
