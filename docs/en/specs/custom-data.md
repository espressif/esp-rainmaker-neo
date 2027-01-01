# Custom Data

## Overview

Members of a group store small key-value data on the group or on one of its subgroups, and each user stores the same kind of data on their own account. Example: a home's theme, a Kitchen's timer, a user's last selected home.

- Each key carries a rule, `p`, naming which roles may read it and which may write it.
- Group data belongs to the group, not to the writer; user data belongs to the user.
- Both live in their own table, `rmng-custom-data`: for each group, subgroup and user, one item per role, holding the keys that role may read.
- Group and subgroup data is deleted with its entity, including when a subgroup is deleted.

**Why it is needed:** without it an app keeps such settings on the phone, as a phone app otherwise does for the last selected home, so another phone, another member or a reinstall starts without them.

### Key design decisions

| Decision | Why | Weighed and not chosen |
| --- | --- | --- |
| Its own table, `rmng-custom-data` | Every group load (node APIs, discovery, assume-role, voice assistants) reads whole `rmng-groups` items, and DynamoDB charges a read on the item's size whatever a projection returns ([read consumption](https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/read-write-operations.html)). Kept apart, 64 KB of custom data adds nothing to those loads | Attributes on the group row: up to 16 extra read units per row on every load. An item in the group's `rmng-groups` partition: every Query on that partition would have to range around it, and one that forgets pays again silently |
| One item per reader role of each entity (the group, each subgroup, each user) | A GET or `?include=custom_data` reads only the caller's item, which holds only the keys its role may read, so a member never pays to read keys hidden from it | One item per entity: one write per change instead of one per item holding the key, but every read pays for every key and filters out the hidden ones. One item per key: replace and clear hit the 100-item transaction limit, and the 64 KB cap needs a running total |
| Sort key `<role>#<entity>` | One role's items of a group and its subgroups share the `<role>#` prefix, so `?include=custom_data` reads them in one Query. A delete names each item's key: the roles an entity can have are known | `<entity>#<role>`: a delete by prefix, but `?include` needs one key per item in a BatchGetItem, charged even for an item that does not exist |
| Partition key `group#<groupId>` or `user#<userId>` | One partition holds a group's and its subgroups' data, so `?include=custom_data` reads the caller's item of the group and of each subgroup in one Query, and a user's data sits in the same table under the same rules | `group_id` alone, which fits groups only; a second table for users, which would copy every rule |
| A PATCH sets or removes only the keys it names in the implied role's item (`prim`, or `usr` on user data), which holds the whole map, failing if that map changed since the read, then replaces each other role's copy that changed. It reads only that item and builds the old copies from its map | The first read is eventually consistent, at half the cost; a stale read fails the lock like a racing write. Any change between the read and the write runs the checks again on a consistent read, up to twice, and a third change is 409, so no write lands on a stale perms or size check or loses another write. Every write takes the same lock on one item, so two members editing different keys at the same moment both land, the later after one retry. Each copy carries the `rev` of the write that produced it and is written only over an older `rev`, so a late write never replaces a newer copy | A transaction over every role item: no stale copy, but twice the write cost, and two writes at the same moment cancel each other with a transaction conflict. Rewriting each whole map under the same condition: the same safety, but larger writes. A transaction that also checks the entity's `rmng-groups` row: it can make an ordinary rename or delete of that row fail with a transaction conflict |
| A group's or subgroup's item is written at create only when `custom_data` is sent | An entity with no item reads `{}` and its first PATCH creates the map, saving a write on every create. A delete removes the entity's item, so a subgroup that reuses a deleted one's 3-character id starts empty, unless that delete failed (Known limitations). A user's item is created on the user's first PATCH: user ids are never reused, and sign-up stays untouched | Writing an empty map at every subgroup create: it also replaces what a failed delete left on a reused id, but costs a write on every create |
| A create checks the entity custom data, then writes the row, then the item; a refusal writes nothing, and if the item write fails the group or subgroup stays and the error says so | No transaction across two tables and no rollback path: the error names the created group or subgroup, so the client sends the data with PATCH instead of creating a second one, and until then the data reads `{}` | Deleting the row again, as when linking the creator fails today. One transaction over both tables, the only cross-table transaction in the product |
| One 64 KB cap on each entity's whole map | Every write reads and rewrites the implied role's item, which holds the whole map, so the cap bounds each write's cost (at most 16 read units on a consistent retry, 64 write units). It keeps about 96 entities within the 6 MB `?include=custom_data` response, and every item far under DynamoDB's 400 KB item limit. The cap is shared by every member of the entity (Known limitations) | A cap per member or per role: each write would have to count every member's or role's bytes separately, and the implied role's item, which holds them all, could still grow past 64 KB |
| Deleted in the same request as its entity, after the entity's row | One small partition, or the entity's items by their keys, one per role it can have. Every request on a subgroup's custom data reads the subgroup's row first, so once the row is gone it can't recreate the data, except in the race in Known limitations | The asynchronous group wipe that deletes automations: a second Lambda, a second grant, and data left readable until it runs |
| User routes have a Lambda of their own | The group Lambda stays group-only; both share the rules in Access Control | User routes in the group Lambda |

## Pre-requisites

- Group and subgroup routes: a signed-in member of the group, `subentity` members only on the subgroups of their grant.
- User routes: a signed-in user.

## Architecture

The parts the feature touches.

```mermaid
flowchart LR
    App[App or CLI]
    GL[Group Lambda]
    UL[User custom-data Lambda]
    M[(rmng-user-group-assoc)]
    G[(rmng-groups)]
    C[(rmng-custom-data)]
    App -- "group and subgroup custom-data routes, include=custom_data, create with custom_data" --> GL
    App -- "/v1/user/custom-data" --> UL
    GL -- "reads the caller's role" --> M
    GL -- "creates and deletes rows; reads a subgroup's row on each request for its custom data" --> G
    GL -- "reads, writes and deletes group and subgroup items" --> C
    UL -- "reads and writes the user's items" --> C
```

Both Lambdas apply the rules in Access Control from one shared module, so the role strings, the defaults and the 64 KB cap change in one place.

## Design

### Flows

A write. Any change to the map since the read repeats the steps from the read of the map, up to twice (Semantics).

```mermaid
sequenceDiagram
    participant App
    participant L as Group Lambda
    participant M as rmng-user-group-assoc
    participant G as rmng-groups
    participant C as rmng-custom-data
    App->>L: PATCH /v1/groups/g1/subgroups/k3x/custom-data
    L->>M: membership row: the caller's role
    L->>G: GetItem g1, k3x: missing is 404
    L->>C: GetItem prim#35;k3x, eventual (a retry reads consistently): the whole map
    L->>L: merge, check perms and the 64 KB cap, split by role
    L->>C: UpdateItem prim#35;k3x if its map is as read: set scene, remove old
    L->>C: PutItem each other role's copy that changed, if its rev is older
    L-->>App: 200, the keys the caller may read
```

On `/v1/user/custom-data` the user custom-data Lambda runs the same steps for `user#<userId>`, with no membership read and no row read: the caller is the user.

Which items a write changes. The implied role's item gets only the keys that changed; each other role's copy is rewritten whole when its keys, values or perms changed.

```mermaid
flowchart TD
    R[Read prim#35;k3x: the whole map] --> K{May the caller write each key, change its perms, stay under 64 KB?}
    K -->|no| X[4xx, nothing written]
    K -->|yes| A[Apply the patch, split the map by role]
    A --> P[UpdateItem prim#35;k3x: set or remove the changed keys, rev + 1, if its map is as read]
    P -->|map changed: up to twice, then 409| R
    P --> C{Each other role: did its copy change?}
    C -->|yes| W[PutItem the whole copy, if its rev is older]
    C -->|no| S[Skip]
```

On subgroup `k3x`, starting with one key `timer` that `sec` may read and `sub` may read and write:

| Write | Body | `prim#k3x` | `sec#k3x` | `sub#k3x` | Writes |
| --- | --- | --- | --- | --- | --- |
| Start | | `timer` 300 | `timer` 300 | `timer` 300 | |
| A `sub` member adds a key | `{"scene": {"v": "dinner"}}` | set `scene`, defaults `r: [sec, sub]`, `rw: [sub]` | adds `scene` | adds `scene` | 3 |
| A `sub` member changes a value | `{"timer": {"v": 600}}` | set `timer` 600 | `timer` 600 | `timer` 600 | 3 |
| The primary narrows a key's perms | `{"timer": {"v": 600, "p": {"r": ["sub"]}}}` | set `timer`, `r: [sub]` | removes `timer`, keeps `scene` | `timer` with `r: [sub]` | 3 |
| The primary adds a key only it may read | `{"note": {"v": 1, "p": {"r": []}}}` | set `note` | unchanged | unchanged | 1 |

A create with `custom_data`.

```mermaid
sequenceDiagram
    participant App
    participant L as Group Lambda
    participant G as rmng-groups
    participant C as rmng-custom-data
    App->>L: POST /v1/groups/g1/subgroups with custom_data
    L->>L: check the entity custom data, with first-write defaults
    alt entity custom data refused
        L-->>App: the reason, nothing written
    end
    L->>G: write row g1, k3x
    L->>C: BatchWriteItem of each role's item (a create with none skips this)
    alt the write fails
        L-->>App: the reason's status: "Subgroup k3x was created, but its custom data was not saved"
    else
        L-->>App: 201
    end
```

A delete.

```mermaid
sequenceDiagram
    participant App
    participant L as Group Lambda
    participant G as rmng-groups
    participant C as rmng-custom-data
    App->>L: DELETE /v1/groups/g1/subgroups/k3x
    L->>G: delete row g1, k3x
    L->>C: BatchWriteItem: delete prim#35;k3x, sec#35;k3x, sub#35;k3x, node#35;k3x, ad#35;k3x
    L-->>App: 200
    Note over L,C: DELETE /v1/groups/g1 instead deletes the group's own items, prim#35;NONE and its copies
```

A group read with `?include=custom_data`: one Query per group, in parallel.

```mermaid
sequenceDiagram
    participant App
    participant L as Group Lambda
    participant G as rmng-groups
    participant C as rmng-custom-data
    App->>L: GET /v1/groups?include=custom_data
    L->>G: Query each group (as without include)
    L->>C: Query group#35;g1, sort key begins with the caller's role (sub#35;), keeping the group and the subgroups in its grant
    L-->>App: each group and subgroup with the keys the caller may read
```

### Cost

| Request | `rmng-groups` | `rmng-custom-data` |
| --- | --- | --- |
| Any group load without `include` | As without custom data | None |
| `GET /v1/groups?include=custom_data` | As without custom data | One Query per group, charged on the summed size of the caller's role items of the group and its subgroups (0.5 read units per 4 KB), including a subgroup outside a `sub` member's grant, which is read and left out |
| GET on a custom-data route | One read of the subgroup's row on a subgroup route, none on a group or user route | One GetItem of the caller's role item |
| PATCH or DELETE on a custom-data route | One read of the subgroup's row on a subgroup route, none on a group or user route | One eventually consistent GetItem of the implied role's item (0.5 read units per 4 KB), then one write of it and one of each copy that changed, each charged on its size at 1 write unit per KB. A key is in up to 5 items on a subgroup (`prim`, `sec`, `sub`, `node`, `ad`). A request that changes nothing writes the implied role's item and every copy again, so sending a request again repairs a copy whose write failed; one that names no key, or finds no item and stores nothing, writes nothing. A stale first read or a racing write costs one consistent read and one write more |
| Create a group or subgroup with `custom_data` | As without custom data | No read: the entity and its generated id are new. One BatchWriteItem that puts the item of each role (4 on a group, 5 on a subgroup), `{}` for a role that may read no key: 1 write unit per KB of each. None without `custom_data` |
| Create a group without `custom_data` | As without custom data | None |
| Group or subgroup delete | As without custom data | One BatchWriteItem that deletes the entity's item of each role by its key (4 on a group, 5 on a subgroup), no read |

The table is pay-per-request, so it has no fixed cost.

## APIs

### Routes

| Method | Path | Does |
| --- | --- | --- |
| GET | `/v1/groups/{groupId}/custom-data` | Read the main group's entity custom data the caller may read |
| PATCH | `/v1/groups/{groupId}/custom-data` | Add, change or delete keys on the main group |
| DELETE | `/v1/groups/{groupId}/custom-data` | Clear every key on the main group; primary only |
| GET | `/v1/groups/{groupId}/subgroups/{subGroupId}/custom-data` | Read one subgroup's entity custom data |
| PATCH | `/v1/groups/{groupId}/subgroups/{subGroupId}/custom-data` | Add, change or delete keys on one subgroup |
| DELETE | `/v1/groups/{groupId}/subgroups/{subGroupId}/custom-data` | Clear every key on one subgroup; primary only |
| GET | `/v1/user/custom-data` | Read the caller's own entity custom data |
| PATCH | `/v1/user/custom-data` | Add, change or delete keys on the caller's own data |
| DELETE | `/v1/user/custom-data` | Clear every key on the caller's own data |

- `GET /v1/groups` and `GET /v1/groups/{groupId}` embed the caller's readable data as `custom_data` on each group and subgroup only with `?include=custom_data`: every group and subgroup may carry up to 64 KB, which can cross the Lambda response limit.
- GET on the custom-data routes takes an optional `keys` query parameter, comma-separated, to return only those keys.

`POST /v1/groups` and `POST /v1/groups/{groupId}/subgroups` accept an optional `custom_data` with the same value with perms shape:

- It is validated with first-write defaults for the creator's role: the primary for a new group, the caller's role on the parent group for a subgroup.
- It is checked before the group or subgroup row is written: if it is refused, nothing is created and the create answers with the reason.
- It is written right after the row. If that write fails, the new group or subgroup stays, and the create answers with the reason's status and a message that names it: `Subgroup k3x was created, but its custom data was not saved: <reason>. Send it with PATCH`.

### Body

```json
{
  "custom_data": {
    "theme": {"v": {"dark": true}},
    "scene_list": {"v": ["movie"], "p": {"rw": ["prim", "sec"]}},
    "layout": {"v": {"cols": 2}, "op": "replace"},
    "old_key": null
  }
}
```

- `custom_data` is required and must be an object.
- Each value with perms is an object with `v` (any JSON), optional `p`, optional `op`, or `null` to delete the key.
- `p.r` (roles that read) and `p.rw` (roles that read and write) are arrays of role strings. Unknown fields in a value with perms or in `p` are rejected.
- `op` is `merge` (the default) or `replace`; see Semantics. It is never stored.
- Key names match `^[A-Za-z0-9_-]{1,64}$`. `.` is reserved so nested-path addressing can be added later without breaking stored keys.
- Keys starting with `_` belong to the product, so members can't take names the product needs and an app can tell who wrote a value. A member request that names one is 400, create, update or delete alike.
- A successful PATCH answers with the entity custom data the caller may now read: the map itself, with no wrapper. GET answers with the same shape, `{}` when nothing is stored, and 404 for a subgroup that does not exist.
- Deleting a key that does not exist is a no-op and still 200.

### Semantics

- Merge, not replace, at both levels. At the map level, keys not named in the request are untouched and `null` deletes a key.
- Inside an existing key, `v` merges per RFC 7396 unless `op` is `replace`: objects merge field by field, `null` removes a field, arrays and scalars replace.
- A new key's `v` is stored as sent, nulls included; to store a `null` field on an existing key, use `op: replace`.
- An omitted `r` or `rw` list keeps the stored one, so a value-only update never changes a key's rule. On a key's first write the defaults in Access Control fill what the request leaves out.

All-or-nothing: every key is validated and permission-checked against the stored entity custom data before anything is written, and one failure rejects the whole request. The write then sets or removes only the keys the request names in the implied role's item, and fails if its map changed since the read; the request is then checked again on a consistent read, up to twice, and a third change is 409.

| Two writes at the same moment | Result |
| --- | --- |
| To different keys | Both land, the later after one retry |
| To the same key, even to different fields of its `v` | The later one merges into the value the earlier one stored, so both changes land |
| One changes a key's perms, the other its value | The value write is checked again against the new perms: it lands if its role may still write the key, otherwise 403 |
| Both create the same key | The later one is checked again against the key as the earlier one stored it: it lands if its role may write the key, otherwise 403 |

## Access Control

### Roles

The caller's role comes from its group membership row, which each custom-data operation reads; create and `?include=custom_data` already hold it.

| Stored `access_type` | Role in a rule | Reaches |
| --- | --- | --- |
| `primary` | `prim` | group and every subgroup |
| `secondary` | `sec` | group and every subgroup |
| `subentity` | `sub` | only the subgroups on its grant |
| `controller` (a device) | none | nothing: GET answers 404, PATCH and DELETE are refused at the edge with 403 because the controller role may only invoke GET, and its group read carries no `custom_data` |

Role strings are short because every key stores them: `prim`, `sec`, `sub`, `usr`, `node` for a group's nodes, and `ad` for admin.

- A rule on the main group may name `prim`, `sec`, `node` and `ad`; on a subgroup also `sub`. Any other string is 400, and `prim` is dropped on the way in.
- `node` and `ad` are stored but grant nothing yet, and a new key's default `r` leaves them out.

On user data the caller is always the user, with role `usr`:

- `usr` is implied like `prim` and dropped if a request names it. Only `ad` may be named, stored for the admin access to come.
- Product keys (`_`) follow the Reserved keys rule: admin routes will write them, and `usr` reads one when its `r` names `usr`, so a user can read a product key but not change it.
- A device principal gets 403 on GET; PATCH and DELETE are refused at the edge.

### Rules

| Rule | Behaviour |
| --- | --- |
| Defaults on a key's first write | `r` omitted means every member role for that entity; `rw` omitted means the writer's role. The implied roles are on top of both |
| Defaults on later writes | An omitted list keeps the stored one |
| Create | Any member may create a key that does not exist, with any valid perms |
| Update or delete | The caller's role must be in the existing key's `rw` list |
| Change perms | Only `prim` may change an existing key's `r` or `rw` list; any other member sending a different list is 403. Resending the stored list, in any order, is not a change |
| Clear | Only `prim` may clear a group's or subgroup's map; any other member is 403. A user clears their own. Reserved `_` keys stay |
| Reserved keys | `_`-prefixed keys are the product's: only admin routes may create, change or delete them, `prim` is not implied for write there, and admin sets `r` per key, defaulting to every member. Until those routes exist every member write to one is 400 |
| Read | A key is returned only if the caller's role is in its `r` or `rw` list, so a role that may write a key always sees it; otherwise it is absent, not an error. A write naming such a key is refused with a 403 that names it, so a member can learn a hidden key exists but never its value or perms; this is accepted |
| Primary implied | `prim`, and `usr` on user data, reads and writes every key whatever the lists say, so a secondary can share a key but never lock the primary out, and every key stays deletable. It is never stored |
| Admin | `ad` gets a member-written or user-written key only when its lists name `ad`, so a product owner sees end users' data only where a writer opts in |
| Effective perms | A read shows the implied roles first, then the stored list: stored `{"r": ["sec"], "rw": []}` reads back as `{"r": ["prim", "sec"], "rw": ["prim"]}` |
| Empty write | `"rw": []`, or a list naming only `prim`, stores an empty list: only the implied roles may change or delete the key |
| Size | A request body, or the stored map a request would produce, over 64 KB is 413. Each item holds at most the entity's map and its `rev`, so DynamoDB's 400 KB item limit still holds |

Default perms on a key's first write, per entity (stored, then as a read shows them):

| Entity | `r` omitted | `rw` omitted |
| --- | --- | --- |
| Group | `["sec"]`, read as `["prim", "sec"]` | written by `prim`: `[]`, read as `["prim"]`; by `sec`: `["sec"]`, read as `["prim", "sec"]` |
| Subgroup | `["sec", "sub"]`, read as `["prim", "sec", "sub"]` | written by `prim`: `[]`, read as `["prim"]`; by `sec`: `["sec"]`, read as `["prim", "sec"]`; by `sub`: `["sub"]`, read as `["prim", "sub"]` |
| User | `[]`, read as `["usr"]` | `[]`, read as `["usr"]` |

### What sharing changes

- A key the primary writes without `p` stays primary-only among members; a key a secondary writes, through PATCH or with a new subgroup, is writable by every secondary.
- A key that several roles should edit, such as a scene list, names them, as in `"rw": ["sec"]` or `"rw": ["sub"]`. An omitted list is kept on later writes, so that choice survives every value-only update.
- Because `prim` is implied rather than stored, the admin and node access to come need no migration.

Personal preferences about a group, such as one member's favourites in a shared home, are not group data and belong in that member's own user custom data.

Unsharing changes nothing stored. The former member simply no longer resolves a role.

## Data model with lifecycle

Example: home `g1` with subgroup `k3x` (Kitchen), and user `u1`, as stored in `rmng-custom-data`.

| `entity_id` | `sub_entity_id` | `custom_data` |
| --- | --- | --- |
| `group#g1` | `prim#NONE` | `{"theme": {"v": "dark", "p": {"r": ["sec"], "rw": []}}}` |
| `group#g1` | `sec#NONE` | `{"theme": {"v": "dark", "p": {"r": ["sec"], "rw": []}}}` |
| `group#g1` | `prim#k3x` | `{"timer": {"v": 300, "p": {"r": ["sec", "sub"], "rw": ["sub"]}}}` |
| `group#g1` | `sec#k3x` | the same `timer` |
| `group#g1` | `sub#k3x` | the same `timer` |
| `user#u1` | `usr#NONE` | `{"last_home": {"v": "g1"}}` |

| Attribute | Type | Holds |
| --- | --- | --- |
| `entity_id` | String, partition key | `group#<groupId>` or `user#<userId>` |
| `sub_entity_id` | String, sort key | `<role>#<entity>`: the entity is `NONE` for a group or a user and the subgroup id for a subgroup. The implied role's item (`prim`, or `usr` on user data) holds every key and is the source of truth; each other role's item is a copy holding the keys whose `r` or `rw` names that role, every `_` key also in `ad`'s. A `_` key stays in the implied role's item even when that role can't read it: every write reads, locks and rebuilds the copies from that one item, so a key left out of it would drop out of every copy |
| `custom_data` | Map | Key to `{v, p{r, rw}}`, a nested map per key so a write can set or remove one key. `v` and `p` are the API's names too, kept short because every stored key repeats them. The lists hold only the roles a member chose, never the implied `prim` or `usr`. `p` is left out when both lists are empty, as on most user data, and reads back as empty lists. `v` is stored in DynamoDB's own type (String, Number, Boolean, Null, List or Map), so it reads in the console and exports. Numbers are 64-bit floating point, as in JavaScript: `1.0` reads back as `1`, and a number longer than about 15 digits is rounded, so send a long id as text. A number outside 1e-130 to below 1e126, or an empty field name, is refused with 400 |
| `rev` | Number | The write that produced the item, counted on the implied role's item. A copy is written only over an older `rev` |

| Event | What happens to the entity's items |
| --- | --- |
| Group or subgroup created | Written with the create's `custom_data`, which also replaces anything a deleted subgroup with the same id left behind. With none, no items until the first PATCH |
| First write | The implied role's item is created on the condition that it still does not exist; if another write created it first, the request is checked again on a fresh read. Each copy is created as the write needs it |
| PATCH | Only the named keys are set or removed in the implied role's item, then each role's copy that changed is replaced; an item left with no keys stays as `{}` |
| DELETE on a custom-data route | Every key but the `_` keys is removed; the items stay |
| Subgroup deleted | Its items are deleted in the same request, after the subgroup row |
| Group deleted | Its own items are deleted in the same request, after the group's rows. A group is deleted only once it has no subgroups, so each subgroup's delete already took its items |
| Member unshared | Nothing |
| User account deleted | Deferred: there is no account delete today. When it is added, it deletes partition `user#<userId>` |

- **If the custom-data delete fails** once the row is gone, the failure is logged and the entity's delete still succeeds: answering an error would not bring the entity back. Known limitations says what is left.

A `custom_data` map that fails to read is an error, never an empty map, which would let the next write skip the perms check on the keys it names. On `?include=custom_data`, one entity's read error fails the whole read.

## Security analysis

- 404 rather than 403 for a membership miss means the response never reveals whether a group exists.
- A hidden key's value and perms never leave the server; the Read rule says what a member can learn. Key names are therefore not private: an app must not put personal or secret information in one.

## Limits

| Limit | Value | Soft/hard | To raise |
| --- | --- | --- | --- |
| Custom data per group, subgroup or user | 64 KB, the body or the stored map a request would produce | Soft | Change the cap in the shared custom-data service and redeploy. DynamoDB's 400 KB item limit is the ceiling, and a larger cap fits fewer groups in the 6 MB `?include=custom_data` read |
| Key name | 1 to 64 characters from `A-Z a-z 0-9 _ -` | Soft | Change the key pattern in the same service and redeploy. Every stored key carries its name, so longer names use more of the 64 KB |
| Keys per request | 200, so an update expression, one SET or REMOVE per key, stays under DynamoDB's 4 KB expression limit | Soft, up to about 250 | Change the limit in the same service and redeploy. DynamoDB's 4 KB expression limit is hard and sets the ceiling |
| `v` nesting | 28 levels of objects and arrays | Hard | DynamoDB nests an item at most 32 levels deep, and `custom_data`, the key and `v` take some of them |
| Numbers in `v` | 1e-130 to below 1e126, exact to about 15 digits | Hard | DynamoDB's number range; send a longer number as text |
| Group read with `?include=custom_data` | 6 MB response, Lambda's limit: about 96 groups and subgroups holding the full 64 KB | Hard | Lambda's synchronous response limit cannot be raised. Read each group's custom data from its own route instead |

All are also in [limits.md](limits.md).

## Probable design: nodes and admin

Not built. It shows how nodes and admins fit the same table, checks and write path; the rows under Open questions need an answer first.

### Entities and roles

`node` and `ad` act in two ways: as a role named on another entity's keys, and as the implied role of an entity of their own.

| Entity | Partition key | Implied role | Roles a key may name | Example |
| --- | --- | --- | --- | --- |
| Group | `group#<groupId>` | `prim` | `sec`, `node`, `ad` | The home's timezone, read by its nodes |
| Subgroup | `group#<groupId>` | `prim` | `sec`, `sub`, `node`, `ad` | A room's settings, read by the nodes in it |
| User | `user#<userId>` | `usr` | `ad` | A support PIN the user lets an admin read |
| Node (new) | `node#<nodeId>` | `node` | `prim`, `sec`, `sub`, `ad` | Calibration data the node writes and its members read |
| Admin (new) | `admin#<deployment>` | `ad` | `usr`, `node` | A notice the admin writes and every user reads |

The sort key stays `<role>#<sub entity>`, so every reader, a node or an admin included, gets one item holding only the keys it may read:

| Who reads what | Partition key | Sort key |
| --- | --- | --- |
| A node reads its group's data | `group#g1` | `node#NONE` |
| A node reads its subgroup's data | `group#g1` | `node#k3x` |
| A node reads its own data | `node#n1` | `node#NONE` |
| A secondary reads a node's data | `node#n1` | `sec#NONE` |
| An admin reads a user's data | `user#u1` | `ad#NONE` |
| An admin reads the admin data | `admin#<deployment>` | `ad#NONE` |
| A user reads the admin data | `admin#<deployment>` | `usr#NONE` |

### Node and admin as roles

| | `node` | `ad` |
| --- | --- | --- |
| Who gets the role | A node whose membership row is in the group, or in the subgroup for a subgroup's data | A caller who passes the admin check the other `/v1/admin` routes use |
| Reads | Keys whose `r` or `rw` names `node` | Keys whose `r` or `rw` names `ad`, and every `_` key |
| Writes | Keys whose `rw` names `node` | Keys whose `rw` names `ad`, and every `_` key |
| Request | An event on `to_cloud`, answered on `from_cloud`, like `getGroupInfo` | Routes under `/v1/admin` for a group's, subgroup's or user's custom data |
| Learns of a change | An event on `from_cloud` when its copy changes, and a read on connect | Its next GET |

A node reads its group's data:

```mermaid
sequenceDiagram
    participant N as Node
    participant L as Node Lambda
    participant M as rmng-group-node
    participant T as rmng-custom-data
    N->>L: custom-data request on to_cloud
    L->>M: read the node's membership row
    M-->>L: group g1
    L->>T: GetItem group#g1, node#NONE
    T-->>L: only the keys that name node
    L-->>N: the keys, on from_cloud
```

An admin writes a `_` key on a user's data:

```mermaid
sequenceDiagram
    participant A as Admin
    participant L as Admin Lambda
    participant T as rmng-custom-data
    A->>L: PATCH {"_plan": {"v": "pro", "p": {"r": ["usr"]}}}
    L->>L: admin check
    L->>T: read user#u1, usr#NONE
    L->>T: update usr#NONE, failing if the map changed
    L->>T: replace the copy ad#NONE
    L-->>A: 200
```

### Node entity data

| Point | Design |
| --- | --- |
| Members' role | From the caller's membership of the node's group: `prim`, `sec`, or `sub` when the grant includes a subgroup the node is in |
| Defaults on a key's first write | `r` omitted means `prim` and `sec`; `rw` omitted means the writer's role |
| Settings for the node | A key a member writes is readable by the node, since `node` is implied, and the node gets the change event |
| Size | Its own 64 KB cap, so a node never uses up its group's space |
| Removal from the group, or a reset | Deletes the node's custom data, so the next owner never sees the last one's |

Values that change often, such as readings, stay in params or timeseries: every write here rewrites the implied role's item and each copy holding the key.

### Admin entity data

| Point | Design |
| --- | --- |
| Scope | One entity for the deployment, shared by all its admins |
| Who writes | Admins only; a list naming `usr` or `node` in `rw` is 400 |
| Defaults on a key's first write | `r` omitted means `ad` only, so nothing reaches users or nodes unless an admin says so |
| Reads | All users read one item and all nodes another, so clients read on launch or connect and keep the result, not on every screen |

### Open questions

| Question | Why it matters |
| --- | --- |
| May an admin write member-written keys, or only read those naming `ad`? | Decides whether `ad` in `rw` is accepted on group and user data |
| Should the primary be able to delete a key the node wrote? | `node` is implied on node data, so the primary can only when the key's `rw` names `prim` |
| Is admin data per deployment or per admin? | Per admin would be `admin#<userId>`, and could not be read by users as one item |
| How does a node read a map near 64 KB? | One reply must fit the 128 KB MQTT message limit, so a group's and a subgroup's data are answered separately |

## Known limitations

| Limitation | What a client sees |
| --- | --- |
| A PATCH that checked the subgroup's row just before the subgroup's delete, and read its custom data just after | It can write that subgroup's map after the delete, leaving data as in the row below |
| A failed custom-data delete after its entity's row is gone | Requests on the deleted subgroup answer 404, but if a new subgroup created without `custom_data` takes the id, its members can read and change the old data as their role allows; once the group is deleted, the data stays in the table, unreachable |
| One 64 KB cap per entity, shared by every member and counting keys the caller cannot read | One member can use up the space for the others: there is no cap per member or per role. A write can be refused with 413 because of keys another member wrote, including keys the caller cannot see, and the message says only that the data is over 64 KB. The primary can always free space, by deleting any key or clearing the map |
| A copy write that fails after the implied role's item is written | The request answers 500: "Custom data was saved, but some members may still see the old data. Send it again." Until it is sent again, that role's members read the old copy, including a key the write took from them; a later write repairs the copy only if it changes a key in it |
| A PATCH still writing its copies while its subgroup is deleted | A copy written after the delete stays in the table. If a new subgroup created without `custom_data` takes the id, members of that role read the old copy |

## Out of scope

| Decision | Waits for |
| --- | --- |
| Admin routes for `_` keys, and per-deployment admin access to member-written keys | The admin custom-data feature |
| Deleting a user's data with their account | A user-account delete |
