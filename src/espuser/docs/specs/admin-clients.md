# OAuth Client Registry

## What this is

The admin-only API that registers and manages the OAuth/OIDC **clients** the IdP issues tokens to — the mobile app, the dashboard, the Alexa skill, and any future first- or third-party relying party. It is CRUD over the `espuser-oauth-clients` table: create a client, list them (optionally with their secrets), patch a client, and delete it. This spec is the authoritative record of the client registry as built.

## Why it is needed

Onboarding a new app or changing its redirect URIs must not require a code deploy. The client registry is the runtime configuration surface every OAuth flow reads: `/oauth2/authorize` checks `redirect_uris`/`require_pkce`, `/oauth2/token` authenticates confidential clients against the stored `secret`, and the OTP direct-token flow checks the client exists. These facts are data in the registry, not code.

## Access control

- **Authorizer**: the admin Cognito pool authorizer (`CognitoAuthorizer`), not our RS256 token — clients are configured by ESP admins, who authenticate against Cognito (D2/D4), never by end users.
- **Claim**: the handler verifies the bearer token against the admin user pool's JWKS; a token that pool did not issue is rejected `403`. Admin-pool membership is the whole privilege, so every admin may register clients (D47).
- Path prefix `/v1/admin/clients` (D47 API-surface table).

## Naming, and who owns a client

**`<product>-<surface>`.** The owner must be readable from the id alone.

| | |
|---|---|
| ✅ | `esp-account-dashboard`, `esp-account-itest`, `secvuln-web`, `rainmaker-mobile` |
| ❌ | `user-pool-client`, `billing-service`, `admin-client` — a bare noun says nothing about whose it is |

This is not tidiness. ESP Account's dashboard authenticated as `user-pool-client` for months
because the name gave no hint that the row belonged to RainMaker. Its redirect URIs and its
`allowed_resources` were appended to somebody else's client, which meant RainMaker's client
could request a token for the ESP Account API. Nobody chose that; the name simply did not
say who it was.

**Every client belongs to exactly one product, and products do not share one.** Separate
registrations are what make per-client revocation, scope ceilings and resource allowlists
possible at all -- they cost nothing, because single sign-on is a property of the session
and not of the client (see [sso-sessions.md](sso-sessions.md)).

## Key rules (enforced on write)

These OAuth 2.1 client invariants are enforced at create/patch so the admin UI fails fast:

1. **Client secrets are stored in plaintext and are retrievable.** A confidential client's secret is stored as-is in the row and returned both at Create and by List when the caller passes `get_secret=true`. **This is a deliberate, weaker-than-hashing posture** (a table read exposes usable secrets) chosen so an admin can look a lost secret back up instead of rotating. It is acceptable here only because the table is admin-only and there is no dynamic/third-party client registration; if that changes, move to hashing (secret shown once) or encryption-at-rest. There is no rotate endpoint — to replace a secret, delete and recreate the client.
2. **`redirect_uris` are exact-match strings** — no wildcards, no path-prefix matching (RFC 9700 / OAuth 2.1). Each is validated at write time: absolute, fragment-free, and no wildcards; `https` must carry a host; plain `http` only for loopback (`localhost`, `127.0.0.1`, `::1`) per RFC 8252 §7.3; a private-use scheme must actually address something; and `javascript:`, `data:`, `vbscript:`, `file:`, `blob:` and `about:` are refused outright — they name code or a local file, not a destination. The registry is the last place a mistake here is cheap; every one of those rejections would otherwise register happily and then either never match or send a browser somewhere it should not go.
3. **`grant_types` may hold only `authorization_code`, `refresh_token` and `client_credentials`**; any other, `implicit` and `password` (ROPC) included, is rejected. `response_types` is `["code"]` only.
4. **`public` clients** may not carry a secret and have `require_pkce` forced `true`. **`confidential`** clients get a generated secret. The `token_endpoint_auth_method` is **derived unless the row states one** — `none` for public, `client_secret_basic` for confidential; see rule 6. (M2M is not a distinct type: it is a confidential client holding the `client_credentials` grant. That grant is **rejected for public clients at write time** — a public client has no credentials to present, so the grant is meaningless for it.)
5. **`allowed_providers` restricts which identity providers a client may be entered
   through.** Absent means **every** provider, not none -- the reverse of
   `allowed_resources` below, deliberately. A resource is an entitlement, so absent must
   fail closed; a provider list is a menu, and an absent menu read as "none" would stop
   every client registered before the field existed from logging in. A blank entry is
   rejected at write time.

   **Enforced in three places, because there are three ways in.** The login page draws only
   the buttons a client admits; `/user/login/federation/start` refuses a provider it does not,
   and that one is the gate -- the URL can be typed, so a menu is not an access control; and
   the SSO shortcut refuses to answer a client from a session established through a provider
   it forbids, or the restriction would hold for the first login of a browser and evaporate
   for every one after it. The provider list fails **open** on an unreadable registry (the gate
   still refuses); the gate fails **closed**.
6. **`post_logout_redirect_uris` get exactly the rules `redirect_uris` get** (rule 2) — same kind of destination, reached the same way, so validating only one of the two would just make the weaker list the one an attacker uses. Exact-match, no wildcards, validated at write
   time -- rule 2 applied to the other list of URLs this server will send a browser to.
   Absent means none, never any. A logout naming an unregistered URI is still **performed**;
   the browser lands on the issuer's own page instead. Refusing to forward is a safe
   outcome; refusing to *sign out* over a cosmetic problem would not be.
7. **`token_endpoint_auth_method` is derived, not stored** — `none` for a public client,
   `client_secret_basic` for a confidential one. A row may state one to override the derived
   value, which is how `private_key_jwt` will be expressed when it arrives. The token endpoint
   accepts `client_secret_basic` and `client_secret_post` from any confidential client, whatever
   this field says.

   Nothing else is admitted "for later". Back-channel logout, RFC 8693 delegation and per-client
   refresh caps are all planned and none has a column: DynamoDB
   is schemaless, so the step that needs a field adds it then, and a column nothing reads is a
   field reviewers must keep deciding about.

8. **`allowed_resources` are absolute URIs with a host and without a fragment**, validated at write time. RFC 8707 §2 requires only an absolute URI without a fragment; **requiring an authority is ours and is deliberately stricter**, because `https:/api.example.com` (one slash) is a legal absolute URI with an empty host that would register happily and then never match the `https://api.example.com` a client sends. A non-authority form such as `urn:` is therefore rejected; revisit if a deployment needs one. They are the resource identifiers the client may request an access token for; the token's `aud` is the one it asks for. **Absent means none, never any** — otherwise the parameter enforces nothing for exactly the clients nobody configured. Exact string equality, like `redirect_uris` and for the same reason.

   **`default_resource` is at most one of them**: the resource an access token is for when a request names none (RFC 9068 §3). A value outside `allowed_resources` is refused at write time. Absent means a request that names no resource is refused with `invalid_target`; no token is ever addressed to the client id.

9. **`first_party` marks an app we ship ourselves** — the RainMaker app, a mobile client — as opposed to a
   delegated partner registered in the same table (the voice-assistant clients such as `rainmaker-neo-alexa-client`), or an MCP connector named by its metadata document, which is never first-party. It decides whether a sign-in needs the person's consent (see
   [authorize-code-flow.md](authorize-code-flow.md#consent--clients-we-do-not-ship)), and it is what account-management endpoints gate on: `GET`/`DELETE /v1/user/sessions` and `/v1/user/connected-apps`
   admit only a first-party client's user token, so a partner delegated *device* control cannot list or end
   a person's sign-ins. **Absent means `false`** — first-party is opt-in, set deliberately at registration
   and never derived, so a client made before this field, or any partner, is correctly not one. Read at the
   account-management edge (not stamped into the token) so revoking it takes effect on the next call.
   Setting it is admin-only, like every field here.

10. **A native app (`application_type: native`) is registered as RFC 8252 describes**, and the seeded Home app follows it:
    - `client_type: public`, because an app cannot keep a secret (RFC 8252 §8.4); a public client must use PKCE (RFC 8252 §8.1, RFC 7636).
    - `redirect_uris`: the app's own private-use scheme (RFC 8252 §7.1) or an `http` loopback address (§7.3); `https` is refused (OIDC Dynamic Client Registration 1.0 §2).
    - No `post_logout_redirect_uris`: the app signs out by revoking its own refresh token with `POST /oauth2/revoke` (RFC 7009), which ends its login and its app session with no browser involved, and it signs in as someone else with `prompt=login` (OIDC Core 1.0 §3.1.2.1). It has no use for `/oauth2/logout`, whose `id_token_hint` would name the app's own session rather than the browser's, so the person would only be asked to confirm.

11. **A `client_id` may not start with `https://`.** Such an id names a client by the URL of its metadata document ([metadata-document-clients.md](metadata-document-clients.md)), so a registration taking one could be confused with that client (draft-ietf-oauth-client-id-metadata-document §9.1).

## APIs

All requests carry the admin Cognito token in `Authorization`. Errors use the API's generic `{ "message": ... }` shape (these are admin config endpoints, not an OAuth protocol surface).

### Create Client

**API**: `POST /v1/admin/clients`

**Request**:
| field | example | notes |
|---|---|---|
| `client_name` | `RainMaker Mobile` |  |
| `client_type` | `public` |  |
| `redirect_uris` | `["com.espressif.rainmaker://callback"]` | exact-match set; custom schemes allowed for native apps |
| `grant_types` | `["authorization_code", "refresh_token"]` |  |
| `response_types` | `["code"]` |  |
| `scopes` | `["openid", "profile", "email", "phone"]` |  |
| `require_pkce` | `true` |  |
| `application_type` | `native` | `web` or `native` (OIDC Dynamic Client Registration 1.0 §2). A native app's code exchange gets a cookie-less session of its own, so a browser sign-out leaves it signed in ([sso-sessions.md](sso-sessions.md)). A native client must be `public` (RFC 8252 §8.4: an app cannot keep a secret), and each of its `redirect_uris` must be a private-use scheme or an `http` loopback address, never `https` (OIDC Dynamic Client Registration 1.0 §2); the rest of a native registration is rule 10. Optional, default `web`; a client registered before the field reads as `web` |
| `first_party` | `true` | marks an app **we ship ourselves** (vs a delegated partner); a first-party client signs in with no consent screen and is the only kind that may call account-management endpoints such as `GET /v1/user/sessions`. Optional, default `false` |
| `logo_uri` | `data:image/png;base64,…` | RFC 7591 §2 logo, shown on the consent screen. Must be a base64 `data:` URI of a PNG, JPEG or WebP image, at most 4 KiB decoded: inline because the sign-in page's CSP is `img-src 'self' data:`, and raster only because SVG can carry script. Optional; without it the screen shows a generic app icon |
| `allow_sign_up` | `false` | whether this client's sign-in page offers account creation; `false` hides it, for a client whose people already have an account, such as a voice assistant link. A page setting only: the sign-up endpoint names no client, so it is not refused there. Optional, default `true`; an update that omits it keeps the stored value |
| `post_logout_redirect_uris` | `["https://app.example.com/bye"]` | exact-match set, validated like `redirect_uris` (rule 6) |
| `allowed_resources` | `["https://api.example.com"]` | RFC 8707 resources the client may request (rule 8) |
| `default_resource` | `https://api.example.com` | one of `allowed_resources` (rule 8) |
| `allowed_providers` | `["cognito"]` | identity providers the client may be entered through; absent means all (rule 5) |
| `client_id` | `rm_mobile` | optional; generated when absent |
> The body accepts exactly the fields above.

**Process**:
1. Authorize (token verified against the admin Cognito pool).
2. Validate the Key Rules above; reject on the first violation with `400` and a specific message.
3. Use the caller's `client_id` when one is supplied, else generate an opaque one (`rm_` + a random id); the write is collision-checked with a conditional write.
4. For `confidential`: generate a high-entropy secret and store it (plaintext) on the row.
5. `PutItem` conditional on `attribute_not_exists(client_id)`; stamp `created_at`/`updated_at`.

**Response** (`201`; `client_secret` present only for confidential):
| field | example | notes |
|---|---|---|
| `client_id` | `rm_mobile` |  |
| `client_secret` | `s3cr3t...` |  |
| `client_type` | `public` |  |

### List Clients

**API**: `GET /v1/admin/clients`

Returns every client as `{"clients": [...]}`, in one response with no pagination. By default the `secret` is omitted; pass **`?get_secret=true`** to include each confidential client's plaintext `client_secret` in the rows (this is how a lost secret is recovered — there is no per-client Get and no rotate). Whether a client has a secret is implied by `client_type` (`confidential` ⇒ yes, `public` ⇒ no).

### Update Client

**API**: `PUT /v1/admin/clients/{client_id}`

**Full replace** of the mutable fields (client name, redirect URIs, post-logout redirect URIs, grant types, scopes, allowed resources, default resource, allowed providers, `require_pkce`, `first_party`, `logo_uri`): the body is the complete desired state, so an omitted field resets to empty/default. `application_type` and `allow_sign_up` are the exceptions: sent, each replaces the stored value; omitted, each keeps it, so an ordinary edit never turns a native app web or reopens a closed sign-up. `client_id`, `client_type`, and the secret are immutable and rejected in the body. `client_name` is required. Re-runs the Key-Rule validation on the result. `404` if unknown.

### Delete Client

**API**: `DELETE /v1/admin/clients/{client_id}`

**Hard delete**: permanently removes the client row. Any tokens already issued keep validating until they expire (they are self-contained JWTs), but the client can no longer authorize, exchange, or use OTP. Returns `200`; an unknown `client_id` returns `500`.

## Seeding the current clients (deploy-time)

The clients that exist today are created by a **deploy-time custom resource** in the **base stack** (not the clients-API/core stack). A missing client is created with a conditional `PutItem` on `attribute_not_exists(client_id)`. An existing one only gains the declared fields it lacks (`SET field = if_not_exists(field, value)`), so **a value already on the row, an admin's edit included, is never replaced** (redirects and scopes are only added to, below), and a row that lacks a declared field gets it (e.g. `first_party` on a hand-made `rainmaker-neo-home-app-client`). A client the seed does not declare is never touched: a deployment that has `user-pool-client` or `va-client` rows keeps them exactly as they are, no deploy grants them a resource, and an operator removes them through this API. The secret and resources are never touched by the seed, and `redirect_uris` is only added to (a set `ADD`), so an app that registers its own callback through this API keeps it and the seeded one alongside. A row written outside this API can hold its redirects as a DynamoDB list, which `ADD` cannot extend; the seed writes that row's redirects back as the set union, only if no registry write moved its `updated_at` since the seed read it. A client that declares scopes regains its declared scopes on every seed run (a deploy that changes the client's definition or `SeedVersion`), so an operator may add scopes to it but not remove them: its stored list keeps its order and any scope an admin added, and gains the declared scopes it lacks at the end, under the same `updated_at` condition, so a declared scope removed through this API, such as `offline_access` on an assistant's client, comes back as a removed seeded redirect does. Any other client's scopes are never touched: a client that declares none is created with `openid email phone profile`, which is how the Home app is seeded, and an operator's narrowing of that list stays. The voice assistants' clients and the `cimd-client-settings` row declare `openid email phone profile offline_access smarthome`: each holds an offline grant, and `smarthome` says it views and controls the person's devices, which the consent screen states. Each assistant's client is seeded with `allow_sign_up=false`, since a person links an assistant to the account they already use, and with its owner's official logo and brand name (Amazon Alexa, Google, SmartThings); like any declared field, the name only fills a row that has none, so a deployment seeded before a rename keeps its old name until an admin edits it. Every seeded client declares its `application_type`, the Home app `native` and the assistants and the `cimd-client-settings` row `web`, so a deployed row that predates the field gains it on the next deploy.

Each voice assistant's client is created the same way by that assistant's own stack (`rmng-alexa-cfg-core`, `rmng-gva-core`, `rmng-st-cfg-core`), so a deployment without the assistant carries no client. That seed also writes the client's secret to a SecureString SSM parameter, `/rmng/<assistant>/esp-user-client-secret`, which is how an operator gets it into the assistant's console without reading this API. It is rewritten whenever the seed runs (a deploy that changes the client's definition or `SeedVersion`), so a secret changed through this API is not copied until then. It is never a stack output.

Seed set = ESP-User OIDC clients for the current first-party apps, with `client_id` fixed so the apps and tests keep a stable id. Each is an OAuth 2.1 `authorization_code`/`refresh_token` client:

| client_id | client_type | notable config | resources (default first) |
| --- | --- | --- | --- |
| `rainmaker-neo-home-app-client` | public | `application_type=native`, `require_pkce=true`, `first_party=true`; redirect `rainmaker://com.espressif.novahome/success` (the Espressif RainMaker Home app) and no post-logout redirect (rule 10); `logo_uri` the app's icon from `assets/rainmaker_home_logo.png`; the password API's client, published as espuser-base `HomeAppClientId` | neo, ESP User |
| `rainmaker-neo-alexa-client` | confidential | created by `rmng-alexa-cfg-core`; a plaintext `secret` is generated; redirects added by Alexa's config API | neo |
| `rainmaker-neo-gva-client` | confidential | created by `rmng-gva-core`; a plaintext `secret` is generated; redirects added by Google Home's config API | neo |
| `rainmaker-neo-smartthings-client` | confidential | created by `rmng-st-cfg-core`; a plaintext `secret` is generated; redirects added by SmartThings' config API | neo |
| `cimd-client-settings` | public | not a client: the shared settings every metadata-document client gets, `scopes` `openid email phone profile offline_access smarthome`, no redirect; refused as a client id ([metadata-document-clients.md](metadata-document-clients.md)) | MCP server |

> Every seeded client holds the `authorization_code` and `refresh_token` grants.

### Resources

An API's names are known only once its stack has deployed it (neo and MCP after ESP User), so each stack grants its own: espuser-base adds every name in `EspUserApiAudiences`, rmng-base `RmngApiAudiences`, rmng-core `McpAudiences` (the execute-api URL and, when a custom domain is mapped, the domain's), to the clients `SEEDED_CLIENT_APIS` (`base_res_constants.py`) names for that API; each voice assistant's stack grants neo's names to its own client when it creates it. Each grant adds the names missing from `allowed_resources` and sets `default_resource` to the API's `…Resource` only on a client that has none; it never removes anything, skips a client an admin deleted, and runs again whenever the names change (a custom domain mapped later). The write is conditioned on the row's `updated_at`, so an admin edit made at the same moment is reread rather than lost.

## Consumers of the registry

- **Native one-time-code sign-in**: looks the client up in the registry and rejects an **unknown** client with `invalid_client`. **Any registered client may use direct-token OTP** — there is no per-client gate. This is safe because client registration is admin-only (there is no dynamic/third-party registration — RFC 7591 is deferred), so every registered client is one an admin vetted and placed here. (This is broader than the `first_party` flag: a delegated partner such as `rainmaker-neo-alexa-client` is registered-and-trusted for the paths it is granted, yet is *not* first-party, so it is still refused at account-management endpoints. Two different questions — "did we put this client here?" versus "is it our own app?") If third-party or dynamic registration is ever added, a per-client gate must be reintroduced before then.
- **Token, authorize, revoke and logout**: confidential-client auth against the stored `secret`; `redirect_uris`, `require_pkce`, `scopes`, `allowed_resources`, `default_resource`, `allowed_providers`, `post_logout_redirect_uris`, `first_party` and `logo_uri` enforcement or display.

## Storage

- TableName: `espuser-oauth-clients`
- **Keys**: `client_id` (PK), no SK.
- Attributes: `client_name`, `client_type`, `secret` (plaintext), `redirect_uris`, `post_logout_redirect_uris`, `grant_types`, `scopes`, `allowed_resources`, `default_resource`, `allowed_providers`, `require_pkce`, `first_party`, `logo_uri`, `token_endpoint_auth_method` (only when a row overrides the derived value), `created_at`, `updated_at`. `response_types` is derived at read time (always `["code"]`), not stored; there is no `status` (delete is a hard delete) and no `has_secret` (implied by `client_type`).
- No GSI: keyed by `client_id`; List scans the table.

## Standards reference

- **[OAuth 2.1 (draft)](https://datatracker.ietf.org/doc/draft-ietf-oauth-v2-1/) / [RFC 9700 (BCP 240)](https://www.rfc-editor.org/rfc/rfc9700)** — exact redirect match, code+PKCE, no implicit/ROPC. Client invariants enforced on write.
- **[RFC 6749 §2](https://www.rfc-editor.org/rfc/rfc6749#section-2)** — client types (`public`/`confidential`) and `token_endpoint_auth_method`.
- **[RFC 8252 (BCP 212)](https://www.rfc-editor.org/rfc/rfc8252)** — native apps: public clients, PKCE, private-use or loopback redirects (rule 10); **[RFC 7009](https://www.rfc-editor.org/rfc/rfc7009)** — revocation, how a native app signs out.
- **[RFC 7591](https://www.rfc-editor.org/rfc/rfc7591)/[7592](https://www.rfc-editor.org/rfc/rfc7592) (Dynamic Client Registration)** — not supported; this API is admin-managed, not self-service DCR.

## Comparison with industry IdPs

Vendor columns as their documentation stood on 2026-11-22 (Keycloak 26.8).

| Aspect | ESP User (this spec) | Keycloak | Okta | Auth0 | Amazon Cognito |
|---|---|---|---|---|---|
| Registration surface | Admin-only REST CRUD at `/v1/admin/clients`; no DCR; an MCP client instead names itself by the URL of its metadata document, unregistered | Admin REST API + OIDC Dynamic Client Registration | Apps API + DCR (`/oauth2/v1/clients`) | Management API `/api/v2/clients` + optional DCR | `CreateUserPoolClient`; RFC 7591 DCR at `/oauth2/register` on the Essentials and Plus plans |
| Client secret at rest | Plaintext, retrievable via `?get_secret=true` | Stored; viewable and regenerable in the console | Managed; viewable in console | Readable via Management API with `read:client_keys` | Returned by `DescribeUserPoolClient`, or kept in Secrets Manager |
| Secret rotation | None; delete and recreate the client | Regenerate; client-secret rotation policy (supported since 26.8) | Two active secrets for zero-downtime rotation | `rotate-secret` endpoint | Two active secrets (`AddUserPoolClientSecret`) |
| Redirect URI matching | Exact string; validated at write (scheme, host, loopback-only `http`); a metadata-document client's loopback entry matches any port | Wildcards allowed (`*` suffix) | Exact; optional subdomain wildcard | Subdomain wildcards allowed | Exact, except that any port matches on a loopback host; `https` except loopback |
| Implicit / ROPC grants | Refused at write time | Per-client toggles (Implicit, Direct Access Grants), off by default | Per-app toggles | Per-application grant types; implicit on by default | Implicit allowed; password via `USER_PASSWORD_AUTH` |
| Audience allowlist | `allowed_resources`; absent means none | Client scopes + audience mappers | Custom authorization server access policies | API client grants | Resource servers + custom scopes per client |
| First-party marker | `first_party`: skips the consent screen and admits the session and connected-apps APIs | "Consent required" toggle | Consent setting per app | `is_first_party` (skips consent) | None |
| Client auth methods | `none` for a public client; a confidential client uses `client_secret_basic` or `client_secret_post` at `/oauth2/token`, Basic only at `/oauth2/revoke` | Basic, post, `private_key_jwt`, `client_secret_jwt`, mTLS | Basic, post, `private_key_jwt`, `client_secret_jwt`, mTLS (Early Access) | Basic, post, `private_key_jwt`, mTLS | Basic, post |
| Post-logout redirect URIs | Exact match, same validation as `redirect_uris`; an unregistered URI is ignored and the sign-out ends on ESP User's own page | Valid post-logout redirect URIs; wildcards allowed | Sign-out redirect URIs | Allowed Logout URLs; wildcards allowed | Allowed sign-out URLs |
| Per-client provider restriction | `allowed_providers`, checked at the login page, `/federation/start` and the SSO shortcut | Identity-provider redirector / per-client flow override | Routing rules | Per-application enabled connections | `SupportedIdentityProviders` per client |
| Deleting a client | Hard delete; refresh fails `401 invalid_client`, access tokens valid until expiry | Refresh fails `401 invalid_client` | Tokens revoked | Not documented | Apps using the client are blocked; error not documented |
| Direct (non-browser) login gate | No per-client toggle: `/v1/user/auth/token` issues tokens for the Home app client, whichever app calls | Direct Access Grants toggle per client | Per-app grant types | Per-application grant types | Auth flows enabled per client (`ExplicitAuthFlows`) |
| Ownership | One client per product, named `<product>-<surface>` | Convention only | Convention only | Convention only | Convention only |

## Edge-case behaviour

| Scenario | ESP User (this spec) | Keycloak | Okta | Auth0 | Amazon Cognito |
|---|---|---|---|---|---|
| Redirect URI with `*` | `400` | Accepted (trailing `*`; bare `*` too) | Only with `wildcard_redirect` on (off by default); subdomain only | One `*` in the leftmost subdomain | Not documented |
| `http://` on a non-loopback host | `400` | Accepted unless a client policy rejects it | Not documented | Not documented | Rejected (`https` except loopback) |
| `javascript:` / `data:` redirect URI | `400` | Rejected (illegal scheme) | Not documented | Not documented | Not documented |
| Redirect URI with a `#fragment` | `400` | Rejected | Not documented | Fragment stripped | Rejected |
| Loopback redirect on another port (RFC 8252 §7.3) | A registered client: rejected, exact match includes the port; a metadata-document client: accepted | Any port when registered without one | Not supported | Not documented | Accepted: the port is ignored on loopback |
| Implicit or password grant on a client | `400` | Allowed per client (off by default) | Allowed per app | Allowed; implicit on by default | Allowed |
| Refresh after the client is deleted | `401 invalid_client`; access tokens valid until expiry | `401 invalid_client` | Tokens revoked | Not documented | Rejected; error not documented |

Same in all five: once a URI is registered, `/authorize` compares the request against it as each server's matching rule says; the differences above are in what each lets you register and how loopback ports match.
