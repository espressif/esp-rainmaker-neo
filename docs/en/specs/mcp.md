# MCP Server

## 1. Overview

The MCP server exposes a RainMaker Neo deployment to AI assistants over the
[Model Context Protocol](https://modelcontextprotocol.io). An assistant that speaks MCP —
Claude, or any other client — connects to one endpoint, authenticates the end user through
an OAuth flow, and can then find that user's devices, read their state, change it, and
manage their schedules, entirely within the permissions that user already has.

One Lambda, **`mcp-server`**, sits behind its own HTTP API. It answers JSON-RPC 2.0 on
`POST /v1/mcp` (`initialize`, `notifications/initialized`, `tools/list` and `tools/call`, and
nothing else) and serves its own protected-resource metadata, which names ESP User as the
authorization server. Clients sign in at ESP User directly.

It is deployed by `McpServerConstruct`
([src/mcp/handlers/core.py](../../../src/mcp/handlers/core.py)), wired up in
`rmng_core_stack.py`, on the reusable module in `src/mcp/mcpserver`.

The server calls rmng's own Go packages in-process — the same `group`, `node` and service
code the REST API uses. It is not a client of the REST API, and it has no data of its own.

### Key design decisions

1. **`list_devices` returns `group_id` on every full and summary row, so node-scoped tools need no second lookup; a `fields` projection keeps it only when named.**
2. **Tool descriptions state what the server does not do, because a tool list cannot express a refusal and a model would otherwise guess at a tool call.**
3. **A write is refused only when the node's config positively contradicts it, so nodes with missing or malformed metadata stay controllable.** Without a device acknowledgement, an undeclared parameter would otherwise report success.
4. **A value for a parameter the node declares as bool, int or float is converted from a quoted form (a bool also from 1/0, on/off, yes/no) and then validated, because smaller models resend the same payload and firmware rejects other types.**
5. **A tool failure is a successful JSON-RPC response with `isError: true` and a message for the model, so the assistant can recover in one turn.**
6. **`set_schedule` reads the node's schedule array, applies the change and writes the whole array back, because ESP RainMaker Neo keeps the authoritative set in the cloud.** Of two concurrent edits, the later write wins.

## 2. Why these tools

An MCP tool surface is a prompt, not just an API. The model chooses which tool to call from
the descriptions alone, so the surface is designed around the requests a user actually
makes rather than around the resources the backend happens to have.

In rmng every node belongs to **exactly one group** (the user's home) and optionally to
subgroups within it (rooms). Nothing exists outside a group. So a real request nearly always
starts from a human name — "the bedroom light" — and never from an id. Two consequences shape
the whole surface:

**Resolution must cost exactly one call.** Node-scoped tools need `group_id` as well as
`node_id`. A discovery tool that returned only `node_id` would force a second lookup for the
group, and a model that has learned to chain lookups will chain them everywhere. So
`list_devices` returns `group_id` on every row, and every description says so.

**Placement and state belong in the same answer.** "Which devices are in the kitchen" and "is
the kitchen light on" are one question asked twice. `list_devices` answers both, because a
node's group membership and its reported shadow are both reachable from its id.

Each description therefore names the sibling tool to use for every adjacent intent, and says
plainly when *not* to call the tool it describes. Those clauses are load-bearing: without
them models insert redundant lookup calls before every action.

Four further clauses were added after observed failures, and are covered by tests because they
are behaviour, not prose:

- **`set_params` bounds what a parameter is.** Given a request the device cannot serve, a model
  would otherwise invent a plausible key — `{"OTA": {"Trigger": true}}` for "run a firmware
  update" — so the description states that every device and parameter name must be one the
  device declared. Description alone could not carry this, though: see [Validating a
  write](#validating-a-write).
- **`set_params` hands timed requests to `set_schedule`.** "Every weekday at 7am" names a device
  and a state, which is enough to look like an immediate write. The description routes anything
  carrying a time, a delay or a repetition to `set_schedule`.
- **`list_devices` accepts a node id in `name`.** See the section below — an argument a model
  cannot fill correctly is a defect in the argument, not in the model.
- **`list_devices` and `list_groups` say what the server cannot do.** With no tool describing
  the boundary, "create a room" or "show me last month's energy" draws a speculative tool call
  instead of a straight answer. Both discovery tools now state that this server does not create,
  rename or move devices, homes or rooms, and does not read history.

A tool surface has no way to express "we do not do that", so the refusal has to live in the
description of the tool a model would otherwise reach for.

### Validating a write

`set_params` is a generic write — `{"<device>": {"<param>": value}}` — not a typed `set_hsv()`, so
nothing about its shape constrains what a model may put in it. For a while the only guard was the
description quoted above, and that was not enough for three reasons that no wording fixes:

- The description tells the model to skip discovery when it already holds the ids, which is the
  right instruction — so it can reach `set_params` having never seen the device's parameter list.
  "Use only what `list_devices` reported" is then a precondition the model cannot check.
- `list_devices`' `params` is the reported shadow: current values, not a specification. It carries
  no types, no ranges and no indication of what is writable.
- Device parameters are named by firmware, so the obvious name is often wrong. A colour light in
  the wild calls its hue, saturation and brightness `H`, `S` and `V`; asked to make the light red,
  a model sends `Hue` — semantically correct and unusable.

The consequence was the worst available failure. There is no acknowledgement from a device, so an
undeclared parameter was accepted, published, ignored by firmware, and reported as
`succeeded: 1` — the user was told a change happened that never did.

Writes are therefore validated against the node's own config before publishing, in
`NodeCfg.ValidateParams`, driven by `service/params`. Two things make it safe to enforce:

- **Only a positive contradiction rejects.** Config is firmware-reported and its ingest is never
  schema-checked, so sparse and malformed configs are normal. A missing `data_type`, an absent
  `properties` list, degenerate bounds, an undecodable config, a Matter node — each means the
  config cannot judge the write, and the write proceeds. Refusing on absent metadata would make
  working devices uncontrollable, which is a worse failure than the one being fixed.
- **A rejection is per node and total.** Nothing is published for a node whose write was refused,
  so a device is never left half-set, and the message names the parameters it does have. That
  turns a silent no-op into something a model corrects in one turn — the same reasoning as
  [§4 Errors](#4-errors).

`list_devices` gained `spec` for the same reason: parameter id to type, range and semantic type
(`{"Colour Light": {"H": "int 0-360, hue"}}`), built from the same `NodeCfg` the validator reads.
That last point is a constraint, not an implementation detail — a model told about a parameter in
`spec` and then refused for using it would be worse off than with no `spec` at all. The semantic
type is what makes a generic write usable: an id is whatever firmware chose, but `esp.param.hue`
is stable across every device, which is the mapping a typed API would have supplied for free.

Schedules are validated identically. A schedule's `action` is a params payload, so leaving it
unchecked would simply teach a refused model to route the same invented parameter through
`set_schedule` and surface the failure at 7am.

Rejection alone turned out to be the wrong answer for one class of mistake. A model that sends `{"Power": "true"}` for a boolean has the intent exactly right and the JSON type wrong, and the smaller models do not read the type out of the error and correct themselves — they retry the identical payload until they run out of turns, which left device control unusable on models whose reads and OAuth worked fine, at a tool invocation per attempt. Relaxing the check was not an option either: firmware fixes a parameter's type at creation and refuses an update of any other type (`ESP_RMAKER_INVALID_ARG`), so accepting the string would publish a message the device drops — the silent no-op again.

So the repair lives with the write. `service/params` is the seam every checked params write goes through: it reads the node's config, repairs the payload, has `NodeCfg.ValidateParams` judge the repaired one, and publishes that — the publish of the repaired payload, not the check, is the load-bearing part. `set_params` calls `ParamsService.Publish`, `set_schedule` calls `ParamsService.Check` because a schedule's action is stored rather than published, and the MCP tools are left with what is theirs: authorization, and how a refusal is reported per node. It is narrower than the validator: `params.Repair` turns a quoted boolean (`"true"`, `"on"`, `"1"`) or a quoted number (`"80"`) into one, against a `data_type` the config actually declares, and nothing else moves. An undeclared type, an unknown parameter, `"red"` for a boolean, `2` for a boolean, `"50.5"` for an int — all travel through untouched and are answered by the validator as before. The repair never makes a value acceptable: `"150"` on a 0-100 parameter becomes `150` and is then refused by the bounds check.

This covers the MCP caller only. Apps publish params straight to MQTT with scoped STS credentials
and no Lambda in the path, and the voice integrations publish through
core's to-node path unchecked, so neither is affected.

## 3. Tools

| Tool | Scope | Purpose |
|---|---|---|
| `list_devices` | user | Find devices by name, type, home or room; return placement and live state |
| `list_groups` | user | Homes and rooms — structure and device counts only |
| `list_schedules` | node | The schedules stored on one device |
| `set_params` | node(s) | Change device state now, one or many devices at a time |
| `set_schedule` | node | Add, edit, remove, enable or disable a schedule |

### list_devices

Reads the user's groups once — which also grants node permissions on the request context —
then fans out per device with [`parallel.ProcessParallel`](../../../src/utils/parallel/parallel.go):
one `node_details` read for the config and one shadow read for params and connectivity.
Filters that need no per-device I/O (`node_id`, `group_id`, `subgroup_id`) are applied first,
and only the devices of the requested page are read (see Paging below).

A device's user-visible name is **not** in its config: rmng's `NodeCfgDevice` carries an id
and a type, and the name lives in the `Name` parameter. The `name` filter therefore matches
against params as well as `config.info.name`, which is why shadows are read before filtering
rather than after.

`name` also matches the **node id**. That is not a semantic slip, it is the only thing that
works: a rmng node id is an arbitrary string with no distinguishing shape, so a model handed
`node_switch` cannot tell an id from a name, and the tool text — "call this first whenever the
user names a device" — points it at `name`. Documenting that `name` excludes ids does not teach
the model a distinction it has no way to draw; it only turns a resolvable request into an empty
result, which the model then reports to the user as "that device does not exist". Matching ids
costs one substring compare and removes the failure, so both argument descriptions say plainly
that an unclassifiable identifier belongs in `name`.

A device whose config or shadow cannot be read is still returned, with an `error` field. One
unreachable device must not blind the assistant to the rest of the home.

`fields` projects the response, accepting both top-level keys and dot paths
(`params.Light.Power`), and returns each value under the path it was asked for. `error` survives
the projection whether or not it was asked for: without it a device whose read failed is
indistinguishable from one that is genuinely offline, and the assistant reports the wrong thing.

#### Paging

Devices are returned in pages ordered by node id. `page_size` sets the page size (default 20, at
most 50; a quoted number is accepted) and a page also ends at about 40 KB of rows, always
holding at least one. The response is `{total, count, next_key, devices}` in that order,
so a client that cuts a long reply short still shows the cursor; without it the model never
asks for the next page. `start_key` continues from `next_key` and is a lower bound, not an
exact match, so a device removed between two pages does not strand the caller.

Each device costs a `node_details` read and a shadow read, so the page is filled lazily:
devices are read in batches no larger than the room left in the page. Without a `name` or
`type` filter a page reads exactly the devices it returns. With one, it stops reading once the
page is full, and `total` is left out unless that page started at the beginning and reached
the end, since counting would mean reading every device. The group walk that resolves access
is repeated on every page; it is a fixed cost per call that does not grow with the page.

`detail: "summary"` returns compact rows (`node_id`, `group_id`, `name`, `type`, `connected`,
`subgroup_names`, and `device`, the key `set_params` is addressed by; `devices` when a node
hosts several). It saves response size, not reads. Every call logs one `list_devices page`
line with its arguments, the devices read and returned, and the bytes.

### list_groups

Structure only — ids, names, device counts, and node ids when `include_devices` is set. It
deliberately returns no parameters, connectivity or config, so there is exactly one tool that
answers questions about devices.

`subgroups` is always serialised, empty array included. An omitted key reads to an agent as
"rooms unknown" and earns a second call; `[]` says plainly that the home has no rooms. This is
why `subgroups` carries no `omitempty` while `node_ids` — which is genuinely opt-in behind
`include_devices` — does.

### set_params

Authorizes and publishes per node, and reports each node separately: a caller cannot smuggle
a foreign node through alongside their own, and one unreachable device does not hide the
writes that did land. When no node could be written the call is reported as a tool failure
rather than a partial success.

The write goes to the desired shadow, so success means published, not applied.

### list_schedules / set_schedule

rmng holds the authoritative schedule set in the cloud (`node_details`, service `schedule`),
unlike classic RainMaker where the firmware merges operations it is sent. `set_schedule` is
therefore a **read-modify-write**: it reads the current array, applies the operation in Go,
and writes the whole array back through `ScheduleService.Put`, which bumps the version and
pushes the full set to the device. `enable`/`disable` set the stored `enabled` flag; there is
no separate firmware operation. Concurrent edits to one node's schedules will clobber each
other, and the tool description says so.

Triggers are written in human terms and converted to the device's wire form: `time` in
`HH:MM` becomes `m`, minutes past midnight; `days` becomes `d`, a weekday bitmask with Monday
in the lowest bit (`daily` 127, `weekdays` 31, `weekends` 96). A trigger already in device
form, or a relative `rsec` trigger, passes through untouched so a listed schedule can be
echoed straight back.

## 4. Errors

The server distinguishes two kinds of failure, and clients must too.

- **Protocol failures** — unparseable body, wrong JSON-RPC version, unknown method, unknown
  tool, missing or wrong-audience token — are JSON-RPC errors (`-32700`, `-32600`, `-32601`,
  `-32602`, `-32001`). No argument change fixes these.
- **Tool failures** — a device the caller cannot reach, a missing argument, an unparseable
  trigger, a parameter the device never declared — are successful JSON-RPC responses whose result
  carries `isError: true` and a message written for the model to act on ("call list_schedules to
  find it").

That split is what lets an assistant recover in one turn instead of reporting a dead end.
Internal error detail never reaches the client; it is logged instead. The one exception is an
error about the caller's own arguments — a JSON decode failure names the field and the shape it
expected, which is the thing that lets the model fix its next call, and reveals nothing about
how the service is built.

A partly-failed `set_params` is the one case that is neither: some devices were written and some
refused the parameters, which is an ordinary success response. It carries a `summary` naming what
did not land, because a model reading `succeeded` alone would otherwise report the whole request
done — tolerable when a node was merely unreachable, not when it rejected the write.

## 5. Authentication

End-user auth is OIDC only. Every request must carry `Authorization: Bearer <token>`, even
`initialize`, so a client discovers the OAuth flow on its very first call — an unauthenticated
request returns `401` with a `WWW-Authenticate: Bearer resource_metadata="..."` header
(RFC 9728). `initialize` and `notifications/initialized` do not *validate* the token;
`tools/list` and `tools/call` do.

Validation requires `aud` to be one of the server's own RFC 8707 names (`McpAudiences`: its
`/v1/mcp` URL on the execute-api host and, once mapped, on its custom domain), so a token for
another API must not authorize MCP calls (RFC 9068 §4, RFC 9700 audience restriction). ID tokens
are rejected; only access tokens are accepted. The JWKS is read from SSM and cached in-process.

The authenticated subject becomes an ordinary `rmngctx.RmngContext`, so every RBAC check in
the DB layer applies exactly as it does for the REST API. Authorization is not re-implemented
here: `authorizeNodeForUser` is the single chokepoint that checks both group access and node
membership, and every node-scoped tool goes through it.

### Signing in

1. `GET /.well-known/oauth-protected-resource` (or its path-inserted form,
   `/.well-known/oauth-protected-resource/v1/mcp`) names ESP User's issuer in
   `authorization_servers`, and as `resource` the server's name on the host the client used.
2. The client reads ESP User's authorization server metadata, which advertises
   `client_id_metadata_document_supported`.
3. It signs in at ESP User with the authorization code flow and PKCE, using the URL of its
   metadata document as its `client_id` and the `resource` from step 1. No registration is
   needed: every such client gets the `cimd-client-settings` row, which allows the
   MCP server's names ([Metadata-Document Clients](espuser/metadata-document-clients.md)).
4. ESP User grants `offline_access` and `smarthome` with whatever else the client asked for and the
   shared settings allow, and always shows its consent screen, which says the agent will control
   the person's devices. The MCP server refuses a token without `smarthome` with `403`
   `insufficient_scope`, since every tool reads or changes devices. The grant is not tied to the browser session the
   person signed in with (OIDC Core 1.0 §11): a connector acts while the person is away, so
   signing out of that browser leaves it working until it is revoked or expires.

A connector refreshes and revokes at ESP User's own `/oauth2/token` and `/oauth2/revoke` as a
public client. Each connector is its own entry in the person's connected apps, named by the host
that serves its document. Access tokens are short-lived JWTs and expire on their own.

## 6. Tool catalogue

[docs/mcp/rainmaker-mcp.json](../../../docs/mcp/rainmaker-mcp.json) is a machine-readable
snapshot of the live tool registry: names, descriptions and input schemas. Offline consumers —
the eval framework, docs generators — read it as the answer to "what does this server expose",
so it must never drift from the code.

It is also the source for the human-readable tool reference published at
<https://api.docs.neo.rainmaker.espressif.com/mcp/>, with the raw catalogue served beside it at
`/mcp/rainmaker-mcp.json` — the same page-plus-raw-spec convention the MQTT and event
references follow. `scripts/generate_mcp_reference.py` renders it and the `sync_mcp` CI job
publishes it, so `docs/mcp/rainmaker-mcp.json` stays the only copy in the tree.

`TestToolCatalogMatchesSnapshot` regenerates the catalog from `createServer()` and
byte-compares it, failing the build on any divergence. Regenerate with:

```sh
make update-mcp-schema
```

The resulting diff is the review artifact for a tool change. Because the descriptions decide
how models behave, rewording one is a behaviour change and should be evaluated as such.

The HTTP surface in front of these tools, the `/v1/mcp` endpoint and the protected-resource
metadata, is specified separately as OpenAPI in
[docs/api/MCP_Api_Swagger.yaml](../../api/MCP_Api_Swagger.yaml), rendered as the **MCP API**
tab of the API reference site.

## 7. Related

- [Schedules](schedules.md) — the schedule service the MCP tools read and write
- [Device management](device_management.md) — node config and shadow structure
- [Group](group.md) — groups, subgroups and the access model MCP inherits
