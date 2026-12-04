// SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
//
// SPDX-License-Identifier: Apache-2.0

package clients

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/espressif/esp-rainmaker-neo/src/espuser/db/oauth_clients_db"
	"github.com/espressif/esp-rainmaker-neo/src/utils"
	"github.com/espressif/esp-rainmaker-neo/src/utils/collections"
	"github.com/espressif/esp-rainmaker-neo/src/utils/oidc"
	"github.com/espressif/esp-rainmaker-neo/src/utils/rmerror"
	"github.com/espressif/esp-rainmaker-neo/src/utils/secretutil"

	"github.com/lithammer/shortuuid/v4"
)

// A DB client is one an admin or a deploy registered, held to its own registry row.

// registeredEntry reads a client's own row; the metadata-document shared settings row is not a client, so its id reads as unknown.
func (s *Service) registeredEntry(clientID string) (*oauth_clients_db.OAuthClientEntry, error) {
	if clientID == CIMDClientSettingsID {
		return nil, ErrClientNotFound
	}
	return s.readEntry(clientID)
}

func dbAllowsRedirectURI(c *ClientResponse, uri string) bool {
	return collections.Contains(c.RedirectURIs, uri)
}

// dbGrantedScope grants exactly what was asked for, or nothing when a scope is outside the client's row.
func dbGrantedScope(c *ClientResponse, requested string) (string, bool) {
	if !c.AllowsScopes(requested) {
		return "", false
	}
	return requested, true
}

func dbDisplay(c *ClientResponse) Display {
	return Display{Name: c.ClientName, LogoURI: c.LogoURI}
}

// clientIDPrefix is prepended to an auto-generated client_id.
const clientIDPrefix = "rm_"

// CreateClientResponse is the create response; the secret is present for confidential clients.
type CreateClientResponse struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	ClientType   string `json:"client_type"`
}

// CreateInput / UpdateInput are the accepted write fields.
type CreateInput struct {
	ClientID               string
	ClientName             string
	ClientType             string
	ApplicationType        string
	RedirectURIs           []string
	PostLogoutRedirectURIs []string
	GrantTypes             []string
	Scopes                 []string
	AllowedResources       []string
	DefaultResource        string
	AllowedProviders       []string
	RequirePKCE            *bool
	FirstParty             bool
	LogoURI                string
	// AllowSignUp nil leaves sign-up allowed.
	AllowSignUp *bool
}

// UpdateInput is the full desired state of a client's mutable fields (PUT semantics): the
// values here replace the stored ones wholesale, so an omitted field resets to empty/default, except ApplicationType.
type UpdateInput struct {
	ClientName string
	// ApplicationType replaces the stored type when set; empty keeps it, because a seeded native app must not turn web on an update that omits the field.
	ApplicationType        string
	RedirectURIs           []string
	PostLogoutRedirectURIs []string
	GrantTypes             []string
	Scopes                 []string
	AllowedResources       []string
	DefaultResource        string
	AllowedProviders       []string
	RequirePKCE            *bool
	FirstParty             bool
	LogoURI                string
	// AllowSignUp replaces the stored choice when set; nil keeps it, so an update that omits it cannot reopen sign-up on a client that closed it.
	AllowSignUp *bool
}

// Create validates and persists a new client, generating a secret for confidential clients.
func (s *Service) Create(in CreateInput) (*CreateClientResponse, error) {
	entry, err := buildEntry(in)
	if err != nil {
		return nil, err
	}

	if entry.ClientType == oauth_clients_db.ClientTypeConfidential {
		if entry.Secret, err = secretutil.GenRandom(secretutil.DefaultSecretBytes); err != nil {
			return nil, err
		}
	}

	now := time.Now().Unix()
	entry.CreatedAt, entry.UpdatedAt = now, now
	if err := s.db.CreateClient(entry); err != nil {
		return nil, err
	}
	return &CreateClientResponse{ClientID: entry.ClientID, ClientSecret: entry.Secret, ClientType: entry.ClientType}, nil
}

// List returns every client. The stored secret is included only when getSecret is true.
func (s *Service) List(getSecret bool) ([]ClientResponse, error) {
	rows, err := s.db.ListClients()
	if err != nil {
		return nil, err
	}
	out := make([]ClientResponse, 0, len(rows))
	for i := range rows {
		out = append(out, toClient(&rows[i], getSecret))
	}
	return out, nil
}

// Update replaces the client's mutable fields with the supplied full state (PUT semantics),
// preserving the immutable client_id/client_type/secret, then re-validates and persists.
func (s *Service) Update(clientID string, in UpdateInput) (*ClientResponse, error) {
	entry, err := s.db.GetClient(clientID)
	if err != nil {
		return nil, err
	}
	entry.ClientName = in.ClientName
	if in.ApplicationType != "" {
		entry.ApplicationType = in.ApplicationType
	}
	entry.RedirectURIs = in.RedirectURIs
	entry.PostLogoutRedirectURIs = in.PostLogoutRedirectURIs
	entry.GrantTypes = in.GrantTypes
	entry.Scopes = in.Scopes
	entry.AllowedResources = in.AllowedResources
	entry.DefaultResource = in.DefaultResource
	entry.AllowedProviders = in.AllowedProviders
	entry.FirstParty = in.FirstParty
	entry.LogoURI = in.LogoURI
	if in.AllowSignUp != nil {
		entry.AllowSignUp = in.AllowSignUp
	}
	// Public clients are forced to require PKCE; otherwise take what was sent (nil ⇒ false).
	if entry.ClientType == oauth_clients_db.ClientTypePublic {
		entry.RequirePKCE = utils.Ptr(true)
	} else {
		entry.RequirePKCE = in.RequirePKCE
	}
	if err := validateEntry(entry); err != nil {
		return nil, err
	}
	entry.UpdatedAt = time.Now().Unix()
	if err := s.db.UpdateClient(entry); err != nil {
		return nil, err
	}
	c := toClient(entry, false)
	return &c, nil
}

// AddRedirectURIs unions redirectURIs onto the client's redirect_uris set in one conditional
// write (DynamoDB set-union dedups; no read-modify-write). Returns the client with the merged set.
func (s *Service) AddRedirectURIs(clientID string, redirectURIs []string) (*ClientResponse, error) {
	// The same rules as registration, checked before the write so one bad URI adds none of the batch.
	for _, uri := range redirectURIs {
		if err := validateRedirectURI("redirect_uris", uri); err != nil {
			return nil, rmerror.NewRMError(ErrInvalidRedirectURI, err.Error())
		}
	}
	merged, err := s.db.AddRedirectURIs(clientID, redirectURIs, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	return &ClientResponse{ClientID: clientID, RedirectURIs: merged}, nil
}

// ErrInvalidRedirectURI is a redirect URI registration would refuse, so a caller can answer it as bad input.
var ErrInvalidRedirectURI = errors.New("invalid redirect URI")

// Delete permanently removes the client from the registry.
func (s *Service) Delete(clientID string) error {
	return s.db.DeleteClient(clientID)
}

// buildEntry maps a validated CreateInput to a storage row, defaulting and forcing per the rules.
func buildEntry(in CreateInput) (*oauth_clients_db.OAuthClientEntry, error) {
	clientID := in.ClientID
	if clientID == "" {
		clientID = clientIDPrefix + shortuuid.New()
	}
	// Draft-ietf-oauth-client-id-metadata-document s9.1: an https id names a client by its document, so no registration may take one, in any case.
	if isMetadataDocumentClientID(strings.ToLower(clientID)) {
		return nil, rmerror.NewRMError(nil, fmt.Sprintf("client_id %q may not start with https://, which names a client by its metadata document", clientID))
	}
	entry := &oauth_clients_db.OAuthClientEntry{
		ClientID:               clientID,
		ClientName:             in.ClientName,
		ClientType:             in.ClientType,
		ApplicationType:        cmp.Or(in.ApplicationType, oauth_clients_db.ApplicationTypeWeb),
		RedirectURIs:           in.RedirectURIs,
		PostLogoutRedirectURIs: in.PostLogoutRedirectURIs,
		GrantTypes:             in.GrantTypes,
		Scopes:                 in.Scopes,
		AllowedResources:       in.AllowedResources,
		DefaultResource:        in.DefaultResource,
		AllowedProviders:       in.AllowedProviders,
		RequirePKCE:            in.RequirePKCE,
		FirstParty:             in.FirstParty,
		LogoURI:                in.LogoURI,
		AllowSignUp:            in.AllowSignUp,
	}
	// Public clients must require PKCE — force it regardless of what was sent.
	if entry.ClientType == oauth_clients_db.ClientTypePublic {
		entry.RequirePKCE = utils.Ptr(true)
	}
	if err := validateEntry(entry); err != nil {
		return nil, err
	}
	return entry, nil
}

// validateEntry enforces the client write-invariants.
func validateEntry(e *oauth_clients_db.OAuthClientEntry) error {
	if e.ClientName == "" {
		return rmerror.NewRMError(nil, "client_name is required")
	}
	switch e.ClientType {
	case oauth_clients_db.ClientTypePublic, oauth_clients_db.ClientTypeConfidential:
	default:
		return rmerror.NewRMError(nil, fmt.Sprintf("client_type must be public or confidential, got %q", e.ClientType))
	}
	switch e.ApplicationType {
	case "", oauth_clients_db.ApplicationTypeWeb, oauth_clients_db.ApplicationTypeNative:
	default:
		return rmerror.NewRMError(nil, fmt.Sprintf("application_type must be web or native, got %q", e.ApplicationType))
	}
	// RFC 8252 s8.4: a secret shipped inside an app is readable by anyone who has the app.
	isNative := e.ApplicationType == oauth_clients_db.ApplicationTypeNative
	if isNative && e.ClientType != oauth_clients_db.ClientTypePublic {
		return rmerror.NewRMError(nil, fmt.Sprintf("application_type native requires client_type public, got %q: an app cannot keep a client secret", e.ClientType))
	}
	// Both redirect lists get the same treatment, because they are one rule: each names a URL
	// this server will send a BROWSER to on a caller's say-so. A bad entry here is an open
	// redirect wearing the issuer's own hostname -- the most credible phishing origin we own --
	// and it is caught at registration rather than at the moment a user is mid-login.
	for field, uris := range map[string][]string{
		"redirect_uris":             e.RedirectURIs,
		"post_logout_redirect_uris": e.PostLogoutRedirectURIs,
	} {
		for _, uri := range uris {
			if err := validateRedirectURI(field, uri); err != nil {
				return err
			}
		}
	}
	if isNative {
		for _, uri := range e.RedirectURIs {
			if err := validateNativeRedirectURI(uri); err != nil {
				return err
			}
		}
	}
	// Only the grants this server implements. No implicit, no password, no token exchange.
	for _, g := range e.GrantTypes {
		if !oidc.IsSupportedGrant(g) {
			return rmerror.NewRMError(nil, fmt.Sprintf("grant_type %q is not allowed", g))
		}
	}
	// RFC 8707 s2: absolute URI, no fragment. The host requirement is ours and is stricter --
	// it catches `https:/api.example.com` (one slash), a legal absolute URI with an empty host
	// that registers happily and then never matches what the client sends. For a field deciding
	// which API a token opens, a silent never-matches is the worst outcome. `urn:` forms are
	// rejected as a consequence; revisit if a deployment needs one.
	for _, r := range e.AllowedResources {
		u, err := url.Parse(r)
		if err != nil || !u.IsAbs() || u.Fragment != "" || u.Host == "" {
			return rmerror.NewRMError(nil, fmt.Sprintf(
				"allowed_resource %q must be an absolute URI with a host and no fragment (e.g. https://api.example.com)", r))
		}
	}
	if e.DefaultResource != "" && !collections.Contains(e.AllowedResources, e.DefaultResource) {
		return rmerror.NewRMError(nil, fmt.Sprintf("default_resource %q must be one of allowed_resources", e.DefaultResource))
	}
	// A blank provider name would silently narrow the chooser to nothing matchable.
	for _, p := range e.AllowedProviders {
		if strings.TrimSpace(p) == "" {
			return rmerror.NewRMError(nil, "allowed_providers may not contain a blank entry")
		}
	}
	if err := ValidateLogoURI(e.LogoURI); err != nil {
		return err
	}
	// Public clients are secretless and must require PKCE.
	if e.ClientType == oauth_clients_db.ClientTypePublic {
		if collections.Contains(e.GrantTypes, oidc.GrantClientCredentials) {
			return rmerror.NewRMError(nil, "public clients may not use the client_credentials grant")
		}
		if e.Secret != "" {
			return rmerror.NewRMError(nil, "public clients may not have a secret")
		}
		if e.RequirePKCE == nil || !*e.RequirePKCE {
			return rmerror.NewRMError(nil, "public clients must require PKCE")
		}
	}
	return nil
}

// maxLogoBytes keeps a client row, which the token and refresh paths read on every call, near one DynamoDB read unit; a provider logo takes the same limit.
const maxLogoBytes = 4 * 1024

// logoDataURI admits raster images only: SVG is a document that can carry script.
var logoDataURI = regexp.MustCompile(`^data:image/(png|jpeg|webp);base64,([A-Za-z0-9+/]+={0,2})$`)

// ValidateLogoURI accepts "" or an inline raster image: "data:image/png;base64,iVBORw0..." passes, "https://cdn.example.com/a.png" does not.
func ValidateLogoURI(logo string) error {
	if logo == "" {
		return nil
	}
	m := logoDataURI.FindStringSubmatch(logo)
	if m == nil {
		return rmerror.NewRMError(nil, "logo_uri must be a data:image/png, jpeg or webp URI in base64")
	}
	decoded, err := base64.StdEncoding.DecodeString(m[2])
	if err != nil {
		return rmerror.NewRMError(nil, "logo_uri is not valid base64")
	}
	if len(decoded) > maxLogoBytes {
		return rmerror.NewRMError(nil, fmt.Sprintf("logo_uri may be at most %d KiB", maxLogoBytes/1024))
	}
	return nil
}

// validateNativeRedirectURI refuses https for a native app, whose redirect must be a private-use scheme or an http loopback address (OIDC Dynamic Client Registration 1.0 s2); validateRedirectURI has already confined http to loopback. "com.example.app:/cb" passes, "https://app.example.com/cb" does not.
func validateNativeRedirectURI(uri string) error {
	if u, err := url.Parse(uri); err == nil && strings.EqualFold(u.Scheme, "https") {
		return rmerror.NewRMError(nil, fmt.Sprintf("redirect_uris %q is not allowed for a native application, which may only redirect to its own URI scheme or an http loopback address; register a web application for an https redirect", uri))
	}
	return nil
}
