# Limits and Quotas

**S**oft limits are adjustable through AWS Support; **h**ard ones are not. Several
defaults are lower in some regions — check the
[AWS IoT Core quotas](https://docs.aws.amazon.com/general/latest/gr/iot-core.html)
page for the deployment's region before designing against a number.

## AWS limits


| Limit                                      | Value      | S/H   | Notes                                                                                                             |
| ------------------------------------------ | ---------- | ----- | ----------------------------------------------------------------------------------------------------------------- |
| Concurrent connections per account | 500,000 | S | 100,000 in some regions |
| Subscriptions per connection               | 50         | S     | Applies to an app and to a node alike. A bridge that subscribed per child would reach it, so it keeps to 6 subscriptions, using wildcards for its children. See [bridge.md](bridge.md#331-bounded-subscription-count) |
| Topic subscriptions per SUBSCRIBE          | 8          | H     | A node with many subgroups splits its subscribe                                                                   |
| MQTT payload | 128 KB | S | One params publish, node config, timeseries batch, or one message's trigger results from a node whose triggers core evaluates (all ids together) |
| Shadow document | 8 KB | S | Whole reported state; grows with device/param count |
| Shadow JSON depth                          | 8          | H     | `state.reported.params.<device>.<param>` is 5                                                                     |
| Shadow name                                | 64 B       | H     | `params-<group>[-<sub>…]` is ≤25 B — why ids are short                                                            |
| Topic slashes                              | 7          | H     | `.../groups/<g>/subgroups/<s>/control` uses 6. Basic Ingest's `$aws/rules/<rule>/` prefix is exempt               |
| Thing name                                 | 128 B      | H     | Node IDs are 36-char UUIDs                                                                                        |
| Indexable thing attributes (no thing type) | **3**      | H     | Things are created without a thing type, so 3 applies — not 50. The node's group uses one                               |
| Thing groups per thing                     | 10         | H     | Admin groups only                                                                                                 |
| Thing group hierarchy depth                | 7          | H     |                                                                                                                   |
| Direct child groups per thing group        | 100        | H     |                                                                                                                   |
| Dynamic thing groups per account | 100 | H |  |
| Persistent session expiry | 1 h | S | How long a `getGroupInfo` push to an offline node stays queued; past it the node recovers via its startup request |
| Unacked outbound publishes per client      | 100        | H     |                                                                                                                   |
| In-flight shadow messages per thing        | 10         | H     |                                                                                                                   |
| Rules per account / actions per rule | 1000 / 10 | S / H | Each rule in this deployment has 1–2 actions |
| Concurrent IoT Jobs per account | 500 | S | Each OTA update is a job. See [ota.md](ota.md) and the [IoT Jobs quotas](https://docs.aws.amazon.com/general/latest/gr/iot_device_management.html) |
| Targets per IoT job | 100 | H | Things and thing groups; a group counts as one |
| IoT job rollout rate | 1000 per minute | S | Nodes one job can start updating each minute |
| Inline session policy (STS `AssumeRole`)   | 2048 chars | H     | 5 groups or 4 shared subgroups per user — see below                                                              |
| `ListJobs` results per call                | 250        | H     | The dashboard's OTA job search reads every job, this many per call                                               |
| `ListJobs` calls per second                | 10         | S     | Per Region. An OTA job search over 10,000 jobs needs 40 calls                                                    |




## ESP RainMaker Neo limits

**S**oft limits change with a code or configuration change and a redeploy; **h**ard ones are fixed by the design or by a hard AWS limit.


| Limit | Value | S/H | Notes |
| --- | --- | --- | --- |
| Main groups per node | **1** | H | A second association moves the node: old group unlinked, shadow and user tags migrated. See [node_assoc.md](node_assoc.md) |
| Subgroups per node | **3** | H | A fourth add is rejected |
| Subgroups per group, nodes per group | unbounded | — | Only subgroups shared *to* a user cost session-policy budget |
| Full-access groups per MQTT session | 5 | H | Consequence of the 2048-char session policy; exceeding it fails credential issuance outright. See [user_auth.md](user_auth.md) §3.3, [group.md](group.md#capacity-limits) |
| Shared subgroups per MQTT session | 4 | H | Same budget, slightly dearer per entry; 5 fit where the region name is short |
| Sharing request validity | 24 h or 7 days | S | From creation, for an invite that names a user; 7 days for one that names nobody, such as a QR code |
| Association request validity | 5 min | S | Refreshed on each status update, so the Matter verify → confirm leg gets a fresh 5 min. See [node_assoc.md](node_assoc.md) |
| Node IDs per claimant | 20 | S | Lifetime cap, operator-configurable from 0 to 10000, deployment-wide or per user; reservations are never deleted, so a removed node does not return its slot. See [assisted-claiming.md](assisted-claiming.md) |
| Timeseries points per batch message | 100 | S | A device sends more points in another message; a larger cloud-recorded message is split. See [timeseries.md](timeseries.md#32-batch-topic-queue-and-ingestion-lambda) |
| Timezone on a cloud-recorded point | 64 bytes | S | The node's `esp.param.tz`, read from its reported shadow; a longer value is dropped and the points bucket in UTC. See [timeseries.md](timeseries.md#32-batch-topic-queue-and-ingestion-lambda) |
| Custom data per group, subgroup or user | 64 KB | S | The request body, or the stored map a request would produce; over it is 413. Can be raised up to DynamoDB's 400 KB item limit. See [custom-data.md](custom-data.md) |
| Custom data key name | 64 characters | S | `A-Z a-z 0-9 _ -` only; longer or other characters is 400. See [custom-data.md](custom-data.md) |
| Custom data keys per request | 200 | S | More is 400. Can be raised to about 250, where DynamoDB's hard 4 KB limit on an update applies. See [custom-data.md](custom-data.md) |
| Custom data `v` nesting | 28 levels | H | Objects and arrays; deeper is 400. DynamoDB nests an item at most 32 levels deep, and the levels around `v` take some of them. See [custom-data.md](custom-data.md) |
| Custom data numbers in `v` | 1e-130 to below 1e126 | H | Outside is 400. DynamoDB's number range. More than about 15 digits is rounded; send a longer number as text. See [custom-data.md](custom-data.md) |
| Group read with `?include=custom_data` | 6 MB | H | Lambda's synchronous response limit, about 96 groups and subgroups holding the full 64 KB; a larger read fails. Lambda's limit cannot be raised; read each group's custom data from its own route. See [custom-data.md](custom-data.md) |

