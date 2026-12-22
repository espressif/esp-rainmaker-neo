# Bridge Device Feature Design

## 1. Overview

A **bridge** is a standard RainMaker node that also connects many **child devices** to the cloud. The children cannot reach AWS IoT themselves, for example Zigbee, Z-Wave, BLE-mesh or proprietary RF devices behind a hub.

| Piece | What it is |
|---|---|
| Child | A real AWS IoT thing with its own shadows, group membership, sharing, schedules, triggers, automations and time series. No certificate; it never connects |
| Child name | `<parent>--<suffix>`. The parent is in the name, so pure SQL can find it |
| Topic rewrite | Rules A and B move every to-node message for a child onto the parent's session, with no Lambda |
| Control channel | `rainmaker/bridges/<parent>/to_cloud`, read by Rule D, adds and removes children |
| IoT policy | `rmng-bridge-policy`, attached to bridge certificates only |
| `rmng-bridge-children` | DynamoDB table of each parent's children, for cascades |
| Plugin transport `bridge` | A child's `cloud_transport`. It sends as `mqtt` does and has no plugin Lambda (§3.9) |

### Architecture

```mermaid
flowchart LR
    subgraph Field["Field"]
        Child["Child devices<br/>(Zigbee, Z-Wave, BLE-mesh, RF)"]
        Bridge["Bridge device<br/>(one MQTT session)"]
    end
    subgraph IoT["AWS IoT Core"]
        RA["Rule A: bridge_from_cloud_rewrite_rule"]
        RB["Rule B: bridge_unicast_rewrite_rule"]
        RD["Rule D: bridge_to_cloud_rule"]
        CoreRules["core rules: node_to_cloud_rule,<br/>node_ts_rule, node_notify_rule"]
        Shadow["child shadows: params, iparams"]
        Presence["presence events"]
    end
    subgraph Plugin["Bridge stacks"]
        ARC["rmng-bridge-add-remove-child"]
        LG["rmng-bridge-node-left-group-hook"]
        RC["rmng-bridge-node-roles-changed-hook"]
        ND["rmng-bridge-node-disconnected-hook"]
        BC[("rmng-bridge-children")]
    end
    subgraph Core["Core Lambdas and tables"]
        Senders["App, Alexa, Google Home,<br/>automations, MCP"]
        Conn["rmng-node-conn"]
        Assoc["group and claim handlers"]
        FC["getGroupInfo, schedules,<br/>to_cloud replies"]
        Reset["rmng-node-reset"]
        Rows[("rmng-group-node-assoc")]
    end
    Child <-->|"side network"| Bridge
    Senders -->|"rainmaker/nodes/{child}/user/{shadow}/params"| RB
    FC -->|"rainmaker/nodes/{child}/from_cloud"| RA
    RA -->|"rainmaker/bridges/{parent}/children/..."| Bridge
    RB -->|"rainmaker/bridges/{parent}/children/..."| Bridge
    Bridge -->|"$aws/things/{child}/shadow/name/.../update"| Shadow
    Bridge -->|"rainmaker/nodes/{child}/to_cloud, ts, notify"| CoreRules
    Bridge -->|"rainmaker/bridges/{parent}/to_cloud"| RD --> ARC
    ARC --> BC
    ARC -->|"add or remove the child's row"| Rows
    ARC -->|"bridgeAck on the parent's from_cloud"| Bridge
    Presence -->|"parent disconnected"| Conn -->|"async invoke"| ND
    Assoc -->|"async invoke"| LG
    Assoc -->|"async invoke"| RC
    LG --> BC
    RC --> BC
    ND --> BC
    ND -->|"online=false"| Shadow
    LG --> Reset
    RC --> Reset
```

### Key design decisions

1. **IoT Rules republish child traffic under `rainmaker/bridges/<parent>/children/...`, because MQTT filters allow only `+` and `#`, so each child would need its own subscribe, and AWS IoT allows 50 subscriptions per connection by default.**
2. **Children are named `<parent>--<suffix>`, so pure SQL finds the parent; a bridge or direct device name and a child suffix never contain `--`.**
3. **Child shadow writes use the stock shadow topics, because one policy statement on `$aws/things/${iot:Connection.Thing.ThingName}--*/shadow/...` covers every child's shadow.**
4. **Child shadow updates expect no response, because subscribing per child to `/update/accepted` and `/update/rejected` on each of its shadows would soon pass AWS IoT's 50 subscriptions per connection.**
5. **A bridge's role is a DynamoDB attribute, not a thing attribute, because nothing queries device classes through Fleet Indexing and things allow three attributes without a thing type.**
6. **The bridge policy lists each child publish topic, because a trailing `/*` would also match `jobs`, `streams` and any future topic.**
7. **The node-left-group and node-roles-changed cascades are asynchronous Lambdas, because a bridge's child count is unbounded.**

## 2. Background

| Existing model | Detail |
|---|---|
| Node | A registered AWS IoT thing with a certificate that authenticates its MQTT session |
| Groups | One group per node ([node_assoc.md](node_assoc.md)), up to 3 subgroups ([group.md](group.md)) |
| Unicast topic | `rainmaker/nodes/<thingID>/user/params-<groupID>[-<sg1>-<sg2>-<sg3>]/params` |
| Cloud to device | `rainmaker/nodes/<thingID>/from_cloud` |
| Group control | `rainmaker/nodes/groups/<groupID>/control` and `.../subgroups/<sgID>/control` ([group-control-feature.md](group-control-feature.md)) |
| Default device policy | Limits a device to its own topics, `${iot:Connection.Thing.ThingName}`, and its group's, `${iot:Connection.Thing.Attributes[group_id]}`. Nothing covers another thing's topics |

| Why not subscribe per child? | |
|---|---|
| MQTT filters allow only `+` and `#` | `rainmaker/nodes/brdge--*/...` is not a valid filter, so each child would need its own subscribe |
| AWS IoT allows 50 subscriptions per connection by default | A bridge would hit it quickly. The rewrite funnels all children onto two wildcard subscriptions |
| Outbound needs no rewrite | Policy resource ARNs accept both substitution and `*`. One statement on `$aws/things/${iot:Connection.Thing.ThingName}--*/shadow/...` covers every child's shadow, so the stock shadow library works on `$aws/things/<child>/...` |

## 3. Design

### 3.1 Bridge Thing

A bridge registers with its own certificate, associates by `challenge_response` (the Matter NOC flow does not apply) and has its own shadows and group subscriptions, like any node.

| Fact | Why |
|---|---|
| A bridge holds the role `bridge` in the record's `roles` ([node_reg.md §3.9](node_reg.md#39-node-identity)) | A list, so a node can hold several roles, such as `["bridge","controller"]` |
| Stored as the registration or claim asked, rewritten on every re-claim (§5.8) | |
| A DynamoDB attribute, not a thing attribute | Nothing queries device classes through Fleet Indexing, and things allow three attributes without a thing type ([limits.md](limits.md)) |
| The role is copied onto the group row | Core can invoke the role's hooks without reading the record |
| The parent's `cloud_transport` stays `mqtt` | It holds its own session |

| Naming rule (enforced at registration) | Why |
|---|---|
| A bridge or direct device name has no `--` | Otherwise `<self>--*` could match it, and Rules A and B would treat it as a child |
| A child suffix has no `--` | The first `--` must be the separator |
| A bridge or direct device name does not end in `-` | Bridge `A-` would name children `A---x`, which bridge `A`'s `A--*` grant also matches, and SQL would resolve the parent to `A` |

These rules make the SQL in §3.4 and the policy substitution in §3.5 unambiguous. Relaxing them breaks isolation (§6).

### 3.2 Child Thing

| Property | Value |
|---|---|
| Name | `<parent>--<suffix>`. The bridge proposes the suffix |
| Credentials | No certificate, no policy |
| Thing attributes | `parent_node_id`, `child_local_id` (the side-network id, used for idempotent re-creation) |
| Group | The bridge's group, through the [ADD NODE TO GROUP FLOW](node_assoc.md#add-node-to-group-flow). It can move between subgroups but never to another group |
| Group row | `cloud_transport` `bridge`, `transports` `["bridge"]`, empty `roles` ([Transports](node_params_messaging.md#transports)) |
| To-node messages | On the child's own `rainmaker/nodes/<child>/...` topics. Rules A and B move them onto the parent's session |

### 3.3 Bridge Namespace

| Topic | Direction | Purpose |
|---|---|---|
| `rainmaker/bridges/<parent>/children/<child>/from_cloud` | cloud → bridge | Rule A's output |
| `rainmaker/bridges/<parent>/children/<child>/user/<shadow_name>/params` | cloud → bridge | Rule B's output |
| `rainmaker/bridges/<parent>/to_cloud` | bridge → cloud | Control channel, Rule D |
| `$aws/things/<child>/shadow/name/<shadow_name>/update` | bridge → cloud | Child shadow writes, no rule |

### 3.3.1 Bounded Subscription Count

A bridge holds exactly **six** subscriptions, whatever the number of children, subgroups or its own memberships.

| # | Filter | Purpose | Covered by |
|---|---|---|---|
| 1 | `rainmaker/nodes/<self>/from_cloud` | The bridge's own cloud-to-device channel | Base device policy |
| 2 | `rainmaker/nodes/<self>/user/+/params` | Its own unicast, every shadow name | Base device policy |
| 3 | `rainmaker/nodes/groups/<groupID>/control` | Group broadcast | Group-control statement ([group-control-feature.md](group-control-feature.md) §3.3) |
| 4 | `rainmaker/nodes/groups/<groupID>/subgroups/+/control` | Every subgroup's control in the group | Group-control statement |
| 5 | `rainmaker/bridges/<self>/children/+/from_cloud` | Every child's cloud-to-device traffic | `rmng-bridge-policy` |
| 6 | `rainmaker/bridges/<self>/children/+/user/+/params` | Every child's unicast | `rmng-bridge-policy` |

| Design point | Why |
|---|---|
| `+` over the shadow name in 2 and 6 | A subgroup change renames a shadow without any subscribe churn |
| `+` over the subgroup id in 4 | One subscription for every subgroup. A bridge-only pattern: a plain device wastes bandwidth this way and keeps the per-subgroup rule of [group-control-feature.md](group-control-feature.md) §3.5 |
| Resubscribe only on a group move or a (re)connect | A move swaps 3 and 4, driven by `getGroupInfo`. On connect, 3 and 4 wait for the first `getGroupInfo` with `pgrp`. Child and subgroup changes cause no churn |

### 3.4 IoT Rules

All three rules are pure SQL: the parent comes from the child's name, so no lookup or enrichment Lambda runs.

There is no Rule C: child shadow writes go straight to `$aws/things/<child>/...`.

| Rule | Name | Source | Action |
|---|---|---|---|
| A | `bridge_from_cloud_rewrite_rule` | `rainmaker/nodes/+/from_cloud` | Republish, QoS 1, to `rainmaker/bridges/<parent>/children/<child>/from_cloud` |
| B | `bridge_unicast_rewrite_rule` | `rainmaker/nodes/+/user/+/params` | Republish, QoS 1, to `rainmaker/bridges/<parent>/children/<child>/user/<shadow>/params` |
| D | `bridge_to_cloud_rule` | `rainmaker/bridges/+/to_cloud` | Lambda `rmng-bridge-add-remove-child`. The Lambda is the action, not an enrichment step |

#### Rule A: Cloud-to-bridge `from_cloud` rewrite (pure SQL)

```sql
SELECT * FROM 'rainmaker/nodes/+/from_cloud' WHERE indexof(topic(3), '--') >= 0
-- republish to:
-- rainmaker/bridges/${substring(topic(3), 0, indexof(topic(3), '--'))}/children/${topic(3)}/from_cloud
```

#### Rule B: Cloud-to-bridge unicast params rewrite (pure SQL)

```sql
SELECT * FROM 'rainmaker/nodes/+/user/+/params' WHERE indexof(topic(3), '--') >= 0
-- republish to:
-- rainmaker/bridges/${substring(topic(3), 0, indexof(topic(3), '--'))}/children/${topic(3)}/user/${topic(5)}/params
```

#### Rule D: Bridge-to-cloud `to_cloud` control plane (pure SQL gate, Lambda action)

```sql
SELECT topic(3) as thing_name, * as data FROM 'rainmaker/bridges/+/to_cloud' WHERE clientid() = topic(3)
```

```mermaid
flowchart TD
    P["publish on rainmaker/nodes/{thing}/..."] --> Q{"topic(3) contains '--'?"}
    Q -- no --> D1["Rules A and B do nothing:<br/>a direct device's own traffic"]
    Q -- yes --> S["parent = substring before the first '--'"]
    S --> R["republish under rainmaker/bridges/{parent}/children/{thing}/..."]
    T["publish on rainmaker/bridges/{x}/to_cloud"] --> U{"clientid() = x?"}
    U -- no --> D2["Rule D does nothing"]
    U -- yes --> L["rmng-bridge-add-remove-child, ThingName = x"]
```

| Fact | Detail |
|---|---|
| `topic(n)` is 1-indexed over every segment | In `rainmaker/nodes/<thing>/user/<shadow>/params`, `topic(3)` is the thing and `topic(5)` the shadow name, carried verbatim |
| Example | `brdge--A`: `indexof` is 5, `substring(topic(3), 0, 5)` is `brdge` |
| Rule roles | A: `iot:Publish` on `rainmaker/bridges/*/children/*/from_cloud`. B: on `rainmaker/bridges/*/children/*/user/*/params` |
| Why Rule D has a `WHERE` | `clientid()` is pinned by the base policy to the bridge's node id. IAM publishers (Lambda roles, `aws iot-data publish`) have no thing substitution; their `clientid()` is empty, so the check drops them |
| Lambda input | `event.ThingName` from `topic(3)`, the shared `PublishInputEvent` shape of `node_to_cloud_rule`. No re-check needed |

### 3.5 Bridge IoT Policy Additions

Core attaches `rmng-bridge-policy` in-process when a registration or claim asks for the `bridge` role, before the device connects ([node_reg.md §3.10](node_reg.md#310-roles-and-their-policies)). Every role's policy is named `rmng-<role>-policy`.

| Deployed statement (`src/bridge/bridge_policy.json`) | Resources, each under `${iot:Connection.Thing.ThingName}` = `<self>` |
|---|---|
| `iot:Subscribe` | `topicfilter/rainmaker/bridges/<self>/children/+/from_cloud`, `.../children/+/user/+/params` |
| `iot:Receive` | `topic/rainmaker/bridges/<self>/children/*/from_cloud`, `.../children/*/user/*/params` |
| `iot:Publish`, control channel | `topic/rainmaker/bridges/<self>/to_cloud` and its Basic Ingest form `topic/$aws/rules/*/rainmaker/bridges/<self>/to_cloud` |
| `iot:Publish`, child shadows | `topic/$aws/things/<self>--*/shadow/name/*/*` |
| `iot:Publish`, child topics | `rainmaker/nodes/<self>--*/ts/*`, `/to_cloud`, `/notify/*`, each also under `$aws/rules/*/` |

| Fact | Why |
|---|---|
| AWS IoT caps a stored policy at 2048 bytes | Statements with the same action and effect are merged and Sids dropped |
| No stack, no policy | Core answers the role unavailable. Claim-verify and admin registration answer `400` (`role "bridge" is not available on this deployment`), not `500` |
| A bridge on Basic Ingest must address `bridge_to_cloud_rule` | Basic Ingest invokes only the named rule. `node_to_cloud_rule` would drop `addChild` and `removeChild` silently |
| The rule's name is generic | Later bridge-only operations can share it without a firmware topic rename. The Lambda dispatches on `event` |
| Child topics are listed, not `<self>--*/*` | Listing mirrors the base device policy for side-by-side review. A trailing `/*` would also match `jobs`, `streams` and any future topic. Children are out of scope for Jobs and Streams (§8) |
| Shadow `*/*` covers `update`, `delete` and `get` | Only `update` is used: moves are done cloud-side, so the grant is wider than needed. Named shadows only, never the classic one |
| No `/update/accepted` or `/update/rejected` subscribe | Fire and forget keeps the subscription count fixed (§5.2) |

Each child topic grant is handled by core's existing rule, with `thing_name = topic(3)` resolving to the child:

| Child publish | Core rule | Result |
|---|---|---|
| `rainmaker/nodes/<child>/to_cloud` | `node_to_cloud_rule` → publish input handler | Reply on `<child>/from_cloud`, moved to the bridge by Rule A (§5.9) |
| `rainmaker/nodes/<child>/ts/<key>` | `node_ts_rule` | `raw_ts_data`, keyed `topic(3).k.dt` as for a direct device |
| `rainmaker/nodes/<child>/notify/<suffix>` | `node_notify_rule` | Webhook and Alexa proactive events |

### 3.6 `bridge_children` Table

`rmng-bridge-children`, in `rmng-bridge-base`.

| Attribute | Type | Description |
|---|---|---|
| `parent_node_id` | String (PK) | The bridge's node id |
| `child_node_id` | String (SK) | `<parent>--<suffix>` |
| `child_local_id` | String | Side-network id, for idempotent re-creation |
| `created_at` | Number | Unix timestamp |

| Fact | Why |
|---|---|
| The source for cascades: query by `parent_node_id` | |
| No index on `child_node_id` | The rules take the parent from the name, so nothing looks it up the other way |
| The same pair is on the child thing as attributes | For debugging and thing-attribute queries. The values are RainMaker node ids |

### 3.7 Online State

Children have no session, so presence events never fire for them and Fleet Indexing's `connectivity.connected` is always `false`.

| Event | Who writes the child's `online` |
|---|---|
| Child reachable or not on the side network | The bridge, through the child's shadow (§5.2) |
| Bridge session ends | `rmng-bridge-node-disconnected-hook` writes `online=false` to every child (§5.10) |
| Bridge reconnects | Nothing automatic. The bridge rechecks each child and publishes its state again |

### 3.8 Publish-Rate Quotas

AWS IoT has a soft quota of inbound publishes per second per connection. Over it, publishes are dropped without PUBACK and then the client is disconnected.

One bridge session carries all its children, so this is the binding limit.

| § | Flow | Publishes per N children |
|---|---|---|
| 5.2 | A side-network change toggling many children, such as a scene | Up to N back to back |
| 5.9 | Reconnect: `getSchedVer` and `getTriggerVer` per child | 2N |
| 5.10 | Reconnect: `online=true` again per reachable child | N |

| Firmware rule | Why |
|---|---|
| One shared limiter (token bucket or sliding window) over all publishes | Own, children and control channel draw from the same quota. Track AWS's published quota, not a fixed number |
| Spread reconnect bursts over time | Version sync and the online republish tolerate seconds of delay |
| Exponential, capped back-off on publish errors or disconnects | Repeated rate disconnects mean a misconfigured limiter: log them locally |

Raising the quota ([AWS IoT Core quotas](https://docs.aws.amazon.com/general/latest/gr/iot-core.html), *Message Broker and Operations*) helps little once the limiter is in place.

### 3.9 Bridge Transport

`src/bridge/transport` registers the plugin transport `bridge`, which every core Lambda links through `transport/all`.

| Method | Behaviour | Why |
|---|---|---|
| `SendParams`, `SendFromCloud` | Embedded `mqtt`: publish on the child's own `rainmaker/nodes/<child>/...` topic | Rules A and B move it to the parent |
| `SendGroupControl` | `ErrNoToNode`, from `mqtt` | The parent hears the group topic and dispatches to its children itself |
| `ToNode` | `ErrNoToNode` | There is no plugin to-node Lambda. Nothing calls it |
| `FromNode` | `ErrNoFromNode` | There is no plugin from-node Lambda. The parent writes child shadows directly |
| `Hooks()` | `node-disconnected` only | The parent's other hooks fire through its `bridge` role. Listing them here would also fire them for every child |
| `UserDirectWrite()` | Neither config nor params | Children report through the parent |

```mermaid
flowchart TD
    A["core sends to a node"] --> B{"cloud_transport on the row"}
    B -- "mqtt (a parent, a direct device)" --> M["publish rainmaker/nodes/{id}/..."]
    B -- "bridge (a child)" --> C["publish rainmaker/nodes/{parent}--{suffix}/..."]
    C --> R["Rule A or B republishes to<br/>rainmaker/bridges/{parent}/children/..."]
    R --> P["parent receives on subscription 5 or 6"]
    B -- "bridge, a group control message" --> G["ErrNoToNode: the parent hears the group topic"]
```

## 4. Bridge `to_cloud` Control Protocol

### 4.1 Message Envelope

The bridge publishes on `rainmaker/bridges/<parent>/to_cloud`. Rule D hands it to `rmng-bridge-add-remove-child`, which dispatches on `event`.

```json
{
  "event": ["addChild"],
  "addChild": { "request_id": "<uuid>", "child_suffix": "A", "child_local_id": "0x00158D00012345AB" }
}
```

The Lambda answers on the parent's own `rainmaker/nodes/<parent>/from_cloud`:

```text
{
  "event": ["bridgeAck"],
  "bridgeAck": { "request_id": "<uuid>", "status": "success" | "error", "error": "<code>", "child_node_id": "<child>", "idempotent": true }
}
```

| Rule | Why |
|---|---|
| One `addChild` or `removeChild` per payload | `bridgeAck` is one object. Later ones in the same payload are ignored |
| Other event names are ignored | Logged at debug |
| No `event` array | The invocation fails and nothing is answered |
| `idempotent: true` | The child already existed (add) or was already gone (remove) |

### 4.2 Action: `add_child`

```mermaid
flowchart TD
    A["addChild"] --> B{"Payload is an object?"}
    B -- no --> E1["error invalid_payload"]
    B -- yes --> C{"child_suffix matches<br/>^[a-zA-Z0-9_]{1,32}$ ?"}
    C -- no --> E2["error invalid_suffix"]
    C -- yes --> D{"child_local_id given?"}
    D -- no --> E3["error missing_child_local_id"]
    D -- yes --> F["query rmng-bridge-children by parent"]
    F --> G{"A sibling has this child_local_id?"}
    G -- yes --> S1["success, existing child_node_id, idempotent"]
    G -- no --> H{"A sibling has this name?"}
    H -- yes --> E4["error child_suffix_in_use"]
    H -- no --> I{"Bridge in a group?"}
    I -- no --> E5["error bridge_not_associated"]
    I -- yes --> J["CreateThing with parent_node_id, child_local_id"]
    J -- fails --> E6["error thing_create_failed"]
    J --> K["put rmng-bridge-children row"]
    K -- fails --> E7["error db_write_failed, thing deleted"]
    K --> L["add the child to the bridge's group,<br/>cloud_transport bridge"]
    L -- fails --> E8["error group_assoc_failed, row and thing deleted"]
    L --> S2["success, child_node_id"]
```

| Fact | Why |
|---|---|
| The parent is `event.ThingName` | Rule D already checked the publisher's client id |
| Suffix allows no `-` | So a child name never holds a second `--` |
| One query serves both checks | The child count per bridge is bounded, so query and filter is cheap. No index needed |
| Group add | Writes the row, sets the thing's `group_id` attribute and publishes `getGroupInfo` to the child's `from_cloud`, which Rule A sends to the bridge |
| A failed read answers `internal_error` | The bridge can send the same request again |

### 4.3 Action: `remove_child`

```json
{ "event": ["removeChild"], "removeChild": { "request_id": "<uuid>", "child_node_id": "<parent>--A" } }
```

| Step | On failure |
|---|---|
| 1. `child_node_id` starts with `<parent>--` and has a suffix | `child_not_owned` |
| 2. `GetItem` on `rmng-bridge-children` | `internal_error`. No row: success, `idempotent` |
| 3. Read the bridge's group | `internal_error` |
| 4. If the bridge is in a group: the REMOVE NODE FROM GROUP FLOW ([node_assoc.md](node_assoc.md#remove-node-from-group-flow)), which queues `rmng-node-reset` for the child (triggers, schedules, time series, automations) | `group_disassoc_failed` |
| 5. Delete the thing | `teardown_failed` |
| 6. Delete the row | `teardown_failed` |
| 7. Success with `child_node_id` | |

### 4.4 No Other Actions in v1

Online state and parameters go straight to the child's shadow (§5.2). The control channel is only for what needs server-side work beyond a shadow write: adding and removing children.

## 5. Lifecycle

### 5.1 Child Discovery and Creation

```mermaid
sequenceDiagram
    autonumber
    participant B as Bridge
    participant D as Rule D
    participant L as rmng-bridge-add-remove-child
    participant T as rmng-bridge-children
    participant IoT as AWS IoT
    participant G as core group flow
    participant A as Rule A

    B->>D: rainmaker/bridges/{parent}/to_cloud addChild
    D->>L: client id equals topic(3), ThingName = parent
    L->>T: query siblings (idempotency, suffix in use)
    L->>G: read the bridge's group
    L->>IoT: CreateThing {parent}--{suffix}, no certificate
    L->>T: put the row
    L->>G: add the child to the group, cloud_transport bridge
    G->>A: getGroupInfo on rainmaker/nodes/{child}/from_cloud
    A->>B: rainmaker/bridges/{parent}/children/{child}/from_cloud
    B->>B: record the child's group and subgroups
    L->>B: bridgeAck on rainmaker/nodes/{parent}/from_cloud
```

Removing a child:

```mermaid
sequenceDiagram
    autonumber
    participant B as Bridge
    participant L as rmng-bridge-add-remove-child
    participant T as rmng-bridge-children
    participant G as core group flow
    participant R as rmng-node-reset
    participant IoT as AWS IoT

    B->>L: removeChild { child_node_id } through Rule D
    L->>L: child_node_id starts with {parent}--
    L->>T: GetItem. None: success, idempotent
    L->>G: remove the child from the bridge's group
    G->>R: async: wipe the child's triggers, schedules,<br/>time series, automations
    L->>IoT: DeleteThing
    L->>T: delete the row
    L->>B: bridgeAck success
```

### 5.2 Child Param Update (Device → Cloud)

```mermaid
sequenceDiagram
    autonumber
    participant C as Child
    participant B as Bridge
    participant S as AWS IoT shadow service
    participant R as core rules: iparams, time series, automations
    participant App as Phone app

    C->>B: state change on the side network
    B->>S: $aws/things/{child}/shadow/name/params-{groupID}/update<br/>{state: {reported: ...}}, QoS 1
    Note over B,S: Allowed by $aws/things/{self}--*/shadow/name/*/*.<br/>No accepted or rejected subscribe
    S->>R: .../update/documents, as for a direct device
    S-->>App: live update
    B->>S: .../shadow/name/iparams/update for online
```

| Fire and forget, because | |
|---|---|
| A stock shadow library subscribes per child to `/update/accepted` and `/update/rejected` | That passes 50 subscriptions at about 20 children. The count must stay fixed (§3.3.1) |
| The bridge is the only writer of a child's params shadow | Version-based concurrency is unnecessary |
| QoS 1 retries transient network failures | A rare shadow rejection heals on the next real change |
| Periodic full-state heartbeats were rejected | Shadow writes are billed. QoS 1 and normal traffic already cover recovery |

| Before each publish | |
|---|---|
| Payload | At most 8 KB, the shadow document limit |
| Shape | Well-formed JSON, `state.reported` an object |
| Rate | A scene can produce N writes at once: respect §3.8 |

The bridge's own shadows use the stock shadow library as normal.

### 5.3 Child Param Update (Cloud → Device)

```mermaid
sequenceDiagram
    autonumber
    participant S as App or core sender
    participant RB as Rule B
    participant B as Bridge
    participant C as Child

    S->>RB: rainmaker/nodes/{child}/user/params-{groupID}/params
    Note over S,RB: A core sender gets this topic from node.SendParams:<br/>the bridge transport publishes as mqtt does
    RB->>B: rainmaker/bridges/{parent}/children/{child}/user/params-{groupID}/params
    B->>B: take the child from the topic, check the shadow name is the child's (§6.7)
    B->>C: apply on the side network
```

### 5.4 Group Broadcast / Subgroup Control

```mermaid
sequenceDiagram
    autonumber
    participant App as App
    participant B as Bridge
    participant C as Children

    App->>B: rainmaker/nodes/groups/{groupID}/control (subscription 3)
    App->>B: or .../subgroups/{sgID}/control (subscription 4)
    B->>B: scope = group, or subgroup sgID
    alt scope is the group, or self is in sgID
        B->>B: apply to itself
    end
    loop each child in scope (group, or child is in sgID)
        B->>C: apply the keys matching its device type
    end
```

| Fact | Why |
|---|---|
| The bridge need not be in `<sgID>` | Subscription 4 is a wildcard, so a subgroup holding only children works |
| Subgroup sets | `self.subgroups` from `getGroupInfo` on subscription 1, each child's from its `getGroupInfo` on subscription 5 |
| Payload is keyed by device type ([group-control-feature.md](group-control-feature.md) §3.2) | Each device applies only its own type's keys |
| Authorisation is unchanged | The user's session policy decides which control topics they may publish. The bridge and its children share the group's trust boundary (§5.3 of group-control-feature.md) |
| No cloud fan-out | The bridge plugin installs no group control rules |

### 5.5 Child Added to / Removed from Subgroup

```mermaid
sequenceDiagram
    autonumber
    participant App as App
    participant G as core group handler
    participant A as Rule A
    participant B as Bridge

    App->>G: add or remove the child in a subgroup
    G->>G: update the child's row, move its shadow to the new name
    G->>A: getGroupInfo on rainmaker/nodes/{child}/from_cloud
    A->>B: rainmaker/bridges/{parent}/children/{child}/from_cloud
    B->>B: update its child to subgroup table
```

The child's own policy and group-control permissions do not matter: it never connects.

### 5.6 `getGroupInfo` for Children

Every `getGroupInfo` to a child, from a group change or a request, reaches the bridge through Rule A. The bridge updates its table of child to group and subgroups, and the child has no subscription to reconcile.

### 5.7 Bridge Restart / Re-Discovery (Idempotent)

A restarted bridge sends `addChild` again with the same `child_local_id`. The Lambda finds the row and returns the existing child, so the bridge need not persist suffixes: the cloud is the source of truth.

The subgroup APIs are in [group.md](group.md) ("Add Node to Subgroup", "Remove Node from Subgroup").

### 5.8 Bridge Disassociation / Group Move (Cascade Delete)

Core invokes `rmng-bridge-node-left-group-hook` when a node with the `bridge` role leaves a group.

| Trigger | Cascade? |
|---|---|
| `DELETE /v1/groups/{groupId}/nodes/{nodeId}` | Yes |
| Association into a new group (a move is removal plus add) | Yes |
| The bridge announces a factory reset (`node_reset`) | Yes |
| First association | No: there is no old group. The hook also ignores an event with no `old_group_id` |
| A child removed | No: the `bridge` transport lists only `node-disconnected` |

```mermaid
sequenceDiagram
    autonumber
    participant U as User or bridge
    participant Core as core group flow
    participant H as rmng-bridge-node-left-group-hook
    participant T as rmng-bridge-children
    participant G as core group functions
    participant IoT as AWS IoT
    participant R as rmng-node-reset

    U->>Core: remove, move or node_reset of the bridge
    Core->>Core: remove the bridge's row, queue its data reset
    Core->>H: async invoke node-left-group { node_id, roles, old_group_id }
    H->>H: read the bridge's session, and stop when a newer one replaced it
    H->>T: query children by parent
    par each child, in parallel
        H->>G: remove from old_group_id, notify Alexa and Google Home
        H->>IoT: DeleteThing (already gone is fine)
        H->>T: delete the row
    end
    H->>R: one async reset for every removed child
```

| Fact | Why |
|---|---|
| The event carries `old_group_id` | The bridge's row is already gone when the hook runs |
| Per-child failures are logged and the fan-out continues | The user action already happened. A partial cleanup leaks rows and things rather than failing it |
| The hook grants itself only `GroupGet`, `GroupListSubEntities` and `GroupEditNodes` on the group | A wildcard would lift a secondary user past their primary's limits |
| Asynchronous | A bridge's child count is unbounded |
| Every child's triggers, schedules, time series and automations are wiped | By choice: children are tied to the bridge's group and found again fresh after a move |

After the cascade the bridge joins its new group, or none. It finds its children again on the side network and adds them with `addChild`.

#### Bridge demotion on re-claim

A re-claim replaces `roles` with the claim's ([assisted-claiming.md §3.6](assisted-claiming.md)). A bridge re-claimed without `bridge` loses its children, since nothing serves them and the presence cascade (§5.10) runs only for the role.

```mermaid
sequenceDiagram
    autonumber
    participant Cl as core claim handler
    participant H as rmng-bridge-node-roles-changed-hook
    participant G as core group functions
    participant T as rmng-bridge-children

    Cl->>Cl: swap certificate, write the new roles on record and row
    Cl->>H: async invoke node-roles-changed { node_id, cloud_transport, roles: lost }
    H->>G: read the node's current group (a re-claim does not move it)
    H->>T: query children, then the same fan-out as above against that group
```

| Fact | Why |
|---|---|
| Core never checks for `bridge` | It tells each role the node lost |
| The hook needs no type check | Only bridges have children. For any other node it finds none |
| The demoted node keeps its group and its own data | If re-claimed as a bridge later, its children are added fresh |
| A bulk update never changes `roles` | So it never demotes |

### 5.9 Child Schedule / Trigger Version Sync on Bridge Reconnect

```mermaid
sequenceDiagram
    autonumber
    participant B as Bridge
    participant H as core publish input handler<br/>(node_to_cloud_rule)
    participant A as Rule A
    participant C as Child

    B->>H: rainmaker/nodes/{child}/to_cloud { event: [getSchedVer] }
    H->>A: rainmaker/nodes/{child}/from_cloud { getSchedVer: { version } }
    A->>B: rainmaker/bridges/{parent}/children/{child}/from_cloud
    alt version differs from the cached one
        B->>H: { event: [getSchedDetails] } on the child's to_cloud
        H->>A: details on the child's from_cloud
        A->>B: rewritten details
        B->>C: push the schedule on the side network
    end
    Note over B,H: Triggers repeat this with getTriggerVer and getTriggerDetails
```

| Fact | Why |
|---|---|
| Online updates need no polling | `ScheduleService.Put` sends details on the child's `from_cloud`, which Rule A delivers. This flow recovers changes made while the bridge was offline |
| No Lambda change | The handler trusts `thing_name = topic(3)`. The `<self>--*` grant guarantees it is one of the bridge's children |
| The bridge persists child to schedule and trigger versions | It skips the details round trip when versions match. Without it, one extra round trip per child per reconnect |
| One `getSchedVer` and one `getTriggerVer` per child | A 2N burst: spread it (§3.8) |

### 5.10 Bridge Disconnect (Online State Cascade)

```mermaid
sequenceDiagram
    autonumber
    participant P as AWS IoT presence
    participant Conn as rmng-node-conn
    participant H as rmng-bridge-node-disconnected-hook
    participant T as rmng-bridge-children
    participant S as child shadows

    P->>Conn: $aws/events/presence/disconnected/{parent}
    Conn->>Conn: drop a stale session. Write the parent offline
    Conn->>Conn: roles from the group row, else the record
    Conn->>H: async invoke node-disconnected { node_id, roles, presence event }
    H->>T: query children by parent
    par up to 10 at a time
        H->>S: params shadow: online=false with the disconnect details
        H->>S: iparams: the same
    end
```

| Fact | Why |
|---|---|
| The children carry the bridge's disconnect timing | They are offline because their bridge dropped |
| A failed read or child write is returned, so Lambda retries it | The writes are repeatable, and the session check keeps a late retry from marking the children of a reconnected bridge offline |
| The reverse is not automatic | On reconnect the bridge rechecks each child and writes `online=true` to `$aws/things/<child>/shadow/name/iparams/update`. A per-N burst (§3.8) |

## 6. Security Analysis

| § | Property | Enforced by | How |
|---|---|---|---|
| 6.1 | A bridge cannot reach another bridge's children, control channel or child shadows | IoT policy | Every bridge statement is pinned to `${iot:Connection.Thing.ThingName}` |
| 6.2 | A bridge cannot add or remove children for another bridge | Rule D | `clientid() = topic(3)`. AWS IoT refuses a connection with another thing's client id |
| 6.3 | A bridge writes only its own children's shadows | IoT policy | `$aws/things/<self>--*/...`. The naming rules (§3.1) make `<self>--*` match only things `<self>` added. Relaxing them breaks this |
| 6.4 | A child has no credential to leak | Design | All its traffic uses the bridge's authenticated session |
| 6.5 | App users need no new grants | Session policy | `rainmaker*nodes/*/user/params-<groupID>*/*`, or `params-<groupID>*<sgID>*/*` for a subgroup share, already covers child unicast. The app never uses the bridge topics |
| 6.6 | `addChild` spam | Nothing yet | No per-bridge cap and no rate limit in v1 |
| 6.7 | Cross-subgroup isolation in one group | Bridge firmware | As for direct devices ([group-control-feature.md](group-control-feature.md#53-cross-subgroup-isolation-within-the-same-home-enforced-at-firmware-layer)) |

| Gap | Detail |
|---|---|
| The session grant restricts the shadow segment, not the node | A direct device is safe: it subscribes only to its exact shadow name. Rule B republishes any `rainmaker/nodes/<bridge>--<child>/user/+/params` unchanged, so a subgroup-only user can address a child in another subgroup by using their own shadow name |
| The bridge must drop such a message | It checks `<shadow_name>` on `.../children/<child>/user/<shadow_name>/params` against the child's current name |
| **Not yet enforced** | The firmware's `__cb_params` (`components/esp_rmaker_neo/src/bridge/bridge_subscriber.c`) ignores `shadow_name`. A subgroup-only user can control a child outside their subgroup |
| Proposed `addChild` limits | Per-parent rate limits (for example 10/s, 1000 in 24 h), configurable per SKU. An alarm on rows per `parent_node_id`. A per-SKU child cap |

## 7. What Does Not Change

| Component | Why |
|---|---|
| Node registration | Bridges register as other nodes. Children skip registration |
| `challenge_response` association | Used by bridges. Children are created by `addChild` |
| `rmng-group-node-assoc` | Children are normal rows |
| User-group mapping and sharing | Children are shared through the existing flow |
| Session policy generation | The standard `rainmaker/nodes/*/...` shape covers children |
| Group control topics | The bridge subscribes as usual and dispatches locally |
| `getGroupInfo` payload | Unchanged. Rule A rewrites the topic only |
| `rmng-node-reset` | Called for children in a cascade, no schema change |
| Shadow naming `params-<groupID>[-<sg1>...]` | Reused for children |
| Triggers, schedules, automations, time series | All work server-side on the child's shadow and node id |
| App topics | Same as a direct device. `GET /v1/groups` reports a child's `cloud_transport` `bridge` and `transports` `["bridge"]` |

## 8. Out of Scope (v1)

| § | Not supported for children | Why | Way forward |
|---|---|---|---|
| 8.1 | AWS IoT Jobs | A job on a child stays `QUEUED`: the bridge never sees it. The job-create admin API must refuse things with `parent_node_id`, and the admin UI must hide them | Two more rules for `$aws/things/<child>/jobs/*`, both ways, and two more policy statements |
| 8.2 | OTA for children | The bridge vendor handles side-network OTA. The app and admin UI should say "Firmware updates for this device are managed by its bridge." | Works once Jobs land and the firmware speaks Jobs for children |
| 8.3 | Fleet Indexing | `connectivity.connected` is always `false`. List children from `rmng-bridge-children` and the group rows, and filter `parent_node_id` out of Fleet Index lists | Index `iparams` and treat `iparams.online` as the source |
| 8.4 | Membership in the cloud-anchored Matter fabric | The cloud has no key or attestation for a child, so no NOC, no `root_ca` leaf and no `nocsr_elements` | None planned |
| 8.5 | Secure Tunneling, Device Defender, Fleet Provisioning | No session, no traffic, no provisioning event | — |
| 8.6 | A per-bridge child cap | None in v1 | A per-SKU cap needs no data model change |

| Matter and bridges | |
|---|---|
| A child may be a Matter device on the bridge's own network | The bridge may run a local fabric and map clusters to RainMaker params. The cloud sees a normal child |
| Any side-network protocol is the same to the cloud | Matter, Zigbee, Z-Wave, Thread, BLE-mesh and RF change no schema, API or topic |
| The bridge itself may join the cloud-anchored fabric | Through `challenge_response` or `nocsr_elements` in a Matter-capable group ([node_assoc.md](node_assoc.md)). Its local fabric is separate |

## 9. Topic Reference Summary

| Topic | Direction | Notes |
|---|---|---|
| `rainmaker/nodes/<parent>/from_cloud` | cloud → bridge | Its own, and every `bridgeAck` |
| `rainmaker/nodes/<parent>/user/params-<groupID>[-<sg>...]/params` | cloud → bridge | Its own unicast |
| `rainmaker/nodes/groups/<groupID>/control` | app → members | Subscription 3 |
| `rainmaker/nodes/groups/<groupID>/subgroups/<sgID>/control` | app → members | Subscription 4 |
| `rainmaker/bridges/<parent>/to_cloud` | bridge → cloud | Rule D. Basic Ingest form: `$aws/rules/bridge_to_cloud_rule/rainmaker/bridges/<parent>/to_cloud` |
| `rainmaker/bridges/<parent>/children/<child>/from_cloud` | cloud → bridge | From Rule A, subscription 5 |
| `rainmaker/bridges/<parent>/children/<child>/user/<shadow_name>/params` | cloud → bridge | From Rule B, subscription 6 |
| `$aws/things/<child>/shadow/name/<shadow_name>/update` | bridge → cloud | QoS 1, fire and forget |
| `rainmaker/nodes/<child>/from_cloud` | cloud → child | Always moved by Rule A |
| `rainmaker/nodes/<child>/user/params-<groupID>[-...]/params` | cloud → child | Always moved by Rule B |
| `rainmaker/nodes/<child>/to_cloud` | bridge → cloud | `getSchedVer` and others (§5.9) |
| `rainmaker/nodes/<child>/ts/<key>` | bridge → cloud | `node_ts_rule` |
| `rainmaker/nodes/<child>/notify/<topic_suffix>` | bridge → cloud | `node_notify_rule` |

## 10. FAQs

**Can a child get its own certificate later?**
Not in v1. Remove it from the bridge and register it as a direct device.

**Can two bridges share a child?**
No. The table row and the name prefix tie a child to one parent.

**What if a child name collides with an existing thing?**
`CreateThing` fails and the bridge gets `thing_create_failed`. Foreign collisions cannot happen: the name starts with the bridge's id, which no other node may extend.

A leftover child of the same bridge is caught by the `child_local_id` and name checks first.

**What happens to a child's automations when the bridge moves?**
The cascade deletes them. After discovery in the new group the child starts fresh, by design.

**Can a user share one child without the bridge?**
Yes. Put the child in a subgroup and share that subgroup.

**Must the bridge request `getGroupInfo` for each child at startup?**
No: it keeps child to group and subgroups locally. It may request one per child to refresh, and the reply comes back through Rule A.

**How long can `child_local_id` be?**
Bounded by DynamoDB's attribute size. Side-network ids are short: a Zigbee EUI-64 is 8 bytes.

**Why a double hyphen?**
A single `-` is common in thing names; `--` almost never appears. It lets Rules A and B filter with `indexof(topic(3), '--') >= 0` and find the parent with `substring`, with no lookup.

## 11. Deployment and upgrade

The bridge is an optional stack group (`bridge` in `cdk/Stackfile.yaml`), built by `cdk/apps/bridge.py` and deployed with `make deploy-bridge`.

| Stack | Holds |
|---|---|
| `rmng-bridge-base` | The `rmng-bridge-children` table and the `rmng-bridge-policy` IoT policy |
| `rmng-bridge-core` | The Lambdas and Rules A, B and D. It names base's resources directly, with no CloudFormation cross-stack reference, so base deploys first |

Hook Lambdas are named `rmng-bridge-<hook>-hook` and invoked by core's `hooks` package ([Lifecycle hooks](node_params_messaging.md#lifecycle-hooks)). Core invokes every hook of a role by name and skips one that is not deployed.

| Lambda | Invoked by | Reached through |
|---|---|---|
| `rmng-bridge-node-disconnected-hook` | `rmng-node-conn`, async, when a bridge's current session ends | The parent's `bridge` role |
| `rmng-bridge-node-left-group-hook` (cascade delete) | Core group flows, async, on removal, move or reset | The parent's `bridge` role |
| `rmng-bridge-node-roles-changed-hook` (demote cascade) | Claim handler, async, when a re-claim drops `bridge` | The parent's `bridge` role |
| `rmng-bridge-add-remove-child` | `bridge_to_cloud_rule` | — |

| Lambda | IAM grants |
|---|---|
| `rmng-bridge-add-remove-child` | `rmng-bridge-children`: Put, Get, Query, Delete. `rmng-group-node-assoc` and its node-id index: Put, Get, Query, Delete. `iot:CreateThing`, `DeleteThing`, `DescribeThing`, `UpdateThing` on `thing/*`. `iot:Publish` on `rainmaker/nodes/*/from_cloud`. Invoke `rmng-node-reset` |
| Left-group and roles-changed hooks | `rmng-bridge-children` and `rmng-group-node-assoc` (with node-id index): Put, Get, Query, Delete. `iot:DeleteThing`, `DescribeThing`. Invoke `rmng-node-reset` |
| Disconnected hook | `Query` on `rmng-bridge-children`, `rmng-group-node-assoc` and its node-id index. `iot:UpdateThingShadow` on `thing/*` |
| Rules A and B | `iot:Publish` on their output topics only |

| Name rule | Why |
|---|---|
| The hook names are pinned, imported from core's constants | A Lambda under another name makes core's invoke miss, and the cascade silently does nothing |

### Upgrading from the single `rmng-bridge` stack

Older deployments own everything in one stack named `rmng-bridge`. CloudFormation allows one owning stack per resource, so `rmng-bridge-base` fails with `already exists in stack .../rmng-bridge` until that stack is gone.

```bash
# 1. Retire the pre-split stack. This deletes the bridge-children table with it:
#    existing parent/child rows are lost and children must be re-added.
aws cloudformation delete-stack --stack-name rmng-bridge --region <region>
aws cloudformation wait stack-delete-complete --stack-name rmng-bridge --region <region>

# 2. Its Lambdas leave unmanaged log groups behind, which the new stack declares
#    as CloudFormation resources and so cannot create over. Clear only the ones
#    the new templates name: point the script at this group's output directory,
#    never at a shared cdk.out holding other groups' templates.
make synth-bridge
python3 scripts/delete_unmanaged_lambda_log_groups.py cdk/cdk.out.bridge --region <region>   # dry run
python3 scripts/delete_unmanaged_lambda_log_groups.py cdk/cdk.out.bridge --region <region> --apply --yes

# 3. Deploy the split stacks, then core.
make deploy-bridge
make deploy-rmng
```

Step 1 also removes `rmng-bridge-policy`, so existing bridges lose their permissions until re-registered. Registration attaches the policy again for the `bridge` role.
