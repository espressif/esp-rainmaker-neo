# Alexa Smart Home

## What is Alexa Smart Home

Alexa Smart Home is the Amazon Alexa integration that allows users to control their RainMaker devices via Alexa voice commands. It implements the [Alexa Smart Home Skill API](https://developer.amazon.com/en-US/docs/alexa/smarthome/understand-the-smart-home-skill-api.html), handling device discovery, state reporting, device control, account linking (AcceptGrant), and proactive state change notifications.

## Why it is needed

To enable voice control and Alexa app integration for RainMaker devices. Users link their RainMaker account with Alexa via OAuth against the ESP User issuer and can then say things like "Alexa, turn on the light" to control their devices. Alexa also receives proactive ChangeReport notifications when device state changes physically, keeping the Alexa app in sync.

## Key design decisions

1. **Alexa linking uses a dedicated OIDC client, `rainmaker-neo-alexa-client`, so only deployments with Alexa have one and a secret leak or rotation affects Alexa only.**
2. **The link asks for `offline_access`, so signing out of the linking browser does not unlink Alexa.**
3. **Automatic setup runs in the background, because it waits for one or two Alexa skill builds of 30–60s each, which outlast API Gateway's 29s limit.**
4. **A setup run moves the live invoke grant and credentials to its skill only at the `activate` stage, after every build, so a failed run never points the deployment at a half-configured skill.**
5. **Setup reconfigures the deployment's live skill when it can reach it, so re-runs do not accumulate skills at Amazon and double as repairs.**
6. **No API returns the LWA refresh token, because it controls every skill of the developer account.** The background worker reads it itself, so it never sits in a queued async event or an on-failure destination.
7. **AcceptGrant records the user's Alexa region, because Alexa delivers it to the user's regional Lambda and each ChangeReport must reach that region's gateway.**
8. **Endpoints advertise the node's `info.manufacturer`, else the brand in `/rmng/alexa/manufacturer_name` (default `Espressif`), because Works With Alexa review refuses placeholder manufacturers and firmware usually leaves `info.manufacturer` empty.**

## Pre-requisites

- User is registered and authenticated
- Alexa Skill configuration

## Architecture

Two Lambda functions serve the Alexa integration:

1. **`alexa_skill`** — Handles Smart Home directives (Discovery, ReportState, PowerController, BrightnessController, Authorization). Invoked directly by the Alexa service (not via API Gateway).
2. **`alexa_cfg`** — Handles Alexa configuration management (store credentials, register redirect URIs on Alexa's OIDC client, add Lambda trigger). Invoked via API Gateway.

## Configuration

### OIDC client

Account linking runs against the ESP User OIDC identity provider, not Cognito. A confidential OAuth 2.1 client of its own, `rainmaker-neo-alexa-client`, is created in the ESP User client registry (`espuser-oauth-clients`) by the `rmng-alexa-cfg-core` stack for Alexa account linking, so a deployment without Alexa carries none and a leaked or rotated secret touches Alexa alone:
- **OAuth flow**: Authorization Code Grant (`grant_types`: `authorization_code`, `refresh_token`)
- **Scopes**: `openid`, `email`, `phone`, `profile`, `offline_access`, `smarthome`. `offline_access` (OIDC Core 1.0 §11) keeps the link working after the person signs out of the browser they linked in; without it, that sign-out unlinks the assistant. `smarthome` is the assistant's access to view and control the person's devices, shown on the consent screen as Smart Home.
- **What ends a link**: disconnecting Amazon Alexa from the person's connected apps (`DELETE /v1/user/connected-apps/rainmaker-neo-alexa-client`), a password change, or Alexa revoking its own token. A browser sign-out, sign out everywhere and a password reset leave it. Alexa reads the next refresh's `invalid_grant` as an unlink.
- **A skill set up before `offline_access`**: add `offline_access` to the skill's **Scope** list (or rerun automatic setup, which writes it), then each person relinks once in the Alexa app; a link made before keeps its old grant, which a browser sign-out still ends.
- **Redirect URIs**: registered by the config API on `rainmaker-neo-alexa-client`. Each POST adds its URIs to the client's set, and each URI must pass the same checks as a registration.
- **Upgrading from the shared `va-client`**: links made through `va-client` stop working at the upgrade. Rerun automatic setup, which points the same skill at `rainmaker-neo-alexa-client` and registers its redirect URLs there (manual setup: set the skill's client ID and secret to `rainmaker-neo-alexa-client`'s and POST its redirect URLs); then each person links again once in the Alexa app.
- **Client ID**: `rainmaker-neo-alexa-client` — the registry client id (`rmng-alexa-cfg-core` output `EspAlexaClientId`)
- **Client Secret**: the generated secret for `rainmaker-neo-alexa-client`, retrievable via the admin clients API (`GET /v1/admin/clients?get_secret=true`) or the SecureString SSM `/rmng/alexa/esp-user-client-secret`; it is never a stack output
- **Resources**: every `rmng-alexa-cfg-core` deploy adds the neo API's resource (`RmngApiResource`) to `allowed_resources` and makes it `default_resource` unless one is already set. The assistant sends no `resource`, so its tokens are for the default, and the skill accepts only tokens addressed to neo (`RmngApiAudiences`)
- **OIDC endpoints**: the `authorization_endpoint` and `token_endpoint` published in the discovery document (`/.well-known/openid-configuration`). Both are served on the ESP User API Gateway base (`EspUserApiUrl`): `<api-url>/oauth2/authorize` and `<api-url>/oauth2/token`.

### Automated Setup (recommended)

The backend does the whole setup in three parts: it creates the skill, configures it at Amazon over SMAPI (Alexa Skill Management API) — all four manual console steps below — and configures Neo to use it. Two entry points post the same request to `POST /v1/admin/integrations/alexa/auto-configuration` (admin, SigV4; schema in [Api_Swagger.yaml](../../api/Api_Swagger.yaml)):

- `esp-morpheus admin integrations alexa setup-auto`, which reads the fields from a config file.
- The Admin Dashboard: **Settings → Voice assistants → Alexa → Automatic** tab (the default) → **Create skill**.

Nothing runs on the operator's machine and no AWS credentials are needed. Enabling the skill and linking the account in the Alexa app stays manual: that is the end user's OAuth consent.

Setup is asynchronous: two Alexa manifest builds take 30-60s each, past API Gateway's 29s limit. The POST returns the skill id immediately with `status: IN_PROGRESS`, and `rmng-alexa-auto-cfg` configures it in a background invocation of itself, publishing progress to `/rmng/alexa/auto-configuration-status` (a plain `String`: it holds no secret):

```json
{ "status": "IN_PROGRESS|DONE|FAILED", "ref_id": "", "stage": "", "error": "", "updated_at": "" }
```

`GET /v1/admin/integrations/alexa/configuration` returns that document as the `config_status` object, even before the credentials exist. It is the only signal of how a run ended. The live invoke permission and the stored credentials keep pointing at the previous skill until the run's last stage (`activate`): a skill being set up invokes the Lambda through its own setup-only permission, so a failed run leaves a working skill untouched. If `activate` itself fails part-way, it restores the previous skill's permission and credentials. Each run first clears setup-only permissions left by runs that died, so run one automatic setup at a time: a concurrent run would lose its permission. `setup-auto` and the Automatic tab both poll it until `DONE` or `FAILED` for the skill they started, and print or show the stage and error on failure. Every status also carries the run's `skill_name`, which the Automatic tab prefills on a rerun. A `FAILED` status names the skill id, because nothing in the backend can delete a skill Amazon has already created. A successful manual configuration (`POST /v1/admin/integrations/alexa/configuration`) clears the document, since it no longer describes the deployment.

Where the itest infra is deployed, the `/rmng/test/webhook-mock` parameter names a made-up LWA profile (`ITEST_LWA_CLIENT_ID`). LWA and SMAPI calls made with that profile go to the test webhook mock (`test/infra/handlers/test_webhook`). Calls made with any other profile reach Amazon, so an admin on a shared test account still sets up a real skill. The end-to-end itest connects with that profile, so it runs on every deployment without creating or changing anything at Amazon, and restores the previous Alexa configuration afterwards.

#### One-time prerequisites

An **LWA Security Profile**, which is what authenticates to SMAPI as you:

- Create one at [Login with Amazon console](https://developer.amazon.com/loginwithamazon/console/site/lwa/overview.html) → note **Client ID** + **Client Secret**.
- On its **Web Settings**, add the Allowed Return URL of each place you will consent from, exactly:
  - the dashboard: `<dashboard-origin>/alexa-lwa-callback` (the Automatic tab shows it)
  - the CLI: `http://127.0.0.1:9090/cb`
- The profile must live in the **same developer account** that owns the skill/vendor.

#### Connecting the Amazon account

SMAPI accepts only a token issued to a person who consented, so client id and secret alone are not enough: the account owner consents once, and the deployment keeps the resulting refresh token.

`PUT /v1/admin/integrations/alexa/lwa-connection` takes the profile's `lwa_client_id` and `lwa_client_secret` with either the `lwa_authorization_code` LWA returned to `lwa_redirect_uri`, or an `lwa_refresh_token` minted elsewhere. The code is redeemed at once, since it expires within minutes. A refresh token is checked with LWA before it is kept. All three values are stored together in one `SecureString`, `/rmng/alexa/lwa-connection`. The refresh token can manage every skill of that developer account, so no API returns it: `GET …/configuration` reports only `lwa_client_id`. `DELETE` on the same path disconnects (200, also when nothing was connected). Access stays granted at Amazon until the owner removes it there.

In the dashboard, **Connect Amazon account** opens Amazon's consent page in a popup with scope `alexa::ask:skills:readwrite alexa::ask:skills:test` and a random `state`. Amazon redirects the popup to `/alexa-lwa-callback`, an unauthenticated dashboard route, which hands `code` and `state` back to the form over a same-origin `BroadcastChannel` and closes. The form checks `state` and sends the code to the PUT. A `BroadcastChannel` rather than `window.opener`, because a page in between may set `Cross-Origin-Opener-Policy` and sever the opener.

An automatic setup takes no LWA credentials of its own: it always runs as the connected account, and answers 400 when none is connected. The background worker reads the connection itself rather than receiving it in its event, because Lambda can keep an async event queued for up to 6 hours and an on-failure destination would write it out in plain text.

When LWA refuses the connected account's token during a setup (revoked, or the owner's password changed), the account is disconnected and the POST answers 400 asking to connect again.

#### Connecting from the CLI

`setup-auto` needs no separate token step. With `lwa_client_id` and `lwa_client_secret` in `alexa_skills_config.json` and no `lwa_refresh_token`, it opens Amazon's consent in the browser on the loopback return URL (`SMAPI_REDIRECT_PORT`, default `9090`), and connects the account with the resulting refresh token before the POST. The token is also cached in `~/.config/rmng/smapi_token.json`, so later runs skip the browser. Delete that file after switching security profiles.

Configs written before the rename, with `smapi_client_id`, `smapi_client_secret` and `smapi_refresh_token`, still work.

#### Input

| Field | Config key (`setup-auto`) | Required | Notes |
|---|---|---|---|
| `skill_name` | `skill_name`, or the command's argument | yes | skill display name |
| — | `lwa_client_id` / `lwa_client_secret` | no | LWA Security Profile, not the skill's own `client_id`/`client_secret` that manual setup takes. When set, `setup-auto` [connects the account](#connecting-the-amazon-account) before the POST. Omitted, the run uses the account already connected |
| — | `lwa_refresh_token` | no | optional with the client ID and secret, see [Connecting from the CLI](#connecting-from-the-cli). Without it, `setup-auto` opens Amazon's consent page |
| `manufacturer_name` | `manufacturer_name` | no | brand advertised in Alexa discovery, set once the run succeeds; absent keeps the stored brand, empty restores the default (as in manual setup). The dashboard prefills the stored brand and sends it only when edited |

Each run creates or replaces the deployment's skill configuration. The target is the deployment's live skill when the connected account can reach it; otherwise a new skill, created under the LWA profile's first vendor (developer organisation). Either way the run registers the skill's account-linking redirect URLs (`…/api/skill/link/<vendorId>`, for the vendor that owns the skill) on `rainmaker-neo-alexa-client`. Reconfiguring runs the same pipeline against the existing skill without creating one, so repeated runs (dashboard or CLI) never pile skills up at Amazon, and a repair is just a re-run. A live skill the connected account cannot reach (set up manually from another Amazon account, or deleted at Amazon) leads to a new skill, and the status says so. Other values (`rainmaker-neo-alexa-client` and its secret, issuer endpoints, endpoint ARNs) are resolved by the backend from the deployment itself.

#### Run

```json
// alexa_skills_config.json
{
  "lwa_client_id": "amzn1.application-oa2-client.xxxx",
  "lwa_client_secret": "xxxx",
  "skill_name": "ESP RainMaker"
}
```
```bash
esp-morpheus admin integrations alexa setup-auto
# reads alexa_skills_config.json by default
```

#### Helpful commands

Inside the `esp-morpheus admin` context (config-driven, no env vars). The config file defaults to `alexa_skills_config.json`; pass `--config` only to override:
```
admin integrations alexa setup-auto [--config config.json] [skill name]
admin integrations alexa list-skills            # list all skills (id + name)
admin integrations alexa delete-skill <skill_id>
```

`tools/alexa_smapi_cli.py` adds SMAPI diagnostics and skill cleanup, for CI or when there is no esp-morpheus admin session. It talks to SMAPI only and never writes the deployment's config:
```bash
./myenv/bin/python tools/alexa_smapi_cli.py --skill-id ... --status          # per-step report
./myenv/bin/python tools/alexa_smapi_cli.py --skill-id ... --status --debug  # + raw SMAPI JSON
./myenv/bin/python tools/alexa_smapi_cli.py --list-skills
./myenv/bin/python tools/alexa_smapi_cli.py --skill-id ... --delete
```

#### Useful overrides

| Flag / Var | Purpose |
|---|---|
| `--skill-id` / `SMAPI_SKILL_ID` | the skill to inspect or delete |
| `SMAPI_REDIRECT_PORT` | loopback port for LWA consent (default `9090`; must match the profile's Return URL) |
| `ALEXA_STAGE` | skill stage the diagnostics read (default `development`) |

The brand advertised in discovery is the optional `manufacturer_name` above; manual setup takes the same field (see [Manufacturer name](#manufacturer-name)).

#### Account-linking scopes

The skill requests `openid email phone profile offline_access smarthome`, and every one of them must be in `rainmaker-neo-alexa-client`'s allowed scopes: the ESP User authorize endpoint rejects the whole request with `invalid_scope` if a single requested scope is outside that set, which the Alexa app reports only as "Unable to link the skill at this time".

The scopes are written onto the skill when it is configured, so changing them in the backend affects **new** skills only. A skill created by an earlier build keeps its original list until its Account Linking is edited in the Alexa console or the skill is recreated.

---

### Manual Setup (Alexa Developer Console — reference)

The steps the automated setup performs, for reference or manual operation. Must be
done before calling the Store Configuration API.

#### Step 1: Create Alexa Smart Home Skill

1. Go to [Alexa Developer Console](https://developer.amazon.com/alexa/console/ask)
2. Click **Create Skill**
3. Select **Smart Home** as the skill type
4. Note the **Skill ID** (e.g., `amzn1.ask.skill.xxx`) — this is the `skill_id` for the config API
5. Under **Account Linking**:
   - **Authorization URI**: the discovery document's `authorization_endpoint` (`<api-url>/oauth2/authorize`)
   - **Access Token URI**: the discovery document's `token_endpoint` (`<api-url>/oauth2/token`)
   - **Client ID**: `rainmaker-neo-alexa-client` (the OIDC client id)
   - **Client Secret**: the `rainmaker-neo-alexa-client` secret from the admin clients API (`GET /v1/admin/clients?get_secret=true`) or the SecureString SSM `/rmng/alexa/esp-user-client-secret`
   - **Scope**: `openid`, `email`, `phone`, `profile`, `offline_access`, `smarthome`
   - **Alexa Redirect URLs**: Copy the redirect URLs shown by Amazon (e.g., `https://pitangui.amazon.com/api/skill/link/...`, `https://layla.amazon.com/api/skill/link/...`, `https://alexa.amazon.co.jp/api/skill/link/...`)

#### Step 2: Get Alexa Client Credentials

1. In the [Alexa Developer Console](https://developer.amazon.com/alexa/console/ask), open your skill
2. Go to **Account Linking** section
3. Note the **Alexa Client ID** and **Alexa Client Secret** shown at the bottom — these are the Alexa credentials for AcceptGrant token exchange

#### Step 3: Store Configuration via API

Store the configuration by calling the admin configuration API below. It persists the Alexa credentials to SSM, registers Alexa's redirect URLs on its OIDC client, and grants the Alexa service permission to invoke the skill Lambda.

From the CLI, fill in a copy of `cli/src/esp_morpheus/data/examples/alexa_skills_manual_config.example.json` (keep it as the gitignored `alexa_skills_manual_config.json`) and run:

```bash
esp-morpheus admin <admin-email> integrations alexa setup alexa_skills_manual_config.json
```

**API**: `POST /v1/admin/integrations/alexa/configuration`

**Authorization**: Admin only (SigV4)

**Request**:
```json
{
  "redirect_uris": [
    "https://layla.amazon.com/api/skill/link/<skill-details>",
    "https://alexa.amazon.co.jp/api/skill/link/<skill-details>",
    "https://pitangui.amazon.com/api/skill/link/<skill-details>"
  ],
  "client_id": "<Alexa Client ID>",
  "client_secret": "<Alexa Client Secret>",
  "skill_id": "amzn1.ask.skill.xxx",
  "manufacturer_name": "Espressif"
}
```

**Process**:
1. Validate all four fields are present (`redirect_uris`, `client_id`, `client_secret`, `skill_id`)
2. Register the redirect URIs on Alexa's own client (env var `OIDC_VA_CLIENT_ID`, value `rainmaker-neo-alexa-client`); a URI a registration would refuse gets `400`
3. Store Alexa client ID in SSM `/rmng/alexa/client_id` and client secret in SSM `/rmng/alexa/client_secret`
4. Add Lambda invoke permission for `alexa-connectedhome.amazon.com` with the skill ID as event source token (env var: `ALEXA_SKILL_FUNCTION_NAME`)
5. If `manufacturer_name` is present, store it in SSM `/rmng/alexa/manufacturer_name` — see [Manufacturer name](#manufacturer-name)

**Response**:
```json
{
  "message": "success"
}
```

#### Step 4. Add Alexa lambda ARNs

1. Go to [Alexa Developer Console](https://developer.amazon.com/alexa/console/ask)
2. Go to **Smart Home > Default endpoint**
3. Set the Lambda ARN from rmng-outputs.json (`AlexaSkillFunctionArn`)

> Note: You would need this lambda deployed in 3 regions to support users from all locations. If any region is unavailable, the users from there won't be able to link their account.

## Smart Home Directives

### Authentication

Alexa sends an ESP User access token (issued to the voice-assistant client at account linking) in the `scope.token` field of the directive payload or endpoint. The Lambda extracts the user ID using this token, which must be addressed to the neo API (one of `ACCEPTED_AUDIENCES`). The `alexa_skill` Lambda is invoked directly by the Alexa service (not via API Gateway) — the Alexa service principal `alexa-connectedhome.amazon.com` has Lambda invoke permission gated by the skill ID.

### Endpoint ID Format

Devices are identified as `<node_id>.<device_name>` (e.g., `ABC123.Light1`). This composite ID maps an Alexa endpoint back to a specific RainMaker node and device within that node.

### Cookie

During Discovery, each endpoint carries a `cookie` containing:
- `groupID` — the group the node belongs to (for permission loading)
- `paramMap_<Capability>` — maps Alexa capability interfaces to RainMaker parameter names (e.g., `paramMap_PowerController: "Power"`)

This cookie is sent back by Alexa on ReportState and Control requests, avoiding additional lookups.

All directives are served by a single Lambda function. The Lambda routes requests based on `directive.header.namespace` and `directive.header.name`:

| Namespace                          | Name            | Handled as                |
| ---------------------------------- | --------------- | ------------------------- |
| `Alexa.Authorization`              | `AcceptGrant`   | Account linking           |
| `Alexa.Discovery`                  | `Discover`      | Device discovery          |
| `Alexa.PowerController`            | `TurnOn/Off`    | Power control             |
| `Alexa.BrightnessController`       | `SetBrightness` | Brightness control        |
| `Alexa.ColorController`            | `SetColor`      | Colour control            |
| `Alexa.ColorTemperatureController` | —               | Colour-temperature control |
| `Alexa.ToggleController`           | —               | Generic toggles           |
| `Alexa.ModeController`             | —               | Generic modes             |
| `Alexa`                            | `ReportState`   | State queries             |

Namespace dispatch happens first; only the bare `Alexa` namespace branches
further on `header.name`. An unrecognized namespace — or an `Alexa` directive
whose name is not `ReportState` — returns an error.

### AcceptGrant (Account Linking)

Alexa sends AcceptGrant when the user links their RainMaker account via the Alexa app.

**Request**:
```json
{
  "directive": {
    "header": {
      "namespace": "Alexa.Authorization",
      "name": "AcceptGrant",
      "messageId": "uuid",
      "payloadVersion": "3"
    },
    "payload": {
      "grant": {
        "type": "OAuth2.AuthorizationCode",
        "code": "<authorization-code>"
      },
      "grantee": {
        "type": "BearerToken",
        "token": "<esp-user-access-token>"
      }
    }
  }
}
```

**Process**:
1. Retrieve Alexa client ID and secret from SSM (`/rmng/alexa/client_id`, `/rmng/alexa/client_secret`)
2. Exchange the authorization code for Alexa access/refresh tokens via `https://api.amazon.com/auth/o2/token`
3. Extract user ID from the grantee token (ESP User access token)
4. Store the Alexa OAuth bundle (access token, refresh token, expiry, region) as an `alexa` endpoint row in `rmng-user-endpoints`

**Response**:
```json
{
  "event": {
    "header": {
      "namespace": "Alexa.Authorization",
      "name": "AcceptGrant.Response",
      "messageId": "uuid",
      "payloadVersion": "3"
    },
    "payload": {}
  }
}
```

**Sequence Diagram**:

```mermaid
sequenceDiagram
    title Alexa AcceptGrant - Account Linking

    participant AlexaSvc as Alexa Service
    participant Lambda as alexa_skill Lambda
    participant SSM as SSM Parameter Store
    participant LWA as Login with Amazon
    participant DB as DynamoDB (users)

    AlexaSvc->>Lambda: AcceptGrant<br/>{grant.code, grantee.token}
    activate Lambda

    Lambda->>SSM: Get /rmng/alexa/client_id, client_secret
    SSM->>Lambda: Alexa credentials

    Lambda->>LWA: POST /auth/o2/token<br/>{grant_type: authorization_code, code}
    LWA->>Lambda: {access_token, refresh_token, expires_in}

    Lambda->>Lambda: Extract user ID from grantee token

    Lambda->>DB: RegisterClient(user_id, "alexa", tokens)
    DB->>Lambda: Success

    Lambda->>AlexaSvc: AcceptGrant.Response

    deactivate Lambda
```

### Discovery

Alexa sends Discovery when the user links their account or requests a device refresh.

**Request**:
```json
{
  "directive": {
    "header": {
      "namespace": "Alexa.Discovery",
      "name": "Discover",
      "messageId": "uuid",
      "payloadVersion": "3"
    },
    "payload": {
      "scope": {
        "type": "BearerToken",
        "token": "<esp-user-access-token>"
      }
    }
  }
}
```

**Process**:
1. Get user ID from the ESP User access token
2. (Optional) If Alexa access token is needed for ChangeReport notifications:
   - Lookup user's Alexa tokens from client registry
   - If access token is expired (timestamp older than 1 hour), refresh using refresh token via `https://api.amazon.com/auth/o2/token`
   - Update stored access token and timestamp in client registry
3. List all groups for the user via `group.ListGroupForUser()`
4. For each group, iterate over `nodeIDs`
5. For each node, fetch node config via `ConfigService.Get()`
6. Mark node as Alexa-enabled and send a notification to the device on the `rainmaker/nodes/<thingName>/from_cloud` topic with `{"event": ["notifications"], "notifications": {"alexa": true}}`
7. For each device in the node config:
   - Generate endpoint ID: `<node_id>.<device_name>`
   - Map RainMaker device type to Alexa display category
   - Determine capabilities from device parameters
   - Build `cookie` with group ID and parameter mappings
   - Add standard capabilities: `Alexa` (v3) and `Alexa.EndpointHealth` (v3.1)
   - Resolve `manufacturerName` — see [Manufacturer name](#manufacturer-name)

**Response**:
```json
{
  "event": {
    "header": {
      "namespace": "Alexa.Discovery",
      "name": "Discover.Response",
      "messageId": "uuid",
      "payloadVersion": "3"
    },
    "payload": {
      "endpoints": [
        {
          "endpointId": "node123.Light1",
          "manufacturerName": "Espressif",
          "description": "Espressif LED_Smart_v2",
          "friendlyName": "Light1",
          "displayCategories": ["LIGHT"],
          "additionalAttributes": {
            "manufacturer": "Espressif",
            "model": "LED_Smart_v2",
            "firmwareVersion": "1.1.0"
          },
          "capabilities": [
            {
              "type": "AlexaInterface",
              "interface": "Alexa",
              "version": "3"
            },
            {
              "type": "AlexaInterface",
              "interface": "Alexa.EndpointHealth",
              "version": "3.1",
              "properties": {
                "supported": [{ "name": "connectivity" }],
                "proactivelyReported": true,
                "retrievable": true
              }
            },
            {
              "type": "AlexaInterface",
              "interface": "Alexa.PowerController",
              "version": "3",
              "properties": {
                "supported": [{ "name": "powerState" }],
                "proactivelyReported": true,
                "retrievable": true
              }
            },
            {
              "type": "AlexaInterface",
              "interface": "Alexa.BrightnessController",
              "version": "3",
              "properties": {
                "supported": [{ "name": "brightness" }],
                "proactivelyReported": true,
                "retrievable": true
              }
            }
          ],
          "cookie": {
            "groupID": "abc123",
            "paramMap_PowerController": "Power",
            "paramMap_BrightnessController": "Brightness"
          }
        }
      ]
    }
  }
}
```

#### Manufacturer name

Works With Alexa (WWA) review rejects a placeholder manufacturer, so every endpoint advertises a
real brand in `manufacturerName` and in `additionalAttributes.manufacturer`. It is resolved per
node, in this order:

1. **The node's own report** — `info.manufacturer` in the node config, if the device sends one.
   Firmware is expected to leave this unset unless an OEM deliberately enables reporting it, so
   one firmware image can ship under several brands.
2. **The deployment's configured brand** — SSM `/rmng/alexa/manufacturer_name`, set through
   `manufacturer_name` on the [configuration API](#step-3-store-configuration-via-api). Rebranding
   a deployment is therefore a config API call, not a redeploy.
3. **`Espressif`** — the default when a deployment has configured no brand.

The value is cached for the lambda container's lifetime, so a change to it takes effect as
containers recycle rather than instantly.

`additionalAttributes.model` is the node's reported `info.model`, omitted when the node reports
none. `info.type` is an internal node-type identifier (e.g. `smartlight-mtr-app`), not a marketing
model name, so it is deliberately not used as a fallback.

#### Device Type Mapping

| RainMaker Type                  | Alexa Display Category |
| ------------------------------- | ---------------------- |
| `esp.device.air-conditioner`    | `AIR_CONDITIONER`      |
| `esp.device.blinds-external`    | `EXTERIOR_BLIND`       |
| `esp.device.blinds-internal`    | `INTERIOR_BLIND`       |
| `esp.device.contact-sensor`     | `CONTACT_SENSOR`       |
| `esp.device.doorbell`           | `DOORBELL`             |
| `esp.device.fan`                | `FAN`                  |
| `esp.device.garage-door-lock`   | `SMARTLOCK`            |
| `esp.device.garage-door`        | `GARAGE_DOOR`          |
| `esp.device.light`              | `LIGHT`                |
| `esp.device.lightbulb`          | `LIGHT`                |
| `esp.device.lock`               | `SMARTLOCK`            |
| `esp.device.motion-sensor`      | `MOTION_SENSOR`        |
| `esp.device.other`              | `OTHER`                |
| `esp.device.outlet`             | `SMARTPLUG`            |
| `esp.device.plug`               | `SMARTPLUG`            |
| `esp.device.security-panel`     | `SECURITY_PANEL`       |
| `esp.device.socket`             | `SMARTPLUG`            |
| `esp.device.speaker`            | `SPEAKER`              |
| `esp.device.switch`             | `SWITCH`               |
| `esp.device.temperature-sensor` | `TEMPERATURE_SENSOR`   |
| `esp.device.thermostat`         | `THERMOSTAT`           |
| `esp.device.tv`                 | `TV`                   |
| `esp.device.washer`             | `WASHER`               |
| `esp.device.water-heater`       | `WATER_HEATER`         |
| Unknown / nil                   | `OTHER` (default)      |

#### Capability Mapping

| RainMaker Param Type   | Alexa Capability             | Cookie Key                      |
| ---------------------- | ---------------------------- | ------------------------------- |
| `esp.param.brightness` | `Alexa.BrightnessController` | `paramMap_BrightnessController` |
| `esp.param.power`      | `Alexa.PowerController`      | `paramMap_PowerController`      |

Standard capabilities added to every endpoint:
- `Alexa` (v3) — base interface
- `Alexa.EndpointHealth` (v3.1) — connectivity status

**Sequence Diagram**:

```mermaid
sequenceDiagram
    title Alexa Discovery

    participant Alexa as Alexa Service
    participant Lambda as alexa_skill Lambda
    participant ConfigSvc as ConfigService
    participant GroupDB as DynamoDB (groups)
    participant UserGroupDB as DynamoDB (rmng-user-group-assoc)
    participant IoT as AWS IoT

    Alexa->>Lambda: Discover<br/>{scope.token}
    activate Lambda

    Lambda->>Lambda: Extract user ID from token

    Lambda->>UserGroupDB: ListGroupForUser(user_id)
    UserGroupDB->>Lambda: groups with node_ids

    loop For each node in each group
        Lambda->>ConfigSvc: Get(node_id)
        ConfigSvc->>Lambda: NodeCfg (devices, params)
        Lambda->>Lambda: UpdateAlexaEnabled(true)
        Lambda->>IoT: SendAlexaEnabled notification
        Lambda->>Lambda: Map devices to Alexa categories/capabilities<br/>Build cookie with paramMap
    end

    Lambda->>Alexa: Discover.Response {endpoints[]}

    deactivate Lambda
```

### ReportState (State Query)

Alexa sends ReportState to get current device state.

**Request**:
```json
{
  "directive": {
    "header": {
      "namespace": "Alexa",
      "name": "ReportState",
      "messageId": "uuid",
      "correlationToken": "correlation-token",
      "payloadVersion": "3"
    },
    "endpoint": {
      "endpointId": "node123.Light1",
      "scope": {
        "type": "BearerToken",
        "token": "<esp-user-access-token>"
      },
      "cookie": {
        "groupID": "abc123",
        "paramMap_PowerController": "Power",
        "paramMap_BrightnessController": "Brightness"
      }
    },
    "payload": {}
  }
}
```

**Process**:
1. Parse endpoint ID into `node_id` and `device_name`
2. Authenticate user via Cognito token and load node permissions using `groupID` from cookie
3. Get device parameters from IoT reported shadow via `node.GetParams()`
4. Convert parameter values to Alexa context properties using capability handlers and cookie mappings
5. Add `Alexa.EndpointHealth` connectivity property

**State Conversion**:

| Capability             | RainMaker Param  | Alexa Property | Conversion                         |
| ---------------------- | ---------------- | -------------- | ---------------------------------- |
| `BrightnessController` | Brightness (int) | `brightness`   | Direct integer (0-100)             |
| `EndpointHealth`       | —                | `connectivity` | Always `{ "value": "OK" }`         |
| `PowerController`      | Power (bool)     | `powerState`   | `true` → `"ON"`, `false` → `"OFF"` |

**Response**:
```json
{
  "event": {
    "header": {
      "namespace": "Alexa",
      "name": "StateReport",
      "messageId": "uuid",
      "correlationToken": "correlation-token",
      "payloadVersion": "3"
    },
    "endpoint": {
      "endpointId": "node123.Light1"
    },
    "payload": ""
  },
  "context": {
    "properties": [
      {
        "namespace": "Alexa.PowerController",
        "name": "powerState",
        "value": "ON",
        "timeOfSample": "2024-01-01T00:00:00Z",
        "uncertaintyInMilliseconds": 0
      },
      {
        "namespace": "Alexa.BrightnessController",
        "name": "brightness",
        "value": 75,
        "timeOfSample": "2024-01-01T00:00:00Z",
        "uncertaintyInMilliseconds": 0
      },
      {
        "namespace": "Alexa.EndpointHealth",
        "name": "connectivity",
        "value": { "value": "OK" },
        "timeOfSample": "2024-01-01T00:00:00Z",
        "uncertaintyInMilliseconds": 0
      }
    ]
  }
}
```

**Sequence Diagram**:

```mermaid
sequenceDiagram
    title Alexa ReportState - State Query

    participant Alexa as Alexa Service
    participant Lambda as alexa_skill Lambda
    participant IoT as AWS IoT Shadow

    Alexa->>Lambda: ReportState<br/>{endpoint, scope.token, cookie}
    activate Lambda

    Lambda->>Lambda: Parse endpoint ID (node_id.device_name)
    Lambda->>Lambda: Authenticate user, load permissions (groupID from cookie)

    Lambda->>IoT: GetParams(node_id, device_name)
    IoT->>Lambda: Device parameters

    Lambda->>Lambda: Convert params to Alexa properties<br/>using paramMap from cookie

    Lambda->>Alexa: StateReport {context.properties[]}

    deactivate Lambda
```

### Control Directives (Device Control)

Alexa sends control directives when the user issues a voice command.

#### PowerController

**TurnOn Request**:
```json
{
  "directive": {
    "header": {
      "namespace": "Alexa.PowerController",
      "name": "TurnOn",
      "messageId": "uuid",
      "correlationToken": "correlation-token",
      "payloadVersion": "3"
    },
    "endpoint": {
      "endpointId": "node123.Light1",
      "scope": { "type": "BearerToken", "token": "<token>" },
      "cookie": { "groupID": "abc123", "paramMap_PowerController": "Power" }
    },
    "payload": {}
  }
}
```

#### BrightnessController

**SetBrightness Request**:
```json
{
  "directive": {
    "header": {
      "namespace": "Alexa.BrightnessController",
      "name": "SetBrightness",
      "messageId": "uuid",
      "correlationToken": "correlation-token",
      "payloadVersion": "3"
    },
    "endpoint": {
      "endpointId": "node123.Light1",
      "scope": { "type": "BearerToken", "token": "<token>" },
      "cookie": { "groupID": "abc123", "paramMap_BrightnessController": "Brightness" }
    },
    "payload": { "brightness": 75 }
  }
}
```

**Process** (common to all control directives):
1. Get bearer token from `directive.endpoint.scope.token` and optionally validate using `GET https://api.amazon.com/auth/o2/tokeninfo?access_token={BearerToken}` (for ESP RBAC context)
2. Parse endpoint ID into `node_id` and `device_name`
3. Authenticate user via Cognito token and load node permissions using `groupID` from cookie
4. Extract capability name from namespace (e.g., `Alexa.PowerController` → `PowerController`)
5. Route to the capability that owns the directive's namespace
6. Map Alexa params to RainMaker params using cookie parameter mappings
7. Subscribe to named shadow `params-<groupID>` for the device `<thingName>` to monitor state changes
8. Publish the parameter write to the device's desired params on the `rainmaker/nodes/<thingName>/user/params-<groupID>/params` topic (for a node on a [module transport](node_params_messaging.md#transports), its module's `rainmaker_<transport>/nodes/<thingName>/...` topic, picked from the `cloud_transport` on the node's group row)
9. Wait for named shadow update for related parameter with timeout
   - If successful, respond with success and current state
   - If timeout or device not reachable, respond with appropriate error

**Command mapping**:

| Namespace                    | Directive       | Cookie Key                      | RainMaker Publish                      | Alexa Response Property |
| ---------------------------- | --------------- | ------------------------------- | -------------------------------------- | ----------------------- |
| `Alexa.BrightnessController` | `SetBrightness` | `paramMap_BrightnessController` | `{ "<device>": { "<param>": int } }`   | `brightness: int`       |
| `Alexa.PowerController`      | `TurnOn`        | `paramMap_PowerController`      | `{ "<device>": { "<param>": true } }`  | `powerState: "ON"`      |
| `Alexa.PowerController`      | `TurnOff`       | `paramMap_PowerController`      | `{ "<device>": { "<param>": false } }` | `powerState: "OFF"`     |

**Response** (same structure for all control directives):
```json
{
  "event": {
    "header": {
      "namespace": "Alexa",
      "name": "Response",
      "messageId": "uuid",
      "correlationToken": "correlation-token",
      "payloadVersion": "3"
    },
    "endpoint": {
      "endpointId": "node123.Light1",
      "scope": { "type": "BearerToken", "token": "<token>" }
    },
    "payload": {}
  },
  "context": {
    "properties": [
      {
        "namespace": "Alexa.PowerController",
        "name": "powerState",
        "value": "ON",
        "timeOfSample": "2024-01-01T00:00:00Z",
        "uncertaintyInMilliseconds": 0
      }
    ]
  }
}
```

**Sequence Diagram**:

```mermaid
sequenceDiagram
    title Alexa Control - Device Control

    participant Alexa as Alexa Service
    participant Lambda as alexa_skill Lambda
    participant IoT as AWS IoT Shadow/MQTT

    Alexa->>Lambda: Control directive<br/>{namespace, name, endpoint, cookie, payload}
    activate Lambda

    Lambda->>Lambda: Parse endpoint ID (node_id.device_name)
    Lambda->>Lambda: Authenticate user, load permissions (groupID from cookie)

    Lambda->>Lambda: Route by namespace<br/>Map Alexa params to RainMaker params via cookie

    Lambda->>IoT: Publish desired params<br/>{device_name: {param: value}}
    IoT->>Lambda: Success

    Lambda->>Alexa: Response {context.properties[]}

    deactivate Lambda
```

## Proactive Notifications (ChangeReport)

When a device's state changes physically (e.g., user presses a physical button), the system sends a ChangeReport to Alexa to keep the Alexa app in sync.

### Dispatcher integration

ChangeReport is delivered through the shared [notifications dispatcher](notifications.md). Specifically:

- Registered service name: **`alexa`**
- Service kind: **user-specific**. The dispatcher resolves the user list for the originating group/subgroup before fanning out per-user.
- Trigger: a shadow update where the dispatch event's `notify` map contains an `"alexa"` key. Direct notifications (`notify/…` topics) are not supported by the Alexa channel — only `shadow_update` events are marshalled.
- Alexa is a bespoke adapter — it owns the URIs, the OAuth refresh-token grant flow, and the ChangeReport body shape, rather than reusing the generic webhook scaffold. See [notifications-webhooks.md](notifications-webhooks.md) for context on the two implementation patterns.

### Process
1. A shadow update notification is received with the node's current state and delta
2. Get node configuration to determine supported capabilities
3. For each device in the node config:
   - Build cookie from device capabilities
   - Generate context properties from the current state
   - Generate change properties from the delta state
   - Remove overlapping properties (context = current minus delta)
4. For each target user, for each linked endpoint:
   - Refresh the Alexa access token using the stored refresh token via `https://api.amazon.com/auth/o2/token`
   - Send the ChangeReport to the event gateway for the user's stored region, with the Bearer token.

### Region-aware gateway routing

Alexa's event gateway is regional and the account-linking token is region-scoped, so each ChangeReport must go to the gateway matching the user's Alexa region — sending to the wrong one is rejected (the user "never enabled" the skill there).

The user's region is captured at **AcceptGrant**: Smart Home skills run only in three AWS regions, and Alexa routes AcceptGrant to the regional Lambda matching the user, so that Lambda's `AWS_REGION` is the user's Alexa region. It is stored on the user's integration-token row (`region`) and used to select the gateway when sending:

| AWS region (stored at link) | Alexa region | Event gateway |
| --- | --- | --- |
| `us-east-1` | North America | `https://api.amazonalexa.com/v3/events` |
| `eu-west-1` | Europe | `https://api.eu.amazonalexa.com/v3/events` |
| `us-west-2` | Far East | `https://api.fe.amazonalexa.com/v3/events` |

A row with no stored region (or an unrecognized one) is skipped and logged — there is no fallback gateway.

### Token storage

Per-user Alexa credentials live in the same `rmng-user-endpoints` DynamoDB table that backs push registration, keyed by user and endpoint:

| Column                 | Value for Alexa                                                                       |
| ---------------------- | ------------------------------------------------------------------------------------- |
| `user_id`              | partition key, the Cognito identity                                                   |
| `integration_endpoint` | sort key, `alexa#<endpoint_id>`                                                       |
| `integration_id`       | `alexa`                                                                               |
| `endpoint_id`          | the Amazon `user_id` from LWA `/user/profile` — so one user can link several Amazon accounts |
| `integration_token`    | nested map: `{access_token, refresh_token, access_expires_at, token_type, region}`     |

The OAuth bundle is the nested `integration_token` map, and the `region` inside
it selects the event gateway.

This row is created by the AcceptGrant handler at account-link time (see [AcceptGrant (Account Linking)](#acceptgrant-account-linking)), which also records the user's region (the handling Lambda's `AWS_REGION`) for gateway routing, and is refreshed in place whenever the cached access token is past its `access_expires_at`. The refresh path POSTs `grant_type=refresh_token&refresh_token=...&client_id=...&client_secret=...` form-encoded to `https://api.amazon.com/auth/o2/token` using the client credentials stored via the [OIDC client config](#oidc-client). A failed refresh for one user is logged and skipped; the broadcast continues to other users.

> **Known limitation.** The Alexa client ID and secret are read from SSM on
> every use — response caching is deliberately off, because invalidating the
> cache when the credentials are deleted is not implemented. The notifications
> path therefore reads SSM on every token refresh. (GVA does cache its
> service-account JSON.)

**ChangeReport Structure**:
```json
{
  "event": {
    "header": {
      "namespace": "Alexa",
      "name": "ChangeReport",
      "messageId": "uuid",
      "payloadVersion": "3"
    },
    "endpoint": {
      "endpointId": "node123.Light1",
      "scope": { "type": "BearerToken", "token": "<Alexa-access-token>" }
    },
    "payload": {
      "change": {
        "cause": { "type": "PHYSICAL_INTERACTION" },
        "properties": [
          {
            "namespace": "Alexa.PowerController",
            "name": "powerState",
            "value": "ON",
            "timeOfSample": "2024-01-01T00:00:00Z",
            "uncertaintyInMilliseconds": 0
          }
        ]
      }
    }
  },
  "context": {
    "properties": [
      {
        "namespace": "Alexa.BrightnessController",
        "name": "brightness",
        "value": 75,
        "timeOfSample": "2024-01-01T00:00:00Z",
        "uncertaintyInMilliseconds": 0
      },
      {
        "namespace": "Alexa.EndpointHealth",
        "name": "connectivity",
        "value": { "value": "OK" },
        "timeOfSample": "2024-01-01T00:00:00Z",
        "uncertaintyInMilliseconds": 0
      }
    ]
  }
}
```

### Error semantics

The Alexa channel is best-effort:
- A failed token refresh for one user is logged and skipped — other users still get their ChangeReport.
- A non-2xx response from Alexa for one (user, device) pair is logged and skipped — the next device in the same node, and the next user, still get attempted.
- The dispatcher only sees a hard failure if the marshal step itself fails, in which case `alexa` is dropped for that event but other channels (push, GVA, …) still fire.

There is no retry, no DLQ, and no delivery receipt — observability comes from logs and the Alexa developer console.

## Beta Sharing

An unpublished Smart Home skill can be shared with a limited set of test accounts before it is submitted for certification. This lets operators validate the end-to-end flow with real Alexa accounts.

### Step 1: Fill Skill Preview Details

Go to **Distribution** -> **Skill Preview** and complete the required fields for your locale(s), including the public name, descriptions, example phrases, category (Smart Home), skill icons, and your own Privacy Policy and Terms of Use URLs. These values are what beta testers see when they install the skill.

### Step 2: Privacy & Compliance

On the same page, complete the **Privacy & Compliance** questionnaire accurately for your deployment.

### Step 3: Enable Beta Test

1. Go to **Availability** and select **Beta Test**
2. Add the email addresses of the users you want to share the skill with (each must match an Amazon account)
3. Copy the generated invitation link and share it with those testers so they can install the skill (e.g., `https://skills-store.amazon.com/deeplink/tvt/<id>`)

## Testing

Download the Alexa app and enable the skill. Link your RainMaker account via the account linking flow in the skill settings.
