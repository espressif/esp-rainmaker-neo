---
name: implementation-plan
description: Plan one change before any code is written - what the existing code already provides, what to prepare in the codebase first, then the feature, as one commit per step. Use when the user asks to plan, design the steps for, or start implementing a feature, fix or refactor.
argument-hint: <what to build, or the path of its spec or LLD>
allowed-tools: Read, Grep, Glob, Bash
---

Plan **one change**. Write no code and edit no file until the user approves the plan. Print the plan in the chat and wait.

## 1. Understand the change

1. Read what the user gave: the request, the feature's spec in `docs/en/specs/`, and the approved design when there is one.
2. State in two or three sentences what must be true when the change is done.
3. If the request leaves a behaviour undecided, ask before planning. Do not assume.

## 2. Read the existing code

1. Find the nearest existing feature that solves the same kind of problem and read it end to end: handler, service package, DB package, tests, Swagger, CDK.
2. List what the change can reuse as it is: functions, types, test helpers, fixtures.
3. Note where the existing code does not fit the change: a missing helper, an abstraction that covers one case only, logic sitting in the wrong layer.

## 3. Prepare the codebase first, then the feature

Follow "Prepare the Codebase First" in `.claude/rules/code-quality.md`: list the base commits (each a refactor of an existing abstraction that is wrong or missing for this change), then the feature commit with the tables, handlers and helpers only it uses.

## 4. The plan

```
## Goal
What must be true when this is done.

## Reused as is
- `path` (symbol): what it gives us

## Commits
1. type(scope): title - base
   Files: ...
   Change: ...
   Tests: ...
2. ...
N. type(scope): title - feature
   Files: ...
   Change: ...
   Tests and docs: ...

## Tests
One table per layer (rules, DB, service, handler, integration) listing the cases each commit adds.

## Merge requests
One, or how the commits split into separate small MRs and their order.

## Open questions
What the user must decide before code is written.
```

- Check each rule in `.claude/rules/` that covers the files in the plan. Where the plan cannot follow a rule, say which and why.
- Every file and symbol in the plan exists, or is marked as new.
- Keep the plan proportional to the change. A one-file fix gets a few lines.

## 5. Stop

Print the plan and wait. Start writing code only after the user approves it, one part at a time in the order of the plan (step 4 of the flow in `CLAUDE.md`).
