# Contributing to ESP RainMaker Neo

Thanks for your interest in contributing. We welcome all contributions!

By contributing, you agree that your contributions are licensed under the
[Apache License 2.0](LICENSE).

## Reporting security vulnerabilities

**Do not open a public issue for a security vulnerability.** See
[SECURITY.md](SECURITY.md) for the private reporting process.

## Working from a fork

`src/esp-cloud-common` is a submodule with a relative URL, so in a clone of your
fork Git looks for `esp-cloud-common` under your account and the clone fails.
Point it at upstream before the first submodule update:

```shell
git config submodule.src/esp-cloud-common.url https://github.com/espressif/esp-cloud-common.git
git submodule update --init --recursive
```

This setting lives in your local `.git/config`, so it does not reach GitHub
Actions: CI runs on your fork's own branches fail at checkout unless you also
fork `esp-cloud-common`. Pull requests into this repository are unaffected.

See [BUILD.md](BUILD.md) for the rest of the setup.

## What we expect in a change

### Tests

- **Go**: [Ginkgo](https://onsi.github.io/ginkgo/) v2 + Gomega, in `*_test.go`
  alongside the code. New behaviour needs both the happy path and the negative
  cases — error paths, permission denials, malformed input.
- **Python unit tests**: pytest, under `test/unittest/`; `make test` runs them
  (`make py-test` on its own), and they need no AWS account or deployed stack.
- **Python integration tests**: pytest, under `test/itest/`.
- **Dashboard**: Vitest, `*.test.ts(x)` alongside the component.

### Coding standards

The conventions this codebase is written to live in [`.claude/rules/`](.claude/rules/) and apply to human and AI-assisted contributions alike:

| Rule file | Covers | Applies to |
|---|---|---|
| [code-quality.md](.claude/rules/code-quality.md) | Simplicity, reuse, smallest change, readable code, comments | Everything |
| [git-flow.md](.claude/rules/git-flow.md) | Branches, commits, pull requests, what must not be committed | Everything |
| [assistant-behaviour.md](.claude/rules/assistant-behaviour.md) | How an AI assistant communicates | AI assistants |
| [backend.md](.claude/rules/backend.md) | Architecture, testing, compatibility, lifecycle, cost | `src/`, `test/`, `cli/` |
| [go-rules.md](.claude/rules/go-rules.md) | Helpers, layers, errors and logging, DynamoDB access, RBAC | Go files |
| [aws-rules.md](.claude/rules/aws-rules.md) | Resource naming, CDK stacks, IAM | `cdk/`, stacks, DB packages, `src/awsutils/`, `src/utils/` |
| [api-rules.md](.claude/rules/api-rules.md) | Wire format, HTTP status codes, OpenAPI | `docs/api/` |
| [admin-dashboard.md](dashboard/.claude/rules/admin-dashboard.md) | The admin dashboard | `dashboard/` |

How the system fits together is in [ARCHITECTURE.md](ARCHITECTURE.md), and the product's terms are in [docs/GLOSSARY.md](docs/GLOSSARY.md).

Two that come up in review often enough to repeat here:

- **Comment the *why*, not the *what*.** Only when it is non-obvious.
- **New files carry an SPDX header** (`SPDX-FileCopyrightText` +
  `SPDX-License-Identifier: Apache-2.0`). Third-party code keeps its original
  copyright and license, which must be Apache-2.0 compatible.
- **IAM grants are least-privilege.** Every AWS SDK call needs a matching policy
  statement scoped to the specific resource. Wildcards need a comment explaining
  why the API requires one.

### Documentation

- Public API changes must be reflected in `docs/api/` (OpenAPI) or the
  AsyncAPI specs for MQTT. CI validates these.
- Behavioural changes belong in the specs under `docs/en/specs/`. See
  [`docs/README.md`](docs/README.md) for the doc build and layout rules.

## Commits and branches

Branch from `main`:

- `feat/descriptive-name` — new features
- `fix/descriptive-name` — bug fixes
- `hotfix/descriptive-name` — urgent production fixes

Commit messages use `type(scope): description`:

```
feat(node): add bulk tag assignment to the admin API
fix(claim): reject expired attestation certificates
docs(timeseries): document the aggregation window limits
```

Types: `feat`, `fix`, `docs`, `refactor`, `test`, `chore`.

Keep the subject on one line. The body may use paragraphs or lists.

## Pull requests

- One logical change per PR. Split refactors out from behavioural changes.
- Describe *why*, not just *what* — the diff already shows what.

## Contributor License Agreement

Before we can merge your first contribution, you need to sign Espressif's
Contributor License Agreement (CLA). The CLA confirms that you have the right to
submit the code and grants Espressif the rights needed to distribute it under
Apache-2.0. You keep the copyright in your contribution.

A bot will comment on your pull request with a signing link the first time you
open one. Signing takes a minute and covers all of your future contributions to
this project — you will not be asked again. The full agreement text is in
[docs/en/contribute/contributor-agreement.md](docs/en/contribute/contributor-agreement.md).

If you are contributing on behalf of your employer, make sure whoever signs is
authorised to do so for your organisation.

## Questions

Open a [discussion or issue](../../issues). For architecture questions, the specs
under [`docs/en/specs/`](docs/en/specs/) and [`docs/GLOSSARY.md`](docs/GLOSSARY.md)
are the best starting points.
