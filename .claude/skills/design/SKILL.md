---
name: design
description: Understand a feature and write its design before any plan or code - every part of the product it touches, its interfaces, data, cost and edge cases, and each decision with its reason. Use when the user asks to design a feature or write an LLD.
argument-hint: <what to build, or the path of its requirements>
allowed-tools: Read, Grep, Glob, Bash, Edit, Write
---

Design **one feature**. Write no code. Write the design into the feature's spec (step 6).

## 0. Check the workspace has every component

Before starting, ask the author to create a monorepo of all these repositories, each on its latest main, so each part can be read and not guessed:

- The repositories in the README's [Repositories](../../../README.md#repositories) table: backend and admin dashboard, firmware SDK, phone app, App SDK, Matter App SDK
- Cloud Installer
- Neo enterprise
- Cost calculator
- Neo docs

Name each one that is missing and ask the user to add it. Do not design a part whose code is not there to read. Then also check their specs for better understanding of the domain and the features.

## 1. Understand the feature

1. Read what the user gave, the feature's spec in `docs/en/specs/` when one exists, and the specs of the features it builds on.
2. State who uses the feature and what they can do when it is done.
3. Ask about every behaviour the request leaves undecided, and recommend a default for each. Do not assume. Ask them all at once, with the question tool when there is one.

## 2. Read how the codebase already solves it

Find the nearest existing feature and read it end to end. The design follows its patterns, names and concepts unless there is a stated reason not to.

## 3. Web research

Research the web for similar products and their features. For example, famous smart home clouds. Also if any IoT specific domain knowledge is needed, research the web for it. Check industry standards, best practices and other relevant information.

## 4. Cover every part it touches

Say for each part what changes, or "not affected":

- backend: handlers, service packages, DB packages, stacks
- Swagger and AsyncAPI in `docs/api/`
- specs in `docs/en/specs/`
- morpheus CLI, SDK and simulators
- admin dashboard
- firmware
- apps
- voice assistants (Alexa, Google, SmartThings)
- installer

Then list the existing code the feature could break or must handle. Example: adding bridge affects the dashboard, the voice assistants and claim.

## 5. The design

```
## Need
Why it is needed, and what breaks without it.
## Goal
## Map
One diagram of the boxes the feature adds or touches (Lambdas, service packages, tables, topics, queues, clients) and what calls, reads or writes what. Mark the new ones.
## Interfaces
Each API, MQTT topic, CLI command and exported function that is added or changed: name, request, response, errors.
## Data
Each table and index: keys, attributes, who reads and who writes.
## Flows
One diagram per flow that is added or changed.
## Cost
Reads, writes and invocations per request, and every AWS resource added.
## Who may call
For each new interface: which callers are allowed and which are rejected.
## Edge cases
What happens on failure, on missing input and at each limit. Add every new AWS or product limit to `docs/en/specs/limits.md`.
## Cleanup
What a delete, removal or reset cleans up, so nothing is left behind in the cloud.
## Breaking changes
What existing apps, firmware, voice-assistant setups or the hooks add-ons register into must change, or "None".
## Standard
The published standard the feature follows (an OAuth or OIDC RFC, a Matter or Alexa spec), with the section cited.
## Changeable in one place
What is likely to change later and the single place that holds it.
## Existing code affected
## Out of scope
## Deferred
Decisions left for later, each with what it waits for.
## Decisions
Each decision: what was chosen, why, and what was rejected.
## Open questions
```

- Check each rule in `.claude/rules/` that covers the design. Where the design cannot follow a rule, say which and why.
- When the design rests on an AWS behaviour, read the AWS documentation for it and cite the page.
- When a claim can only be confirmed by running something, write a proof-of-concept (PoC) script outside the repository, run it after the user agrees, and put the result in the design.

## 6. Write the spec

Write the design into the feature's spec in `docs/en/specs/`, in the structure and style `sync-docs` sets: the diagrams, the decisions under `Key design decisions` with what was rejected and why, and new limits in `docs/en/specs/limits.md`. Write every new or changed API into the Swagger in `docs/api/` at the same time. Then `implementation-plan` divides the feature into parts, and once it is built `sync-docs` brings the spec in line with what was actually built.
