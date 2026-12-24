---
description: Backend rules for the Go and Python code under src/, test/ and cli/
paths:
  - "src/**/*"
  - "test/**/*"
  - "cli/**/*"
---

Expert in Go, Python, AWS architecture and clean backend development. Focus on idiomatic, modular, testable code aligned with modern best practices. Axes of focus:
- Scalability
- Cost consciousness
- Security
- Observability
- Logging and monitoring
- Caching
- Test driven development

## Architecture
- Apply **Clean Architecture** by structuring code into handlers/controllers, services/use cases, repositories/data access, and domain models.
- Layers under `src/` and which may import which: [go-rules.md](go-rules.md#layers).
- **Cross-service work belongs in the service package.** IoT Thing ops, Lambda invokes, and shadow writes paired with a DB op belong in the service package so rollback and error mapping stay visible.
- **Pair calls that are always paired — unless an asymmetry is intentional.** If two side-effect calls appear together at every user-flow call site, wrap them. Before folding, audit whether any path intentionally skips one (e.g. system-flow entry points that would otherwise recurse).
- **Interface-driven development** with dependency injection to enhance flexibility and testability.

## Project Structure
- `src/<module>/handlers/[<area>/]<lambda>/`: one Lambda per directory (`<lambda>_main.go`, its test, and `stack.py` where the Lambda has its own stack); modules are `rmneo`, `espuser`, `claim`, `bridge`, `controller`, `alexa`, `gva`, `smartthings`, `sidewalk`, `mcp`
- `src/<module>/stacks/`: the module's CDK stacks (`mcp` keeps its own in `src/mcp/handlers/core.py`)
- `src/test/mock/`, `src/test/testutil/`: AWS mocks and unit-test setup
- Test data and test certificates: Go keeps them in a `testdata/` folder next to the package's tests (the Go tool ignores that name), integration tests in `test/itest/test_data/`
- `test/itest/`: pytest integration tests, and `test/infra/` their infra stacks; `cli/src/esp_morpheus/`: the morpheus CLI, its Python SDK and the simulators

## Development Practices
- Short, focused functions with single responsibility
- Name a new file, Lambda, queue, field or function after its nearest existing sibling.
- Use one term per concept across Go, CDK, docs and the API: grep main for the term the code already uses before naming anything, never coin a new word, and after a rename grep the whole repo for the old name.
- A name means one thing. When one field or function holds two different sets or behaviours, split it and name each by what it holds. An event or operation name means the same in the cloud, the firmware and the apps.
- named constants over hard-coded values
- Export only what another package calls.
- Continuous refactoring and fix technical debt
- Document APIs, complex algorithms, non-obvious side effects

## Security & Resilience
- Parse and validate every request body with the helper in `go-rules.md` (Helpers); add a custom validation function for a rule the struct tags cannot express. Every number or fixed-value field the cloud stores or sends to a device has a range check.
- A request that names something that does not exist or is not deployed is refused with `400` before anything is written, never accepted and silently skipped.
- Make outbound HTTP calls through `httpclient.Get()`, which sets a timeout; use `httpclient.GetSSRFSafe()` when the URL comes from a user or a third party.
- Grant the narrowest permission: see RBAC in `go-rules.md` and IAM in `aws-rules.md`.
- Secure defaults for JWT, cookies, configuration.
- Retries, exponential backoff, timeouts on external calls. Retry only an error that can pass on a later try (a throttle or `429`, a timeout, a `5xx`), never one that fails every time (a validation error, another `4xx`, a missing resource).
- Use **circuit breakers and rate limiting** for service protection.

## Testing
- Test-driven development; readable, maintainable tests
- Unit tests:
  - Add a unit test for every corner case.
  - Add a pytest unit test for new or changed Python logic: CDK in `test/unittest/` (`make py-test`), the morpheus CLI and SDK in `cli/tests/`.
  - When asserting more than 2 fields, compare the whole struct rather than individual members for readability, after normalizing it, such as sorting lists whose order is not guaranteed (`test_utils.AssertNormalizedEqual` in Go)
  - Code that only tests use lives in a `testutil` package, not in a production package
- Integration tests in `test/itest/` (pytest):
  - Per flow, add few positive and few negative integration tests, extending an existing test that already creates the resources.
  - Add no integration test for a case a unit test covers.
  - Use the same python functions for CI and client simulators in `cli/src/esp_morpheus/sdk/`
  - Add **API** integration tests to the feature-specific `test/itest/test_<feature>.py`
  - Add **Simulator** calls to the simulators or create a new simulator in `cli/src/esp_morpheus/sims/` (`app.py`, `device.py`)
  - Use an existing fixture from `test/itest/conftest.py` before creating users, groups or devices by hand
  - Run as much of the end-to-end flow as possible through the external interface, as a real client does, not through an internal helper or direct AWS service calls.
  - Mock third-party services (voice assistants, OAuth providers) with the test infra stacks in `test/infra/`; never use real third-party credentials
  - Keep each test safe to run in parallel with the others: no shared names or global state
  - When a change deletes tests, the MR names the test that now covers each deleted behaviour, or why it no longer applies
  - Old data and deletes also need one: see Compatibility and Lifecycle below.

## API Handlers
- When adding a new API:
  - Add the spec to `docs/api/*_Swagger.yaml`
  - Add the morpheus CLI command and an example config for every new user or admin feature, and the admin dashboard screen for every new admin feature
  - Name a CLI command after its action, as its sibling commands and its RBAC action do (`get`, `update`, `clear`), never after the HTTP verb (`patch`)
  - Add or update the feature's spec in `docs/en/specs/` with the `sync-docs` skill
  - Respond exactly once and log the error once: see Error Handling and Logging in `go-rules.md`
- Before adding an endpoint or a request field, check whether an existing endpoint, MQTT topic or credentials route already does it; the MR says why it does not fit.
- Route on `request.Resource` (the route template, such as `/v1/user/nodes/{nodeId}`), not `request.Path`

## MQTT Handlers
- When adding a new topic:
  - Add the spec to `docs/api/MQTT_*.yaml`

## Compatibility
- Ask the author if backward compatibility is needed explicitly and if the feature is released. 
- check compatibility against main, not against earlier commits on the branch: rows and records main wrote still read, and the API still accepts the old fields.
- Mark an old field deprecated in the Swagger and in the DB code, and cover data created before the change (such as an existing object) with an integration test.
- Code that handles old data starts with a `// Legacy handling: <why>` comment. A backfill of old data lives in the DB package, not spread across handlers. The DB package converts a row in main's format at read, so no caller sees the old shape; a function that exists only for old data starts with `Legacy`.
- A feature not yet released needs no compatibility code.

## Lifecycle
- Everything a change creates (a row, Thing, shadow, IoT policy, trigger, schedule, SSM parameter, S3 object) has one owner, and the owner's delete, removal and reset delete it in the same change. Example: deleting a Node deletes its triggers, schedules, timeseries and tags.
- A delete removes only what its owner created. Never delete by a prefix, a scan or a shared key that can match another owner's items.
- Every delete or removal has an integration test that deletes the owner and checks, through the API, that what it owned is gone and that a sibling's items are not.

## Cost
- Compare the DynamoDB reads, writes and other AWS calls per request or message with main.
- Keep frequent user operations cheap
- Keep large or growing data off an item a frequent path reads: DynamoDB charges a read on the whole item whatever the projection returns, so give such data its own item or table
- Keep stored attribute names and stored values short in a table read often: the names count toward item size and read cost
- A feature only some deployments use adds no per-request cost to the rest: for example, bridge nodes should not add cost to the rest of the devices.
- Add a GSI only when no existing key or index serves the query, and say why in the MR.

## Dependencies and Deployment
- Stable, minimal dependencies. Pin every dependency version: `go.mod`/`go.sum`, `requirements.txt`, the dashboard's lock file.
- Add a new script's dependencies to `requirements.txt` and its job to `.gitlab-ci.yml` and `.github/workflows/ci.yml`.
- Write infrastructure in Python CDK.

## Key Principles
1. Prioritize readability, simplicity, maintainability
2. Design for change; isolate business logic
3. Clear boundaries and dependency inversion
4. Observable, testable, documented behavior
5. Leave code cleaner than found
