# Email Senders

## What this is

How ESP User decides which address its mail is sent from. There is no admin surface: the account's SES identities and the active-sender choice are both configured out of band, and this describes only how a send resolves the address to use.

## Why it is needed

SES sends only from an identity that is verified in the account and region. Mail ESP User sends through SES therefore needs a verified identity chosen for it, and needs that choice to survive redeploys.

## Two stores: SES for identities, admin-config for the active choice

- **SES** owns which identities *exist* and whether each is *verified*. It is read directly, never from a cached copy. Verified means SES reports the status as `SUCCESS`.
- **`espuser-admin-config`** (DynamoDB, PK `config_name`, SK `subtype`) records the **active sender per category**: rows `config_name="email-sender"`, `subtype=<category>`, `value=<address>`.

## Active sender resolution

The active sender for a category is resolved **store-first**: the explicit selection in `espuser-admin-config`, else — for the `global` category only — a **fallback** to the sole verified SES identity when exactly one exists. So an account with a single verified identity needs no selection at all, while the fallback stays silent when none or several are verified, because either is ambiguous. An explicit selection always wins. A row of any other category is returned as stored, with no fallback.

## Sending

A sender sends from the resolved `global` address and fails with an explicit error when none resolves. It does **not** check whether the SES account is in the sandbox: SES is the gate. Inside the sandbox SES still delivers to *verified* identities and rejects an unverified recipient, so a deployment whose recipients are verified identities sends without production access.

## Mail from the bundled Cognito pool

The bundled pool's own mail (sign-up and password-reset codes) does not use this resolution. It is sent as the pool's email configuration says: Cognito's default sender on a first deploy, or an SES identity set on the pool outside CDK. Every deploy reads the pool's current email configuration and writes it back, so a sender switched by hand survives redeploys.

## Comparison with industry IdPs

Vendor columns as their documentation stood on 2026-11-22 (Keycloak 26.8).

| Aspect | ESP User (this spec) | Keycloak | Okta | Auth0 | Amazon Cognito |
|---|---|---|---|---|---|
| Sender configuration | Verified SES identity; active choice stored in `espuser-admin-config` | Per-realm SMTP settings (host, `From`) | Okta default sender, a DNS-verified custom email domain, or a custom SMTP provider | Built-in test provider or a custom provider (SES, SendGrid, SMTP, …) | Cognito default sender (low quota) or SES `DEVELOPER` mode |
| Implicit default | Falls back to the sole verified SES identity when exactly one exists | None; SMTP must be configured | Okta's own domain | Built-in provider (test use only) | Cognito default sender |
| Per-category / per-template sender | `global`, with the fallback; a row of another category is used as stored | One per realm | One per brand | `From` overridable per template | One per pool |
| Admin surface | None; configured out of band | Admin Console + REST API | Admin Console + API | Dashboard + Management API | `UpdateUserPool` `EmailConfiguration` |
| Custom delivery hook | None | Email provider SPI | Custom SMTP email provider | Custom provider via Actions | Custom email sender Lambda trigger |
| Sandbox handling | No pre-check; SES rejects an unverified recipient and the send fails | Not applicable (SMTP) | Not applicable with Okta's sender; provider-dependent with custom SMTP | Provider-dependent | SES sandbox applies in `DEVELOPER` mode |
| Production access | An AWS account request, outside ESP User | Not applicable | Not applicable | Provider-dependent | Same SES request |
| Identity verification state | Read from SES only for the fallback; an explicit selection is not checked against SES | Not applicable | DNS verification of the custom domain | Provider-dependent | SES identity must be verified |

**Edge cases:** none that can be compared across vendors. A missing sender or the SES sandbox are SES behaviour, the same as Cognito in `DEVELOPER` mode.
