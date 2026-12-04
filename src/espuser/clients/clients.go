// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

// Package clients is the ESP User OAuth-client service over espuser-oauth-clients: create,
// list, patch, delete, enforcing the client write-invariants. Spec: espuser/docs/en/specs/admin-clients.md.
package clients

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
	"github.com/espressif/esp-rainmaker-neo/src/utils/oidc"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/oauth_clients_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rlog"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmngctx"
)

// Callers collapse both to invalid_client (RFC 6749 §5.2), so the endpoint is no oracle for which clients or secrets exist.
var (
	ErrClientNotFound   = errors.New("client not found")
	ErrClientAuthFailed = errors.New("client authentication failed")
)

// ErrNotFirstParty refuses a client that is not one of our own apps, or not registered at all, on the account's own endpoints.
var ErrNotFirstParty = errors.New("client is not first-party")

// Service manages the OAuth client registry.
type Service struct {
	db *oauth_clients_db.OAuthClientsDB
}

func NewService(rmngCtx *rmngctx.RmngContext) *Service {
	return &Service{db: oauth_clients_db.NewOAuthClientsDB(rmngCtx)}
}

// ClientResponse is the API view of a registered client. client_secret is populated only when the
// caller opts in (get_secret); a client's secret presence is otherwise implied by client_type.
type ClientResponse struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name,omitempty"`
	ClientType              string   `json:"client_type"`
	ApplicationType         string   `json:"application_type"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	RedirectURIs            []string `json:"redirect_uris,omitempty"`
	PostLogoutRedirectURIs  []string `json:"post_logout_redirect_uris,omitempty"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types"`
	Scopes                  []string `json:"scopes,omitempty"`
	AllowedResources        []string `json:"allowed_resources,omitempty"`
	DefaultResource         string   `json:"default_resource,omitempty"`
	AllowedProviders        []string `json:"allowed_providers,omitempty"`
	RequirePKCE             bool     `json:"require_pkce"`
	// FirstParty marks a client we ship ourselves; only a first-party client may manage a user's own sessions.
	FirstParty bool `json:"first_party"`
	// LogoURI is the RFC 7591 s2 logo, held as a data: URI so the consent page can show it under img-src 'self' data:.
	LogoURI string `json:"logo_uri,omitempty"`
	// AllowSignUp is whether this client's sign-in page offers account creation; a page-only choice, since sign-up itself names no client.
	AllowSignUp  bool   `json:"allow_sign_up"`
	ClientSecret string `json:"client_secret,omitempty"`
	CreatedAt    int64  `json:"created_at,omitempty"`
	UpdatedAt    int64  `json:"updated_at,omitempty"`
}

// IsNative reports whether the client is a native app, whose login holds a session of its own.
func (c *ClientResponse) IsNative() bool {
	return c.ApplicationType == oauth_clients_db.ApplicationTypeNative
}

// AllowsRedirectURI reports whether the client may be sent back to uri: an exact match of one of its redirect URIs (RFC 9700 §2.1).
func (c *ClientResponse) AllowsRedirectURI(uri string) bool {
	if isMetadataDocumentClientID(c.ClientID) {
		return cimdAllowsRedirectURI(c, uri)
	}
	return dbAllowsRedirectURI(c, uri)
}

// AllowsPostLogoutRedirectURI reports whether uri exactly matches a registered
// post-logout redirect. Same exact-match rule as AllowsRedirectURI, and the same reason: a
// logout endpoint that will forward the browser anywhere is an open redirect wearing the
// issuer's hostname.
//
// A client with none registered may pass none -- absent must not read as "any", or the
// check enforces nothing. The caller then lands the user on the issuer's own page instead.
func (c *ClientResponse) AllowsPostLogoutRedirectURI(uri string) bool {
	return collections.Contains(c.PostLogoutRedirectURIs, uri)
}

// AllowsScopes reports whether every space-delimited requested scope is within the client's allowed set.
func (c *ClientResponse) AllowsScopes(requestedScope string) bool {
	for _, want := range strings.Fields(requestedScope) {
		if !collections.Contains(c.Scopes, want) {
			return false
		}
	}
	return true
}

// GrantedScope is the scope a sign-in asking for requested is granted; false is invalid_scope (RFC 6749 s4.1.2.1).
func (c *ClientResponse) GrantedScope(requested string) (string, bool) {
	if isMetadataDocumentClientID(c.ClientID) {
		return cimdGrantedScope(c, requested)
	}
	return dbGrantedScope(c, requested)
}

// AllowsResource reports whether the client may request a token for this RFC 8707 resource.
//
// Exact string equality, like redirect URIs and for the same reason: a prefix or suffix rule
// is an opening. A client with no registered resources may request none -- absent must not
// read as "any", or the parameter enforces nothing.
func (c *ClientResponse) AllowsResource(resource string) bool {
	return collections.Contains(c.AllowedResources, resource)
}

// AllowsProvider reports whether this client may offer the named identity provider.
//
// No registered providers means every provider, not none -- the reverse of AllowsResource
// above. A resource is something a client must be entitled to, so absent must fail closed.
// A provider list is a menu narrowing what the chooser shows, and an absent menu can only
// sensibly mean "all of them": read the other way, every client registered before this
// field existed would be unable to log in at all.
func (c *ClientResponse) AllowsProvider(provider string) bool {
	return len(c.AllowedProviders) == 0 || collections.Contains(c.AllowedProviders, provider)
}

// readClient reads the row a client is held to: its own for a DB client, the shared settings for a CIMD client.
func (s *Service) readClient(clientID string) (*oauth_clients_db.OAuthClientEntry, error) {
	if isMetadataDocumentClientID(clientID) {
		return s.readCIMDClient(clientID)
	}
	return s.registeredEntry(clientID)
}

func (s *Service) readEntry(clientID string) (*oauth_clients_db.OAuthClientEntry, error) {
	entry, err := s.db.GetClient(clientID)
	if errors.Is(err, oauth_clients_db.ErrOAuthClientNotFound) {
		return nil, ErrClientNotFound
	}
	return entry, err
}

// AuthenticateClient authenticates a client per RFC 6749 §2.3 (a confidential client must present its matching secret, a public client none) and returns the client it read, so the caller need not read it again.
func (s *Service) AuthenticateClient(clientID, clientSecret string) (*ClientResponse, error) {
	if clientID == "" {
		return nil, ErrClientAuthFailed
	}
	entry, err := s.readClient(clientID)
	if err != nil {
		return nil, err
	}

	if entry.ClientType == oauth_clients_db.ClientTypeConfidential {
		// Constant-time compare to avoid leaking the secret via timing.
		if clientSecret == "" || subtle.ConstantTimeCompare([]byte(clientSecret), []byte(entry.Secret)) != 1 {
			return nil, ErrClientAuthFailed
		}
	} else if clientSecret != "" {
		return nil, ErrClientAuthFailed
	}
	client := toClient(entry, false)
	return &client, nil
}

// AuthenticateForOAuth authenticates a client and maps the outcome to an OAuth response for the
// token/revoke endpoints: errCode is the RFC 6749 §5.2 code ("" when authenticated), and internal
// is true only for an unexpected (non-auth) error so the caller can pick 500 vs 401. Callers build
// the actual response so the clients package stays free of the HTTP/response layer.
func (s *Service) AuthenticateForOAuth(clientID, clientSecret string) (client *ClientResponse, errCode string, internal bool) {
	client, err := s.AuthenticateClient(clientID, clientSecret)
	switch {
	case err == nil:
		return client, "", false
	case errors.Is(err, ErrClientNotFound), errors.Is(err, ErrClientAuthFailed):
		return nil, oidc.OAuthErrInvalidClient, false
	default:
		// An unexpected (non-auth) error — e.g. a DynamoDB failure reading the registry. Log it:
		// the caller collapses this to a generic server_error, so this is the only record of the cause.
		rlog.Error(context.TODO()).Err(err).Str("client_id", clientID).Msg("Client authentication failed on an internal error")
		return nil, oidc.OAuthErrServerError, true
	}
}

// IsRegistered reports whether the client has a registration of its own, which a CIMD client never has; enterprise's OTP direct-token sign-in gates on it. An unknown client is false, not an error.
func (s *Service) IsRegistered(clientID string) (bool, error) {
	if isMetadataDocumentClientID(clientID) {
		return false, nil
	}
	_, err := s.registeredEntry(clientID)
	if errors.Is(err, ErrClientNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Get returns a client (never its secret) for validating requests against its metadata; unknown is ErrClientNotFound. A metadata-document client comes back without its redirect URIs, which only its document holds.
func (s *Service) Get(clientID string) (*ClientResponse, error) {
	entry, err := s.readClient(clientID)
	if err != nil {
		return nil, err
	}
	c := toClient(entry, false)
	return &c, nil
}

// GetForAuthorization is Get for the start of a sign-in, the one place a client may be completed from the network.
func (s *Service) GetForAuthorization(ctx context.Context, clientID string) (*ClientResponse, error) {
	client, err := s.Get(clientID)
	if err != nil {
		return nil, err
	}
	if isMetadataDocumentClientID(client.ClientID) {
		if err := loadCIMDDocument(ctx, client); err != nil {
			return nil, err
		}
	}
	return client, nil
}

// Display is how a client presents itself to a person; any field may be empty.
type Display struct {
	Name    string
	LogoURI string
	// Host is the host serving a metadata-document client's document, the one fact about it the fetch proves.
	Host string
	// ClientID is a metadata-document client's full id, its document's URL, which consent prints; a registered client's id is never shown.
	ClientID string
}

// Display is how this client presents itself to a person.
func (c *ClientResponse) Display() Display {
	if isMetadataDocumentClientID(c.ClientID) {
		return cimdDisplay(c)
	}
	return dbDisplay(c)
}

// Displays returns each client's Display keyed by client id, reading the rows of only the clients that have one, in one read; an unregistered id is absent from the map.
func (s *Service) Displays(clientIDs []string) (map[string]Display, error) {
	out := map[string]Display{}
	var registered []string
	for _, id := range slices.Compact(slices.Sorted(slices.Values(clientIDs))) {
		if !isMetadataDocumentClientID(id) {
			registered = append(registered, id)
			continue
		}
		client := ClientResponse{ClientID: id}
		out[id] = client.Display()
	}
	if len(registered) == 0 {
		return out, nil
	}
	entries, err := s.db.BatchGetDisplays(registered)
	if err != nil {
		return nil, rmerror.NewRMError(err, "failed to read client displays")
	}
	for _, e := range entries {
		client := ClientResponse{ClientID: e.ClientID, ClientName: e.ClientName, LogoURI: e.LogoURI}
		out[e.ClientID] = client.Display()
	}
	return out, nil
}

// RequireFirstParty reads the client's registration on every call, so taking first-party standing away applies to its next request rather than when its tokens expire.
func (s *Service) RequireFirstParty(clientID string) error {
	if isMetadataDocumentClientID(clientID) {
		return ErrNotFirstParty
	}
	client, err := s.Get(clientID)
	if err != nil && !errors.Is(err, ErrClientNotFound) {
		return err
	}
	if client == nil || !client.FirstParty {
		return ErrNotFirstParty
	}
	return nil
}

// ----- helpers -----

// dangerousRedirectSchemes never name a place to send a browser; they name code to run or a
// local file to open. None has a legitimate use as an OAuth redirect, and each is a known
// XSS vector when a redirect target is reflected into a page.
var dangerousRedirectSchemes = map[string]bool{
	"javascript": true, "data": true, "vbscript": true, "file": true, "blob": true, "about": true,
}

// loopbackHosts are the only hosts allowed to use plain http, per RFC 8252 s7.3: a native app
// receiving its code on 127.0.0.1 never puts it on a network.
// IsDangerousRedirectScheme reports whether a URI scheme names code or a local file rather than a destination, case-insensitively. Shared by registration and the logout forwarder so one deny-list governs both.
func IsDangerousRedirectScheme(scheme string) bool {
	return dangerousRedirectSchemes[strings.ToLower(scheme)]
}

var loopbackHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

// validateRedirectURI enforces the registration rules for a URL the authorization server will
// redirect a browser to. Deliberately stricter than RFC 6749, which only requires an absolute
// URI without a fragment, because a registry is the last place a mistake is cheap: every rule
// below rejects something that would otherwise register happily and fail — or leak — later.
func validateRedirectURI(field, uri string) error {
	fail := func(why string) error {
		return rmerror.NewRMError(nil, fmt.Sprintf("%s %q %s", field, uri, why))
	}
	if strings.TrimSpace(uri) == "" {
		return fail("may not be blank")
	}
	// Wildcards first: the matcher is exact equality, so a wildcard never matches anything and
	// registers a client that can never complete a login (RFC 9700 s2.1).
	if strings.Contains(uri, "*") {
		return fail("must be exact-match (no wildcards)")
	}
	u, err := url.Parse(uri)
	if err != nil || !u.IsAbs() {
		return fail("must be an absolute URI with a scheme")
	}
	scheme := strings.ToLower(u.Scheme)
	if IsDangerousRedirectScheme(scheme) {
		return fail("uses a scheme that names code or a local file, not a destination")
	}
	// RFC 6749 s3.1.2: the endpoint URI MUST NOT include a fragment. The authorization
	// response appends its own, so one here is either ignored or corrupts the response.
	if u.Fragment != "" || strings.Contains(uri, "#") {
		return fail("must not contain a fragment")
	}
	switch scheme {
	case "https":
		if u.Host == "" {
			return fail("must include a host")
		}
	case "http":
		// Plain http over a network puts the authorization code in cleartext. Loopback is the
		// documented exception for native apps and local development.
		if !loopbackHosts[u.Hostname()] {
			return fail("may use http only for loopback (localhost, 127.0.0.1, ::1); use https")
		}
	default:
		// A private-use scheme for a native app (RFC 8252 s7.1), e.g. com.example.app://cb.
		// It must actually address something -- a bare "myapp:" matches nothing.
		if u.Opaque == "" && u.Host == "" && strings.Trim(u.Path, "/") == "" {
			return fail("names a scheme but no destination")
		}
	}
	return nil
}

// toClient projects a storage row to the API view. getSecret includes the plaintext secret.
func toClient(e *oauth_clients_db.OAuthClientEntry, getSecret bool) ClientResponse {
	// Derived from the type unless the row states one. Storing it is how private_key_jwt
	// will be expressed once a client publishes a jwks_uri; until then nothing sets it and
	// every client gets the value its type implies.
	authMethod := oidc.TokenAuthNone
	if e.ClientType == oauth_clients_db.ClientTypeConfidential {
		authMethod = oidc.TokenAuthBasic
	}
	if e.TokenEndpointAuthMethod != "" {
		authMethod = e.TokenEndpointAuthMethod
	}
	c := ClientResponse{
		ClientID:                e.ClientID,
		ClientName:              e.ClientName,
		ClientType:              e.ClientType,
		ApplicationType:         cmp.Or(e.ApplicationType, oauth_clients_db.ApplicationTypeWeb),
		TokenEndpointAuthMethod: authMethod,
		RedirectURIs:            e.RedirectURIs,
		PostLogoutRedirectURIs:  e.PostLogoutRedirectURIs,
		GrantTypes:              e.GrantTypes,
		ResponseTypes:           []string{oidc.ResponseTypeCode},
		Scopes:                  e.Scopes,
		AllowedResources:        e.AllowedResources,
		DefaultResource:         e.DefaultResource,
		AllowedProviders:        e.AllowedProviders,
		RequirePKCE:             derefBool(e.RequirePKCE),
		FirstParty:              e.FirstParty,
		LogoURI:                 e.LogoURI,
		AllowSignUp:             e.AllowSignUp == nil || *e.AllowSignUp,
		CreatedAt:               e.CreatedAt,
		UpdatedAt:               e.UpdatedAt,
	}
	if getSecret {
		c.ClientSecret = e.Secret
	}
	return c
}

func derefBool(b *bool) bool { return b != nil && *b }
