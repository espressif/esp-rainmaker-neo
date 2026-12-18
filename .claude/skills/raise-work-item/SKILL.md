---
name: raise-work-item
description: Raise a GitLab work item for a bug or tech debt found while reading code, under the proper parent, after the user confirms. Use when the user asks to raise, file or create a work item, issue or task, or to note tech debt for later.
argument-hint: <what was found, and where>
allowed-tools: Bash, Read, Grep, Glob
---

Raise **one work item** for something found while reading the code that does not belong in the current change: a bug, gap or code that is too hard to read/maintain (tech debt). Ask the author if they would like to raise it as part of this change.

## 1. Write it down

Crisp and to the point. State what is needed from the outside, not how to build it: no code suggestions.

- One-line summary.
- Where: `path` and symbol.
- For a bug: Observed, Replicate.
- Requirements: what must be true from the outside (API, MQTT, behaviour).
- Clients and devices: which apps, firmware or voice assistants are affected, or "None".
- Infra: AWS resources or deployment steps involved, if any.
- Acceptance criteria: how to tell it is done.
- Tests: the integration tests or validations to add, when the change affects existing behaviour.
- The description stands alone. No "see the chat" and no customer names.

## 2. Search before creating

Search this repository's open work items with a few different keywords. When one already covers it, show the user that item and the detail you would add, wait for a clear yes, then add it and stop. You can link to the item in the description.

## 3. Place it

- A child of an existing parent is a **Task** with that parent set. Only a Task can be a child of an Issue.
- Standalone work is an **Issue**. Standalone work of weight 1 or 2 with no parent, such as tech debt or a missing test, is a **Task** carrying the label (`tech-debt`, `tests`).
- Labels: the concern (`tech-debt`, `reliability`, `security`, `performance`, `cost-efficiency`, ...) and the component label (`component/*`) when the change is outside the backend.
- Weight 1 to 5: 1 a simple fix, 3 mid, 5 a full feature.
- When the proper parent is not clear, ask. Do not guess one.

## 4. Confirm, then create

Create exactly the one item that was asked for and give the user its link.

## Without the GitLab MCP server

Sections 2 and 4 need the GitLab MCP server. When it is not present in the session, skip the search and the creation, and give the user the keywords to search with and the full work item (title, type, parent, labels, weight, description) to create by hand. Do not use another route to reach GitLab.
