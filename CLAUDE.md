# ESP RainMaker Neo — Claude Instructions

This repository's working rules live in [.claude/rules/](.claude/rules/) and load automatically — no need to open them.

`code-quality.md`, `assistant-behaviour.md` and `git-flow.md` load every session. `api-rules.md`, `backend.md`, `go-rules.md` and `aws-rules.md` carry `paths:` frontmatter, so they load when a task touches the files they cover.

The dashboard has its own rules at [dashboard/.claude/rules/](dashboard/.claude/rules/), which load when work touches that directory. Cursor reads the same file through a symlink at `dashboard/.cursor/rules/admin-dashboard.mdc` — edit the real file under `.claude/`.

How the parts connect (code layers, AWS services, product concepts) is in [ARCHITECTURE.md](ARCHITECTURE.md); the product's terms are in [docs/GLOSSARY.md](docs/GLOSSARY.md).

## Flow for a new feature

Each step is a skill in [.claude/skills/](.claude/skills/):

1. `design`: understand the feature, and write its design across every component it touches into the feature's spec.
2. `design-review`: review the design before any code.
3. `implementation-plan`: divide the feature into parts.
4. For each part: write the code, check it against each `.claude/rules/` file that covers the changed files, `run-tests`, then `commit-message`.
5. `sync-docs`: bring Swagger and the spec in line with the code.
6. `wingman`: the author reviews their own branch.
7. `/raise-mr` (only the user starts it): rebase, write the title and description with `mr-template`, open the MR.
8. `mr-review`: the reviewer gets a reading guide and a review record.

`raise-work-item` files a bug or tech debt found along the way, without fixing it in the current change.

## Conflict resolution

Where existing code breaks a rule, follow the rule, not the code. If a rule in one file conflicts with another, the more specific rule wins (`go-rules.md` over `backend.md` for `.go` files and where Go code lives; `aws-rules.md` over `backend.md` for CDK code).
