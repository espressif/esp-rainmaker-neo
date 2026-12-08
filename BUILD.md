# Building ESP RainMaker Neo from source

This guide covers **Option 3** of the [README](README.md): building and deploying
the cloud yourself, and modifying it. For the public deployment or the packaged
installer, see the [documentation](https://docs.neo.rainmaker.espressif.com/) instead.

This repository holds the cloud backend, its infrastructure, the admin dashboard, docs, and the test tooling. It is broken down below by component — **Backend**, **Dashboard**, **Apps**, **Firmware**, **Voice assistants**, **CLI** — each with the tests that cover it.

## Repository layout

```
esp-rainmaker-neo/
├── src/                      all Go code, plus the CDK constructs that deploy it
│   ├── rmneo/                core product
│   │   ├── handlers/         deployed Lambdas, grouped by subdomain; each leaf
│   │   │                     directory name == binary name == Lambda name, and
│   │   │                     holds its *_main.go + stack.py (core.py/base.py sit
│   │   │                     one level up, per subdomain)
│   │   ├── db/               one package per DynamoDB table + shared core
│   │   ├── node/ group/ service/ user/ nodeadmin/ notification/ file/
│   │   │                     domain libraries (pure Go)
│   │   └── stacks/           domain-wide CDK stacks
│   ├── espuser/              user management: auth, OAuth, IdP, scopes
│   ├── alexa/                Alexa integration (deploys to Alexa regions)
│   ├── claim/                assisted claiming (its own CDK app)
│   ├── mcp/                  MCP server (mcpserver is its own Go module)
│   ├── utils/                cross-domain primitives (rlog, jwtutil, validation, …)
│   ├── awsutils/             AWS SDK wrappers (kmsutil, sesutil, dynamodbutil, …)
│   ├── test/                 Go test support (mock/, testutil/)
│   ├── tools/rmng-lint/      repo-specific static analysers
│   └── esp-cloud-common/     shared Go module (git submodule)
├── cdk/                      apps/ (one per stack group) · utils/ (shared
│                             constructs) · Stackfile.yaml · cdk.out/
├── dashboard/                admin dashboard (React + Vite + Tailwind)
├── cli/                      the installable `esp-morpheus` console client
├── py_sdk/                   pre-rename SDK import path; binds cli/src/esp_morpheus/sdk
├── test/                     integration tests, simulators, itest infra stacks
├── docs/                     documentation source (Sphinx) + api/ (OpenAPI/AsyncAPI)
├── scripts/                  scripts
├── tools/                    operational helpers
├── deployment/               Dockerfile and CI definitions
├── assets/                   logos and static assets
├── Makefile                  build, test, deploy and publish targets
└── cdk.json                  CDK config (must stay at the repo root)
```

Two conventions worth knowing:

- **A Lambda's name comes from its `*_main.go` filename**, not its directory
  (`Makefile` uses `notdir`). Directories are free to rename; renaming a
  `*_main.go` renames a deployed AWS resource. `addon_modules/` is the exception —
  there the Lambda takes its *directory* name.
- **Python lives only in `handlers/` and `stacks/`.** Everything else under
  `src/` is Go.

## Backend

Prerequisites:

- Your own AWS account
- [AWS CLI](https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html) (latest)
- [Go 1.26.11](https://go.dev/doc/install)
- [Python 3.12](https://www.python.org/downloads/)
- [Node.js 24](https://nodejs.org/)

```shell
# One-time: submodules + Python environment (run from the repo root)
# Cloned from a fork? Point the submodule at upstream first, or the clone fails:
#   git config submodule.src/esp-cloud-common.url https://github.com/espressif/esp-cloud-common.git
git submodule update --init --recursive
python3 -m venv myenv && source myenv/bin/activate
pip3 install -r requirements.txt
# Point at the right account/region (optional if your defaults are correct)
export AWS_REGION=ap-south-1
export AWS_PROFILE=dev

# First deploy: sets up the S3 bucket and bootstraps CDK
make setup
# Subsequent builds + deploys
make deploy
```

`make deploy` builds the Go Lambdas, the dashboard **and** the sign-in page, then deploys them.

The sign-in page ([`src/espuser/hosted-ui/`](src/espuser/hosted-ui/)) is a Preact + TypeScript app
built by Vite and compiled into the authorize Lambda with `go:embed`. `go_build` depends on that
bundle, so it is always rebuilt first — without that ordering a stale UI would be compiled into
fresh handlers and nothing would say so. It needs no bucket, no distribution and no cache
invalidation: the UI and the backend that serves it are one artifact.

```shell
make hosted-ui-build    # just the bundle
make hosted-ui-test     # its unit tests, also run by make test
```

In a browser the page is covered by `make itest` like everything else: the Playwright tests
live in `test/itest/test_user_login_ui.py` beside the rest of the login journey, and register
their own client and person through the usual fixtures. The sign-up and password-reset journey
reads the codes Cognito really mails from a Mailosaur inbox.

Both the build and the deploy run in parallel by default: the lambda binaries build across
all cores, and stack groups that do not depend on each other (alexa, smartthings, gva, ...)
deploy at the same time, as do the three regions each of alexa and smartthings ships to.
Groups that share a wave log to `build/cdk/logs/<group>.log` instead of the terminal, and a
group that fails has its log dumped in full before the deploy stops.

| Variable | Default | What it does |
|---|---|---|
| `DEPLOY_JOBS` | number of cores | Stack groups deployed at once within a wave. **`DEPLOY_JOBS=1` restores a strictly serial deploy**, which is what you want when bisecting a failing one. |
| `CDK_CONCURRENCY` | 4 | Stacks CDK deploys at once *within* one group. CDK still honours the stack dependency graph. |
| `BUILD_JOBS` | number of cores | Parallel `go build` jobs for the lambda binaries. |

```shell
make deploy DEPLOY_JOBS=1     # serial, for debugging a bad deploy
```

To understand the backend, start from the [specs and API references](README.md#specs--documents) and the documentation under [docs/](docs/).

**Tests**

```shell
make lint        # rmng-lint over ./src/... and ./test/...
make go-lint     # golangci-lint checks gated in .golangci.yml (blocks CI); make go-fmt fixes formatting
make test        # Ginkgo unit tests + coverage, for rmng and its submodules

# Integration tests: one-time setup per environment — deploys the test infra
# and seeds test users/nodes via `esp-morpheus admin test-data setup`
make itest-setup
make itest       # pytest test/itest/, HTML report in build/tests/
```

## Dashboard

React + TypeScript + Vite + Tailwind, in [dashboard/](dashboard/). You only need the steps below to work on the dashboard itself with hot reload — a plain `make deploy` already builds and ships it.

Prerequisites: **Node.js 24** (ships npm 11.x)

```shell
cd dashboard
npm install

npm run dev      # http://localhost:5174
```

See the [dashboard README](dashboard/README.md) for the full dev-vs-deployed config story.

**Tests** — from `dashboard`:

```shell
npm run lint         # eslint + i18n key check
npm run typecheck    # tsc --noEmit
npm test             # vitest run
```

## Apps

The **ESP RainMaker Home** app (React Native + Expo, built on TypeScript SDKs) is released from [espressif/esp-rainmaker-home](https://github.com/espressif/esp-rainmaker-home) — install it from the store links in the [README](README.md), select the **ESP RainMaker Neo** platform, then point it at your own deployment by scanning the QR code displayed in the admin dashboard.

**Tests** — none here; the app is tested in its own repo. What this repo can do is exercise the same APIs the app uses, via the integration suite and the CLI. You can also use the app simulator, `esp-morpheus app-sim`, to test your own deployment.

## Firmware

Device firmware lives in the [firmware SDK](https://github.com/espressif/esp-rainmaker-neo-firmware). To try a device against the public deployment, flash a prebuilt binary with [ESP Launchpad](https://espressif.github.io/esp-launchpad/?flashConfigURL=https://espressif.github.io/esp-rainmaker-neo-firmware/launchpad.toml) — it flashes over WebSerial, so use a Chrome- or Edge-based browser.

For a device on *your* deployment, build an example from the SDK and flash it alongside a **factory partition** — the `rmaker_creds` NVS binary carrying the node id, its IoT certificate and key, and your endpoints. Generate it from the admin dashboard, flash `bin/node-<index>-<node-id>.bin` per device, and upload `common/node_certs.csv` to register the nodes.

**Tests** — no hardware needed: the device simulator, `esp-morpheus device-sim`, speaks the same MQTT protocol a real node does.

## Voice assistants (Optional)

Both integrations are cloud-side and live in this repo, so they deploy with everything else. You can add more device types or customise interactions and redeploy. Use the admin dashboard to configure the voice assistants.

- **Alexa Smart Home** — See [docs/en/specs/alexa.md](docs/en/specs/alexa.md), which also covers driving skill creation and updates over SMAPI.
- **Google Voice Assistant** — See [docs/en/specs/gva.md](docs/en/specs/gva.md), which also covers creating and updating the Google Home Action.

**Tests** — covered by the integration suite; the specs above flag the manual account-linking steps that can't be automated.

## CLI (Morpheus)

`esp-morpheus` is a console client that exercises a deployment end-to-end — as a user, an admin, or a simulated device — without a phone app or real hardware. It runs from any directory, with or without this checkout.

```shell
pip install -e ./cli          # from a checkout; `pip install esp-morpheus` otherwise
esp-morpheus user user@example.com
```

The make targets need no install: `make itest-setup` and `make destroy` run it from `cli/src` through [`scripts/esp-morpheus`](scripts/esp-morpheus). Install it only to use the command yourself.

It needs AWS credentials for the target account and region for some commands, plus the deployment's outputs — either a local `rmng-outputs.json` or a published URL via `--client-outputs`.

See the [CLI guide](cli/README.md).

**Tests** — `pytest cli/tests` covers the command tree, the shell and the output formatter offline, and checks that the in-repo scripts built on the SDK still load. `make itest-setup` calls `esp-morpheus admin test-data setup` to seed test users and nodes.
