# Online / Offline Push Notifications

> Builds on the [notifications dispatcher](notifications.md) and the [mobile push channel](notifications-push.md). This page covers only the online/offline behaviour.

## What it is

When a node goes offline or comes back online, every user who can see that node gets a push notification on their phone.

## Why it is needed

Users find out a device is down only when they open the app. A push tells them right away, so they can check power or Wi-Fi.

## Pre-requisites

- The node is in a group (see [group.md](group.md)).
- The user has registered their phone for push (see [Register Endpoint](notifications-push.md#register-endpoint)).

## How it works

The existing `shadow_notify_rule` and notifications Lambda carry online changes; no new infrastructure is involved.

```
Node goes offline                         Node comes online
  |                                         |
  v                                         v
presence_event_handler                    firmware writes
(10 s check, then writes online=false)    online=true
  |                                         |
  +------------> params-<group> shadow <----+
                        |
                        v
              shadow_notify_rule  (already fires when `online` changes)
                        |
                        v
              notifications Lambda
                        |
                        v
              push service --> SNS --> APNS / GCM --> phone
```

1. The node's `online` value changes in its `params-<group>` shadow. See [node_connection.md](node_connection.md) for when that happens.
2. `shadow_notify_rule` fires and calls the notifications Lambda.
3. The Lambda sees that `online` changed from an earlier value and the update did not bump `notify`, so it sends the event to the `push` service. It does this even if the node's `notify` map has no `push` key.
4. The push service sends `node_disconnected` or `node_connected` to every phone of every user in the group.

## Who gets it

The same users who get `node_alert` for this node, using the normal [group fanout](notifications.md#group-fanout-semantics):

- Group-level users (owners) always get it.
- Subgroup users get it only if the node is in their subgroup.
- Shared users are included, because accepting a share adds them to the group or subgroup.

## What the user sees

| | Node goes offline | Node comes online |
|---|---|---|
| Event name | `node_disconnected` | `node_connected` |
| Title (default) | `Device offline` | `Device online` |
| Body (default) | `Node {nodeID} is offline` | `Node {nodeID} is back online` |
| `event_data` | `{ "event_type": "rmaker.event.node_disconnected", "type": "node_disconnected", "data": { "nodeID": "<id>" }, "ts": <unix> }` | `{ "event_type": "rmaker.event.node_connected", "type": "node_connected", "data": { "nodeID": "<id>" }, "ts": <unix> }` |
| Category | `node_connectivity` | `node_connectivity` |
| Grouping ID | `<nodeID>.connectivity` | `<nodeID>.connectivity` |
| APNS collapse ID | `<nodeID>.connectivity` (SHA-256 hex if over 64 bytes) | `<nodeID>.connectivity` (SHA-256 hex if over 64 bytes) |

- iOS: both events carry the same APNS collapse ID, so the newer one replaces the older one for that node.
- Android: every push is a separate notification. The app does not collapse by `notif_grp_id`, so a flapping node stacks notifications.
- `event_type` sits at the top level of `event_data`, where the Android app looks before falling back to `type`. It maps the two values to its `node_offline` / `node_online` channels.
- Title and body can be overridden per locale in `push_text_config.json`, the same as `node_alert`.

## When no push is sent

| Case | Why |
|---|---|
| Node reconnects within 10 s (reboot, short Wi-Fi drop) | `presence_event_handler` sees the new session and never writes `online=false`, so `online` never changes. |
| First `online=true` of a new node | The previous state has no `online` value, so this is a first report, not a reconnect. |
| Node is not in any group | `shadow_notify_rule` skips the bare `params-` shadow, so there is no one to send to. |
| The same update also bumps `notify.version` | It is handled as a normal `node_alert`. |
| User has no phone registered | Nothing to send to. |

There is no extra delay, rate limit or mute setting. A node that keeps dropping for more than 10 s sends a push on every change: iOS shows only the latest per node, Android stacks them.

## Testing

- Unit: the push service builds the right event for `online` going `true → false`, `false → true`, and for a normal notify update.
- Unit: an online-only update reaches `push` even when `notify` has no `push` key. When `prev_state` has no `online`, it does not.
- Unit: an event name with no configured text still gets a title and body.
- Integration (push mock via `push_mock_sqs_url`): disconnect a node and expect `node_disconnected` on every registered endpoint of each group user. Reconnect it and expect `node_connected`. A reconnect within 10 s produces nothing.

## Not covered

- Bridge child nodes. Their `online=true` is written only to `iparams`, which `shadow_notify_rule` does not watch, so they get the offline push but not the online one.
- Muting per user or per node.
- Replacing an earlier notification on Android. The Home app would need to post connectivity notifications with `notif_grp_id` as the notification tag.
- Opening the node screen when the notification is tapped.
