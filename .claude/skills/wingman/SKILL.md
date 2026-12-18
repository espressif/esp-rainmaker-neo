---
name: wingman
description: For the author - review your own branch against main before asking a human for review. Use when the user asks to self-review, check their branch or MR before review, or asks whether a branch is ready for review.
allowed-tools: Bash, Read, Grep, Glob, Skill
---

Review the **current branch** against `main` the way a reviewer would. Report only: do not edit, commit or push.

## 1. Collect the change

1. `git rev-parse --abbrev-ref HEAD` (never on `main`), then `git fetch origin main`.
2. `git log --oneline origin/main..HEAD` and `git diff origin/main...HEAD`.
3. Read all the affected code, not just the diff hunks: every changed file in full, and the callers of everything that changed.

## 2. Check

- **Correctness.** The change does what its commits say. Trace each changed function through its callers and its error paths.
- **Rules.** Check each rule in `.claude/rules/` that covers a changed file against the change.
- **Security.** When the change touches who can do what (sign-in, tokens, RBAC, IAM, delete paths, limits) or what data leaves the system, run Claude Code's built-in `security-review` skill on the branch and include its findings; where it is not available, check those paths by hand. Report a vulnerability only with the full chain: who the attacker is, the request they send, the code path, why the existing checks do not stop it, and the impact. Anything less is a question for the author.
- **Map.** Draw the map of the change: each Lambda, service operation, table and topic it touches, and what calls, reads or writes what (`go list -deps` and grep show it). Check it against `code-quality.md` (Readable as a Map): each piece in its layer, each function at one level, long functions broken into named steps, related code bucketed together. The Code layers and Infra diagrams in "What this MR adds" show the map, in both documents.
- **Architecture.** Check the change against `ARCHITECTURE.md` and `docs/GLOSSARY.md`: a new product concept has a glossary row; a new module, AWS service, client or relationship between glossary nouns is in the matching diagram, and `make diagrams` was run after a `docs/diagrams/*.mmd` change. If one is missing, it is a must-fix.
- **Naming, functions, interfaces.** Check them against `backend.md` (Development Practices) and `code-quality.md` (Smallest Change).
- **UI.** For dashboard changes, review the screen itself: no step, control or label the task does not need; labels use the terms the dashboard already uses.
- **Deployment.** When CDK code or `cdk/Stackfile.yaml` changes, check the Stackfile rules in `aws-rules.md` and name the deploys the change needs: into an empty account and as an upgrade from the last release.
- **Siblings.** When the change fixes or restricts one path, list the parallel paths (list and count, user and admin, each sign-in method, each client) and check each.
- **Commits.** Flag a hunk outside the MR's purpose; propose a split when the MR breaks the Pull Requests rules in `git-flow.md`.
- **Leftovers.** For every identifier, field, parameter, table or fixture that was removed, renamed or given a new meaning, default or lifetime, grep the whole repo. Also look for debugging left behind: a raised log level, commented-out code, a disabled check, a hardcoded local value. When `../addon_modules` is checked out, run `make optional-build`.
- **Lifecycle.** For every item the branch creates, name the code path that deletes it (`backend.md` Lifecycle). If there is none, it is a must-fix.
- **Tests.** Run the skill run-tests, and `make py-lint` when Python changed. Name the integration tests the change needs.

Before reporting a finding, try to disprove it: look for a guard elsewhere, check that the path is reachable, and check that this branch caused it. Drop it if any of these succeeds.

## 3. Two documents

Write the author's document as an artifact, or when the Artifact tool is not available as `wingman-author-<branch>.md` in the directory above the repository, so it is never committed. Write the reviewer's document as markdown in `wingman-reviewer-<branch>.md` in that same directory: `raise-mr` puts it in an internal GitLab snippet and links the snippet from the MR.

**For the author**

Drop a section the branch has nothing for (a rules-only MR has no Code layers or Infra).

````
## Verdict
Ready / Ready after fixes / Split before review: one sentence why. Then the counts: must fix, should fix, decisions.

## What this MR adds
### Code layers
A Mermaid diagram of the packages added or changed, one row per layer (handlers, service, DB, awsutils, utils) with their imports as arrows. New boxes green, changed amber, untouched grey; an import that breaks the Layers table is a red arrow:
```mermaid
flowchart LR
  H[handler]:::changed --> S[service]:::new --> T[(table)]:::same
  classDef new fill:#d3f9d8,stroke:#2b8a3e
  classDef changed fill:#fff3bf,stroke:#e67700
  classDef same fill:#f1f3f5,stroke:#868e96
```
Then:
| Layer | Added | Changed | Layer problems |
### Glossary
| Term | New? | In docs/GLOSSARY.md |
### Infra
A Mermaid diagram of the AWS resources added or changed (Lambdas, tables, indexes, queues, topics, IAM grants), coloured as in Code layers. Then reads and writes per request against main.

## Issues
| # | Must / Should | Where (`path` and symbol) | Problem | Fix | Rule | Time |
- [ ] 1  - [ ] 2
For a one-line fix, the line before and after.

## Possible issues
What looks wrong but could not be confirmed or disproved:
| Where | What may be wrong | How to confirm |

## Gotchas
What is not wrong but can trip someone up: a deploy order, a limit, data that changes shape, behaviour a client will not expect.

## Cost and performance
Ways to make the change cheaper or faster (fewer reads or writes, a parallel fan-out, a smaller payload), each with its saving:
| Where | Suggestion | Saving |

## Decisions for you
Each choice only the author can make, with the options.

## Rules checked
One row for every rule file in `.claude/rules/` and `dashboard/.claude/rules/`, including those that load every session; a file that covers no changed file says not applicable:
| Rule file | Changed files it covers | Result (issue numbers, or pass) |

## Other parts
Each part a user or admin feature also needs, whether this MR has it:
| Part | Needed | In this MR |
Swagger and AsyncAPI, specs, `docs/GLOSSARY.md`, `docs/en/specs/limits.md`, morpheus CLI command and example config, simulators, admin dashboard screen.

## Tests
| Check | Result |
Lint, unit tests: pass or fail. Layers: checked by hand in the Map check. What the author still has to run.
One row per case, positive and negative, as in the MR template's Testing table; mark each gap:
| Case | Unit test | Integration test |

## Draft MR answers
Breaking changes, Cost analysis, Related MRs, Submodule changes.
````

**For the reviewer**

````
## Why this MR exists
Two sentences at most.

## What this MR adds
The same section as in the author's document.

## Where to start reading
| # | File | Why read it here |

## What was checked
| File | Read in full / skimmed / not read | Note |
Rule files checked.

## Tests
The same section as in the author's document.

## What was not checked
## Open questions
````

- Report a finding only with the `path`, the symbol and the fix.
- No style findings that no rule states.
- Merge duplicates: one mistake in eight places is one finding with a list.
- If nothing is wrong, say so.
- The reviewer's document carries no finding the author has not seen.
