# ESP RainMaker Neo — Glossary

This file defines product terms and their canonical spellings/capitalizations for use in
specs, READMEs, design docs, and other written artifacts in this repository.

Engineering conventions (identifier casing, refactoring rules, multi-region rules,
stack-family prefixes) live in the project's rules in `.claude/rules/` — not here.

The Term column lists the canonical form first, with accepted variants and identifier forms in brackets.

| Term | Definition |
| --- | --- |
| Access Type (`access_type`: `primary`, `secondary`, `subentity`; group listings report `subentity` as `subgroup`) | A User's level of access to a Group: primary (full, including node management and sharing), secondary (no node management, group delete or sharing) or sub-entity (only specific Subgroups). |
| Action (`Actions`) | What an Automation does when its Conditions are met: sets a Parameter on a Node in its Group. |
| Add-on (`addon_modules`, add-on module) | A separately distributed, optional enterprise module, kept outside this repository, that registers into rmng's Hooks at deploy time. rmng builds, deploys and passes its tests without any. |
| Admin (`admin`) | Operator account in the admin Cognito user pool, provisioned rather than self-registered, that manages Nodes through the admin APIs and dashboard. |
| Admin Group (`admin groups`, `admin_group_names`; Admin Node Group, dashboard: Node Group) | An AWS IoT thing group an Admin puts Nodes in at Registration or by an Update Job, used to scope operator tooling. |
| Admin Parent Group (`admin_parent_group_name`; Parent Admin Node Group) | An Admin Group under which other Admin Groups are created; the top of an Admin Group hierarchy. |
| Alexa (`alexa`, Alexa Smart Home) | Amazon Alexa Smart Home skill integration: users link their account through ESP User and control Devices by voice; state changes reach Alexa as ChangeReports. |
| App Endpoint | An Endpoint on an APNS or GCM Integration: one phone's app install, which gets push notifications. |
| Assisted Claim (`claim`, claiming) | Optional onboarding in which the Cloud assigns a Node ID and signs the Node's CSR with a CA whose private key is in AWS KMS, so no certificate is made at manufacture. A claim gives no permission over the Node. |
| Assumed Role (`assumed-roles`) | Temporary AWS credentials a User gets for one Group, Subgroup or Node, limited to that scope. Not a Node Role. |
| Attribute (`Attributes`) | Metadata property on Nodes, Devices, or Services. |
| Automation (`Automations`, `automation`) | A user-defined rule that sets Parameters on Nodes in its Group when its Conditions are met. Comprises Triggers, Conditions, and Actions. Group-scoped and run by the Cloud. Stored in the `rmng-automations` table. |
| Bridge (`bridge` role) | A Node that also connects Child Nodes, which cannot reach AWS IoT themselves (e.g. Zigbee, BLE-mesh), to the Cloud over its own MQTT session. |
| CA (Certification Authority) | Signs certificates. First mention: `CA (Certification Authority)`. |
| Child Node (child, child device; `<parent>--<suffix>`) | A Node behind a Bridge, with its own Thing, shadows and Group membership but no certificate. It never connects; its Cloud Transport is `bridge`. |
| Client (`Clients`) | Application or interface through which a User interacts with IoT devices (mobile app, CLI, dashboard, voice assistant). |
| Cloud | The ESP RainMaker Neo cloud platform powered by AWS. Used when referring to the product cloud specifically. |
| Cloud Transport (`cloud_transport`) | How the cloud reaches a Node: its own MQTT session (`mqtt`), a parent's (`bridge`), `matter_bridge` for a pure Matter Node, or a Plugin Transport, such as `sidewalk`. One per Node, stored on the Node record and the group row. See `docs/en/specs/node_params_messaging.md` (Transports). |
| Condition (`Conditions`) | The part of an Automation that names the Triggers that must fire for its Actions to run. |
| Configuration (`config`, `Config Version`) | The JSON document a Node publishes in a `setNodeConfig` event on `rainmaker/nodes/<node_id>/to_cloud`, describing its Devices, Parameters, Services, and Attributes. Also used for admin-set integration configs (e.g., GVA Configuration, Alexa Configuration). Prose uses `Configuration`; identifiers use `config`, except the `gva_cfg` and `st_cfg` Lambdas. |
| Connected App (`connected-apps`) | An OAuth Client that holds a live `offline_access` grant for a User, such as the Alexa client after account linking. |
| Control (`Controls`) | A user-issued command directed at a Node or Device to change a Parameter (e.g., turn on, set brightness). Distinguished from Node-emitted Updates. |
| Controller (`controller` role; RainMaker Neo Controller) | A Node that reads and controls the other Nodes in its one Group, like the phone app but with only its certificate and no user credentials. |
| CSR (Certificate Signing Request) | Submitted to CA for signing. First mention: `CSR (Certificate Signing Request)`. |
| Custom Data (`custom_data`) | Key-value data an app stores on a Group, a Subgroup or its own User, each key with a value (`v`) and the roles that may read (`r`) and read and write (`rw`) it. Keys starting with `_` belong to the product. See `docs/en/specs/custom-data.md`. |
| Desired State (`state.desired`) | The values the Cloud asks a Node to take, via its Shadow. Counterpart to Reported State. Maps to AWS IoT Shadow `state.desired`. |
| Device (`Devices`, `device_id`) | Logical user-controllable entity (switch, lightbulb, thermostat). One Node has one or more Devices. |
| Endpoint (`endpoint_id`) | One User's delivery target on an Integration, such as one phone's app install or one linked Alexa account. |
| ESP User (`espuser`) | The deployment's OAuth 2.1 and OpenID Connect authorization server, which issues every end-user token. Apps, MCP clients and voice assistants sign users in there. |
| File (`files`) | Something an Admin uploads through a pre-signed URL, such as node certificates or a push text configuration. |
| File Template (`file-templates`) | The format of one File type, which an Admin fetches before uploading; today only the push text configuration. |
| Fleet Indexing | AWS IoT Fleet Indexing, configured at deploy time over the Node registry and the `iparams` shadow, so the admin dashboard can search Nodes by tags and Indexed Params. |
| Group (`Groups`, `group_id`, `Group ID`) | A collection of Nodes and Subgroups, like a home, that Users reach with an Access Type. A User can have many. |
| Group Capabilities (`capabilities`) | On a Group, the features it has, e.g. `["matter"]` for a Matter fabric; each has a `cap_<name>` column. Not a Node field. See `docs/en/specs/group.md`. |
| Group Capability | One entry of a Group's Group Capabilities, such as `matter`. |
| Group Control | One message that every Node in a Group or Subgroup receives at the same time, addressed by Device type rather than by Device. See `docs/en/specs/group-control-feature.md`. |
| GVA (`gva`, Google Voice Assistant, Google Home) | Google Voice Assistant Smart Home integration. Lambda surfaces: `gva_action` (Smart Home fulfillment), `gva_cfg` (admin configuration). Uppercase in prose. |
| Hook | A seam rmng offers for code it does not hold: an Add-on's deploy entry point (`register`, `register_espuser`), or a Plugin Transport's lifecycle Lambda `rmng-<name>-<hook>-hook` (e.g. `node-associated`), skipped when not deployed. |
| Identity Provider (Provider, `provider_name`; IdP) | A way a User signs in at ESP User: an OIDC provider ESP User redirects to (Google, Apple, GitHub), email OTP, or the built-in Cognito pool (`cognito`). Each is a row an Admin manages in `espuser-identity-providers`, so adding one needs no deploy; each OAuth client lists the providers it allows. |
| Indexed Params (`iparams`) | A Node's fixed-name `iparams` shadow, holding chosen Parameter values and its Node Tags. An IoT rule mirrors it into DynamoDB so it can be queried without a shadow read. |
| Integration (`integration_id`) | One configured instance of an Integration Type, created by an Admin, e.g. an APNS app, a GCM project, the Alexa skill or the SmartThings connector. |
| Integration Type (`integration_type`) | A delivery channel family: `apns`, `apns_sandbox`, `gcm`, `alexa`, `gva`, `webhook`. |
| IoT Event Mode (`iot-event-mode`) | The Admin setting for how high-volume IoT events reach their Lambdas: `direct` from the IoT rule, or `sqs` through a queue in batches. See `docs/en/specs/iot_event_mode.md`. |
| Local Control | A Service that lets a Client on the same network talk to a Node directly over HTTP, without going through the Cloud. |
| Location Service (`esp.service.location`) | A Service whose latitude, longitude and altitude the Cloud writes from positions AWS resolves for a Sidewalk Node, gated by its consent param. See `docs/en/specs/sidewalk.md`. |
| Matter Fabric (`matter` capability, `cap_matter`) | A Group created or converted with the `matter` Group Capability. The Cloud holds the fabric's root CA, IPK and CAT ids and issues NOCs from it. |
| MCP (`mcp`, Model Context Protocol) | Protocol for AI-agent access to ESP RainMaker Neo. Lambda surface: `mcp-server`; MCP clients sign in at ESP User directly. Uppercase in prose. |
| MQTT (`mqtt`) | Transport protocol for Node–Cloud communication. Uppercase in prose; `mqtt` is the built-in Cloud Transport value. |
| MQTT Topic | Path used to publish/subscribe (e.g., `rainmaker/nodes/<node_id>/to_cloud`). Topics formatted as inline code. |
| Node (`Nodes`, `node`, `node_id`; AWS-side: `Thing`, `thing_name`, `ThingName`) | A device the Cloud addresses by a unique Node ID, usually an ESP32-series chip with its own X.509 Certificate; a Child Node or a Node on a Plugin Transport has none of its own. Capitalized when referring to the concept. In AWS IoT primitives this is called a Thing — use `Node` in product/spec/docs/resource names; `Thing` only when invoking AWS IoT APIs directly. Go code may retain `thing_name` for AWS-side identifiers; do not surface `thing` in public APIs, docs, or resource names. |
| Node Association (`node-assoc`; User-Node Association) | Adding a Node to a Group through an Association Request, which establishes a User's ownership of it. |
| Node Connection (`node_conn`) | How the Cloud tracks a Node's `online` state from AWS IoT presence events (connect / disconnect) and writes it to the Node's shadow. |
| Node ID (`Node ID` in prose, `node_id` in identifiers, `nodeId` only as a path parameter; never `node-id`) | Unique identifier per Node, the CN of its X.509 Certificate, set at Registration or Assisted Claiming. |
| Node Role (`roles`; formerly `node_type`) | What a Node does for other Nodes besides being a device, e.g. `["bridge","controller"]`. Stored on the Node record; registration or claim attaches each role's IoT policy `rmng-<role>-policy`. Not an IAM role. |
| Node Services (`services`) | The per-Node AWS services a Node's certificate may use: `s3`, `kvs`. Not the Service entity of a Node's Configuration. |
| Node Tag (`Node Tags`) | Key-value tag on a Node, kept in its `iparams` shadow. Admin-, device- or user-scoped, by who sets it. |
| NOC (Node Operational Certificate) | The Matter identity certificate, signed by a Matter Fabric's root CA, that a phone presents to a device or a Matter device receives at Node Association. First mention: `NOC (Node Operational Certificate)`. |
| OAuth Client (`client_id`) | An application an Admin registers at ESP User so it can sign Users in and get tokens; it lists the Identity Providers it allows. |
| OTA (`ota`, Over-The-Air; never `Ota`) | Over-The-Air firmware update. First mention: `OTA (Over-The-Air)`. Uppercase always. |
| OTA Image (firmware image) | A firmware `.bin` an Admin uploads under the `ota/` prefix of the deployment's files bucket, which an OTA Job ships to Nodes. |
| OTA Job (`OTA Jobs`) | An AWS IoT Job that ships a firmware image to a Node, a group of Nodes or a query-defined fleet. The admin dashboard creates it directly; there is no OTA backend. |
| Parameter (`Parameters`, `params`) | Control/monitoring capability of a Device (power state, brightness, temperature). Prose uses `Parameters`; identifiers and MQTT topic segments use `params`. |
| Plugin Transport | Any Cloud Transport other than the built-ins `mqtt` and `matter_bridge`, e.g. `bridge` or `sidewalk`: a Go package implementing core's `Transport` interface, plus the Lambdas and IoT rules its stack deploys. |
| Primary Parameter (`primary`) | A Device's main Parameter, named in the Device's `primary` field of the Configuration (e.g. `Power`). |
| Property (`properties`: `read`, `write`, `persist`, `time_series`, `indexed`) | A flag a Parameter carries in the Node's Configuration: `read` and `write` say whether a User can read or change it, `persist` makes the firmware keep it across a reboot, `time_series` stores its history, and `indexed` copies its value into Indexed Params. |
| Registration (`registration`) | Recording a Node in the Cloud: its Thing, X.509 Certificate, `rmng-nodes` row and Admin Groups. Capitalized as a named process. |
| Registration Job (`Registration Jobs`) | Bulk Node-registration task. |
| Reported State (`state.reported`) | The values a Node has confirmed via its Shadow. Counterpart to Desired State. Maps to AWS IoT Shadow `state.reported`. |
| Role Alias | AWS IoT role alias a Node presents with its X.509 Certificate to get temporary AWS credentials for a Node Service, e.g. `rmng-node-file-role-v1` for `s3`. |
| Schedule (`Schedules`) | A time-based rule stored against one Node and run by the Node's firmware on its own clock; the Cloud stores the set and pushes it to the Node. Distinct from Automation: Schedules are Node-resident; Automations are run by the Cloud. |
| Service (`Services`) | Entity similar to a Device in structure but for ops not necessarily user-visible (e.g., Time, Local Control). |
| Session (`sessions`, `sessionId`) | One browser a User is signed in on at ESP User, with the applications signed in on it. |
| Shadow (`shadow`, AWS IoT Device Shadow) | The JSON document the Cloud maintains per Node holding `reported` (Node-asserted) and `desired` (Cloud-requested) state. A Node's Parameters live in a group-scoped named shadow, `params-<groupID>[-<subgroupID>...]`. Capitalize when used as a named concept; lowercase in code paths (`shadow_db`, MQTT topic `$aws/things/+/shadow/...`). |
| Sharing Request (`sharing-requests`) | A pending invitation for a User to join a Group or Subgroup with an Access Type, which the invitee approves or declines; a QR-code request names no recipient. |
| Sidewalk (`sidewalk`, Amazon Sidewalk) | Optional Plugin Transport for devices with no network of their own, which reach the Cloud through Amazon's Sidewalk network; the Cloud writes their shadow for them. |
| SmartThings (`smartthings`; never `Smartthings`, `Smart Things`) | Samsung SmartThings Schema (cloud-to-cloud) Smart Home integration. Lambda surfaces: `st_action` (Schema App handler), `st_cfg` (admin configuration). Always spelled `SmartThings` in prose. |
| Stack Group (`--stack-group`) | A set of stacks deployed together, listed under `groups` in `cdk/Stackfile.yaml`. `espuser` and `rmng` are mandatory; others, such as `claim`, `bridge` and `sidewalk`, are optional. |
| Subgroup (`Subgroups`; never `sub-group`, `sub group`) | One word, capitalized concept. Nested group inside a Group. |
| Timeseries (`timeseries`; Time-Series Data; `ts` in table, rule and topic names) | Timestamped numeric Parameter readings a Node publishes over MQTT, stored raw and rolled up into hourly, daily, weekly and monthly aggregates. The Cloud records them on each message from the Node when its Cloud Transport has no ts topic (Sidewalk). |
| TLS (`tls`, Transport Layer Security) | Uppercase always. |
| Transports (`transports`; formerly `capabilities`) | Every way a Node can be reached: its Cloud Transport first, then `matter` for a Node on the group's Matter fabric, e.g. `["mqtt","matter"]`. See `docs/en/specs/node_reg.md` §3.9. |
| Trigger (`Triggers`) | A per-Node named condition evaluated by the Node's firmware, or by the Cloud on each message from the Node when its Cloud Transport cannot deliver the set to it (Sidewalk). When it fires the Node reports its composite ID `<nodeID>~<automationID>~<triggerIndex>`, which an Automation's Conditions reference. |
| Update (`Updates`) | A Node-emitted message reporting its own Parameter values to the Cloud. Counterpart to a Control. Maps to the Shadow `reported` state in AWS IoT terms. |
| Update Job (`Update Jobs`) | Bulk job that changes tags and Admin Groups on registered Nodes or replaces mistakenly registered certificates. |
| User (`Users`, `user_id`; `End user` only when contrasting with Admin) | End-user account. |
| Voice Assistant Endpoint | An Endpoint on an Alexa, GVA or SmartThings Integration: one User's linked account, which gets Device state and device-list changes. |
| Webhook (`webhook`) | A notification channel that POSTs a per-user notification body to a third party, such as Alexa or Google HomeGraph. |
| Wi-Fi Provisioning (`Wi-Fi`, hyphenated) | Setup stage during which Nodes receive Wi-Fi credentials. |
| X.509 Certificate | Mutual-auth credential between Node and Cloud. |
