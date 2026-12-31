# Federated Identity Providers

Every upstream identity provider is configuration, not deployment. A provider is one row in
`espuser-identity-providers`, reached over the public internet, and our deployment holds no authority
over it. A provider in another AWS account, another organisation, or a non-AWS product is described
the same way. Cognito is one such row.

## The provider row

| Field | Meaning |
| --- | --- |
| `provider_name` | Key; the value `/user/login/federation/start?provider=` takes. Providers are listed, and a default among them is picked, in `provider_name` order |
| `type` | `oidc` or `otp`. An `otp` row is a one-time code on our page; an `oidc` row signs in as its `password_verifier` says. A Cognito pool can be either: an `oidc` row with `password_verifier` `cognito` takes the password on our page, one without it is a button to the pool's own hosted UI |
| `password_verifier` | On an `oidc` row, who checks a password typed on our page: `cognito` (Cognito `InitiateAuth` against the row's pool; needs a `client_id`). Unset, the row is a button to the provider's own page. Any other value, or the field on an `otp` row, offers neither |
| `enabled` | Whether `/oauth2/authorize` offers it. Unset counts as disabled |
| `display_name` | The label of this provider's "Continue with" button or password form. Names the credential or the brand, never the vendor: nobody signing in knows what Cognito is |
| `logo` | The image on this provider's button: a `data:image/png`, `jpeg` or `webp` base64 URI of at most 4 KiB, the same rule as a client's `logo_uri`, drawn as `<img>`. A row named `google`, `apple` or `github` gets that brand's own "Sign in with" button instead and ignores it; any other value is ignored and the button shows a plain shield |
| `issuer` | The provider's OIDC issuer: the discovery base and the ID token `iss` check |
| `authorize_url` | Where a login begins on an `oidc` row naming no `password_verifier`; absent, it comes from discovery. A row naming one, and an `otp` row, do not read it |
| `client_id` | The one app client we hold for this provider |
| `client_secret` | That client's secret |
| `scopes` | Space-separated, requested on the upstream authorize (default `openid email phone`) |
| `token_endpoint_auth` | How the client authenticates at the token endpoint: `client_secret_basic` (default) or `client_secret_post` |
| `attribute_mapping` | Our claim name → the provider's claim name; see [Attribute mapping](federation.md#attribute-mapping) |
| `session_max_ttl_seconds` | Optional cap on our session's retention for federated logins this provider authenticated: retention becomes `min(now + session.SessionTTLSeconds, auth_time + this)`. It is the operator's assertion of what the upstream sanctions (not discoverable over OIDC), and can only shorten retention |
| `end_session_url` | The provider's sign-out endpoint. Unset ⇒ the upstream hop is skipped and only our session ends. See **Sign-out** below |
| `end_session_redirect_param` | The query parameter that provider uses for "come back here afterwards". Defaults to `post_logout_redirect_uri`; Cognito names it `logout_uri` |
| `token_url`, `jwks_url` | Optional pins; absent, they come from discovery |
| `userinfo_url` | Stored on the row; nothing reads it |

Nothing else about a provider exists anywhere: no SSM parameters, no Lambda environment variables, no
IAM grant naming it, no deploy step. Adding a provider is one write to this table.

## Sign-out — two fields here, one URL there

Adding a provider is not finished when logins work. Ending our session leaves the provider's
own untouched, and a provider that still holds a cookie answers the next authorize request
without prompting: the person signs out, signs in, and is straight back in without typing
anything. Signed out in every technical sense, and not at all in the sense they meant.

**Set on this row:**

| Field | Cognito example |
| --- | --- |
| `end_session_url` | `https://<domain>/logout?client_id=<the client_id above>` |
| `end_session_redirect_param` | `logout_uri` |

Most OIDC providers publish the endpoint as `end_session_endpoint` in their discovery document
and name the return parameter `post_logout_redirect_uri`, in which case the second field is
left unset. Cognito publishes the endpoint but names the parameter `logout_uri` and expects
`client_id` on the URL itself — which is exactly why both fields exist rather than a
provider-type branch in code.

**Register with the provider — exactly one URL, forever:**

```
{issuer}/oauth2/federation/logout/callback
```

That is this authorization server's sign-out return point, and it is the whole list. It does
not grow when a product is added, because the provider is never told about products: it knows
this authorization server and nothing behind it, exactly as it does on the login leg where it
holds a single `/oauth2/federation/callback`. A product's own post-sign-out page is registered
**here**, in that client's `post_logout_redirect_uris`, and applied after the provider hands
the browser back.

In Cognito that list is the app client's **Allowed sign-out URLs**. A provider that has none
registered refuses the hop, and sign-out silently stops ending the upstream session.

**Checklist for a new provider:**

1. `end_session_url` on the row — or leave unset and accept that only our session ends.
2. `end_session_redirect_param`, if the provider does not use the OIDC-standard name.
3. `{issuer}/oauth2/federation/logout/callback` registered with the provider. Once.

Then verify the way that matters: sign in, sign out, sign in again — the provider must ask for
a password. If it does not, one of the three is missing.

## One confidential client per provider

A provider is reached through exactly one app client, and it is confidential. On a row whose `password_verifier` is
`cognito` it serves the password sign-in on our page and the native `/v1/user/auth/*` surface; on an `oidc`
row naming none, the brokered authorization-code flow.

It is confidential because a public client can be driven by anyone who learns its id — client ids are
not secret — which would expose sign-up, password reset and password sign-in on the provider's pool to
the internet. Only our issuer holds the secret. Clients of ours never talk to the provider at all,
so they never need a client of their own.

Sharing the client means the provider requires proof of possession on operations that are otherwise
unauthenticated. Cognito's form of that proof is a keyed hash of the username and client id under the
client secret, sent with every such call.

## The secret is stored as given

`client_secret` holds the secret in the row. DynamoDB encrypts at rest and the table is reachable only
through the IAM grants on the issuer's own Lambdas, so the trust boundary is the table's access policy.

## Keys and endpoints come from the issuer

The provider's authorize, token, userinfo and key-set endpoints are read from its discovery document,
cached per issuer for the container lifetime. Its verify keys are then fetched from the key-set URL and
cached per URL, so upstream key rotation is picked up on cold start. A row may pin any of these as a
URL, which a provider that publishes no discovery document needs and nothing else does.

## The password surface

Our page's password form (`POST /user/login/password`) and the native `/v1/user/auth/*` surface need six things from a provider: password sign-in, sign-up,
resend of a sign-up code, sign-up confirmation, password-reset start, and password-reset confirmation.
All six are unauthenticated provider operations — they take the app client id and no AWS credential —
which is what lets the surface work against a provider in any account.

The enabled row whose `password_verifier` is `cognito` and that has a `client_id`, named by a request's `provider`, or else the first such row by `provider_name`, serves it. Token refresh and sign-out reach no pool and take no `provider`. A named provider that is not such a row is refused with `400` `{"message":"Unknown provider."}`; when no row is, it fails closed: the routes exist but authenticate nothing.

Operations that presume ownership of the provider's pool are not available. Nothing on this path is
given a pool identifier, so an operation that would administer the pool has nothing to address.
Operator-driven user management against an external provider would require an explicit cross-account
role and is not offered.

## The bundled pool

Our own CDK creates a Cognito pool and seeds it as one ordinary `oidc` row named `cognito` whose `password_verifier` is `cognito`, so a fresh deployment has a
working login without manual configuration. It is a default, not a dependency: deleting the row leaves
a system with no provider configured, and adding a different row is the same operation for Cognito as
for anything else.

## Related

- [federation.md](federation.md) — the brokered authorization-code flow
- [legacy-user-auth.md](legacy-user-auth.md) — the password surface and its token conversion

## Comparison with industry IdPs

Vendor columns as their documentation stood on 2026-11-22 (Keycloak 26.8).

| Aspect | ESP User (this spec) | Keycloak | Okta | Auth0 | Amazon Cognito |
|---|---|---|---|---|---|
| Provider configuration | One row in `espuser-identity-providers`; no deploy | Identity Provider per realm (console / REST) | Identity Providers API | Connections (Management API) | `CreateIdentityProvider` per pool |
| Protocols | OIDC, plus `otp` rows and Cognito password rows answered on ESP User's own page | OIDC, SAML, social | OIDC, SAML, social, smart card | OIDC, SAML, social, AD/LDAP, WS-Fed | OIDC, SAML, Google/Apple/Facebook/Amazon |
| Endpoint discovery | OIDC discovery, with per-row URL pins | Discovery import or manual | Discovery or manual | Discovery or manual | Discovery or manual |
| Upstream sign-out | `end_session_url` + `end_session_redirect_param`; one fixed return URL | Front/back-channel logout to brokered IdP | SAML SLO; IdP Single Logout for SAML and OIDC (Early Access) | Federated logout (`?federated`) | SAML SLO |
| Password against an upstream | `password_verifier: cognito` on the row; app-client operations only | Only via LDAP/Kerberos user federation | Delegated authentication (AD/LDAP agent) | Custom Database connection scripts | Not applicable (native pool users) |
| Upstream client secret | Plaintext in the row; DynamoDB encryption at rest + IAM | DB; Vault SPI supported | Managed | Managed | Managed |
| Per-provider session cap | `session_max_ttl_seconds`, federated logins only; can only shorten | — | — | — | — |
| Clients at the provider | Exactly one confidential client, shared by brokered login and the password surface | One client per IdP config | One client per IdP | One client per connection | One client per IdP |
| Default provider | The bundled Cognito pool, seeded as an ordinary row that every deploy rewrites, keeping only `enabled` | None | Okta itself | Username-Password database | The pool itself |
| No password-capable provider | Password routes exist but refuse everything | Not applicable | Not applicable | Not applicable | Not applicable |

**Edge cases:** compared with the brokered login in [federation.md](federation.md#edge-case-behaviour).
