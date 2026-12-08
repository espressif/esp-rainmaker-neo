# Metadata-document clients

## What this is

A client that names itself by the `https` URL of its **Client ID Metadata Document** instead of registering ([draft-ietf-oauth-client-id-metadata-document-03](https://datatracker.ietf.org/doc/draft-ietf-oauth-client-id-metadata-document/)). MCP clients such as Claude, Cursor and the agents gateway connect this way: the MCP authorization spec (2025-11-25) makes it the preferred way for a client and an authorization server that have never met.

Every endpoint resolves such a client the same way it resolves a registered one, so none needs a special case.

## Recognising one

A `client_id` that starts with `https://` is a metadata-document client, and nothing else is: the registry refuses to create a client under such an id ([admin-clients.md](admin-clients.md) rule 11). The URL must also have a path other than `/`, no credentials, no fragment and no `.` or `..` segment (draft §3); any other `https://` id is an unknown client. The id is compared as a plain string and never normalised.

## The shared client settings

Every metadata-document client gets its settings from one shared registry row, `cimd-client-settings`, seeded by espuser-base and granted the MCP server's names by rmng-core.

| From the row | Forced, whatever the row says |
| --- | --- |
| `scopes`, `allowed_resources`, `default_resource`, `allowed_providers`, `allow_sign_up` | `public`, `require_pkce`, not `first_party`, no `logo_uri`, no `post_logout_redirect_uris`, grants `authorization_code` and `refresh_token` |

The resolved client's `client_id` is the URL, so every check that compares client ids (a code's client, a refresh token's signed client) works unchanged. Its name is the URL's host, which the fetch proves, never the `client_name` the document asserts (draft §10.6).

**The row holds settings and is never a client.** A request that names its id as a client gets the unknown-client answer.

An admin edits the row through the clients API like any client, and the change applies to the next request. The seed puts its declared scopes back on every run, as it does for every client that declares scopes. Deleting the row refuses every metadata-document client until the next deploy recreates it.

## Reading the document

Only `/oauth2/authorize` fetches the document. No other endpoint touches the network: a code is bound to its client, redirect and PKCE challenge on the flow row, and a refresh token's signed claims name its client, so the token and revoke endpoints need only the shared settings row.

The document is never fetched again after sign-in. Draft §6 asks the server to re-fetch it periodically, and §6.1 to end the client's refresh tokens when it stops matching; we depart from both so that refresh makes no network call. A grant whose document is withdrawn, or whose domain changes hands, lasts until the person disconnects it in connected apps or leaves it unused for a year, the refresh token's sliding lifetime.

| Check | Rule | Source |
| --- | --- | --- |
| Transport | SSRF-safe: no redirect followed, no private, loopback, link-local or CGNAT address dialled, checked at connect time; 10 s timeout | draft §6, §10.7 |
| Status | 200 only | §6 |
| Size | at most 5 KiB | §10.11 |
| Identity | the document's `client_id` equals the URL | §4 |
| No secret | `client_secret` or `client_secret_expires_at` present is refused | §4.1 |
| Authentication | `none` offered: `token_endpoint_auth_methods_supported` holds `none`, or, when that list is absent, `token_endpoint_auth_method` is absent or `none`. A document that also offers `private_key_jwt`, as ChatGPT's does, signs in as a public client, because discovery advertises `none` alone | §5 |
| Grants | `grant_types` absent or holding `authorization_code`; `response_types` absent or holding `code` | §6 |
| Redirects | at least one; each passes the registration rules for `redirect_uris` | §4.2 |

Nothing is cached: a sign-in starts rarely, and an unchanged document costs one fetch. A document that fails any check, or cannot be fetched, is an unknown client and gets the error page, never a redirect.

## Redirect URIs

The `redirect_uri` must equal one in the document. One exception: an `http` loopback entry (`localhost`, `127.0.0.1`, `::1`) matches the same URL on any port, because a native app listens on whatever port is free (RFC 8252 §7.3). It applies to metadata-document clients only; a registered client's redirect matches exactly.

## Signing in

`/oauth2/authorize` treats a metadata-document client as any third-party client, with three differences.

- **Scope is narrowed, not refused.** The granted scope is the requested scopes the shared settings allow, plus `offline_access` and `smarthome` when the shared settings hold them (RFC 6749 §3.3 lets the server grant less than asked). A connector acts while the person is away, so its grant must survive their browser sign-out (OIDC Core §11); and the agents gateway asks for every scope in `scopes_supported`, `account:sessions` included, which refusing would break. The SSO shortcut grants the same scope. `smarthome` is granted unasked because an agent reaches the person's devices through its `resource`, and the consent screen must say "to control your devices" whatever scope the client asked for. The MCP server requires `smarthome` on every call, so the scope the person consented to is the one that unlocks the tools.
- **Consent always shows.** The client is never first-party, so `prompt=none` answers `consent_required`.
- **The sign-in and consent pages show what the fetch proved, never what the document claims.** A document's `client_name` is never shown, since whoever controls the document chooses it. The page data carries `client_id` (the document's URL) and `document_host`, so the later pages never fetch again. Consent prints the full client id under App details, below what the app gets, so the person sees exactly which document they are trusting.
  - A document the hosted UI knows, matched by its exact URL (Claude Code's and Claude's on `claude.ai`, ChatGPT's, its per-connector `https://chatgpt.com/oauth/<id>/client.json` and Codex's on `chatgpt.com`, VS Code's on `vscode.dev`, Zed's on `zed.dev`), is named by the hosted UI's own list (Claude Code, Claude, ChatGPT, Codex, VS Code, Zed); every ChatGPT connector is shown as ChatGPT, since any ChatGPT user can make one. Its maker's mark comes unchanged from that maker's kit: Claude's spark for `claude.ai`, OpenAI's Blossom for `chatgpt.com` and Zed's logomark. Microsoft's terms do not cover this use, so VS Code shows the agent mark.
  - Any other document, one elsewhere on those same hosts included, is named by its host with the generic agent mark, since anyone who can publish JSON on a site can publish a document calling itself anything.
  - The document's `logo_uri` is never loaded: it is the client's own claim and would make a lookalike more convincing.

The token, revoke and logout endpoints need nothing new. Each reads the shared settings row once in place of a client row, so a refresh costs the same reads as any client's.

| Endpoint | Client reads | Document fetch |
| --- | --- | --- |
| `GET /oauth2/authorize` | 1 (shared settings row) | 1 |
| Sign-in and consent pages | 1 | none |
| `POST /oauth2/token`, code or refresh | 1 | none |
| `POST /oauth2/revoke` | 1 | none |
| Connected apps | none for these clients; named by host; disconnected with the URL percent-encoded in the path | none |

Discovery advertises `client_id_metadata_document_supported`, `none` among the token and revocation auth methods, and `authorization_response_iss_parameter_supported` ([oidc-oauth2.md](oidc-oauth2.md)).
