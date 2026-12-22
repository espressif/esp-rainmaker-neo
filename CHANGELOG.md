# Changelog

All notable changes to the ESP RainMaker Neo cloud backend are documented here.


## [0.10.0] (2026-12-22)

### Before you upgrade

- **If you run your own deployment**
  - Assisted claiming quota: a claiming config saved without `max_nodes_per_claimant`, or with 0, used the default of 20; now 0 blocks every new claim. After upgrading, save the whole config again; an omitted quota is now stored as 20.
  - Claiming config API: `POST /v1/admin/claiming/config` is now `PUT`, and `max_nodes_per_claimant` must be 0–10000.
- **If you build your own phone app, for any deployment including RainMaker Neo Public**
  - Shadow writes: a user's MQTT credentials can no longer publish to a node's AWS IoT Core shadow `update` or `delete` topics. Send control messages on the node's control topic.
  - HTTP status code change:
    - sender rejecting their own sharing request: 200 → 400
    - `GET` and `DELETE /v1/groups/{groupId}/nodes/{nodeId}/timeseries`: 200 → 404. Read `timeseries/raw`, `timeseries/latest` or `timeseries/aggregates` instead.
    - storage failure while checking group access (update, delete, share, unshare, list or withdraw sharing requests): 403 → 500
- **If you build your own firmware**
  - Batch time-series: send `t` in Unix milliseconds, as the single-point topic and our firmware already do. The spec used to say seconds, and points sent in seconds landed in 1970 aggregate windows.

### Added

- **User identity**
  - Tokens and userinfo carry `email_verified` and `phone_number_verified` (OpenID Connect), so a service that accepts only verified emails can sign users in with ESP User.
  - OAuth client `rainmaker-neo-home-web-client` for the Home web app, since a native client cannot redirect to https.
- **Node identity**
  - **Amazon Sidewalk**: Amazon's low-bandwidth shared network. A device with no Wi-Fi sends to the cloud through any nearby Amazon Echo or Ring device (US, Canada and Mexico only).
    - Claiming: `POST /v1/sidewalk/claim`.
    - Control and reporting: the cloud writes the device's params and sends them over the radio.
    - Node setup: a group's primary user gets per-node `params` credentials from `POST /v1/groups/{groupId}/nodes/{nodeId}/assumed-roles`.
  - **Per-user claim quota (`/v1/admin/claiming/quota-overrides`)**: an admin raises or lowers one user's assisted claiming quota. The admin dashboard enables assisted claiming, shows the default quota and manages these overrides.
- **User node management**
  - **Withdraw a sharing request (`DELETE /v1/groups/{groupId}/sharing-requests/{requestId}`)**: any primary user of the group takes back a pending named, QR-code or subgroup invite, whoever sent it.
- **Node data**
  - Raw time-series points expire after the `d` days the node sends with them (1–65535), so raw storage stops growing; aggregates are kept. Points without `d` are kept as before.
- **User messaging**
  - Push notifications when a node goes offline (`node_disconnected`) or comes back online (`node_connected`), category `node_connectivity`. Not sent for a bridge's child nodes.

### Changed

- **Node identity**
  - Claim and admin node registration take `services` (`s3`, `kvs`) and `roles` (`bridge`, `controller`) as separate lists.
- **User node management**
  - `GET /v1/groups` node details carry `cloud_transport`, `transports`, `roles` and `transport_details`.

### Fixed

- **Node identity**
  - Assisted claiming: the claiming config showed a CA that no longer matched its key as working. It now reports `ca_matches_key`.
- **Node data**
  - Any user who could delete a node's config could also delete all of its time-series history through the API. Only removing or resetting a node deletes it now.
  - **Time-series aggregates** were wrong when samples arrived late, out of order or twice:
    - a late, lower cumulative reading counted as a meter reset
    - an older sample replaced the aggregate's last value
    - a late sample from an earlier hour overwrote that hour's aggregate
    - a redelivered batch was counted twice
- **Voice assistants (Alexa, Google Home, SmartThings)**
  - **Google Home**: the configuration showed a redirect URI rebuilt from the project ID instead of the registered one, so account linking failed with no visible error.
- **AI assistants (MCP)**
  - ChatGPT could not connect since 0.9.0: ESP User refused its client registration, which prefers `private_key_jwt`. Now works.

### Security

- Updated dependencies with published security advisories: Go 1.26.12 (GO-2026-7049, GO-2026-7051, GO-2026-7052) and minimatch.

### Deprecated

- **Node identity**
  - `capabilities` in claim and admin node registration: send `services` and `roles` instead.
- **User node management**
  - `capabilities` and `capability_details` in `GET /v1/groups` node details: read `transports` and `transport_details` instead.
- **Node control**
  - **Schedules, triggers and automations**: these APIs are deprecated and will be removed fully.
    - APIs: `/v1/groups/{groupId}/nodes/{nodeId}/schedules`, `/v1/groups/{groupId}/nodes/{nodeId}/triggers`, `/v1/groups/{groupId}/service/automations` and `/v1/groups/{groupId}/service/automations/{automationId}`.
    - Data: deletes every existing schedule, trigger and automation.
    - Firmware and apps: need an update.


## [0.9.0] (2026-12-04)

### Before you upgrade

Each access token now works with one service only, and every app, assistant and MCP client has their own OAuth client. Tokens issued before the upgrade stop working.

- **If you run your own deployment**
  - Sign in again: tell your users to sign in and relink, as listed under **If you use the apps**.
  - Reconfigure your assistants after the upgrade: rerun Alexa automatic setup from the dashboard. For Google Home and SmartThings, save their configuration again, then enter the new client ID and secret in their consoles.
  - Sign-in provider added by hand: replace `/oauth2/logout/done` with `/oauth2/federation/logout/callback` in its sign-out URLs.
- **If you use the apps on RainMaker Neo Public deployment**
  - Sign in again in the phone app.
  - Link Alexa, Google Home and SmartThings again.
  - Connect every MCP client again: they now sign in at ESP User directly.
  - Send pending sharing requests again: the upgrade deletes them.
- **If you build your own phone app, for any deployment including RainMaker Neo Public**
  - Client ID change: the Home app client is now `rainmaker-neo-home-app-client` (public, native). `user-pool-client` is removed.
  - Change password: send the access token in the `Authorization: Bearer` header; a missing one gets 401.
  - Sign out: revoke the app's refresh token (RFC 7009), then use `prompt=login` on the next sign-in.
  - Sign-in paths: `/oauth2/login` no longer exists, and `/oauth2/federation/start` moved to `/user/login/federation/start`.
  - HTTP status code change:
    - revoking another client's refresh token: 200 → 400 `invalid_grant`
    - native sign-out API with a non-Home-app token: 200 → 401
    - `/v1/users/*` and `/v1/user/sessions` from a client we do not ship: 200 → 403 `access_denied`
    - storage failure on revoke or sign-out: 500 → 503

### Added

- **User identity**
  - Custom sign-in page served by your deployment, including password sign-in. Replaces the old Cognito hosted login.
  - **Consent screen**: shows the app's name and logo, says when an assistant controls devices, and shows the exact address it returns to. An app we do not ship asks for consent on every sign-in; `prompt=none` returns `consent_required` for it.
  - **Connected apps (offline_access grants)**: users see and disconnect the assistants and MCP clients that stay connected after a browser sign-out and "Sign out everywhere".
  - Sign-out confirmation on our own page, unless the app proves which session it ends (OpenID Connect RP-Initiated Logout).
  - Tokens carry how the user signed in (`amr`, RFC 8176) and through which provider (`idp`), so clients can tell a password sign-in from any other.
  - OAuth clients are registered as web or native; a native client (RFC 8252) must be public and redirect only to its own scheme or a loopback address.
- **Node identity**
  - **RainMaker Neo Controller**: can control all devices in its own group, using IoT credentials. `GET /v1/groups/{groupId}` returns one group to any caller with access. See the [Controller specification](https://docs.espressif.com/projects/esp-rainmaker-neo/en/latest/specs/controller.html).
- **Node configuration**
  - A param can declare its unit and its allowed values.
- **User node management**
  - **Group sharing**: primary users see a group's or subgroup's pending invites, including other primaries' and QR invites, before anyone accepts them.
  - **Per-group MQTT credentials (`POST /v1/groups/{groupId}/assumed-roles`)**: open to any user with access to the group, not only admins. `POST /v1/assumed-roles` is deprecated.
- **OTA**
  - **Admin dashboard**: OTA images can be marked host MCU firmware or a custom file type, sent to the node with the OTA job.
- **Voice assistants**
  - Alexa, Google Home and SmartThings pick up devices added to or removed from a node without relinking or rediscovery.
  - **Alexa automated setup**: the admin dashboard creates and configures the skill from an LWA client ID and secret ([how to create them](https://docs.espressif.com/projects/esp-rainmaker-neo/en/latest/specs/alexa.html#one-time-prerequisites), [setup](https://docs.espressif.com/projects/esp-rainmaker-neo/en/latest/specs/alexa.html#automated-setup-recommended)).
  - **Alexa and Google Home**: fan speed and swing controls; Google Home no longer sets a speed the fan rejects.
- **Tooling**
  - **Admin dashboard**: "Email me a code" is the default sign-in; an admin seeded without a password sets one through "Forgot password".
  - **`esp-morpheus`**: install with `pip install esp-morpheus`; see the [command reference](https://api.docs.neo.rainmaker.espressif.com/cli/).

### Changed

- **User identity**
  - Signing out in the phone's browser leaves the Home app signed in.
  - A password change applies at the provider the user signed in with; a user who signed in without a password gets 403.
- **Node configuration**
  - Matter nodes use the default data model only, as firmware and apps already do; `data_model: "matter"` configs are now validated like any other.
- **AI assistants**
  - **MCP OAuth proxy removed**: MCP clients sign in at ESP User directly, and each one can be disconnected on its own.
  - Added pagination to MCP `list_devices`, with an optional compact summary row. A home with a few dozen devices used to overflow MCP clients.

### Fixed

- **User identity**
  - Security: any client could revoke another client's refresh token, signing that user out there.
  - **Admin dashboard**: logout did not revoke the refresh token, so a copy left on disk could still get new tokens.
  - A password change or reset left other sessions signed in. A change now ends every session and connected app; a reset ends every session but keeps connected apps.
- **User node management**
  - Security: sharing a group you could not share revealed whether a username had an account; every such caller now gets the same 403.
  - Security: a node ID containing `--` gave a bridge access to an unrelated node, and such a node could not be removed from a group. Registration now refuses node IDs containing `--` or ending in `-` (400; `INVALID_CERT` in bulk).
  - **Subgroups**: subgroup users could not control any node in the subgroup, and per-group MQTT credentials for an empty subgroup allowed every topic in the group.
  - **Bridges**: listed only their first 1000 child nodes, and a bridge re-claimed without bridge support was still treated as a bridge.
- **Node data**
  - Time-series history stopped after the first 1 MB. It now returns pages of at most 1000 points, with `next_key` for the rest.
  - Security: another AWS account's IoT rule could send presence, to-cloud and time-series data for any node.
- **Voice assistants**
  - **Alexa**: toggles never worked, because their state left out the instance Alexa requires.
  - **SmartThings**: showed every temperature in °C, even for a param declared in °F.
- **AI assistants**
  - Claude apps asked for a client ID instead of signing in on their own due to missing key in metadata.

### Security

- Updated dependencies with published security advisories: Go 1.26.11 (GO-2026-6859), vite, source-map-js, follow-redirects and seroval.

## [0.8.1] (2026-10-27)

### Before you upgrade

- **If you build your own phone app**
  - HTTP error code change: a secondary user adding a node to a group now gets 403 Forbidden. It used to get 500 for a new node and 200 for a node already in the group.
- **If you use the command-line tool**
  - Command name change: the tool is now `esp-morpheus` instead of `morpheus`, matching its package name. Update any scripts that call it; existing settings and environment variables still work.

### Added

- **User identity**
  - **Single sign-on**: sign in once to use every app on the deployment. Users see where they are signed in, can sign out a lost phone from another browser, and the global sign-out ends every app.
  - **Resource indicators (RFC 8707)**: an app can ask for a token for one service, so a leaked token cannot be used against the others.
- **Node identity**
  - **Certificate update jobs**: listed separately, so past updates are visible, and created and tracked from the admin dashboard; registration jobs now list only registrations.
- **Node configuration**
  - **Smaller server configuration replies**: a node asks only for the keys it needs. The full reply was too large for small nodes such as the ESP32-C2.
- **Integrations**
  - **Alexa**: renaming a device renames it in Alexa too.
- **Deployment**
  - **App assets**: a CDN on your deployment where an admin can publish the ESP RainMaker Home web app and its over-the-air app updates, if they choose to.
  - **`make outputs`**: rebuilds the deployment's output file without a deploy, for CI jobs that only run tests.
- **Tooling**
  - **Admin dashboard: branding (beta)**: publish a brand made in App Studio to your deployment's client configuration under Settings → Branding.
  - **`esp-morpheus`**: provisioning now runs without prompts, without ESP-IDF and through assisted claiming; camera nodes' live video can be watched from the command line.

### Changed

- **Deployment**
  - Time-series tables no longer keep point-in-time backups.
  - Removing a deployment also deletes its signing keys and node ID table instead of leaving them in the account.
- **CI**
  - Merges are blocked on the full Go lint set (including gosec and errcheck) and Python lint set (including bugbear and undefined names).

### Fixed

- **User identity**
  - ID tokens carry the right sign-in time.
  - Sign-up and password emails keep your configured sender after an upgrade.
  - A new user in no group yet gets 409 from assume-role, not a server error.
- **User node management**
  - A secondary user adding a node to a group could leave it in no group: the node left its old group before the add was refused. The old owner's schedules and history were then never wiped and carried over to the next owner.
  - Secondary and sub-group users changing a subgroup's nodes get 403, not a server error.
  - **Bridges**: adding one to its first group could delete the child nodes it had just added, and a factory reset left its child nodes in the old owner's group.
- **Node identity**
  - A certificate update job removed a node's file, video and bridge permissions while still reporting success.
  - Cameras onboarded by assisted claiming could never stream video.
  - A node that becomes a bridge on re-claim now gets its bridge permissions; asking for bridge support on a deployment without it returns 400, not a server error.
- **Node configuration**
  - Nodes could not fetch server configuration on deployments outside `us-east-1`.
- **User messaging**
  - Nodes that don't use notifications no longer fill the logs with errors.
- **Integrations**
  - One node reporting power in an unexpected format stopped state updates to Alexa, Google Home and SmartThings for every device.
  - **SmartThings**: failed account links no longer duplicate devices, and lights with colour temperature 0 refresh again.
- **Deployment**
  - Fresh installs no longer roll back the Alexa, Google Home and SmartThings stacks on a timing issue, and `make setup` works on a new account.
  - `make destroy` reported success but deleted nothing. It now deletes the stacks after you type the region name to confirm, stops at the first stack group that fails, and cleans up test data again; `CONFIRM=1` skips the confirmation in CI.
- **Tooling**
  - **Admin dashboard**: no login loop on an expired session, and Settings no longer crashes without a voice assistant.
  - **`esp-morpheus`**: provisioning works with security version 2 and with nodes in a subgroup.

### Security

- Updated dependencies with published security advisories: Go 1.26.10, `x/net`, PyJWT, fastmcp, zod, urllib3, axios, follow-redirects, certifi, seroval and source-map-js.

## [0.8.0] (2026-09-22)

First tagged release!

### Added

- **User identity**
  - **ESP User**: a standalone OIDC provider for end users: discovery, JWKS, authorization-code with PKCE, refresh-token rotation, token, userinfo and revoke.
  - **Brokered federation**: upstream identity providers brokered rather than passed through, plus attachable external providers.
  - **Native auth**: `/v1/user/auth/*` for phone apps: signup verification, password recovery and sign-out.
  - **Scoped session credentials**: identity-pool credentials, or `AssumeRole` with a per-session policy limited to the groups a user may reach.
- **Admin identity**
  - **Admin authentication**: on Cognito, separate from the end-user provider.
- **Node identity**
  - **Assisted claiming**: claim-initiate and claim-verify APIs, a KMS-backed certificate issuer, so a node gets its identity without per-device secrets in the factory.
  - **Node registration**: single and bulk; bulk runs as an asynchronous CSV job on ECS Fargate.
  - **Node connection lifecycle**: govern connect, disconnect and recovery.
- **User node management**
  - **Node association**: user–node binding, ownership teardown, and group and subgroup sharing.
  - **Groups and subgroups**: group permissions, node management and access control.
  - **Matter commissioning**: including per-group NOC issuance.
- **Node control**
  - **Local and remote control**: local within network range, remote over MQTT from anywhere.
  - **Schedules**: time-based periodic node actions.
  - **Automations**: node-to-node automations: a parameter change on one node triggers an action on another.
  - **Group and subgroup control**: one command reaches every node in the group or subgroup.
  - Matter control
  - **Bridge nodes**: a node providing cloud connectivity for non-IP children behind a hub (Zigbee, Z-Wave, BLE-mesh or proprietary RF).
- **Node data**
  - **Time series**: storage and query of historical parameters: raw, latest and aggregates.
  - **Indexed parameters**: a fleet-indexed per-node shadow of slow-moving facts; what makes admin node search possible.
  - **Node file storage**: S3-backed, with presigned upload URLs.
  - **Camera streaming**: through Kinesis Video Streams.
- **User messaging**
  - **Push notifications**: iOS and Android through AWS SNS Mobile Push, with per-user device endpoints.
- **OTA**
  - **Firmware rollouts**: to a node, a group or a query-defined fleet, orchestrated by AWS IoT Jobs.
  - **Image management**: versioned images in the files bucket, with metadata read from the binary.
  - **Rollout control**: monitoring, cancel and delete from the dashboard.
- **Integrations**
  - Alexa Smart Home
  - Google Voice Assistant
  - Samsung SmartThings
- **AI assistants**
  - **MCP server**: read and control devices, groups and schedules from an assistant; a client connects with its Client ID Metadata Document (CIMD), so it needs no pre-registration.
- **Deployment**
  - **Node scalability modes**: high-volume MQTT handlers fed direct from an IoT rule, or through SQS for batching; switchable at runtime.
- **Tooling**
  - **Admin dashboard**: UI for all admin operations.
  - **`morpheus`**: a console client that exercises all paths as a user/admin or a simulated node.

### Known issues

- **Deployment**
  - A fresh install can roll back the Alexa, Google Home and SmartThings stacks on a race condition. Fixed in 0.8.1 ([!894](https://gitlab.espressif.cn:6688/app-frameworks/esp-rainmaker-neo/-/merge_requests/894)).

[Unreleased]: https://github.com/espressif/esp-rainmaker-neo/compare/v0.10.0...HEAD
[0.10.0]: https://github.com/espressif/esp-rainmaker-neo/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/espressif/esp-rainmaker-neo/compare/v0.8.1...v0.9.0
[0.8.1]: https://github.com/espressif/esp-rainmaker-neo/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/espressif/esp-rainmaker-neo/releases/tag/v0.8.0
