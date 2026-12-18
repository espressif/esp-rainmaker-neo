---
name: design-review
description: Review a feature design before it is implemented - minimal interfaces, naming, concepts and abstractions, reuse, genericity, existing patterns, AWS behaviour, PoCs and affected existing code. Use when the user asks to review a design, an LLD or a spec proposal.
argument-hint: <path of the feature's spec>
allowed-tools: Read, Grep, Glob, Bash
---

Review **one design**. Change nothing. Report findings and questions.

## 1. Read

1. Read the whole design spec in `docs/en/specs/`. For an existing feature, also read `git diff origin/main -- docs/en/specs/`, so the review covers what the design changed.
2. Read the code and specs it builds on or relates to. Do not judge a design against code you have not read.

## 2. Check

**Why and what**
- **Need.** Why the feature or each part of it is needed at all; what breaks without it.
- **Minimal interfaces.** Every field, parameter, endpoint and topic has a caller. Nothing is returned that the request already carried.
- **Naming and concepts.** Names match the terms the codebase and the specs already use. No second name for an existing concept.
- **Standard.** Where a published standard applies (OAuth, OIDC, Matter, Alexa), the design follows it and cites the section.

**Fit with the codebase**
- **Abstractions.** Each abstraction covers the cases the design names, and sits in the layer `.claude/rules/go-rules.md` (Layers) gives it.
- **Reuse.** What the design builds already exists, or it says why the existing code does not fit.
- **Genericity.** What is likely to change is held in one place.
- **Existing patterns.** The design solves the problem the way the nearest existing feature does, or states why not.
- **Siblings.** The design covers the parallel cases: the other voice assistants, Node types, user types, and the user and admin versions of an API.
- **Missed effects.** Existing code the feature could affect and the design does not mention, existing table rows written before the change (do they need a migration), and what survives a stack delete and reinstall (including parameters written at runtime). Check each part: dashboard, voice assistants, claim, bridge, morpheus, firmware, apps, installer.
- **Rules.** Check each rule in `.claude/rules/` against the design.

**Behaviour**
- **Who may call.** Each new interface names who is allowed and who is rejected, and what data each caller can see; no caller gains more than it needs.
- **Failure and limits.** What happens on failure, on missing input, and at each AWS limit (item size, response size, page size). Every new AWS or product limit is in `docs/en/specs/limits.md`.
- **Cleanup.** A delete, removal or reset cleans up everything the feature created, including automations, schedules and cloud resources.
- **Breaking changes.** Everything the design's `Breaking changes` section names keeps working, or the design says what must change.

**Data and cost**
- **Stored data.** Each stored field is needed: it cannot be derived from what is already stored. It uses the right key and table.
- **Cost.** Reads, writes and invocations per request compared with main, and how often the call runs.
- **AWS behaviour.** Every service behaviour the design relies on (limits, consistency, cost, quotas) is confirmed against an AWS documentation page, which the design cites.

**Evidence**
- **Inconsistencies.** Within the design, and between the design, the specs, Swagger and the code.
- **Spec format.** The spec follows `sync-docs`: diagrams first, short text, and `Key design decisions` with what was rejected and why.
- **PoC.** For every claim that only running can confirm, a script PoC exists and confirms it.

## 3. Report

```
## Verdict
Ready / Ready after changes / Needs redesign: one sentence why.

## Findings
- <section of the design>: what is wrong, the evidence (`path`, spec section or AWS page), and the change.

## Questions for the author
Anything whose intent the design does not state. Do not guess the intent.

## Checked and fine
One line per check above that found nothing.
```

Report a finding only with evidence. Anything less is a question.
