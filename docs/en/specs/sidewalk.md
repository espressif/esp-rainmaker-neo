# Amazon Sidewalk

## 1. Overview

A Sidewalk device has no network of its own. It transmits to any Amazon Echo or Ring device in range, which forwards the message through Amazon's Sidewalk network into an AWS account.

| | |
|---|---|
| Coverage | United States, Canada and Mexico. AWS exposes it in `us-east-1` only |
| Regions | Only the Sidewalk resources are pinned to `us-east-1`. The backend stays in its own region, as the Alexa and SmartThings stacks do |
| Bandwidth | 19 bytes on the long-range link, 200 over FSK, 255 over Bluetooth. The device does not pick the link for a message |
| Connection | None. The node cannot publish its shadow, subscribe to a to-node topic or answer on the control channel. The cloud writes its shadow and encodes its to-node messages |
| Packaging | One [plugin transport](node_params_messaging.md#transports), deployed as one optional stack group with two stacks (§3.2). No table of its own |
| Payload | RainMaker CBOR Codec v1 (§4): booleans, integers, floats and string enums. Free-form strings, objects and arrays go to the shadow. A message larger than one frame is refused both ways |
| Notifications | None. A from-node message sends no push, Alexa change report, Google Home or SmartThings update. The app sees the change on its live subscription |

| Who | Does |
|---|---|
| Phone app | Sets the device up over Bluetooth, then controls it through the cloud |
| Alexa, Google Home, SmartThings, automations, MCP agent | Send to-node messages and read state through core. Only the topic core picks changes |
| Operator | Mints the claiming CA and moves to a new device profile when one runs out (§2) |

### Key design decisions

| Decision | Why | Section |
|---|---|---|
| The phone app carries the node configuration, not the radio | It is 7–8 KB. The app is on Bluetooth during setup, reads it and uploads it in one request. Nothing is reassembled in the cloud | §7 |
| The app forwards the configuration exactly as the device produced it | The stored copy is what the device would publish over Wi-Fi, so the rest of the platform treats it as an ordinary node | §7 |
| A RainMaker certificate over the Sidewalk key, and no IoT policy | Association runs the normal certificate path. The device never connects, so it needs no policy | §5, §6 |
| The node record, not the node id, says what kind of node it is | A node id outlives a firmware change and is shared with Wi-Fi claiming, so a transport in it could go stale | §13 |
| To-node messages go on Sidewalk's own topic | AWS IoT bills a rule for every message matching its topic filter, whatever its `WHERE` says. On Sidewalk's topic no other node's traffic reaches the rule | §9 |
| Core reaches the plugin by the node's cloud transport, never by import | The one lifecycle hook is a Lambda named after the transport. Association needs no hook: the transport is in the certificate | §7 |
| Parameters travel in RainMaker CBOR Codec v1 | Any one or two parameters fit 19 bytes | §4 |
| The cloud writes the parameters the device never acts on | The device only echoes a friendly name, and the codec carries no free-form strings | §9 |
| One function on the from-node path, no queue | Rule SQL cannot resolve a wireless device id to a node. A Sidewalk fleet cannot surge the way a Wi-Fi fleet does after an outage | §8 |
| AWS resolves the position of every device, and the user's consent gates it | The device sends radio data only. The claim turns positioning on for every device, so location needs nothing set up per device. Positions come to a location destination of their own, so they are routed, retried and observed apart from frames and stamped with the time AWS gives them | §8.6 |
| One client change: publish on `rainmaker_sidewalk/...` when `cloud_transport` is `sidewalk` | The payload and shadow name stay the same. Only the first topic level changes | §9 |

## 2. Pre-requisites

| What | Detail |
|---|---|
| Region | AWS IoT Core for Amazon Sidewalk runs only in `us-east-1` (docs.sidewalk.amazon, *Sidewalk Gateways*). The backend does not have to be there |
| Device profile | One prototype profile per deployment. The wireless stack keeps the profile SSM names, else uses the highest-numbered `<prefix>sidewalk-profile-<region>-N`, else creates `<prefix>sidewalk-profile-<region>-1`, then writes its id to SSM |
| Why a custom resource | CloudFormation's `AWS::IoTWireless::DeviceProfile` models LoRaWAN only. CloudFormation runs the custom resource only when its properties change, so a deleted parameter stays deleted until set by hand |
| Profile allowance | A created profile is a prototype: its key signs at most 1,000 devices. A stack delete never deletes it. A production deployment sets its own profile id in SSM, which is kept |
| IoT Wireless destinations | Created by the wireless stack in `us-east-1`, one for frames and one for positions. Each publishes through Basic Ingest straight to its rule, with a role IoT Wireless assumes |
| Claim group, deployed first | The claim reserves node ids in `rmng-claim-base` and signs with the CA key that stack creates. Run `make deploy-claim` before `make deploy-sidewalk`. Without it `rmng-sidewalk-core` fails to deploy |
| Claiming CA, set up once | Minted through `POST /v1/admin/claiming/ca` ([Assisted Claiming](assisted-claiming.md)). Until then every claim answers 500 before it changes anything. The CA's leaf subject and validity apply here too |
| No pre-existing node | Claiming creates the node and assigns its id. Group membership follows from association |

| SSM parameter | Type | Region | Read by |
|---|---|---|---|
| `/rmng/sidewalk/device-profile-id` | `String`: the profile new devices are minted against | The deployment's region, not `us-east-1` | The claim, cached for 5 minutes |

> **When a profile runs out.** Create `<prefix>sidewalk-profile-<region>-2` (and so on) and set its id in the parameter. Claims use it within 5 minutes with no deploy.
>
> Devices already minted keep their old profile, which must never be deleted.

## 3. Architecture

### 3.1 External view

```mermaid
flowchart LR
    User(["User"]) --> App["Phone app"]
    Op(["Operator"]) -->|"claiming CA"| Neo
    App -->|"Bluetooth, setup only"| Dev["Sidewalk device"]
    Dev -->|"radio: long-range, FSK or Bluetooth"| GW["Amazon Echo or Ring device"]
    GW --> Net["Amazon Sidewalk network"]
    Net -->|"from-node message"| IW["AWS IoT Wireless, us-east-1"]
    IW -->|"to-node message, queued until the device listens"| Net
    Net --> GW
    GW --> Dev
    IW -->|"from-node message on the destination topic"| Neo["ESP RainMaker Neo cloud"]
    Neo -->|"create and read wireless device, send data"| IW
    App -->|"REST: claim, association, config"| Neo
    App -->|"MQTT: to-node message on rainmaker_sidewalk"| Neo
    Neo -->|"shadow updates on the app subscription"| App
    VA["Alexa, Google Home, SmartThings, automations, MCP agent"] -->|"to-node messages and state reads"| Neo
```

| Fact | Why |
|---|---|
| Setup is local, over Bluetooth | After setup the radio belongs to the network |
| Only the from-node half is cross-region | A destination and its rule are region-local. The from-node and location functions run in `us-east-1` and write the shadow in the deployment's region |
| Claim and send run in the deployment's region | They are ordinary IoT Wireless API calls with the region set |
| The wireless device is not bound to the IoT thing | The two are in different regions. The node id travels as a tag on the wireless device instead |

### 3.2 Internal view

```mermaid
flowchart LR
    subgraph Senders
        AppS["Phone app"]
        Core["Core senders: Alexa, Google Home,<br/>SmartThings, automations, MCP"]
    end
    subgraph REG["Deployment region"]
        API["API Gateway /v1"]
        Claim["rmng-sidewalk-claim"]
        Verify["core: node-assoc verify"]
        Cfg["core: PUT .../config"]
        Hook["rmng-sidewalk-node-config-uploaded-hook"]
        PRule["IoT rule: sidewalk_params_rule"]
        GRule["IoT rules: sidewalk_group_control_rule,<br/>sidewalk_subgroup_control_rule"]
        GC["core: rmng-group-control"]
        ToNode["rmng-sidewalk-to-node"]
        Conn["core: rmng-node-conn"]
        Resv[("claim reservations, rmng-claim-base")]
        Nodes[("rmng-nodes")]
        Rows[("rmng-group-node-assoc<br/>index rmng-group-node-assoc-by-alias-sidewalk")]
        Cert["IoT thing and certificate, no policy"]
        Sh["params and iparams shadows"]
    end
    subgraph USE1["us-east-1"]
        IW["IoT Wireless: device profile,<br/>wireless devices tagged rmng_deployment"]
        Dest["destination rmng-sidewalk-wireless-{region}"]
        FRule["IoT rule: sidewalk_from_node_{region}"]
        From["rmng-sidewalk-from-node-{region}"]
        LDest["destination rmng-sidewalk-location-{region}"]
        LRule["IoT rule: sidewalk_location_{region}"]
        Loc["rmng-sidewalk-location-{region}"]
    end
    AppS -->|"POST /v1/sidewalk/claim"| API --> Claim
    Claim --> Resv
    Claim -->|"cloud_transport, alias_sidewalk"| Nodes
    Claim -->|"alias_sidewalk"| Rows
    Claim -->|"issue, attach, retire"| Cert
    Claim -->|"create, read"| IW
    AppS -->|"verify"| Verify
    Verify -->|"ListThingPrincipals"| Cert
    Verify -->|"cloud_transport sidewalk"| Rows
    AppS -->|"config"| Cfg
    Cfg --> Nodes
    Cfg -->|"async invoke"| Hook
    Hook --> Rows
    Hook -->|"online, tags"| Sh
    Hook -->|"connected event"| Conn
    AppS -->|"publish rainmaker_sidewalk/..."| PRule
    Core -->|"node.SendParams publishes"| PRule
    AppS -->|"group control topic"| GRule
    PRule --> ToNode
    GRule --> GC
    GC -->|"async invoke per member"| ToNode
    ToNode --> Rows
    ToNode --> Nodes
    ToNode -->|"SendDataToWirelessDevice"| IW
    ToNode -->|"shadow half"| Sh
    IW --> Dest -->|"Basic Ingest"| FRule --> From
    From -->|"by alias_sidewalk"| Rows
    From -->|"config"| Nodes
    From -->|"params, sidewalk.sent_at, online"| Sh
    IW --> LDest -->|"Basic Ingest"| LRule --> Loc
    Loc -->|"by alias_sidewalk"| Rows
    Loc -->|"config"| Nodes
    Loc -->|"consent read; position, online"| Sh
```

| Stack | Region | Holds |
|---|---|---|
| `rmng-sidewalk-core` | Deployment's | `POST /v1/sidewalk/claim` and `rmng-sidewalk-claim` on the shared API. Core's shared plugin resources: `rmng-sidewalk-node-config-uploaded-hook`, `sidewalk_params_rule` with `rmng-sidewalk-to-node`, the two control rules, and the index `rmng-group-node-assoc-by-alias-sidewalk`. No from_cloud rule |
| `rmng-sidewalk-wireless-<region>` | `us-east-1` | The from-node and location destinations and their roles, the rule and error log group behind each, `rmng-sidewalk-from-node-<region>` and `rmng-sidewalk-location-<region>`, the device profile custom resource. Takes the deployment's region as the `RmngRegion` stack parameter, as `rmng-alexa-core` and `rmng-st-core` do |

A deployment without the group creates no Sidewalk resources.

### 3.3 Setup sequence

Drawn from the app's side. §5–§7 describe each cloud step.

```mermaid
sequenceDiagram
    autonumber
    participant App as Phone app
    participant Dev as Device
    participant Cloud as Neo cloud
    participant AWS as AWS IoT Wireless

    Note over Dev: Provisioning mode. Bluetooth belongs to the app,<br/>the Sidewalk stack is not started
    App->>Dev: connect over Bluetooth, read MAC address
    loop configuration frames
        App->>Dev: read one frame
        Dev-->>App: sequence, total, bytes
    end
    App->>App: cache the configuration
    Note over App: No node id or group yet, so no upload yet
    App->>Cloud: POST /v1/sidewalk/claim { mac_addr }
    Cloud->>AWS: reuse or mint the wireless device (§5)
    Cloud-->>App: 200 { node_id, mfg_binary_b64, certificate, ca_certificate }
    App->>Dev: write manufacturing binary, then node id (raw bytes, two partitions)
    App->>Dev: write certificate and CA certificate
    Note over Dev: Deferred-commit write: no restart here
    App->>Cloud: POST /v1/groups/{groupId}/node-assoc-requests
    Cloud-->>App: 201 { request_id, challenge }
    App->>Dev: challenge
    Dev-->>App: P-256 signature
    App->>Cloud: POST .../{requestId}/verify { node_id, challenge_response }
    Cloud-->>App: 200, node in the group with transport sidewalk (§6)
    App->>Dev: write the timezone
    App->>Cloud: PUT /v1/groups/{groupId}/nodes/{nodeId}/config
    Cloud-->>App: 200, node renderable (§7)
    App->>Cloud: write the timezone to the node's params
    App->>Dev: setup complete
    Dev->>Dev: commit and restart
    Note over Dev: Joined Sidewalk. No local channel is left
```

| Rule | Why |
|---|---|
| Everything local happens in one Bluetooth session, restart last | After the restart the Sidewalk stack owns the radio. An interruption before it means setting up again, not a lost device |
| Association and upload come before the restart | Doing them after would need a local channel beside the Sidewalk link, which is harder |
| The app caches configuration, node id and group id together | The cache must survive the app being closed. Before the restart it is a retry path; from the restart on it is the only source |

### 3.4 Device requirements

| Step | Requirement |
|---|---|
| Provisioning mode | Bluetooth belongs to the app and the Sidewalk stack is not started |
| Configuration read | Serialised when provisioning begins. Read in frames of sequence, total and bytes: about 17 frames for 7–8 KB |
| Credential write | Manufacturing binary and node id, raw bytes, two endpoints, two partitions. **Deferred commit**: no restart. `sid_pal_mfg_store_write()` is a failure stub on ESP32, so the write goes to the partition directly |
| Certificate write | Certificate and CA certificate from the claim. Not needed for signing |
| Signing | SHA-256 of the challenge, signed with the Sidewalk P-256 key from the manufacturing store. ECDSA, ASN.1 DER, passed hex-encoded as a Wi-Fi node does |
| Timezone write, params read | The app writes the timezone, then reads `{ device: { param: value } }`. A timezone never travels on the radio, so the app also writes it to the node's params after the config upload, as any user write of the param. The cloud keeps it in the shadow, where recording timeseries points reads it |
| Location | Optional. Every device has AWS positioning on from its claim (§8.6); a node whose config declares the Location service gets the positions. It keeps the user's consent, true from the factory, and sends no location without it. It reports the consent each time it changes (§8.6) |
| Setup complete | The device commits and restarts into Sidewalk |
| Manufacturing store version | The cloud packs version 8. Firmware must accept it |
| Parameter codes | Append-only across firmware revisions where possible (§4) |

| Power loss | Result |
|---|---|
| Between credential write and node id write | No node id, so the device is set up again. The other order would look provisioned with bad credentials |
| Before *setup complete* | The store arrives as one image. The platform fails closed on an incomplete one: `MFG RESULT: FAIL … device will not join Sidewalk` |
| So | A device on the network always has a complete store. The open risk is the restart, which the app's cache covers |

## 4. Parameter encoding

Shared by from-node (§8) and to-node (§9). A frame is a bare CBOR map from a one-byte id to the value, with no header byte.

| Parameter | On the radio |
|---|---|
| Boolean | `F4` / `F5`. `Switch 1.Power` at code 1 set true is `A1 01 F5`, 3 bytes |
| Integer | CBOR integer, shortest form, up to 32 bits of either sign |
| Float | CBOR half precision, both ways |
| String enum (non-empty `valid_strs`) | Its index in `valid_strs`. A to-node message must name an entry exactly |
| Name, free-form string, object, array | Never. The cloud writes the friendly name to the shadow itself |

A `data_type` is read only in lowercase, as firmware writes it. A configuration with another spelling, such as `Bool`, builds no key table, so the node cannot be controlled.

| Id rule | Detail |
|---|---|
| Source | The parameter's `code` in the node configuration, numbered 1, 2, 3 … over devices then services. A code may be a string. Nothing is hashed |
| Cost | An id of 0–23 costs one byte, above 23 two. A long-range frame holds nine booleans with ids 0–23, six above 23 |
| No code | The parameter never travels. A to-node write of it is refused. A from-node frame with only unknown ids is refused whole |
| Code on a non-travelling type | Ignored. A Name keeps its metadata handling either way |

| Firmware's rule | Why |
|---|---|
| Codes run in configuration order from 1 | Unique by construction, and the first 23 cost one byte |
| Codes stay append-only | The cloud keeps the configuration stored at setup. A moved code writes the wrong parameter |
| A code is 0–255 | The codec's id is one byte. Out of range on a travelling parameter refuses the node |

The upload route does not check codes. The config hook does (§7).

## 5. Claim

The claim mints or reuses the wireless device, packs the manufacturing binary and issues the node certificate.

| Why | Detail |
|---|---|
| A wireless device and a manufacturing store | Without them the device cannot join the network |
| A RainMaker certificate | So association runs the normal certificate path |
| Credentials before association | The device signs the challenge with its P-256 key, which arrives in the binary |
| A packed binary, not loose keys | The binary is the firmware's format: 35 tagged values (serial number, Ed25519 and P-256 private keys, attestation, product, manufacturer and Amazon chains), as Amazon's `sid_provision` writes it. The cloud packs once; the app writes bytes it does not read |
| A random node id, not one derived from the serial number | A from-node message carries the wireless device id, never the serial number. A 32-byte serial gives a 68-character id, and truncating it brings back the Matter id collision. The reservation gives idempotency |

### 5.1 Claim sequence

```mermaid
sequenceDiagram
    autonumber
    participant App as Phone app
    participant C as rmng-sidewalk-claim
    participant R as claim reservations
    participant N as rmng-nodes
    participant IoT as AWS IoT
    participant IW as IoT Wireless (us-east-1)
    participant Row as rmng-group-node-assoc

    App->>C: POST /v1/sidewalk/claim { mac_addr }
    par in parallel, nothing changes and no quota is spent until both succeed
        C->>IW: GetDeviceProfile and check it (unusable: 503)
        C->>C: load claiming CA and leaf profile (none: 500)
    end
    C->>R: reserve (caller, MAC) to node id. A repeat counts nothing
    C->>N: consistent read of the record
    alt record on mqtt, or no record
        C->>IoT: deactivate and detach every certificate on the thing (role held: 403 first)
    end
    C->>N: conditional write cloud_transport sidewalk (another plugin or a role: 403, changed since read: 503)
    alt alias_sidewalk names a device AWS still has, with its profile
        C->>IW: GetWirelessDevice
        opt positioning off, or not to the location destination
            C->>IW: UpdateWirelessDevice, positioning on (fails: 429, 502 or 503)
        end
        C->>IoT: CreateThing (an existing thing is fine)
    else no device, or AWS lost it or its profile
        C->>IoT: CreateThing first, so a failure spends nothing
        C->>N: consistent re-read. Another claim named a device: reuse it
        C->>IW: CreateWirelessDevice, positioning on, tags ManagedBy, node_id, rmng_deployment
        C->>N: set alias_sidewalk if still empty or still the lost one
        Note over C,N: First recorded wins. A loser deletes its own device and reuses the winner's
        C->>IW: GetWirelessDevice
    end
    C->>Row: copy the alias when the row is on sidewalk (fails: 500)
    C->>C: pack the binary with the device's profile, extract the P-256 key
    par
        C->>IoT: list the thing's certificates
        C->>C: sign: CN node id, description sidewalk
    end
    C->>IoT: RegisterCertificateWithoutCA
    C->>N: consistent read. Moved by a Wi-Fi claim since: 503
    C->>IoT: attach with no policy, then retire the listed ones
    C->>R: record the CA id (a failure is logged)
    C-->>App: 200 { node_id, mfg_binary_b64, certificate, ca_certificate }
```

| Step rule | Why |
|---|---|
| Reserve first | The reservation counts the caller's allowance: their quota override when an admin set one, else the configured quota. A caller with none left cannot drive the rest |
| Profile, CA and record before any change | A misconfigured deployment leaves the node as it was and spends no signature |
| Retire old certificates before the transport changes | Association can no longer verify the old Wi-Fi key. A node holding a role is refused before this, so it keeps working |
| Thing before mint | A failure there spends nothing |
| Re-read just before mint | A device another claim named meanwhile is reused, not minted again |
| Name the device right after the create | A retry reuses it. From here on a failure keeps the device |
| Positioning at every claim | A device is minted with it, and a reused one without it, or positioning elsewhere, is updated, so a device minted earlier gets it at its next claim. A failed update fails the claim, and a retry finishes it (§8.6) |
| The alias is copied to the group row on every successful claim | A re-mint updates the row. A node in no group, or whose row is not on `sidewalk`, has nothing to copy to |
| Snapshot certificates before attach, retire only those | Overlapping claims never retire each other's certificate both ways, so one stays active |

### 5.2 Certificate and binary

| Item | Detail |
|---|---|
| Certificate | X.509 over the device's P-256 key, signed by the claiming CA. CN = node id. No CSR: the cloud has the key from the mint |
| Transport attribute | X.520 `description` (`2.5.4.13`) = `sidewalk`. Standard, so no registered OID, and operator subject settings cannot set it. Only a claim builds the subject |
| Attachment | Registered in AWS IoT, attached to the node's thing with no IoT policy |
| Every claim | Issues a new certificate, a repeat included, and retires the ones held before the attach |
| Binary | Packed by the claim, byte for byte as `sid_provision` writes it for the ESP32-C6, from `GetWirelessDevice` and `GetDeviceProfile`. Store version 8 |
| Stricter than the tool | A serial number, application server key or APID of the wrong size, or a chain for another serial, fails the claim |
| SMSN | `CreateWirelessDevice` takes no device serial. It is read back with the keys and packed, never stored |
| Older profile | A reused device is packed with the profile it was minted against, since the binary carries that profile's key |

### 5.3 Repeat and concurrent claims

| Case | Result |
|---|---|
| Repeat by the same caller | Same node and device. The binary is packed again and a new certificate issued over the same key. Nothing is minted unless AWS lost the device or its profile. This is the factory-reset and retry path |
| Another caller, same MAC | A node and device of their own. The MAC is asserted, not proven, and the device takes whichever credential is written |
| Concurrent claims by one caller | They share the node. Both may mint and spend a signature. The first to name its device wins; the other deletes its own |

### 5.4 Cloud transport changes

Reservations are shared with Wi-Fi claiming, so a reflashed device keeps its node id, group and reservation, and uses no allowance.

| Claim | Of | Does | On failure |
|---|---|---|---|
| Sidewalk | A Wi-Fi node, or a thing with no record | Retires every certificate on the thing, then the normal claim | 403 when the node holds a role, before anything changes. 500 if a certificate cannot be retired, before anything else changes |
| Wi-Fi `verify` | A node whose `cloud_transport` is a plugin's | Retires every certificate, attaches the new one with the default policy. Sets `cloud_transport` `mqtt` and the claim's `roles` and `services`. Moves the group row to `mqtt` and drops its `alias_sidewalk`. The record's `alias_sidewalk` stays | 500 before anything changes if a certificate cannot be retired. A role the deployment lacks answers 400 after the retire, record unchanged |
| Sidewalk | A node on another plugin's transport | Nothing | 403 |

| Rule | Why |
|---|---|
| Only claims change a cloud transport | An admin certificate update refuses a plugin node. Setting a node's roles and services refuses to change one |
| A node with a role is refused | Its role keeps state for it, such as a bridge's children, which a move would orphan |
| A transport name is 2–16 lowercase letters or digits, starting with a letter | It becomes a topic level and part of Lambda names |
| Sidewalk is not told of a move to Wi-Fi | The wireless device stays unused. The to-node function drops writes for a record not on `sidewalk` |
| A Wi-Fi node claimed over Sidewalk keeps MQTT delivery until it re-associates | Association rewrites the row's transports, keeping its subgroups. A re-association that changes nothing writes nothing, unless the row still has old attribute names ([Node association](node_assoc.md#group-node-row)) |

### 5.5 Mint logging

A wasted signature logs an error, the level deployments keep by default, with node id and wireless device id, in the claim function's log group. There is no metric: a profile's signatures are shared by every deployment in the AWS account.

| Mint | Log |
|---|---|
| The node's first device, or a re-mint after AWS lost it | None |
| Deleted because no record names it | Error `Deleted a minted Sidewalk device no record names` |
| Could not be deleted | Error `A minted Sidewalk device names no node and is leaked` |
| Kept because the record could not be read after a failed write | Warning `Record unreadable after a failed write; the minted Sidewalk device is kept` |
| The function stopped between creating the device and recording it | None. The device stays in IoT Wireless, tagged with the `node_id`; the next claim mints another |

### 5.6 Infra and IAM

| Piece | Detail |
|---|---|
| Route | `POST /v1/sidewalk/claim` on the shared API Gateway |
| Lambda | `rmng-sidewalk-claim`, deployment region, env `SIDEWALK_FROM_NODE_DESTINATION_NAME`, `SIDEWALK_LOCATION_DESTINATION_NAME` |
| DynamoDB | Claim reservations (`rmng-claim-base`). Claimant quota overrides: `GetItem`. `rmng-nodes`: `GetItem`, `UpdateItem`, consistent reads. `rmng-group-node-assoc`: node-id index `Query`, `UpdateItem` of `alias_sidewalk`. User details: `GetItem` |
| IoT | `CreateThing`, `ListThingPrincipals` on `thing/*`. `RegisterCertificateWithoutCA` on `*`. `AttachThingPrincipal`, `DetachThingPrincipal`, `DescribeCertificate`, `UpdateCertificate` on `cert/*` |
| IoT Wireless (`us-east-1`) | `CreateWirelessDevice` on `WirelessDevice/*` with request tag `rmng_deployment`, and on the exact from-node and location destinations and `DeviceProfile/*` without. `GetDeviceProfile`. `TagResource` with request and resource tag. `GetWirelessDevice`, `DeleteWirelessDevice`, `UpdateWirelessDevice` with resource tag, and `UpdateWirelessDevice` on the exact location destination |
| SSM | `/rmng/sidewalk/device-profile-id`. The CA key parameter from `rmng-claim-base` |

| Fact | Consequence |
|---|---|
| Every deployment in an AWS account shares `us-east-1` | Each minted device is tagged `rmng_deployment=<prefix><region>`. Claim and send roles reach only this deployment's devices. This matters most for `GetWirelessDevice`, which returns private keys |
| `CreateWirelessDevice` is authorised against the new device as well as the destination and profile, though the IAM reference lists only the latter two | The role grants all three |
| `aws:RequestTag` applies only to the new device | Two statements: one with the tag condition, one on exact ARNs without |
| Key custody | Keys are held in Lambda memory only while packing. Never logged or stored |

## 6. Association

Association is core's flow, unchanged ([Node association](node_assoc.md)). A Wi-Fi node also associates before it is on its network, so nothing here is Sidewalk-specific.

| Step | Detail |
|---|---|
| Start | `POST /v1/groups/{groupId}/node-assoc-requests`. The app keeps the group id for the config upload |
| Window | The request is valid for five minutes |
| Verify | Core verifies against the thing's active certificates. It reads the transport from the certificate that verified and writes the row. No record read, no hook, no plugin import |

| Outcome | Result |
|---|---|
| Verifying certificate names `sidewalk` | Row `cloud_transport` `sidewalk`, `transports` `["sidewalk"]`, no `matter`, `alias_sidewalk` copied from the record |
| It names no plugin transport | A plain node: `mqtt`. A certificate whose `description` an operator's CA set to something else lands here too |
| No active certificate verifies | 401, challenge burned |
| Certificates unreadable, or two different plugin transports named | 500, challenge kept for a retry |

| Note | Detail |
|---|---|
| Listing lag | `ListThingPrincipals` can lag an attach by tens of seconds. A verify right after a claim can answer 401. A retry with a fresh challenge succeeds |
| Moves | A valid signature moves the node from any group, as for Wi-Fi. The wireless device stays. The old shadow is deleted and nothing is copied; the new one fills from the uploads and from-node messages |
| Key copies | The key is minted in the cloud and passes through the phone, so a copy can move the node. Accepted risk (§14) |
| Removal | Keeps the wireless device, `alias_sidewalk` and the certificate |
| Infra | Core's association Lambdas, `rmng-node-assoc-reqs`, `rmng-group-node-assoc`, `ListThingPrincipals` |

## 7. Configuration upload

Covers the upload, the node-config-uploaded hook, the other lifecycle hooks and presence.

| Why | Detail |
|---|---|
| The app uploads it | 7–8 KB does not fit the radio |
| Cached, not uploaded on connect | The route is `PUT /v1/groups/{groupId}/nodes/{nodeId}/config`, and neither id exists yet. The node id comes from the claim, the group from association |
| A hook | The upload is refused with 400 only when the configuration does not decode. The hook checks parameter codes and marks the node present, since a Sidewalk node raises no presence event |

### 7.1 Upload and hook sequence

```mermaid
sequenceDiagram
    autonumber
    participant App as Phone app
    participant Svc as core: node service
    participant N as rmng-nodes
    participant H as rmng-sidewalk-node-config-uploaded-hook
    participant Row as rmng-group-node-assoc
    participant Sh as params and iparams shadows
    participant Conn as core: rmng-node-conn
    participant IW as IoT Wireless (us-east-1)

    App->>Svc: PUT /v1/groups/{groupId}/nodes/{nodeId}/config
    Svc->>Svc: gate: row's transport takes a user config write,<br/>caller is the group's primary user
    Svc->>Svc: decode the config (fails: 400, nothing stored)
    Svc->>N: store config
    Svc->>H: async invoke { node_id, cloud_transport }
    Svc-->>App: 200 (failed invoke: 500, upload again)
    H->>N: consistent read. Record not on sidewalk: drop
    H->>H: build the key table from the config
    alt no config yet
        H-->>H: error, Lambda retries
    else invalid_config
        H->>H: log warning, continue
    end
    H->>Row: consistent read of the group row (none yet: retry)
    par
        H->>Sh: params shadow online=true
        H->>Sh: iparams online=true, tags type, model, fw_version
        H->>Conn: connected event
    end
```

| Rule | Why |
|---|---|
| Forward the configuration exactly as produced | The cloud reads `code` and `valid_strs` from it. An app that rebuilds it can drop them, and then nothing travels |
| Gate | The row's transport must allow a user config write. For a plugin node the caller needs `group:writenodeconfigparams`, the group's primary user |
| Failed invoke answers 500 | The configuration is already stored. A repeat upload is safe |
| Marked present even when unusable | So the app shows the node and the user can upload again. Without `online=true` the app's SDK treats the node as unreachable |
| Tags in `iparams` | The admin dashboard's type, model and firmware filters read them. Nothing else writes them for this node |

| `invalid_config` when the configuration | |
|---|---|
| Names a device or service `notify` | Reserved: reported `notify` sends notifications |
| Declares a parameter twice | |
| Gives a travelling parameter a code that is not an integer, outside 0–255, or repeated | |
| Has a string with a code whose `valid_strs` is present but not a list of strings (null is absent) | Names excepted |
| Has a code on a missing or unknown data type, or one not in lowercase | Firmware writes data types in lowercase |

A configuration that does not decode, such as a bound that is not a number, is refused on upload with 400. Every later to-node and from-node message for an `invalid_config` node is refused and logged as an error.

| Hook result | Shadows | Log |
|---|---|---|
| Configuration builds a key table | Marked present, tagged | Debug |
| `invalid_config` | Marked present, no tags, not retried | Warning |
| No configuration yet, no live group row, or a failed read or write | Error returned, Lambda retries | None |

### 7.2 Lifecycle hooks

Core invokes `rmng-<name>-<hook>-hook` for a plugin only when the plugin declares the hook ([Lifecycle hooks](node_params_messaging.md#lifecycle-hooks)). Sidewalk declares one.

```mermaid
sequenceDiagram
    autonumber
    participant Core as core
    participant H as rmng-sidewalk-node-config-uploaded-hook

    alt config uploaded
        Core->>H: async invoke node-config-uploaded
    else node associated, left a group, or roles changed
        Core->>Core: sidewalk does not list the hook, nothing invoked
    else session ended
        Core->>Core: no session, so no presence event
    end
```

| Hook | Sidewalk | Invocation and failure |
|---|---|---|
| `node-config-uploaded` | `rmng-sidewalk-node-config-uploaded-hook` | Async. A missing function is skipped and logged. Two retries, 15-minute maximum event age |
| `node-associated`, `node-left-group`, `node-roles-changed` | Not listed | A move or removal leaves the wireless device, `alias_sidewalk` and certificate as they are |
| `node-disconnected` | Not listed | A Sidewalk node never holds a session |

### 7.3 Presence

```mermaid
sequenceDiagram
    autonumber
    participant H as config hook
    participant F as from-node function
    participant Sh as params and iparams shadows
    participant App as Phone app

    H->>Sh: online=true after each config upload
    loop every written from-node message
        F->>Sh: params with online=true (iparams too when an indexed param is carried)
    end
    Sh-->>App: live update
    Note over Sh: Nothing ever writes online=false
```

| Fact | Why |
|---|---|
| A from-node message is the only sign of life | No session, no presence event. It also covers a node the hook never marked |
| A node always shows online | AWS publishes no connection events for a Sidewalk device. A to-node message is queued anyway, so an out-of-range device receives it later |

### 7.4 Infra

| Piece | Detail |
|---|---|
| Route | Core's `PUT /v1/groups/{groupId}/nodes/{nodeId}/config` |
| Lambda | `rmng-sidewalk-node-config-uploaded-hook`, deployment region, built by core's shared plugin resources |
| Hook role | `rmng-nodes` `GetItem`. Group row node-id index `Query` and `GetItem`. `iot:UpdateThingShadow` on `thing/*`. Invoke `rmng-node-conn` |

## 8. From node

Device to cloud: decode the frame, publish the node's trigger results, write the shadow, mark the node online, record its timeseries points. A position AWS resolves for the device comes through its own destination, rule and function (§8.6).

| Why | Detail |
|---|---|
| A function | A from-node message names only a wireless device id, which rule SQL cannot resolve to a node |
| No queue | No device holds a connection and the radio bounds each one's rate, so there is no reconnect surge |
| The named params shadow | The same one a Wi-Fi device writes, so the app's live updates work unchanged |

### 8.1 Sequence

```mermaid
sequenceDiagram
    autonumber
    participant Dev as Device
    participant AWS as Sidewalk network and IoT Wireless
    participant Rule as sidewalk_from_node_{region}
    participant Fn as rmng-sidewalk-from-node-{region}
    participant Row as group-node-assoc-by-alias-sidewalk
    participant N as rmng-nodes
    participant Sh as params and iparams shadows
    participant App as Phone app
    participant TS as node_ts_batch_rule
    participant NR as node_notify_rule

    Dev->>AWS: binary parameter message
    AWS->>Rule: Basic Ingest on the destination topic, wireless device id only
    Rule->>Fn: SELECT topic() AS topic, * AS from_node
    Fn->>Fn: checks that need no read (topic, device id, payload, send time)
    Fn->>Row: read 1: query by alias_sidewalk, exactly one row
    Fn->>N: read 2: the record's configuration
    Fn->>Fn: decode against the configuration
    Fn->>Sh: read the params before the frame, when it gives a trigger a result
    Fn->>NR: trigger results through Basic Ingest, when a result flipped, is new, or retriggers
    Fn->>Sh: params, online=true, sidewalk.sent_at and link. No notify map
    Fn->>Sh: indexed params to iparams, in parallel
    Sh-->>App: live update
    Fn->>TS: points through Basic Ingest, when the frame reports a time_series param, after a shadow read for the timezone when the config declares one
```

| Topic fact | Why |
|---|---|
| The destination publishes to `$aws/rules/sidewalk_from_node_<region_with_underscores>/rmng/sidewalk/<region>/from_node` | Basic Ingest skips the broker and its charge |
| The function drops a message whose `topic()` is not `rmng/sidewalk/<region>/from_node` | `topic()` is what follows the rule name. A bare `$aws/rules/<rule>` gives an empty topic |
| Only the destination role may publish there | Node and user policies grant `$aws/rules` only under `rainmaker/nodes/<own id>` |
| The plain topic still reaches the rule through the broker | For manual tests and the device simulator |

### 8.2 When a message is dropped

```mermaid
flowchart TD
    A["from-node event"] --> B{"Parses, on the destination topic,<br/>has a wireless device id,<br/>payload is base64?"}
    B -- no --> X1["drop, error"]
    B -- yes --> C{"Send time more than<br/>5 minutes ahead?"}
    C -- yes --> X2["drop, error: bad device clock"]
    C -- no --> D{"Rows in Sidewalk's by-alias index"}
    D -- none --> X3["drop, warning"]
    D -- two --> X4["drop, warning"]
    D -- one --> F{"Record read"}
    F -- fails --> R1["error returned, retried"]
    F -- ok --> G{"Decodes against<br/>the configuration?"}
    G -- "invalid_config or undecodable" --> X6["drop, error"]
    G -- yes --> T{"Trigger results, when the frame<br/>gives a trigger a result"}
    T -- "refused for its content<br/>or denied" --> H
    T -- "any other failure,<br/>such as throttling" --> R3["error returned, retried,<br/>nothing written"]
    T -- "published, or none" --> H{"Shadow writes"}
    H -- "refused for its content" --> X7["drop, error"]
    H -- "any other failure" --> R2["error returned, retried,<br/>results published again"]
    H -- ok --> P{"Timeseries points, when the frame<br/>reports a time_series param"}
    P -- "refused for its content<br/>or denied" --> X9["points dropped, error<br/>(results published, shadow written)"]
    P -- "any other failure,<br/>such as throttling" --> R4["error returned, retried,<br/>results published and shadow written again"]
    P -- "published, or none" --> W["written, debug log<br/>(skipped ids listed)"]
```

| Case | Note |
|---|---|
| No usable send time | Treated as now, with a warning |
| Payload is base64 of hex | Unwrapped: IoT Wireless has been seen sending both forms |
| No row names the device | Never claimed here, claimed and not associated, removed from its group, or re-claimed over Wi-Fi, which drops the row's `alias_sidewalk` |
| Two rows name the device | Mid-move. No error is returned, so no batch is poisoned. The next message reads again |
| Timeseries points or trigger results refused | The IoT data plane refused the publish for its content (`InvalidRequestException`, `RequestEntityTooLargeException`) or denied the Lambda (401 or 403). No retry fixes either. Refused results still let the shadow write and the points go ahead. Every other failure, such as throttling, is returned and retried |

### 8.3 What is written

```json
{"state": {"reported": {"params": {"Light": {"Power": true}}, "online": true, "sidewalk": {"sent_at": 1792972800000, "link": "LoRa"}}}}
```

| Field | Why |
|---|---|
| Shadow name | From the row's group and subgroups, as a Wi-Fi node derives it. Core's subgroup move copies the old shadow whole, `sidewalk` included |
| `sidewalk.sent_at` | The device's send time in Unix milliseconds. Messages are not ordered: a late one is written, and `sent_at` says how late |
| `sidewalk.link` | FSK or Bluetooth has ten times the room of the long-range link, which decides whether several parameters fit |
| No notify map | The shadow-notification rule does not fire |
| Timeseries points | The radio has no ts topic. After the write core publishes the frame's `time_series` params as one batch to the timeseries batch rule through Basic Ingest, so the timeseries API reads them as it reads a Wi-Fi node's ([Time Series §3.2](timeseries.md#32-batch-topic-queue-and-ingestion-lambda)). Each point's `t` is the frame's send time, `sidewalk.sent_at`, so a late frame lands at the time the device sent it, and is a late sample to the aggregates ([Time Series §3.5](timeseries.md#35-aggregation-logic)). A frame with no usable send time is stamped with the time the Lambda read it, so a retry stores its point again. The path reads the shadow for the node's timezone only when the frame reports a `time_series` param and the config declares a timezone, and reuses the read the trigger results made when there was one; one longer than 64 bytes is dropped, and the aggregation reads a zone it cannot load as UTC |
| Trigger results | The radio cannot receive a trigger set. Before the write core evaluates the node's triggers against the frame and publishes the results firmware would against the params before it, to the notify rule through Basic Ingest, so automations run unchanged ([Automations §3.7](automations.md#37-trigger-evaluation-for-a-sidewalk-node)). The set comes with the record and the config with the frame's decode; a frame with a result adds one shadow read, for the params before it, and any other frame adds none. A trigger on a param that never travels on the radio is stored and never fires, since no frame reports it |
| Shared with Wi-Fi | After the write: the named shadow, the live update and the mirroring of indexed params into search |

### 8.4 Decoding

| Case | Result |
|---|---|
| Unknown id | Skipped, the rest written, skipped ids logged at debug. Real firmware sends more than its stored configuration declares |
| No known id, an id twice, wrong CBOR type, enum index past `valid_strs`, integer not in shortest form, float not finite | Refused whole, never retried |
| Bytes after the map, or an empty map | Refused whole |
| A header instead of a map | Refused: only a piece of a multi-frame message has one (§17), or an unknown version |
| Optional sequence number, arrival order | Accepted and ignored |

| Result | Logged by | Log |
|---|---|---|
| Written | Sidewalk | Debug |
| Written in part | Sidewalk | Debug with skipped ids. A build that reuses an id for another parameter of the same type decodes without error |
| Dropped: undecodable, no usable configuration | Sidewalk | Error |
| Dropped: implausible send time, not an IoT Wireless message, a shadow write or publish IoT Core refuses for its content or permissions | Sidewalk | Warning |
| Dropped: no row, two rows | Core's alias lookup | Warning |
| Error returned | — | Failed read or write; retried |

### 8.5 Infra

| Piece | Detail |
|---|---|
| Stack | `rmng-sidewalk-wireless-<region>`, `us-east-1` |
| Destination | `rmng-sidewalk-wireless-<region>`. Its role may `iot:Publish` the Basic Ingest topic and needs `iot:DescribeEndpoint`; without that every message is dropped before the rule, silently |
| Rule | `SELECT topic() AS topic, * AS from_node FROM 'rmng/sidewalk/<region>/from_node'`. Error action: a CloudWatch log group, used only when the rule cannot invoke the function |
| Lambda | `rmng-sidewalk-from-node-<region>`, env `RMNG_REGION` and `SIDEWALK_FROM_NODE_TOPIC`. One retry, 5-minute maximum event age |
| Location | The same three pieces for positions (§8.6): destination `rmng-sidewalk-location-<region>`, rule `SELECT topic() AS topic, * AS location FROM 'rmng/sidewalk/<region>/location'`, Lambda `rmng-sidewalk-location-<region>` with the role below |
| Role, each Lambda | `Query` on `rmng-group-node-assoc-by-alias-sidewalk`. `GetItem` on `rmng-nodes`. `iot:UpdateThingShadow`. `iot:Publish` on `$aws/rules/node_notify_rule/rainmaker/nodes/*/notify/*` and `$aws/rules/node_ts_batch_rule/rainmaker/nodes/*/ts/*/batch`. `iot:GetThingShadow`, for the params before a frame that gives a trigger a result for the timezone and, in the location function, for the consent. All in the deployment's region |

### 8.6 Location

A device sends radio data (Wi-Fi access points, GNSS, or the gateways that hear it) and AWS IoT Wireless resolves it to a position ([Device Location for Sidewalk](https://docs.aws.amazon.com/iot-wireless/latest/developerguide/sidewalk-location-devices.html)). The claim turns positioning on for every device, sending positions to the deployment's location destination (§5.1). AWS charges for each location it resolves ([AWS IoT Core pricing](https://aws.amazon.com/iot-core/pricing/)). When the device sends is the firmware's choice.

A node takes part when its configuration has a service of type `esp.service.location`. Params are found by type, so their ids are the firmware's.

| Param type | Data type | Code | Written by |
|---|---|---|---|
| `esp.param.latitude`, `esp.param.longitude` | float, read only | None | The cloud, in decimal degrees |
| `esp.param.altitude` | float, read only | None | The cloud, in metres. Absent when AWS gives none: no third coordinate, or a measured position's `verticalAccuracy` of 0. A `UserInput` position keeps the altitude it gives, with a `verticalAccuracy` of 0 |
| `esp.param.consent` | bool, read and write | Yes | The device, like any bool. False means the user withholds the location |

```mermaid
sequenceDiagram
    autonumber
    participant App as Phone app
    participant Dev as Device
    participant AWS as IoT Wireless and its resolver
    participant Loc as rmng-sidewalk-location-{region}
    participant Fn as rmng-sidewalk-from-node-{region}
    participant Sh as params shadow

    Dev->>AWS: location radio data, only with consent
    AWS->>Loc: GeoJSON Point through the location destination and rule
    Loc->>Loc: checks that need no read, then row and record (§8.1)
    Loc->>Sh: reads the consent, when the configuration declares one
    Loc->>Sh: Latitude, Longitude, Altitude (null when AWS gives none), online=true
    App->>Dev: Consent = false, an ordinary to-node write (§9)
    Dev->>Fn: reports Consent = false
    Fn->>Sh: Consent = false, and the position null in the same write
```

The message carries `coordinates` as `[longitude, latitude, altitude]` and no `PayloadData` or device send time:

```json
{"coordinates": [22.75, 11.5, 560.25], "type": "Point", "WirelessDeviceId": "<wireless_device_id>", "properties": {"measurementType": "Wi-Fi", "horizontalAccuracy": 16, "verticalAccuracy": 17.2, "timestamp": "2026-01-01T00:00:00Z"}}
```

| Rule | Why |
|---|---|
| A value AWS does not give is written as null, which deletes it from the shadow, and from `iparams` when indexed | 0 is a real place and a real altitude, so it cannot stand for none |
| Withheld consent deletes the position, altitude included | The app must not keep showing the last place. The device's report does it, as it is the only proof the write arrived |
| A position that arrives while the reported consent is false is dropped | AWS may finish resolving one after the device stopped sending. The consent is read from the params shadow for each position, so it cannot be out of date; a move to another group starts a new shadow without it |
| A position handled while the consent turns off may still be written | It read the consent before the frame that withheld it wrote it; the device sends no location after that, so at most one position is left until the next one is cleared |
| A consent never reported, or not in the shadow, counts as given | It is on by default, and the device itself sends nothing without it |
| A null is not recorded and no trigger sees it | It is not a measurement. A trigger on the consent still runs |
| A real position is recorded and evaluated like a reported param | A `time_series` position is stamped with the time AWS gives it, and a trigger on one runs though it has no code |
| A to-node write that carries a position is refused | The three are read only (§9.3) |
| `sidewalk.sent_at` and `link` are left as they are | They describe the last frame the device sent |
| A position whose `measurementType` is `UserInput` is written but does not mark the node online | An account principal set it with `UpdateResourcePosition`; it says nothing of the device |
| The configuration upload carries no values, so the cloud does not seed the consent | The app gives the choice made at setup to the device over Bluetooth, and may write it to the shadow with the node's `params` credentials (§11) |

| Dropped, never retried | Log |
|---|---|
| Fewer than two coordinates, or one out of range; no usable configuration | Error |
| A time more than 5 minutes ahead; no location service in the configuration; a shadow write or publish IoT Core refuses for its content or permissions | Warning |
| Consent withheld | Debug |

No log line carries a coordinate.

| Cost of one position | |
|---|---|
| AWS | The Device Location price of the method used, on top of the message ([AWS IoT Core pricing](https://aws.amazon.com/iot-core/pricing/)). Nothing for a device that sends no location |
| Neo | What a frame costs: one rule action and invoke, an index query and a record read, one shadow write (two when a position param is indexed), a publish each for points and trigger results when declared. Plus one shadow read each: for the consent, when the configuration declares one; for the params before it, when a trigger watches a position param; for the timezone, when a position param is recorded |
| Other nodes, Wi-Fi included | None |

## 9. To node

Cloud to device: parameter writes, the split between shadow and radio, `Seq`, results.

| Why | Detail |
|---|---|
| A function | The node holds no MQTT subscription. The cloud encodes the write and hands it to IoT Wireless |
| A topic of its own | A rule is metered for every message matching its `FROM` filter, even when `WHERE` applies no action ([FROM clause](https://docs.aws.amazon.com/iot/latest/developerguide/iot-sql-from.html), [AWS IoT Core pricing](https://aws.amazon.com/iot-core/pricing/)). A rule on the shared topic would be billed for every node's writes |
| Outside every device policy | No device can subscribe to Sidewalk's to-node messages |

### 9.1 How core picks the topic

```mermaid
flowchart TD
    A["core sends params to a node"] --> B{"Caller may publish<br/>to the device?"}
    B -- no --> E1["error"]
    B -- yes --> C["cloud_transport from the group row<br/>(no row: mqtt)"]
    C --> D{"cloud transport"}
    D -- "mqtt" --> M["publish rainmaker/nodes/{id}/user/{shadow}/params"]
    D -- "bridge" --> BR["same topic as mqtt,<br/>moved to the parent by the bridge rule"]
    D -- "sidewalk, or a valid unlinked plugin name" --> P["publish rainmaker_{name}/nodes/{id}/user/{shadow}/params"]
    D -- "matter_bridge" --> N["not sent: debug log, no error"]
    D -- "invalid name" --> E2["error: unknown transport"]
```

| Topic | `rainmaker_sidewalk/nodes/<node_id>/user/<shadow>/params` |
|---|---|
| `<shadow>` | `params-<group>`, then its subgroup ids, sorted, each after a hyphen |
| General form | `rainmaker_<transport>/nodes/<node_id>/user/<shadow>/params` |
| Plain topic | A write on `rainmaker/nodes/<node_id>/...` reaches neither the device nor the rule, with no error |

| Topic choice | Why |
|---|---|
| The transport in the first level | A device policy grants everything under `rainmaker/nodes/<its id>/`. Outside it, the only reserved node id is `groups` |
| Five slashes | AWS IoT allows seven, not adjustable ([quotas](https://docs.aws.amazon.com/general/latest/gr/iot-core.html)). Two remain for a later sub-topic such as `/schedules` |
| One prefix for every plugin | The app's grant `rainmaker*nodes/*/user/params-<grp>*/*` and the voice assistants' `rainmaker_*/nodes/*/user/*/params` need no change for a new plugin |

| Sender | How it learns the topic |
|---|---|
| Phone app | `GET /v1/groups` lists `node_details[<node_id>].cloud_transport` = `sidewalk` |
| Alexa, Google Home, SmartThings, automations, MCP | Core's send, above |

> **Note for the phone app.** `mqtt` and `bridge` use the plain topic, and a plugin its own prefix. `matter_bridge` gets nothing from the cloud yet, and the payload is unchanged.

### 9.2 Sequence: a parameter write

```mermaid
sequenceDiagram
    autonumber
    participant S as App or core sender
    participant Rule as sidewalk_params_rule
    participant Fn as rmng-sidewalk-to-node
    participant Row as rmng-group-node-assoc
    participant N as rmng-nodes
    participant IW as IoT Wireless
    participant Sh as params and iparams shadows
    participant Dev as Device

    S->>Rule: publish rainmaker_sidewalk/nodes/{node}/user/{shadow}/params
    Rule->>Fn: topic, sent_at = timestamp(), payload
    Fn->>Row: read 1: group row (in a group, on sidewalk, shadow name matches)
    Fn->>N: read 2: record (on sidewalk, alias_sidewalk, configuration)
    Fn->>Fn: coerce, validate, split shadow half from radio half, encode
    Fn->>IW: SendDataToWirelessDevice, Seq from sent_at
    Fn->>Sh: shadow half (name and other non-travelling params, iparams for indexed)
    IW->>Dev: queued until the device listens
    Dev-->>IW: applied value, as a from-node message (§8)
    Note over IW,Dev: On the long-range link the confirmation can be<br/>a quarter of an hour behind. It is the only one
```

### 9.3 When a write is dropped or refused

```mermaid
flowchart TD
    A["to-node event"] --> B{"Topic is Sidewalk's params topic?"}
    B -- no --> X1["drop, error"]
    B -- yes --> C{"Older than 120 s by sent_at?"}
    C -- yes --> X2["drop, warning"]
    C -- no --> D{"Group row: in a group,<br/>on sidewalk?"}
    D -- no --> X3["drop, warning"]
    D -- yes --> E{"Topic shadow is the<br/>node's live shadow?"}
    E -- no --> X4["drop, error"]
    E -- yes --> F{"Record on sidewalk,<br/>names a wireless device?"}
    F -- "other transport" --> X5["drop, warning"]
    F -- "no device yet" --> X6["refuse, warning"]
    F -- yes --> G{"Usable configuration?"}
    G -- "invalid_config" --> X7["refuse, error"]
    G -- "none" --> X8["refuse, error<br/>(group control: warning)"]
    G -- yes --> H{"Write valid, fits one frame,<br/>shadow half fits a shadow?"}
    H -- no --> X9["refuse, error"]
    H -- yes --> I{"SendDataToWirelessDevice"}
    I -- "device gone or request invalid" --> X10["drop, error"]
    I -- "throttled, 5xx, timeout" --> R["error returned, retried"]
    I -- ok --> J{"Shadow half write"}
    J -- fails --> X11["sent, shadow half lost, error, not retried"]
    J -- ok --> OK["sent"]
```

| Check | Why |
|---|---|
| Age, before any read | A write applied long after it was sent surprises the sender. 120 s is also the Lambda's maximum event age |
| Row on `sidewalk` | Core's to-node checks make it, so a plugin never sends for a node it does not own |
| Shadow name | The publish grant binds only the shadow segment. It is the only proof the publisher holds the node's group (§12) |
| Record on `sidewalk` | A Wi-Fi claim keeps `alias_sidewalk`, so the device alone does not make the node Sidewalk's |

| Refused whole, sender not told | |
|---|---|
| A write naming `notify` | The shadow half lands in reported params, where `notify` sends notifications |
| A value its type cannot hold | A float beyond ±65504, a string not in `valid_strs` |
| A parameter not declared, read-only, or out of bounds | Checked after core repairs a quoted value, `"1"` to an integer and `1` to a float. A fractional bound, such as a minimum of -0.5, is checked like any other |
| A travelling parameter with no code | Never half applied |
| A shadow half over 8 KB or eight levels deep | Checked before the send |
| A frame over 19 bytes | Any one or two parameters fit (§17) |

### 9.4 Send order and `Seq`

| Rule | Why |
|---|---|
| Radio half first, shadow half only after IoT Wireless accepts | A refused send applies nothing |
| A failed shadow write after the send is logged, not retried | A retry would send the frame again. A write the shadow service refuses for its content is not retried either |
| A write of only non-travelling params | Written to the shadow. Nothing is sent |
| `Seq` = `sent_at` in 10 ms steps plus the frame's CRC-32, modulo 16384 | The device drops a recent repeat of the same id and size. A Lambda retry repeats the number; a new write gets a new one, even within 10 ms of another; two different frames share one only by chance, 1 in 16384. The steps wrap every 163.84 s, longer than the 120 s age limit |
| A throttled send is tried 5 times, over up to 15 s | IoT Wireless takes 10 sends a second per account, and a group command sends one per member at once |
| `TransmitMode` 0, unacknowledged | The from-node echo is the confirmation |
| Message type `CUSTOM_COMMAND_ID_NOTIFY` | What the firmware decodes today. TODO: Amazon's type for a to-node message is SET |
| From-cloud pushes (schedules, voice-assistant enablement) | The transport takes none: core drops them with a debug log. Nothing tells the sender |
| Triggers | Never pushed: core evaluates them on each from-node message (§8.3) |

| Result | Log | Meaning |
|---|---|---|
| Sent | Debug | IoT Wireless accepted it, not that the device got it |
| Written to the shadow | None | Only non-travelling params |
| Discarded | Warning | No parameters at all |
| Refused | Error. Warning when no device yet, or for a group control member with no configuration stored yet | Nothing applied |
| Dropped | Warning, by core's to-node checks | Too old, or not this plugin's node |
| Dropped | Error | Device gone (the next claim mints one), or request invalid (needs a code fix) |
| Sent, shadow half lost | Error | Not retried |
| Error returned | — | Transient; retried once |

### 9.5 Infra

| Piece | Detail |
|---|---|
| Rule | `sidewalk_params_rule`: `SELECT topic() as topic, timestamp() as sent_at, * as payload FROM 'rainmaker_sidewalk/nodes/+/user/+/params'`. No `WHERE`. Error log group `sidewalk_to_node` |
| Lambda | `rmng-sidewalk-to-node`, behind core's to-node checks. One retry, 120 s maximum event age |
| Role | Node-id index `Query`. `rmng-nodes` `GetItem`. `iot:UpdateThingShadow`. `iotwireless:SendDataToWirelessDevice` on `WirelessDevice/*` in `us-east-1`, with `aws:ResourceTag/rmng_deployment` |

## 10. Group control

A group or subgroup control message is one publish on a topic that names only the group. A Sidewalk node cannot hear it.

```mermaid
sequenceDiagram
    autonumber
    participant S as App or sender
    participant R as sidewalk_group_control_rule<br/>sidewalk_subgroup_control_rule
    participant GC as core: rmng-group-control
    participant Row as rmng-group-node-assoc
    participant Fn as rmng-sidewalk-to-node
    participant N as rmng-nodes
    participant IW as IoT Wireless
    participant W as Wi-Fi members

    S->>W: publish on the control topic (they hear it themselves)
    S->>R: same publish
    R->>GC: topic, sent_at, cloud_transport sidewalk, payload
    GC->>Row: list the group's rows once, keep those on sidewalk
    par each member, up to 3 tries in this invocation
        GC->>Fn: async invoke with the member's row and sent_at
    end
    Fn->>N: read the record (no row read: the member came with it)
    Fn->>Fn: derive the member's own write from its configuration
    Fn->>IW: same compact frame a unicast write sends
```

| Fact | Why |
|---|---|
| The rules exist only because Sidewalk's construct sets `group_control` | A deployment without Sidewalk has no rule on the control topics ([Group Control](group-control-feature.md) §3.6) |
| Only failed members are tried again, in the same invocation | Retrying the event would send again to every member already reached, each a billed send |
| A message addressing none of the member's devices is skipped | Debug log |
| `sent_at` and `Seq` survive a retry | Same as a unicast write |
| Cost | One radio message per Sidewalk member, one record read each. No larger payload |
| Simultaneity is lost | Members are handed off in parallel, then each waits for its own radio. Wi-Fi members act at once |

## 11. APIs

| Call | Served by | Sidewalk behaviour |
|---|---|---|
| `POST /v1/sidewalk/claim` | `sidewalk` group | Sidewalk's own route (§5) |
| `POST /v1/groups/{groupId}/node-assoc-requests` | core | Unchanged |
| `POST /v1/groups/{groupId}/node-assoc-requests/{requestId}/verify` | core | Reads the cloud transport from the claim's certificate |
| `PUT /v1/groups/{groupId}/nodes/{nodeId}/config` | core | Accepts a node whose transport takes a user config write. Primary user only. Refuses a config that does not decode or that the transport refuses with 400. Fires the node-config-uploaded hook |
| `PUT`, `DELETE /v1/groups/{groupId}/nodes/{nodeId}/triggers` | core | Never pushed to the device; `PUT` stores the set as any node's, and a trigger core cannot evaluate never fires ([Automations §3.7](automations.md#37-trigger-evaluation-for-a-sidewalk-node)) |
| `POST /v1/groups/{groupId}/nodes/{nodeId}/assumed-roles` with `services: ["params"]` | core | Credentials to write and read back the node's params shadow directly. Primary user only, and only for a node that cannot report its own params |

### Claim a Sidewalk device

`POST /v1/sidewalk/claim` takes no node id, since none exists yet. It is one call, so it has no `initiate` or `verify`.

| | |
|---|---|
| Request | `{"mac_addr": "<mac_address>"}`, the field the claim code already validates and normalises |
| 200 | `{"node_id", "mfg_binary_b64", "certificate", "ca_certificate"}`: only what the app writes to the device. The binary is base64 because the response is JSON |
| 200 (repeat) | Same node and device, binary packed again, new certificate. Mints only if AWS lost the device or its profile |
| 400 | `mac_addr` missing, or not 12 or 16 hex digits once separators are stripped |
| 401 | Not an authenticated user |
| 403 | No claiming allowance left. Or the node is on another plugin's transport or holds a role, such as a bridge; refused before its certificates are retired |
| 404 | Claiming not enabled (mode is not `user_authenticated`) or its configuration unreadable. Nothing minted |
| 405 | Not a POST |
| 500 | Claiming CA not set up, or leaf profile unreadable: nothing changed. Certificate could not be issued, registered, attached or the others retired. Record read or write failed (an unnamed minted device is deleted). Old Wi-Fi certificates could not be retired. A warm Lambda that failed to load the CA keeps answering 500 until replaced. A retry is safe |
| 502 | IoT Wireless failed to create or read the device, or the binary or key could not be packed. A named device is kept for the retry |
| 429 | IoT Wireless is throttling. Nothing a retry would repeat was minted |
| 503 | Sidewalk not configured, profile unusable, destination missing, or the SSM read failed. Or a concurrent claim changed the node: worth retrying |

## 12. Access control

| Operation | Authorised by |
|---|---|
| Claim | An authenticated user. The reservation is keyed on that user and the MAC |
| Association | The challenge, verified against the claim's certificate. The transport comes from that certificate's subject, which only a claim builds |
| Configuration upload | Group access. For a plugin node, full group access (`group:writenodeconfigparams`): a subgroup share gets 403, though it can still send to the node |
| Params shadow credentials | Same as the upload |
| To-node messages | The publisher's IoT policy (below), plus the to-node function's shadow-name check |

| To-node publisher | Grant |
|---|---|
| Phone app, full group access | `topic/rainmaker*nodes/*/user/params-<grp>*/*` |
| Phone app, subgroup share | `topic/rainmaker*nodes/*/user/params-<grp>*<sg>*/*` |
| Alexa, Google Home, SmartThings | `iot:Publish` on `rainmaker_*/nodes/*/user/*/params`, beside `rainmaker/nodes/*` |
| Automations (notifications), MCP | Their existing grant on `*` |

| Fact | Consequence |
|---|---|
| The grant binds the group through the shadow name, not the node | Enough for MQTT, where the device hears only its own shadow. The Sidewalk function checks the shadow name instead |
| The reservation is not proof of possession | The MAC is asserted. Minting is bounded by the caller's allowance and one device per node |
| One allowance with Wi-Fi | Both claims count against the same lifetime total. A repeat of a held MAC does not |
| Admins | Admin and bulk registration accept any certificate, so an admin could set the transport attribute by hand. Admins are trusted |
| No device can receive Sidewalk's to-node messages | They are under `rainmaker_sidewalk/`, outside every device policy |
| Cloud roles reach only this deployment's devices | The `rmng_deployment` tag (§5.6) |

## 13. Data model

Sidewalk keeps no table of its own.

| Attribute | Table | Written by | Value |
|---|---|---|---|
| `cloud_transport` | `rmng-nodes` | The claim, before it mints. A Wi-Fi claim replaces it | `sidewalk` |
| `alias_sidewalk` | `rmng-nodes` | The claim, right after it mints, if empty or still the lost device. Never cleared | Wireless device id. The claim and the to-node function read it here |
| `roles`, `services` | `rmng-nodes` | Not set by the claim. A Wi-Fi claim writes the claim's | None for a Sidewalk node |
| Certificate `description` (`2.5.4.13`) | AWS IoT | Every claim | `sidewalk`. Absent on a Wi-Fi certificate |
| `cloud_transport`, `transports` | `rmng-group-node-assoc` | Association, from the verifying certificate. A Wi-Fi claim moves them to `mqtt` | `sidewalk`, `["sidewalk"]`. `GET /v1/groups` lists both |
| `alias_sidewalk` | `rmng-group-node-assoc` | Association, copied from the record. Every successful claim when the row is on `sidewalk`. A Wi-Fi claim drops it | Key of Sidewalk's by-alias index |
| `roles` | `rmng-group-node-assoc` | Copied from the record | Empty for a Sidewalk node |
| `transport_details` | `rmng-group-node-assoc` | Not used by Sidewalk | |

Node fields are read under their old names and written under the new ones ([Group-node row](node_assoc.md#group-node-row)).

| New name | Old name, still read |
|---|---|
| `roles` on the record | `node_type`, and the non-service entries of `reg_capabilities` |
| `services` on the record | Service entries of `reg_capabilities` |
| `transports` on the row | `capabilities` (`rmng` read as `mqtt`) |
| `transport_details` on the row | `capability_data` |

| Fact | Detail |
|---|---|
| One device per node | No mint lock, mint count, certificate id or network state is stored |
| `alias_sidewalk` survives removal and a Wi-Fi claim | A later claim reuses the device |
| What else the claim writes | The thing and certificate, the CA id on the reservation, the record's registration time. It does not use the admin registration path, which would attach the default policy and fire the register hook |

### The index

`rmng-group-node-assoc-by-alias-sidewalk`: partition key `alias_sidewalk` (String), projection `ALL`, sparse. Sidewalk's own, declared by `rmng-sidewalk-core` through rmng-base's index orchestrator, which holds the stack until the index is readable.

| Fact | Consequence |
|---|---|
| Projects the whole row | One query gives node id, groups and cloud transport |
| Only rows with `alias_sidewalk` | A node never claimed over Sidewalk, in no group, or re-claimed over Wi-Fi is absent |
| Eventually consistent | A message right after a claim or association can miss the change |

| When | Do |
|---|---|
| Index queries fail | The function retries once, then parks the event. Purge the queue; do not redrive it, since a late message would overwrite newer state |
| The copied fields must change | Build a new index beside the old, move the function, drop the old. Never change it in place: the rebuild fails Sidewalk's from-node messages for minutes |

### Who reads the transport

Every core Lambda knows the `sidewalk` transport and reads what it declares: what the app may write for a Sidewalk node. Core never calls Sidewalk's code directly ([Known limitations](node_params_messaging.md#known-limitations-of-the-transport-layer)).

| Reader | Reads | For |
|---|---|---|
| Association verify | The verifying certificate's subject | The row's transports |
| Configuration upload | Group row's `cloud_transport` | Whether the write is allowed, which hook to fire |
| Every to-node sender | Group row `cloud_transport`; the app through `GET /v1/groups` | The topic (§9) |
| From-node function | Sidewalk's by-alias index, then the record | Node, shadow name, configuration |
| To-node function | Group row, then the record's `cloud_transport` and `alias_sidewalk` | That the node is Sidewalk's, and which device |

| Rule | Why |
|---|---|
| Only association and a Wi-Fi claim write a row's transports | A plugin can never reroute a node's to-node messages |
| `roles` are not on the reservation | Both claims share it and a reflash keeps it. Roles there would go stale |

## 14. Security analysis

| Property | How |
|---|---|
| A device's id is never taken from the device | `alias_sidewalk` is written only by the claim. A configuration is stored under the node id the cloud assigned |
| Credentials are never shared between owners | The binary holds the private keys. Another user claiming the same MAC gets a new node and device |
| A stranger cannot take a live device offline | The claim deletes only a device it minted itself that no record names. Nothing else deletes a device |
| A key copy can move the node (accepted risk) | The key passes through the setup phone. A node with no active certificate fails association with 401 |
| Minting is bounded | One signature per device: 1,000 on a prototype profile ([device profiles](https://docs.aws.amazon.com/iot-wireless/latest/developerguide/sidewalk-provision-profile.html)). A spent signature is treated as gone for good, as AWS documents no refund |
| Qualified profiles | Their key lives in the manufacturer's HSM. AWS documents factory provisioning and import by SMSN, not minting |
| No per-node mint count is needed | No path mints twice for one node: every claim reuses the device, and removal or a Wi-Fi claim keeps it. Otherwise a loop of Wi-Fi and Sidewalk claims could drain a profile. The surplus and leak errors (§5.5) are the alarm signals |
| Deployments are isolated | The `rmng_deployment` tag and role conditions |
| A to-node message reaches the device only from its group | Shadow-name check, row and record on `sidewalk` |
| A position follows the user's consent | The device gates sending, the cloud drops what arrives late and deletes what it holds (§8.6). The position sits in the node's shadow, so whoever can read the node's params reads it |
| Only the owner's claim changes the transport | Old certificates are deactivated before anything else changes. An admin certificate update refuses a plugin node |

## 15. Limits

| | |
|---|---|
| Payload | 19 bytes long-range, 200 FSK, 255 Bluetooth. The cloud cannot pick the link for a to-node message |
| Oversized messages | No fragmentation in the protocol or the service. Splitting would be the codec's FHDR/FIDX framing (§17). Refused both ways |
| To-node rate | 10 TPS per AWS account for sending to a wireless device, adjustable. A group command sends one message per Sidewalk member, so a command to more than about 100 of them needs a higher quota, or some exhaust their retries (an estimate from the quota, not load-tested) |
| Device creation rate | 10 TPS per AWS account, adjustable |
| Signing allowance | Per profile, set by Amazon, not reclaimed on delete. One per node, another only if AWS loses the device or its profile |
| Concurrent claims of one node | Not serialised. Only claims inside one create call both mint |
| Devices per node | One, kept across removals and transport changes |
| Retries | From-node, location and to-node: one. Config hook: two. Event age: 5 min from-node and location, 2 min to-node, 15 min hook |
| Bridge owner's data | At most 500 MB a month and 80 kbps per gateway. Caps what a gateway contributes, not what one device sends |
| From-node rate | Set by the Sidewalk network, not AWS. Long-range: stationary one per 15 min (96 a day), mobile one per 6 min (250 a day). FSK 700 a minute, Bluetooth 600 a minute (docs.sidewalk.amazon, *How Amazon Sidewalk Works*) |
| Cost | Per message, both ways, and per position resolved (§8.6) |
| Cost without Sidewalk | None. No resources, the by-alias index included |
| Cost to other devices | None for unicast. Every group or room command also hits Sidewalk's two control rules: one rule action, one invoke and one row query each, even for a group with no Sidewalk member |
| Configuration transfer | About 17 Bluetooth frames |
| Parameter types | Booleans. Integers to 32 bits. Floats as half precision, round to nearest even, to ±65504. String enums as their index. An integer dropdown travels as an integer |
| Parameters per long-range frame | Any one or two. Up to nine booleans with ids 0–23, six above 23 |

## 16. Known limitations

| Area | Limitation | Why |
|---|---|---|
| Schedules | Device schedules do not work | A schedule is an array, which never travels. No cloud-side schedule exists; that is a platform addition |
| Presence | Always online | No connection, and AWS publishes no Sidewalk connection events |
| Factory reset | Invisible to the cloud | Announced on a channel the device lacks |
| Timezone | Lost on a move to another group, so points bucket in UTC until the app writes it again | The move starts a new shadow, and the device never sends the timezone; only the app's write after setup puts it there (§3.3) ([Time Series §2.5](timeseries.md#25-timezones--per-sample-and-what-a-change-does)) |
| Meters | Readings aggregate as values, not consumption | The points core records never carry `cumulative` ([Time Series §7](timeseries.md#7-future-work)) |
| OTA | Not over the long-range link | An image is far beyond splitting. The network's bulk transfer is Bluetooth-only and one device at a time. A fleet-wide job must exclude Sidewalk nodes explicitly |
| Rate | Slow and rationed from-node messages | About four confirmed actions an hour on long-range. Exceeding the limit looks like silence |
| Interactivity | A quarter of an hour between tap and value change is normal | Queued to-node message, rate-limited confirmation |
| Group control | Members act one at a time | §10 |
| Encoding | Free-form strings, objects and arrays never travel | The codec does not carry them |
| Floats | About three significant digits | `22.5` exact, `21.7` arrives as `21.703125` |
| Configuration | Cannot be refreshed after setup | Read once over Bluetooth. With append-only codes only new ids are skipped. A build that moves codes writes the wrong parameter silently |
| Ordering | A late message overwrites a newer value | `sidewalk.sent_at` shows a frame's age. A position's age is not kept, so the last to arrive wins |
| Positioning | On for every device from its claim. Over Bluetooth a positioned device's every frame reaches the from-node destination and each position the location destination; over LoRa and FSK this is unverified | AWS's guide says a device with location enabled has its location sent instead of its raw payload ([Configuring location](https://docs.aws.amazon.com/iot-wireless/latest/developerguide/sidewalk-configure-location.html)). Amazon's device library says a frame that also asks for a location still arrives ([usage guide](https://docs.sidewalk.amazon/app-notes/location-library/usage-guide.html)) |
| Withheld consent | Clears the shadow only | Points already recorded stay, and so does the last position AWS keeps for the device |
| A position while the consent is withdrawn | Can be written after the withdrawal, and stays until the next position or consent change | The location function reads the consent, then writes. A from-node message withdrawing it in between is overwritten by the position. The device reports the consent only when it changes, so no later report clears it |
| Before association | From-node messages are dropped | No group row, so no shadow name |
| After a move | About a second of dropped or misrouted messages | The index is eventually consistent; a move deletes the old row before adding the new one |
| Lost app cache after the device write | Setup cannot finish | The device joins but no configuration can be recorded |
| Claim limit | Shared with Wi-Fi, counts every MAC ever claimed | Removing nodes frees nothing. Raising it is a deployment setting |
| Device cleanup | A device a node still names is never deleted | A re-add needs only association, and a claim back reuses it |
| Certificates | A double tap can leave the first response holding a retired certificate | Same key, so association still verifies. A certificate that could not be attached is deactivated |
| Wi-Fi and Sidewalk claims at once | Two windows remain: a Wi-Fi certificate retired under a Wi-Fi record, or a live Wi-Fi certificate under a Sidewalk record | No lock, by choice. Only the owner or an admin can cause it, and the next claim repairs it |
| Clients | One that ignores `cloud_transport` cannot control the node | It publishes on the plain topic with no error |
| Capacity | Shadow API rate and Lambda concurrency in `us-east-1` are shared | With Wi-Fi traffic and other deployments in the AWS account |

## 17. Scope

Covered: setup, from-node messages, to-node messages from every sender, and group control, for messages that fit one frame. A removal keeps the device.

| Out of scope | Why |
|---|---|
| To-node responses | No transport has them |
| Devices whose credentials someone else wrote at manufacture | Recognising one needs registration to carry a hardware id |
| Schedules run by the cloud | A platform addition |
| OTA over the long-range link | §16 |
| Multi-frame messages | The codec's FHDR/FIDX framing is not implemented |

## 18. FAQs

**Why does the app carry the configuration?**
At 7–8 KB it does not fit the radio. The app is already on Bluetooth, and nothing has to survive a reboot.

**How does a to-node message reach a device out of range?**
The network queues it until the device next listens. There is no rejection to observe and no cloud timeout.

**Why is the transport in the topic, not the node id?**
The topic keeps other nodes' traffic off Sidewalk's rule, which is billed per match. The node id outlives firmware changes, so the type lives on the record.

**What if two to-node messages are sent at once?**
Writes to different parameters merge. Two writes to one parameter apply in arrival order, which may differ from send order.

**Does Sidewalk cost a deployment's other devices anything?**
Only group and room commands, through the two control rules (§15).

**Can a deployment outside `us-east-1` use Sidewalk?**
Yes, since only the Sidewalk resources are pinned there. The cost is a cross-region hop on the from-node path.

**Can the app talk to the device directly after setup?**
No. The radio belongs to the network, so everything goes through the cloud as a parameter write.
