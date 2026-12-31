# Node Parameters & Messaging

## What this covers

The *plumbing* by which a RainMaker node's parameters and configuration move
between an application, the cloud, and the device firmware. There are two
distinct data planes:

- **Device shadow** — the AWS IoT named shadow that holds a node's parameters.
  Firmware writes its live state into the shadow's `reported` section; an app
  reads that section to learn current state.
- **`to_cloud` request/response channel** — an MQTT topic on which firmware
  asks the cloud questions ("what group am I in?", "what schedule version do
  you hold?", "is Alexa enabled?") and receives answers on a paired
  `from_cloud` topic, brokered by the to-cloud request handler.

A third, derived plane — **indexed params (`iparams`)** — mirrors a slice of the
reported shadow into DynamoDB so operators can query params without a
per-node shadow read.

A node that holds no MQTT session of its own is reached through its **cloud
transport**: the [Transports](#transports) section is the contract between core
and the plugins that reach such nodes, with its layering and lifecycle hooks.

This is a design/lifecycle companion to the user-facing
`docs/05-device-app-messaging.md`. It describes the wire shapes, topics, and
handlers, not the payload semantics of any particular feature carried over
them.

### Out of scope (covered elsewhere)

| Concern | Where |
|---|---|
| Connect/disconnect/`online` tracking | `node_connection.md` |
| Group add/remove shadow *migration* (moving params between group-named shadows) | `group.md`, `node_assoc.md` |
| The node-config schema itself (`setNodeConfig` payload content) | config service |
| Schedule / trigger payload content and versioning rules | `schedules.md`, `automations.md` |
| Alexa / Google Voice enablement logic | `alexa.md`, voice-assistant specs |

This spec covers only how those payloads are *transported* and where the
handlers sit. Where a `to_cloud` event delegates to one of those features, the
event is listed here but its body is not described.

## Key design decisions

1. **Node details are fetched once per `to_cloud` batch that has voice, schedule or trigger events, so those events share one DB read.**
2. **`getServerConfig` replies `{}` when it knows none of the keys, so an unknown key still gets a reply and the node stops retrying.**
3. **`getTimeSync` answers on `from_cloud` with the server time, so the node need not wait for SNTP, with accuracy bounded by message latency.**

## Actors

| Actor | Role |
|---|---|
| **Node (FW)** | Writes live parameter state into its `reported` shadow. Publishes `to_cloud` requests. Subscribes to `from_cloud` and to its `user/.../params` topic to receive param intents and request responses. |
| **App / client** | Sets a parameter by publishing a param-set intent to the device's user-params topic. Reads current state from the `reported` shadow. |
| **AWS IoT Shadow service** | Stores named-shadow documents; merges partial updates; computes `desired`/`reported` deltas; emits `.../update/documents` events. |
| **To-cloud request handler Lambda** | Consumes `to_cloud` requests, dispatches each named event to its handler, assembles one response, and publishes it to `from_cloud`. |
| **`node_to_cloud_rule` IoT rule** | Routes `rainmaker/nodes/+/to_cloud` to the handler Lambda (or to a queue in scalable mode, see [iot_event_mode.md](iot_event_mode.md)). |
| **`iparams_index_rule` IoT rule** | Mirrors the `iparams` reported shadow into the `NODE_IPARAMS` DynamoDB table — no Lambda in the path. |

## Data plane A — device shadow (parameters)

### Shadow model

A node's shadow document follows the standard AWS IoT structure: a `state` with
a `reported` section (device → cloud state) and a `desired` section (app →
device intent, see note below), plus server-set `metadata` and `version`. Each
section can carry:

- `params` — the per-device parameter map
- typed tags — admin / device / user scopes
- `online` and disconnect info — connection state (see `node_connection.md`)

A node's parameters live in a **group-scoped named shadow**, not the classic
shadow. The name is derived from group membership:

```
params-<groupID>[-<subgroupID>...]   // subgroups sorted alphabetically
```

Resolving the name fetches the node's group if not already known and errors if
the node belongs to no group — an unassociated node has no param shadow. (The
mechanics of *moving* params between shadows on a group change are in
`group.md` / `node_assoc.md`.)

### Reading current state (device → cloud)

Firmware publishes its live parameter values into the `reported` section of the
group shadow. An app reads them back by calling `GetThingShadow` on the
group-named shadow and returning the `reported` block. A missing shadow
(`ResourceNotFoundException`) is treated as empty, not an error.

A narrow accessor reads the reported shadow and returns a single device's params
as a map, or an empty map if the device or params are absent.

Reads are RBAC-gated: reading a node's shadow requires read-shadow permission on
the node.

### Setting a parameter (app → device)

The desired-state intent is **not** written to the shadow's `desired` section.
A helper to do so exists "for completeness" but is never used in practice.
Instead, the param-set intent is sent as a **direct MQTT publish** to the
node's user-params topic:

```
rainmaker/nodes/<thing>/user/<shadowName>/params
        where <shadowName> = params-<groupID>[-<subgroupID>...]
```

The device is subscribed to this topic and applies the new param values, then
publishes the resulting state back into its `reported` shadow — which closes the
loop for any reader.

```
App           publish  params → rainmaker/nodes/<thing>/user/params-<grp>/params
Device        applies params, updates its firmware state
Device        write   reported shadow (Params) via $aws/things/<thing>/shadow/name/params-<grp>/update
App/reader    GetThingShadow(name=params-<grp>) → reads reported.Params
```

This param-set publish is the shared primitive behind the app-facing and
integration surfaces — voice assistants, automations, and the MCP tool layer all
route through it. Publishing requires publish-to-device permission; writing the
reported shadow requires write-shadow permission.

**Offline device behaviour.** Because the intent is a plain MQTT publish and
*not* a shadow `desired` write, it is fire-and-forget: there is no
store-and-forward. The publish path does **not** check the node's connection
state, so setting a parameter on an offline device does not fail and does not
report the device as *unreachable* — the call succeeds as long as the broker
accepts the publish. If the device is offline at that moment it simply never
receives the message, and — unlike a `desired`-shadow delta, which a device
reconciles on reconnect — there is nothing queued for it to pick up later, so the
change is lost rather than applied when it comes back. The `reported` shadow
therefore never updates, and a reader keeps seeing the previous value. Knowing a
device is offline is a **separate** concern: callers read the node's `online` /
connectivity state (see `node_connection.md`) to judge whether the message is
likely to arrive. Only *stateful* callers that publish and then wait for the
`reported`-shadow echo with a timeout surface an explicit unreachable/timeout
result — for example the Alexa / Google Voice control flow (see `alexa.md`). The
bare param-set primitive does not.

Shadow writes populate either the `reported` or `desired` section and call
`UpdateThingShadow`; the Shadow service merges the update into the stored
document. Partial updates merge (not replace), and a JSON `null` for a key
deletes it — clearing user tags relies on this by sending an explicit
`{"data":{"user":{"t":null}}}` that omit-empty marshaling would otherwise drop.

A field-level delta between an old and new shadow state can be computed where
only the changed subset should be acted on.

## Data plane B — the `to_cloud` request/response channel

### Topics and routing

Firmware publishes a request to:

```
rainmaker/nodes/<thing>/to_cloud
```

The `node_to_cloud_rule` IoT rule matches `rainmaker/nodes/+/to_cloud`, projects
the thing name from the third topic segment and the full message body, and
targets the to-cloud request handler Lambda. Responses are published back to:

```
rainmaker/nodes/<thing>/from_cloud
```

at QoS 1. The handler holds `iot:Publish` only on
`rainmaker/nodes/*/from_cloud`.

### Request shape and dispatch

The request body carries an `event` array — a list of named requests batched
into one message. The handler iterates the array, dispatches each name, and
accumulates results into a single response, which is published once at the end
(only when at least one event produced output).

```
Device → to_cloud   { "event": ["getGroupInfo","getSchedVer"], ... }
Lambda              dispatch each name → append to response
Lambda → from_cloud { "event": ["getGroupInfo","getSchedVer"],
                      "getGroupInfo": {...}, "getSchedVer": {...} }
```

If any of `getAlexaEn`, `getGVAEn`, `getSchedVer`, `getSchedDetails`,
`getTriggerDetails`, `getTriggerVer` appear, the handler reads the node's
details **once** up front and reuses it across those events, avoiding a
per-event DB read.

Per-event errors are logged and the loop continues — one failing event does not
abort the batch. Non-string entries are skipped.

### Supported `to_cloud` event names

| Event | What it returns / does | Feature spec |
|---|---|---|
| `getGroupInfo` | Node's parent group (`pgrp`) and subgroups (`subgrps`) | `group.md` |
| `hello` | Echoes the supplied `hello` object back (liveness / handshake) | — |
| `setNodeConfig` | Persists node config via the config service; replies `{status: success\|error}` | config service |
| `getAlexaEn` | Whether Alexa is enabled for the node | `alexa.md` |
| `getGVAEn` | Whether Google Voice is enabled | voice-assistant spec |
| `getSchedVer` | Current schedule version held by the cloud | `schedules.md` |
| `getSchedDetails` | Full schedule payload + version | `schedules.md` |
| `getTriggerVer` | Current trigger version | `automations.md` |
| `getTriggerDetails` | Full trigger payload + version | `automations.md` |
| `getTimeSync` | Current server time as `{time: <epoch ms>}` — fast coarse clock sync so the node need not wait for SNTP; accuracy bounded by message latency | — |
| `getServerConfig` | The deployment output values that the request tree names — see [`getServerConfig` request tree](#getserverconfig-request-tree) | — |

An unrecognized event name is not fatal: it is logged as a warning — most often
a firmware typo or an event not yet implemented — and the rest of the batch
proceeds.

This spec enumerates the events and where they route; the *content* of the
config/schedule/trigger/voice payloads belongs to those feature specs.

### `getServerConfig` request tree

The node sends `getServerConfig` as an object tree next to the `event` array.
A member with the value `null` requests that key. A member with an object value
is a nested level, with the same rules. Names are case-sensitive.

```
Device → to_cloud   { "event": ["getServerConfig"],
                      "getServerConfig": { "rmng-base": { "StackRegion": null, "NoSuchKey": null },
                                           "no-such-level": { "Foo": null } } }
Lambda → from_cloud { "event": ["getServerConfig"],
                      "getServerConfig": { "rmng-base": { "StackRegion": "us-east-1" } } }
```

The handler reads `<region>/rmng-client-outputs.json` from the public-assets
bucket — the sanitized deployment outputs that `upload_rmng_outputs.py` writes.
It copies the request tree and replaces each `null` with the string value of
that key. It omits unknown keys, keys with a non-string value, and levels with
no known key. If no requested key is known, the reply is `{}`, so the node
still gets an answer and stops the retries.

- If the `getServerConfig` object is missing or is not an object, the handler logs an error and gives no answer for that event, as for `setNodeConfig`.
- If the outputs object is missing or is not valid JSON, the handler logs an error and gives no answer for that event.

Keep the reply under 3 KB: ESP32-C2 nodes use a 3 KB MQTT inbound buffer and
drop a larger message.

### The `hello` / config-refresh pattern

A common firmware flow on (re)connect is to batch a `hello` with the version
queries (`getSchedVer`, `getTriggerVer`, `getGroupInfo`, `getAlexaEn`, …) in one
`to_cloud` message. The device compares the returned versions against what it
holds locally and, when they differ, issues a follow-up `getSchedDetails` /
`getTriggerDetails` to pull the full payload. The messaging layer imposes no
ordering beyond "one response per request batch"; the reconciliation logic lives
in firmware and the respective feature handlers.

## Event modes — direct vs. scalable

The to-cloud request handler's business logic is identical across two event
modes, switched at runtime ([iot_event_mode.md](iot_event_mode.md)); firmware and the wire protocol are
unchanged between them.

- **Direct** (default): the `node_to_cloud_rule` IoT rule invokes the handler
  Lambda directly — one invoke per message. IoT Core is granted
  `lambda:InvokeFunction`, scoped to that rule's ARN.
- **Scalable**: an alternate mode that consumes events via a queue.
  The rule writes to a Standard SQS queue (with a DLQ); the Lambda consumes
  batches through an event-source mapping. Each record is validated (non-empty
  thing name and data) and processed independently, returning per-record
  batch-item failures so only failed records are retried. Records arrive
  **without ordering guarantees**; the queue absorbs bursts that would otherwise
  fan out as concurrent direct invocations.

## Data plane C — indexed params (`iparams`)

Alongside the group-scoped param shadow, each node has a fixed-name indexed
shadow named `iparams`. Its `reported` section is read and written like any
shadow section; it also carries the node's typed tags (admin / device / user)
and is where user-tag clears operate.

The `iparams_index_rule` IoT rule mirrors this shadow into DynamoDB **with no Lambda
in the path** — a direct IoT→DynamoDB action. The rule matches the shadow's
`.../update/documents` event topic, takes the node id from the third topic
segment, and projects the reported block from the shadow document.

Every time the `iparams` shadow is updated, the Shadow service emits an
`.../update/documents` event; the rule extracts the reported block and
`PutItem`s it into the `NODE_IPARAMS` table (partition key `node_id`). Reads of
`iparams` still go to the shadow; no code reads the table. The rule role holds
only `dynamodb:PutItem` on that table; failures route to a CloudWatch Logs error
action.

```
Device → $aws/things/<thing>/shadow/name/iparams/update   (write reported)
Shadow → $aws/things/<thing>/shadow/name/iparams/update/documents  (event)
Rule   → PutItem NODE_IPARAMS { node_id: <thing>, iparams: {reported...} }
```

## Transports

A node's **cloud transport** (`cloud_transport`) is how the cloud reaches it. It
is one value per node, separate from the node's roles (`roles`, such as
`bridge`) and from whether the node is on the group's Matter fabric (`matter` in
the group row's `transports`). The node identity fields are defined in [Node
registration](node_reg.md#39-node-identity); this section is the contract
between core and the transports.

| Cloud transport | Kind | Nodes | To-node message | From-node message |
|---|---|---|---|---|
| `mqtt` | built-in | Wi-Fi RainMaker nodes, bridge parents, controllers | the node's own MQTT session: `rainmaker/nodes/<id>/user/<shadow>/params` | the node writes its own shadow and topics |
| `matter_bridge` | built-in | pure Matter nodes | none yet (TODO: `rainmaker_matter_bridge/groups/<group_id>/nodes/<id>/user/<shadow>/params`, sent on by a device in the group with the `matter_bridge` role) | none |
| `bridge` | plugin | a bridge's child nodes | the child's own topic, moved to the parent's session by the bridge's rewrite rules | through the parent |
| `sidewalk` | plugin | Sidewalk radios | `rainmaker_sidewalk/nodes/<id>/user/<shadow>/params`, selected by the plugin's rule | the plugin's from-node Lambda writes the shadow |
| `custom` | plugin (an example enterprise add-on) | the add-on's devices | `rainmaker_custom/nodes/<id>/user/<shadow>/params`, selected by the plugin's rule | the plugin's from-node Lambda republishes the device's own topics |

Core knows only the **built-ins**, `mqtt` and `matter_bridge`, by name. Every other
transport is a **plugin transport**: the Lambdas, IoT rules and index its own stack
deploys, all named after the transport. An enterprise add-on plugin is specified in
its own repository.

The cloud sends a pure Matter node nothing yet. TODO: publish its writes on `rainmaker_matter_bridge/groups/<group_id>/nodes/<id>/user/<shadow>/params` and add the `matter_bridge` and `matter_controller` device roles and their IoT policy.

### Key design decisions

| Decision | Why |
|---|---|
| Core sends through the node's transport and never branches on a plugin's name | sending is what varies by transport; core stays the same for every plugin |
| Core names only `mqtt` and `matter_bridge` | a condition on the closed set needs no lookup and holds whatever plugins are deployed |
| Each plugin decodes its device's messages in its own from-node Lambda | what varies is decoding; what follows (find the node, write its shadow, record presence) is the same for every transport and done the same way by each |
| A plugin's to-node message is a publish on `rainmaker_<transport>/...`, not on `rainmaker/nodes/...` | an IoT rule is billed for every message matching its `FROM`, so a first topic level of its own keeps a plugin's rule to the plugin's traffic, and a user's publish and core's take the same rule |
| Group control reaches a plugin member through a direct invoke of its to-node Lambda | a plugin node cannot hear the group topic; invoking saves a publish and a rule evaluation per member |
| Lifecycle hooks are Lambdas named `rmng-<name>-<hook>-hook` | core tells a plugin about its node without linking its code; an undeployed hook is skipped |
| The cloud transport is stored on the node record and on the group row | the row routes on the hot path, where it is already read for the shadow name; the record types the node before any row exists and after it is gone |

### Consumers

| Consumer | Cloud transport | Matter fabric | User writes config / params | Takes `from_cloud` | Group control | To-node max age | Alias | Hooks it takes |
|---|---|---|---|---|---|---|---|---|
| Wi-Fi node | `mqtt` | once commissioned | no / no | yes | hears the group topic | 0 | — | — |
| Pure Matter node | `matter_bridge` | yes | yes / no | no | none yet (TODO: a `matter_bridge` device hears the group topic) | 0 | — | — |
| Bridge child | `bridge` | no | no / no | yes, through the parent | the parent hears it | 0 | — | `node-disconnected` |
| Bridge parent | `mqtt`, role `bridge` | no | no / no | yes | hears it | 0 | — | reached by role: `node-left-group`, `node-roles-changed`, `node-disconnected` |
| Sidewalk (optional stack group) | `sidewalk` | no | yes / yes | no | through group control rules | 120 s | `alias_sidewalk` | `node-config-uploaded` |
| Enterprise add-on (example `custom`) | `custom` | yes | no / no | yes | through group control rules | 0 | `alias_custom` | `node-associated`, `node-left-group` |

### DB rows and APIs

| Table | Key | Holds |
|---|---|---|
| `rmng-nodes` | `node_id` | the node record: `cloud_transport`, `roles`, `services`, `config`, a plugin's `alias_<name>` |
| `rmng-group-node-assoc` | `group_id`, `node_id`; index `rmng-group-node-assoc-by-node-id` on `node_id` | the group row: `cloud_transport`, `transports`, `transport_details`, `roles`, a plugin's `alias_<name>` |
| `rmng-group-node-assoc-by-alias-<name>` | `alias_<name>`, sparse, projection `ALL` | one index per plugin that receives from-node messages, created by the plugin's stack |
| `rmng-bridge-children` | `parent_node_id`, `child_node_id` | a bridge's children, for cascades ([Bridge §3.6](bridge.md#36-bridge_children-table)) |

**Per transport.** Only the attributes this section is about; `config` is the node config, written by the device's `setNodeConfig` or by `PUT .../config`.

| Cloud transport | `rmng-nodes` record | `rmng-group-node-assoc` row | Written by |
|---|---|---|---|
| `mqtt` | `{"node_id":"N1","cloud_transport":"mqtt","config":{...}}` | `{"group_id":"G1","node_id":"N1","cloud_transport":"mqtt","transports":["mqtt"],"roles":[]}`; `["mqtt","matter"]` once on the group's fabric | record: `POST /v1/admin/nodes`, the registration jobs, `POST /v1/claim/verify`; row: `POST .../node-assoc-requests/{requestId}/verify` |
| `matter_bridge` | `{"node_id":"N2","cloud_transport":"matter_bridge","config":{...}}` | `{"group_id":"G1","node_id":"N2","cloud_transport":"matter_bridge","transports":["matter_bridge","matter"],"roles":[]}` | both: `POST .../node-assoc-requests/{requestId}/confirm` with no `cloud_transport`; `config`: `PUT .../config` |
| `bridge` | none | `{"group_id":"G1","node_id":"B1--L1","cloud_transport":"bridge","transports":["bridge"],"roles":[]}` | row: `rmng-bridge-add-remove-child` on `rainmaker/bridges/B1/to_cloud`; no REST API |
| `sidewalk` | `{"node_id":"N3","cloud_transport":"sidewalk","alias_sidewalk":"<wireless device id>","config":{...}}` | `{"group_id":"G1","node_id":"N3","cloud_transport":"sidewalk","transports":["sidewalk"],"roles":[],"alias_sidewalk":"<wireless device id>"}` | record: `POST /v1/sidewalk/claim`; row: `POST .../verify`, alias copied from the record; `config`: `PUT .../config` |
| `custom` | `{"node_id":"N4","cloud_transport":"custom","alias_custom":"<endpoint id>"}` | `{"group_id":"G1","node_id":"N4","cloud_transport":"custom","transports":["custom","matter"],"roles":[],"transport_details":{"custom":{"endpoint_id":"de15..."}},"alias_custom":"<endpoint id>"}` | both: `POST .../confirm` with `cloud_transport` `custom`; alias: the plugin's `node-associated` hook |

**Per role.** A role is stored on the record and copied to the row; the cloud transport stays `mqtt`.

| Role | `rmng-nodes` record | `rmng-group-node-assoc` row | Other table | IoT policy | Written by |
|---|---|---|---|---|---|
| `bridge` | `"roles":["bridge"]` | `"roles":["bridge"]` | `rmng-bridge-children`: `{"parent_node_id":"B1","child_node_id":"B1--L1","child_local_id":"L1","created_at":1765843200}` | `rmng-bridge-policy` | record: `POST /v1/admin/nodes`, the registration jobs, `POST /v1/claim/verify` with `roles`; row: association copies it |
| `controller` | `"roles":["controller"]` | `"roles":["controller"]` | none | `rmng-controller-policy` | as `bridge` |
| `matter_bridge`, `matter_controller` | not built | not built | — | — | — |

**Per plugin.** What the plugin's own stack adds beside the core tables.

| Plugin | Attribute on core tables | Index | Own table | Own API or topic |
|---|---|---|---|---|
| `bridge` | the child's row | none | `rmng-bridge-children` | `rainmaker/bridges/<parent>/to_cloud` ([Bridge](bridge.md)) |
| `sidewalk` | `alias_sidewalk` on the record and the row | `rmng-group-node-assoc-by-alias-sidewalk` | none | `POST /v1/sidewalk/claim` ([Sidewalk](sidewalk.md)) |
| `custom` | `alias_custom` on the record and the row; `transport_details.custom` on the row | `rmng-group-node-assoc-by-alias-custom` | the add-on's own, in its repository | none in core |

**Per API.** Paths are in [Api_Swagger.yaml](../../api/Api_Swagger.yaml); `...` is `/v1/groups/{groupId}`.

| API | Writes | Reads |
|---|---|---|
| `POST /v1/admin/nodes`, `POST /v1/admin/nodes/registration-jobs` | record: `cloud_transport` `mqtt`, `roles`, `services` | — |
| `POST /v1/admin/nodes/update-jobs` | none of these attributes: it replaces the certificate, and is refused on a plugin node | record |
| `POST /v1/claim/verify` | record: `cloud_transport` `mqtt`, `roles`, `services`; a re-claim of a plugin node also moves its row to `mqtt` and drops `alias_<name>` | record |
| `POST /v1/sidewalk/claim` | record: `cloud_transport` `sidewalk`, `alias_sidewalk`; row: `alias_sidewalk` | record |
| `POST .../node-assoc-requests/{requestId}/verify` | row: `cloud_transport` from the certificate, `transports`, `roles`, `alias_<name>` copied | record |
| `POST .../node-assoc-requests/{requestId}/confirm` | record and row: `cloud_transport` from the body, or `matter_bridge`; row: `transports`, `roles` | record |
| `GET /v1/groups` | — | row: `cloud_transport`, `transports`, `transport_details`, `roles` |
| `GET`, `PUT`, `DELETE .../nodes/{nodeId}/config` | record: `config`; `PUT` only for a transport that lets the app write the config, and refused with 400 when the config does not decode | row, record |
| `POST .../nodes/{nodeId}/assumed-roles` | — | row: allowed only for a transport that lets the app write the params shadow |
| `DELETE .../nodes/{nodeId}` | row deleted; `node-left-group` gets the row's `alias_<name>` | row |

### Infra layering

```mermaid
flowchart TB
    subgraph callers["Callers"]
        APP["App session (MQTT)"]
        CORE["Core Lambdas: node_service, Alexa, GVA, SmartThings, automations, MCP"]
    end
    subgraph coreinfra["Core"]
        GC["Lambda rmng-group-control"]
        CONN["Lambda rmng-node-conn"]
        N2C["Lambda rmng-node-to-cloud"]
        NODES[("DynamoDB rmng-nodes")]
        ROWS[("DynamoDB rmng-group-node-assoc, an index rmng-group-node-assoc-by-alias-name per plugin")]
    end
    subgraph bridge["Bridge"]
        BRULE["IoT rules bridge_unicast_rewrite_rule, bridge_from_cloud_rewrite_rule"]
        BTC["IoT rule bridge_to_cloud_rule"]
        BARC["Lambda rmng-bridge-add-remove-child"]
        BHOOK["Lambdas rmng-bridge-node-disconnected-hook, -node-left-group-hook, -node-roles-changed-hook"]
        BCH[("DynamoDB rmng-bridge-children")]
    end
    subgraph sidewalk["Sidewalk"]
        SRULE["IoT rules sidewalk_params_rule, sidewalk_group_control_rule, sidewalk_subgroup_control_rule"]
        STN["Lambda rmng-sidewalk-to-node"]
        SHOOK["Lambda rmng-sidewalk-node-config-uploaded-hook"]
        SIW["IoT Wireless (us-east-1)"]
        SFR["IoT rule sidewalk_from_node_REGION (us-east-1)"]
        SFN["Lambda rmng-sidewalk-from-node-REGION"]
    end
    subgraph custom["Enterprise add-on (custom)"]
        ARULE["IoT rules custom_params_rule, custom_from_cloud_rule, custom_group_control_rule, custom_subgroup_control_rule"]
        ATN["Lambda rmng-custom-to-node"]
        AHOOK["Lambdas rmng-custom-node-associated-hook, rmng-custom-node-left-group-hook"]
        VAPI["vendor cloud API"]
        AQ[["SQS rmng-custom-from-node-queue"]]
        AFN["Lambda rmng-custom-from-node"]
        ATC["IoT rule node_to_cloud_custom_rule"]
    end

    APP -->|publishes params| BRULE
    APP -->|publishes params, group control| SRULE
    APP -->|publishes params, group control| ARULE
    CORE -->|publishes params, from_cloud| BRULE
    CORE -->|publishes params| SRULE
    CORE -->|publishes params, from_cloud| ARULE
    CORE -->|invokes node-config-uploaded| SHOOK
    CORE -->|invokes node-associated, node-left-group| AHOOK
    CORE -->|invokes node-disconnected, node-left-group, node-roles-changed| BHOOK
    CONN -->|invokes node-disconnected| BHOOK
    BRULE -->|republishes to the parent's topic| APP
    BTC -->|invokes| BARC
    BARC -->|writes| BCH
    BARC -->|writes child row| ROWS
    BHOOK -->|reads, deletes| BCH
    SRULE -->|params: invokes| STN
    SRULE -->|group control: invokes| GC
    ARULE -->|params, from_cloud: invokes| ATN
    ARULE -->|group control: invokes| GC
    GC -->|reads members| ROWS
    GC -->|invokes per member| STN
    GC -->|invokes per member| ATN
    STN -->|reads| ROWS
    STN -->|SendDataToWirelessDevice| SIW
    SHOOK -->|reads| NODES
    SHOOK -->|online| CONN
    SIW -->|destination topic| SFR
    SFR -->|invokes| SFN
    SFN -->|resolves device by alias| ROWS
    SFN -->|reads config| NODES
    ATN -->|reads| ROWS
    ATN -->|reads alias| NODES
    ATN -->|sends the command| VAPI
    AHOOK -->|pair, unpair| VAPI
    AHOOK -->|writes, clears alias| NODES
    AHOOK -->|copies, clears alias| ROWS
    VAPI -->|SNS| AQ
    AQ -->|batch| AFN
    AFN -->|resolves endpoint by alias| ROWS
    AFN -->|connectivity| CONN
    AFN -->|republishes to_cloud| ATC
    ATC -->|invokes| N2C
```

### What a plugin declares

| Declares | Means | Used by |
|---|---|---|
| Name | the `cloud_transport` value, the topic level `rainmaker_<name>`, the Lambda name segment; for a plugin, 2 to 16 characters, a lowercase letter then lowercase letters and digits (a built-in such as `matter_bridge` is exempt) | everyone |
| What the app may write | whether a user may upload the node's config, and write its params shadow with per-node credentials | `PUT .../config`, `POST .../assumed-roles` |
| Hooks | the lifecycle hooks the plugin takes | core's hook invokes |
| To-node max age | a to-node message older than this is dropped; 0 keeps every one | the plugin's to-node Lambda |

How each transport sends. "Not sent" is logged and is not an error. A user's own MQTT publish reaches the node's rule directly.

| Cloud transport | Params | `from_cloud` | Group control member | Triggers and time series |
|---|---|---|---|---|
| `mqtt` | publish on `rainmaker/nodes/<id>/user/<shadow>/params` | publish on `rainmaker/nodes/<id>/from_cloud` | not sent: the node hears the group topic | the device evaluates its triggers and publishes its points |
| `matter_bridge` | not sent (TODO: publish on `rainmaker_matter_bridge/groups/<group_id>/nodes/<id>/user/<shadow>/params`) | not sent | not sent (TODO: a `matter_bridge` device hears the group topic) | the device evaluates its triggers and publishes its points |
| `bridge` | as `mqtt` | as `mqtt` | as `mqtt` | as `mqtt` |
| `sidewalk` | publish on `rainmaker_sidewalk/...` | not sent | invoke `rmng-sidewalk-to-node` | core evaluates the triggers on the params the frame reports or the position the cloud writes ([Automations §3.7](automations.md#37-trigger-evaluation-for-a-sidewalk-node)), and publishes the points, stamped with the frame's send time or the position's own |
| `custom` | publish on `rainmaker_custom/...` | publish on `rainmaker_custom/nodes/<id>/from_cloud` | invoke `rmng-custom-to-node` | as the plugin decides in its from-node Lambda |

Core never calls a plugin's code directly: it reads only what the plugin declares. A plugin a core Lambda does not know is still reached by name, with these defaults:

| Default | Value |
|---|---|
| Alias | attribute `alias_<name>`, index `rmng-group-node-assoc-by-alias-<name>` |
| Hooks | every asynchronous hook; one the plugin did not deploy is skipped at invoke |
| Sends on | the plugin's `rainmaker_<name>/...` topics and to-node Lambda |
| App writes | none |

A node has exactly one cloud transport, and changing it is one conditional write on
one attribute. It is stored on the node record ([Node
registration](node_reg.md#39-node-identity)) and on the node's group row ([Node
association](node_assoc.md#group-node-row)). A condition in core names only the
built-ins: "not on a plugin" is `cloud_transport` absent or in (`mqtt`, `matter_bridge`).

### To-node: params and `from_cloud`

Core sends every to-node message through the node's cloud transport. The node's
row names the cloud transport and the shadow; a caller that already holds the
row hands it over, so the send makes no read.

```mermaid
sequenceDiagram
    autonumber
    participant Core as Core sender
    participant Rule as Plugin's params or from_cloud rule
    participant W as rmng-TRANSPORT-to-node

    Core->>Rule: publish on rainmaker_TRANSPORT/nodes/NODE/user/SHADOW/params, or rainmaker_TRANSPORT/nodes/NODE/from_cloud
    Note over Rule: a user's params publish on the same topic reaches the same rule
    Rule->>W: invoke with topic, sent_at, payload
    Note over W: drops the message when a check in the table below fails
    W->>W: deliver to the device, as params, group control or from_cloud
```

The params rule is below; the `from_cloud` rule uses the same projection.

```
SELECT topic() as topic, timestamp() as sent_at, * as payload FROM 'rainmaker_<transport>/nodes/+/user/+/params'
```

A plugin gets the `rainmaker_<transport>` prefix only when it has a to-node
Lambda for the rule to invoke; bridge children have none, so they stay on
`rainmaker/nodes/...`, which the parent bridge receives from the broker.

| The to-node Lambda drops, before delivering | Log |
|---|---|
| a malformed event, or a topic that is not this transport's | error |
| a message older than the plugin's to-node max age | warning |
| a node in no group | warning |
| a row whose cloud transport is not this one | warning |
| a shadow segment that is not the node's live shadow | error |

A drop is not retried; a failed group row read is retried.

The shadow segment is the only part of the publish grant bound to the caller's
group, so the shadow check is what scopes a user's publish to their group.

A group or subgroup control message reaches a plugin member through the plugin's
group control rules and core's `rmng-group-control`, which hands each member to
the plugin's to-node Lambda: see [Group Control
§3.6](group-control-feature.md#36-members-on-a-plugin-transport).

### From-node: finding the node by its alias

Each plugin receives in its own from-node Lambda.

```mermaid
sequenceDiagram
    autonumber
    participant Fn as Plugin's from-node Lambda
    participant Idx as rmng-group-node-assoc-by-alias-name
    participant Rec as rmng-nodes
    participant Sh as params and iparams shadows
    participant TS as node_ts_batch_rule
    participant Conn as rmng-node-conn

    Fn->>Fn: decode the network's event
    Fn->>Idx: query by the device's own id, one query
    Idx-->>Fn: the node's group row, which only a row on this transport is in
    opt the plugin needs the record (Sidewalk, for the config)
        Fn->>Rec: GetItem
    end
    alt what the device sent
        Fn->>Sh: write the reported params, and the indexed ones
        opt the device publishes no timeseries points (Sidewalk)
            Fn->>TS: publish its time_series points as firmware would
        end
    else its connectivity
        Fn->>Conn: connected or disconnected
    end
```

| Alias lookup finds | Means | Log |
|---|---|---|
| no row | no group row names this device id: the node is in no group, or the device was never claimed here | warning |
| two rows | two group rows name the device id; the message is dropped | warning |
| a failure | the query failed | none: the Lambda returns it and is retried |

| Write | Does |
|---|---|
| Params | writes the reported params shadow; when some are indexed, writes those to the indexed shadow with the `online` flag the plugin passes, and none when it passes none, in parallel |
| Timeseries points | for a node whose device publishes none, publishes the reported `time_series` points to the batch rule as firmware would ([Time Series §3.2](timeseries.md#32-batch-topic-queue-and-ingestion-lambda)), stamped with the send time the plugin passes, which a retry must repeat. It reads no table: the config is the one the plugin decoded |
| Trigger results | for a node whose device cannot receive a trigger set, before the params write: evaluates the node's triggers on the reported params and publishes the results firmware would against the params before the message ([Automations §3.7](automations.md#37-trigger-evaluation-for-a-sidewalk-node)) |
| Online | writes `online` to the reported and indexed shadows, with the device's tags when given, and tells `rmng-node-conn` the node connected |
| Offline | tells `rmng-node-conn` the node disconnected; dropped when the node reported online again after it |

The group row the lookup read names the shadow, so the write makes no second read. A
plugin whose transport raises no connectivity events (Sidewalk) sets `online` in
the shadow write itself; one that does (`custom`) reports connectivity. A plugin's
from-node Lambda fails only for a failure a retry could fix, and logs why it drops
any message it drops.

### Lifecycle hooks

Core async-invokes `rmng-<name>-<hook>-hook` for each of the node's
**targets**: each of its roles, once each, then its cloud transport when that is
a plugin. A role's hook is invoked by name; a plugin's fires only when the
plugin declares it. A hook nobody deployed is skipped with a log line.

| Node | Targets |
|---|---|
| `cloud_transport` `mqtt`, `roles` `[]` (a Wi-Fi node with no role) | none: no hook fires |
| `cloud_transport` `mqtt`, `roles` `["bridge","controller"]` | `bridge`, `controller` |
| `cloud_transport` `custom`, `roles` `[]` | `custom` |

| Hook | Fires | Invocation |
|---|---|---|
| `node-associated` | the node is placed in a group: confirm, and verify when the certificate names a cloud transport | async, since a plugin may pair for longer than a request waits; at confirm a DryRun on the hook of the body's `cloud_transport` checks that the plugin is deployed; a failed invoke answers 503 and keeps the request |
| `node-config-uploaded` | a config was stored, by `PUT .../config` or by the device's `setNodeConfig`; only for a node on a plugin transport, never for its roles | async; a failed invoke answers 500 and the app uploads again |
| `node-left-group` | a removal, a move or a reset; never a first association | async, best effort |
| `node-roles-changed` | a claim changed the record's cloud transport, or dropped one of its roles; the old targets are told | async, best effort |
| `node-disconnected` | `rmng-node-conn` saw the node's current session end | async, best effort; no added read when the node's group row carries its roles |

Registration invokes no hook: core attaches each requested role's policy, `rmng-<role>-policy`, itself ([Node registration §3.10](node_reg.md#310-roles-and-their-policies)).

| Event | Payload |
|---|---|
| `node-associated` | `{node_id, cloud_transport, roles, group_id, user_id, challenge, matter_node_id}` |
| `node-config-uploaded` | `{node_id, cloud_transport}` |
| `node-left-group` | `{node_id, cloud_transport, roles, old_group_id, alias}`; `alias` is the plugin's id the removed row named, since the row is gone when the hook runs |
| `node-roles-changed` | `{node_id, cloud_transport, roles}`: the cloud transport and the roles the node had, whose targets are told |
| `node-disconnected` | `{node_id, cloud_transport, roles}` beside the IoT presence event's own fields (`clientId`, `eventType`, `timestamp`, `disconnectReason`, ...) |

| Rule | Detail |
|---|---|
| Drop | a hook Lambda drops, with a warning, an event naming no node or whose node has neither the Lambda's name as a role nor as its cloud transport |
| Retries | a plugin's hook Lambda has a 15-minute maximum event age and two retries |
| Deploy order | core and bridge deploy together: bridge serves its hooks only under the typed names, and its `node-disconnected` hook drops an event without `node_id` |

### Alias and index

A plugin whose transport names a device by its own id keeps that id as its alias:

| Where | Name | Who writes it |
|---|---|---|
| Node record | attribute `alias_<name>` | the plugin |
| Node's group row | attribute `alias_<name>`, a copy, only while the row's cloud transport is `<name>` | see below |
| Index on the group rows | `rmng-group-node-assoc-by-alias-<name>`, key `alias_<name>`, projection `ALL`, sparse | the plugin's own stack |

| Who | When | Row's `alias_<name>` |
|---|---|---|
| Association | the node is placed in a group | copied from the record |
| The plugin | after it records the id | copied |
| The plugin | after it clears the id | dropped |
| A move to another cloud transport, such as a Wi-Fi re-claim | the claim | dropped |

Both plugin writes are idempotent and run as the caller; a node in no
group, or whose row is on another transport, has nothing to copy to. The first
recorded alias wins, a device id two rows name is dropped as a duplicate, and a
plugin whose removal invalidates the id clears it. A projection cannot change in
place, so a change is a new index beside the old one.

### Node lifecycle with a cloud transport

Where the cloud transport is written: at registration and claim ([Node
registration §3.9](node_reg.md#39-node-identity)), and at confirm ([Node
association](node_assoc.md#association-confirm-api)).

```mermaid
stateDiagram-v2
    [*] --> Reserved: claim initiate (keyed on MAC and claimant)
    Reserved --> DirectClaimed: Wi-Fi verify (record mqtt; certificate with policy)
    Reserved --> PluginClaimed: plugin claim (record names the plugin; alias; certificate names the transport, no policy)
    [*] --> DirectClaimed: admin or bulk registration
    DirectClaimed --> PluginClaimed: plugin claim of a direct node with no role
    PluginClaimed --> DirectClaimed: Wi-Fi re-claim (node-roles-changed to the plugin; plugin fields kept)
    DirectClaimed --> Associated: verify, or confirm with no cloud_transport (record mqtt kept)
    PluginClaimed --> Associated: verify, cloud transport from the certificate (node-associated)
    [*] --> PureMatter: confirm of a pure Matter request with no cloud_transport (record and row matter_bridge)
    [*] --> Associated: confirm whose cloud_transport names a plugin with a deployed node-associated hook (node-associated)
    Associated --> Configured: the device publishes its config, or the user uploads it (node-config-uploaded)
    Associated --> Associated: move to another group (node-left-group, then node-associated)
    Associated --> Unplaced: removal or reset (row deleted; node-left-group; record kept)
    Configured --> Unplaced: removal or reset
    Unplaced --> Associated: re-association
```

| Without an automatic exit | Behaviour |
|---|---|
| Claimed, never associated | The reservation is keyed on the MAC and the claimant, so the same claimant can always come back and another cannot take the MAC |
| Removed from a group | The device, the alias and the certificate stay. A plugin that must act on leaving subscribes to `node-left-group` (`custom` unpairs); Sidewalk subscribes to nothing |
| Cloud transport changed while associated | Same node id and group; the row routes by the old cloud transport until the next association rewrites it |

### Delivery guarantees

| Lambda | Delivery | Idempotency key | A failure means | Success means |
|---|---|---|---|---|
| `rmng-<name>-to-node` | at least once: rule or invoke to an async Lambda, one retry, maximum age the plugin's to-node max age or 5 minutes | `(node_id, shadow, sent_at)`; `(node_id, sent_at)` for `from_cloud` | transient: retried | sent, or not sent and logged with why |
| the plugin's from-node Lambda | at least once (rule or queue) | the transport's own sequence | transient: retried | written, or dropped and logged with why |
| the from-node write: trigger results, then shadows, then points | as its Lambda | none: a retry publishes the trigger results, writes the shadow and publishes the points again; the points are each stored once as they keep their key, and a repeated flip runs its automation again | a failed write, shadow read or publish: retried; a results publish refused for its content or denied drops only the results | written, and the results and points published or none to publish |
| `rmng-<name>-node-config-uploaded-hook` | at least once | the config on the record | transient: retried | done |
| `rmng-<name>-node-associated-hook` | at least once | `(node_id, group_id)` | transient: retried | done |
| `rmng-<name>-node-left-group-hook` | at least once | `(node_id, old_group_id)` | transient: retried | done |
| `rmng-<name>-node-disconnected-hook` | at least once | `(node_id, timestamp)` | transient: retried | done |

### What a plugin's stack deploys

| Feature | Creates | Needed when |
|---|---|---|
| always | `rmng-<name>-to-node` behind `<name>_params_rule` | — |
| `from_cloud` | `<name>_from_cloud_rule`, and `node_to_cloud_<name>_rule` on `rainmaker_<name>/nodes/+/to_cloud` to core's `rmng-node-to-cloud` | the plugin sends `from_cloud` |
| group control | `<name>_group_control_rule`, `<name>_subgroup_control_rule` to `rmng-group-control` | the plugin's nodes take group control |
| hooks | `rmng-<name>-<hook>-hook` per hook | each hook the plugin declares |
| alias writes | the alias write grant on hook roles: the record, and the group row's copy | a hook records the alias |
| to-node max age | the to-node Lambda's maximum event age (else 5 minutes) | the plugin declares one |
| from-node messages | `rmng-group-node-assoc-by-alias-<name>`, built through rmng-base's index orchestrator and held until it is readable; the query on it, the shadow write and, for connectivity, the invoke of `rmng-node-conn` granted to the from-node Lambda | the plugin receives from its devices |
| timeseries recording | `iot:Publish` on `$aws/rules/node_ts_batch_rule/rainmaker/nodes/*/ts/*/batch` and `iot:GetThingShadow` on every thing, for the timezone, granted to the from-node Lambda in the data-plane region | its devices publish no timeseries points |

| Plugin | Hooks | `from_cloud` | Group control | From-node path |
|---|---|---|---|---|
| `bridge` | `node-disconnected`, and by role `node-left-group`, `node-roles-changed`; its own stack | — | — | through the parent's session |
| `sidewalk` | `node-config-uploaded` | no | yes | IoT Wireless destination, rule and Lambda in `us-east-1` |
| `custom` | `node-associated`, `node-left-group` | yes | yes | SQS queue fed by the vendor cloud's SNS topic |

### Cost on the Wi-Fi/MQTT path

| Path | Reads | Invokes and rules | Note |
|---|---|---|---|
| Device `to_cloud` message | as without plugins | none | the reply names `mqtt` from the inbound event; a transport lookup is in memory |
| App → device params | none | none | |
| Core to-node message | one `Query` through the node-id index unless the caller holds the row | none | the topic comes from the row |
| `from_cloud` | none when the sender holds the row; else one `Query` | none | once per user action, never per device message |
| Device notify and automation | none added | none | |
| Device timeseries points | none added | none | |
| `GET /v1/groups` | none: the roles come from the row; one batch read of `rmng-nodes` for rows written before roles were copied, which are then filled in | none | `transports` and `cloud_transport` come from the row |
| Config PUT | one consistent `GetItem` on the node's row in the caller's group; a plugin node adds one consistent `GetItem` on the record | `node-config-uploaded` only for a node on a plugin transport that deploys that hook | |
| Association of a built-in node (verify, confirm) | none when the old row carries roles; otherwise one `GetItem` on the record for them | none | the new row copies the roles |
| Removal or reset of a built-in node | none: the roles come from the row; one `GetItem` on the record for a row written before roles were copied | `node-left-group` only for a node whose roles or plugin transport deploy that hook | |
| Disconnect | none: the roles come from the group row the shadow write read; one `GetItem` on the record for a node in no group or a row written before roles were copied | `node-disconnected` only for a node whose roles or plugin transport deploy that hook | |
| Confirm | none added | one DryRun invoke (not billed) for the `cloud_transport` named, then the async invoke for a plugin node as before | a confirm with no `cloud_transport` pays nothing |
| Registration with roles | none | one `iot:AttachPolicy` per role, `rmng-<role>-policy`; no Lambda invoke | |
| Group control | none | none without a plugin that installs control rules; with one, per plugin a rule evaluation, an async invoke, one `Query` page, and per member one async invoke and one record read in the plugin | paid by the deployment that installs such a plugin, even for a group with none of its nodes (TODO in [Group Control §3.6](group-control-feature.md#36-members-on-a-plugin-transport)) |
| SSM | none | none | |

### Transport access control

| Principal | Grant |
|---|---|
| node_assoc | `lambda:InvokeFunction` on `rmng-*-node-associated-hook` and `rmng-*-node-left-group-hook` |
| node service, node_to_cloud | `lambda:InvokeFunction` on `rmng-*-node-config-uploaded-hook` |
| group, notifications | `lambda:InvokeFunction` on `rmng-*-node-left-group-hook` |
| claim | `lambda:InvokeFunction` on `rmng-*-node-roles-changed-hook` |
| node_conn | `lambda:InvokeFunction` on `rmng-*-node-disconnected-hook` |
| group control | `lambda:InvokeFunction` on `rmng-*-to-node` |
| core senders of `from_cloud` | `iot:Publish` on `rainmaker_*/nodes/*/from_cloud` beside `rainmaker/nodes/*/from_cloud` |
| Alexa, SmartThings | `iot:Publish` on `rainmaker_*/nodes/*` beside `rainmaker/nodes/*` |

**User session policy.** A user's MQTT credentials:

| Action | Scope |
|---|---|
| publish | the params topics of both families (`topic/rainmaker*nodes/*/user/params-<group>*/*`, or `...params-<group>*<subgroup>*/*` for a shared subgroup); the group and subgroup control topics; the `get` topic of the caller's groups' params shadows (`$aws/things/*/shadow/name/params-<group>*/get`) |
| not publish | a shadow `update` or `delete`, so params reach a node only through its transport's to-node path |
| subscribe, receive | the caller's groups' params shadows |

`*` in an IoT policy resource spans topic levels, so one resource covers both
topic families.

A plugin grants its own Lambdas what they read and write:

| For | Grant |
|---|---|
| a to-node message | `dynamodb:Query` on the group-node node-id index |
| a from-node message | `dynamodb:Query` on the plugin's by-alias index, `rmng-group-node-assoc-by-alias-<name>` |
| a node-config-uploaded hook, a from-node Lambda that reads the record | `dynamodb:GetItem` on `rmng-nodes` |
| a hook that writes the alias | `dynamodb:UpdateItem` on `rmng-nodes` |
| wherever the alias is copied to the row | `dynamodb:Query` on the node-id index, `dynamodb:UpdateItem` on `rmng-group-node-assoc` |
| a write to the node's reported shadow | `iot:UpdateThingShadow` |
| reporting connectivity | `lambda:InvokeFunction` on `rmng-node-conn` |
| publishing trigger results for a node whose device cannot receive a trigger set | `iot:Publish` on `$aws/rules/node_notify_rule/rainmaker/nodes/*/notify/*`, `iot:GetThingShadow` for the params before the message |
| recording timeseries points for a node whose device publishes none | `iot:Publish` on `$aws/rules/node_ts_batch_rule/rainmaker/nodes/*/ts/*/batch`, `iot:GetThingShadow` for the timezone |

### Known limitations of the transport layer

These are open, not decided.

| Open item | What a reader sees today |
|---|---|
| Core Lambdas know the open-source plugins | every core Lambda knows the `bridge` and `sidewalk` transports, to read what they declare: whether a name is a deployed plugin and what the app may write. Ending that needs a decision on where core learns those facts: from the transports each Lambda knows, or from data the plugin's stack deploys |

## Topic reference

| Topic | Direction | Purpose |
|---|---|---|
| `rainmaker/nodes/<thing>/to_cloud` | device → cloud | Batched requests to the to-cloud request handler |
| `rainmaker/nodes/<thing>/from_cloud` | cloud → device | Responses / cloud-initiated notifications |
| `rainmaker/nodes/<thing>/user/params-<grp>[-<sub>...]/params` | app → device | Parameter-set intent |
| `rainmaker_<transport>/nodes/<thing>/user/params-<grp>[-<sub>...]/params` | app → plugin's rule | Parameter-set intent for a node on a [plugin transport](#transports), such as Sidewalk; the session policy's `rainmaker*nodes/...` grant covers both |
| `$aws/things/<thing>/shadow/name/params-<grp>[-<sub>...]/update` | device → cloud | Reported param state |
| `$aws/things/<thing>/shadow/name/iparams/update` | device → cloud | Indexed params + tags |
| `$aws/things/<thing>/shadow/name/iparams/update/documents` | shadow → rule | Feeds `iparams_index_rule` → `NODE_IPARAMS` |
