---
description: Go coding standards and best practices for the rmng project
paths:
  - "**/*.go"
---

# Go Standards for ESP RainMaker Neo

## Helpers: use these before writing your own

| Need | Use | Where |
|---|---|---|
| Parse a request body | `rmngrequest.ExtractRequestStruct(request, &req)` | `src/utils/rmngrequest` |
| Identify the caller of a data API request | `principal.FromAPIRequest(ctx, request)`; `nil` → `401` | `src/rmneo/principal` |
| Page size from the query string | `rmngrequest.ParsePageSize(request.QueryStringParameters)` | `src/utils/rmngrequest` |
| Build an API response | `utils.APIGwRespJSON(status, body)`, `utils.NewAPIStatus("<message>")` | `src/utils/common.go` |
| Return an API error | `rmerror.NewRMError(err, "Failed to <action>").WithClientStatus(status, "<client message>")`, then `utils.APIErrorRespJSON(err)`; any other error answers `500` | `src/utils/rmerror`, `src/utils/common.go` |
| OAuth error response | `oidc.OAuthErrorResp(status, code, description)` | `src/utils/oidc` |
| AWS clients and region | `awscommon.GetDynamoDBClient()` and siblings, `awscommon.GetRmngRegion()` | `src/utils/awscommon` |
| RBAC actions | the constants in `src/utils/actions.go` | `src/utils/actions.go` |
| Slice: contains, find, sort, copy | `slices.Contains`, `slices.ContainsFunc`, `slices.IndexFunc`, `slices.SortFunc`, `slices.Clone` | Go standard library |
| Slice: remove by a condition, split into chunks | `slices.DeleteFunc`, `slices.Chunk` | Go standard library |
| Slice: remove duplicates, union, difference | `collections.Unique(items)`, `collections.Union(lists...)`, `collections.Difference(a, b)` | `src/utils/collections/slice.go` |
| Map: copy, merge, sorted keys | `maps.Clone`, `maps.Copy`, `slices.Sorted(maps.Keys(m))` | Go standard library |
| Struct: convert to or from a map or another struct | `utils.ConvertAnyToAny(source, &target)` | `src/utils/type.go` |
| Struct: compare | `==`, or `reflect.DeepEqual` when it holds slices or maps | Go standard library |
| JSON: nested map from a dotted path, `"Light.Power"` -> `{"Light": {"Power": value}}` | `jsonutil.ToJson(path, value)` | `src/utils/jsonutil` |
| JSON: what changed between two maps | `convert.ComputeJSONDelta(old, new)` | `src/utils/convert/json.go` |
| Set | `map[T]bool`, checked with `set[item]` | Go built-in |
| Pointer to a value | `utils.Ptr(value)` | `src/utils/type.go` |
| Untyped value (`any`) to string, number or bool | `utils.ToString`, `utils.ToNumber`, `utils.ToBool` | `src/utils/type.go` |
| Run a function over a list in parallel | `parallel.ProcessParallel` | `src/utils/parallel` |

## Layers

Every Go package under `src/` belongs to one layer. A package imports only what its row in the table below allows.

| Layer | Where | What it does | May import | Must not import |
|---|---|---|---|---|
| Handlers | `src/MODULE/handlers/**` | one Lambda each: parse the request, call the service package, log once, respond once | service packages, `awsutils`, `utils` | another handler, DB packages, `src/awsutils/dynamodbutil` |
| Service packages | `src/MODULE/NAME` (group, node, user, session, ...) | business logic and cross-table work | DB packages, `awsutils`, `utils`, other service packages | handlers |
| DB packages | `src/MODULE/db/TABLE_db` | one DynamoDB table each (`src/espuser/db/cognito` wraps the Cognito user pool) | `awsutils`, `utils` | handlers, service packages |
| AWS wrappers (`src/awsutils`) | `src/awsutils/SERVICEutil` | one AWS service each | `utils` | handlers, service packages, DB packages |
| Utilities (`src/utils`) | `src/utils/**` | shared generic reusable helpers | no other layer | every other layer |

The picture of these layers is in [ARCHITECTURE.md](../../ARCHITECTURE.md#code-layer).

Any other package under `src/<module>/` is a service package. `src/esp-cloud-common` and `src/mcp/mcpserver` are separate Go modules outside these layers.

`src/test/` and `src/tools/` sit outside the layers: they may import any layer, and only `_test.go` files, packages under `src/test/` and `testutil` packages import `src/test/`.

### Placing new code

- A function that needs an upward import is in the wrong layer. Move the function, or rethink the service abstractions. Do not add the import, and do not copy the function to break an import cycle.
- A type other than an entity struct that two layers need lives in the lower one.
- Product rules (roles, permissions, defaults) live in a service package, never in `src/utils`; a DB package that stores them keeps its own storage struct instead of importing the rule types.
- An entity has two or three structs: the storage struct in its DB package (see DynamoDB Access below), the external API or MQTT struct with `json` tags, and, when the service package needs fields the other two do not carry, one used inside the service package with no `json` tags. The API struct lives in the handler, or in the service package when two handlers share it.
- Two handlers that need the same logic get it from a service package or a utility function in `src/utils`.
- Logic that is the same for different types, such as contains, sort or find, is one generic function, not a copy per type: use the standard `slices` or `maps` package, else add a function with type parameters to `src/utils/collections`, in `slice.go` for slices or `map.go` for maps.
- When a handler needs a DB call, add or extend an operation in the service package and call that.

## Naming
- **Files**: snake_case (`main_exec.go`)
- **Functions/Variables**: camelCase
- One value keeps one name across the functions it passes through: name a variable after the type it holds.
- **AWS SDK**: Named imports (`acmpcatypes "github.com/aws/aws-sdk-go-v2/service/acmpca/types"`)

## Dependencies
- `go mod tidy` to update go.mod
- `go get` for new packages

## Error Handling and Logging
- Always wrap errors with `rmerror.NewRMError(err, "Failed to <action>")` and don't just return the error
- If generating a new error (nothing to wrap), use `rmerror.NewRMError(nil, "<what went wrong>")`, not `fmt.Errorf`
- Return API errors with `utils.APIErrorRespJSON(err)`. Set the HTTP status and client message on the `RMError` where the cause is known: `rmerror.NewRMError(err, "subgroup not in db").WithClientStatus(http.StatusNotFound, "Subgroup not found")`. An outer level can replace only the message with `WithClientMessage()`; the outermost level that set each value wins. An error with no client status returns `500 Internal Server Error`
- A client message is short and says what went wrong and what the caller can do about it.
- When a request did part of its work before it failed, the message says what was done and what is left: `Subgroup k3x was created, but its custom data was not saved: <reason>. Send it with PATCH`.
- Never put `err.Error()` in a response body. `rmerror.TopMessage()` is temporary, for handlers not yet migrated; don't use it in new code
- Branch on an error with `errors.Is` or `errors.As` against a sentinel or type, never on its message text
- Log only through `rlog.<Level>(ctx)`
- Log error once with `rlog.Error(ctx)` at outermost level (lambda function handler) and never log Error in internal functions, so no log repeats; don't add log Info/Debug/Trace unnecessarily, let the developer add them manually
- Always log Warnings. When errors are not returned, they are logged as Warnings

## Memory Management
- Pass/return by value to avoid mutations
- Slices and maps contain pointers to underlying data. Be aware of scenarios when they need to be copied or passed/returned by functions. (Ref: https://medium.com/@diko/go-reference-type-slices-vs-maps-fa6ae612607a)
- Defer resource cleanup to avoid leaks

## Concurrency
- Parallelise wherever possible (Use src/utils/parallel).
- No bare `go` statement in a Lambda: fan out with `parallel.ProcessParallel`, which caps the goroutine count, waits for all of them and recovers panics. Guard shared state with channels or sync primitives

## Code Structure
- Prefer early returns over nested if-else
- In an options struct (such as `parallel.ParallelOptions`), each field's comment states its default.
- Define a struct with `json` tags for JSON you read or write; no `map[string]any` or `map[string]interface{}`. Exception: a payload whose keys are not known in advance, such as node params.
- Keep code flat and readable

## Testing
- Use **Ginkgo** (BDD-style) for unit tests
- Table-driven tests with parallel execution
- Test coverage for all exported functions
- A package with Ginkgo specs has a `RunSpecs` suite function; without it `go test` passes and runs nothing. Put it in the package's test file; add a separate `_suite_test.go` only when the package has more than one test file
- One test file per feature or source file (like the itests' `test_<feature>.py`), with a `Describe` per section, instead of many small test files
- Assert a write, publish or delete on the mock's stored row or recorded call, not only on `err == nil` or the status code
- Test edge cases and error conditions — always include **negative cases** (invalid input, missing resource, AWS error paths)
- A permission rule gets one table spec over every role × operation × resource state, and a spec for each change of a member's access that checks the access before the change and again after it; a refusal also asserts the stored row is unchanged.
- Keep tests readable and maintainable
- Add DynamoDB read and write profiles to important unit tests using the mock.Profile struct and print them after suite using test_utils.CreateCommonSummaryFile()
- Assert the read and write counts of each create, update and frequent path with `mock.Profile`; an MR that changes an existing count says why.
- A parser of client or device JSON has a spec with hostile input (oversized, deeply nested, wrong types, nulls) that checks it is refused without a panic.
- Each limit is listed in `docs/en/specs/limits.md` and has one test at the limit.

## Style Guide
- Follow **[Effective Go](https://go.dev/doc/effective_go)** for idiomatic Go — naming, interfaces, embedding, concurrency patterns, and error conventions. Ignore its Commentary section: do not add godoc to every exported symbol; the Commenting rule in code-quality.md and the Documentation section below override it.
- Follow the **[Uber Go Style Guide](https://github.com/uber-go/guide/blob/master/style.md)** for all Go code, with the same carve-out for comments.

## AWS SDK Integration
- Only `src/awsutils` calls an AWS SDK client (`awscommon.Get…Client()`). Every other package calls a function in `src/awsutils/<svc>util`. Tests may reach a client to set up its mock.
- Define AWS SDK interfaces in [src/utils/awscommon/aws_interfaces.go](../../src/utils/awscommon/aws_interfaces.go)
- Initialise concrete clients in [src/utils/awscommon/clients.go](../../src/utils/awscommon/clients.go) and in [src/test/testutil/test_setup.go](../../src/test/testutil/test_setup.go) for tests
- For new AWS SDK functions: add them to the service's package under `src/awsutils/` (`s3util`, `iotutil`; create `<svc>util` if it does not exist), add the mocker under `src/test/mock/`, and add unit tests

## DynamoDB Access
- A TTL attribute has no `omitempty` and is always written unless the author has asked to skip it in a comment; a read treats a missing expiry as not expired and compares the time.
- A check followed by a write on the same item is one conditional write (`Table.Create`, or `WriteOpts.If`), never a `Get` then an unconditional `Put`.
- Single item: if the item doesn't exist, return an error.
- Multiple items: if there are no items, return an empty list instead of an error.
- Always create separate DB structs for each table, with a `dynamodbav:""` tag on each field.
- Join the parts of a composite partition or sort key with `#`, most general part first, in one helper per key. Only the last part may contain a `#`. 
- The DB package owns the stored shape: it normalises what it reads and writes and refuses a corrupt item, so no caller repeats the check.
- Update only the attributes or map keys a request names (`SET custom_data.#key`), never rewrite the whole item. When the write depends on what the request read (a permission or size check), lock on that attribute (`WriteOpts.Lock`) and retry once on a fresh read, so the write never lands on a stale check.
- Prefer ordered single-item writes over a transaction; use a transaction only when a half-done write would be visible and harmful, and say why in a comment.
- All DynamoDB access goes through `dynamodbutil.Table[T]`, never the raw client. Call `attributevalue` directly only for what a table does not handle, such as a single attribute value or a stream record.
- Do not read an item you already hold or are about to write. Pass the item down to the function that needs it, and use the item `Table.Update` returns instead of a `Get` after the write. This holds across a Lambda invoke too: put the item in the event.
- To check one item, read that item's row; never list the partition and search it.
- **A listing must read every page.** Use `Table.Query` with `Limit: 0`, `Table.QueryEach` or `Table.Scan`, which follow `LastEvaluatedKey`, never a single raw-client `Query`. DynamoDB returns at most 1 MB per call whether or not you set a `Limit`, so one call silently truncates once the partition grows. A single page is correct only when the key condition can match a single item (both keys fixed, or reading `Items[0]` off a unique GSI key) or when a `Limit` is the caller's own bound. When a listing also grants permissions per row, truncation denies access as well as hiding data, so this is not only a display bug.
- Cover a listing with a spec that seeds past `mock.DynamoDBMock.MaxPageItems`; without it the mock returns everything in one page and a truncating read looks correct.
- **A batch write or batch read must drain its response.** Use `Table.BatchGet`, `BatchPut`, `BatchDelete` or `QueryDelete`, never `BatchWriteItem` or `BatchGetItem` directly. DynamoDB answers a partial throttle with 200 and the leftovers in `UnprocessedItems`/`UnprocessedKeys`, so a call that discards them reports a success that did not happen; the `Table` methods re-submit them with backoff, within a bounded budget, and return `UnprocessedError` when it runs out.
- Cover a batch write or batch read with a spec that sets `mock.DynamoDBMock.NextBatchWriteUnprocessedCount` or `NextBatchGetUnprocessedCount`; without it the mock applies every request in the batch and a caller that discards the response looks correct.

## RBAC / Authorization
- **Checks live in the DB layer, not the caller.** Every DB helper performs its own `IsAuthorized` check, unless it serves a caller that has already checked (the `Authorized` suffix below); callers do not re-check before calling. A caller adds an explicit check only when the DB layer cannot express the constraint (rare). A DB method that needs no check at all says why in a one-line comment.
- **Fail closed.** On an authorization path, an error, an empty allow-list or a missing value denies. It never falls back to allow, and identity comes only from the verified token, never from a body, path or query value.
- **A DB function that leaves the `IsAuthorized` check to its caller ends in `Authorized`** (`removeUserFromGroupAuthorized`), so the caller knows the check is its responsibility. Call one only where the caller has already checked; never use it to get past an RBAC error.
- **Decide with actions, not role names.** Who may do something is an action in `src/utils/actions.go` checked with `IsAuthorized`, never a comparison with a role string (`primary`, `secondary`).
- **Avoid `*All` wildcards in `IsAuthorized` or `SetAllow`.** Use the most specific action in `src/utils/actions.go`. Wildcards are reserved for constructing fully-trusted accessors at process boundaries; a wildcard used on purpose carries a comment saying why.
- **Use the caller's context.** Build a system-actor context (`rmngctx.NewRmngContextWithCtx(ctx, utils.NewSystemActor())`) only where the caller's own context cannot do the work or the actor is genuinely system-level.
- **Grant the minimum a downstream chain needs.** When a function grants permissions for its caller's next step, grant the union of what that chain actually checks — not the convenience wildcard. Over-granting is a privilege escalation (a secondary user gains rights their primary's restrictions deny).

## Documentation
- Format using `go fmt`, `goimports`, `golangci-lint`