---
name: sync-docs
description: Sync API definitions (swagger YAMLs) and specs (docs/en/specs/) with the code on the current branch, documenting any new/changed features the branch introduces.
allowed-tools: Bash, Read, Edit, Write, Grep, Glob
---

Bring the documentation in line with the code on the **current branch**.

## What "docs" means here

- **API definitions** — the OpenAPI/AsyncAPI YAMLs in `docs/api/`:
  `Api_Swagger.yaml` (platform API), `User_Api_Swagger.yaml` (sign-up/auth), `MCP_Api_Swagger.yaml`, `MQTT_Node.yaml`, `MQTT_User.yaml`, `MQTT_Bridge.yaml`, `Push_User.yaml`, `Test_Webhook.yaml`.
- **Specs** — the feature specs in `docs/en/specs/` (one markdown file per feature area, plus `docs/en/specs/admin/`).

## Spec structure

One file per feature area (`group.md`, `node_assoc.md`, `notifications-webhooks.md`). A single `# Title` H1, then H2 sections in this order:

```
# <Feature>

## Overview                   — what it is and what problem it answers
### Key design decisions      — the load-bearing choices, each with its why and why not
## Pre-requisites             — preconditions (auth, registration, config)
## Architecture               — a flow diagram plus a short walkthrough and how the cloud works with the device and clients. We can also specify the actual end to end external flow, so the design is more perfect with this product knowledge.
## Design                     — the core; one subsection per component or flow
## APIs                       — routes, request/response shapes
## Access Control             — per-role permissions (primary / secondary / subentity)
## Data model with lifecycle  — tables, keys and columns created when, deleted when (by which delete, removal or reset)
## Security analysis          — the isolation each layer enforces
## Limits                     — capacity and shape bounds, and what exceeding one costs; each also goes in `limits.md`
## Known limitations          — what does not work, and what a client sees
## Out of scope               — owned elsewhere, with a pointer
## FAQs
```

Only `Overview` and `Key design decisions` are universal; include the rest when the feature has them, and keep the surviving sections in this relative order. Cross-link siblings with a blockquote note under the H1 rather than duplicating shared material.

`Key design decisions` is the most valuable part of a spec — a reader should be able to understand a constraint without reading the code. This also has a compounding effect as it specifies to the reader why the design was chosen and what the tradeoffs are.

### Conventions

- Fenced code blocks for topics, IAM policies, CSV shapes, and CLI examples; Mermaid (```mermaid fences) or ASCII diagrams for flows (no image assets).
- **Diagrams first, short text.** Give each flow, each set of related parts (Lambdas, tables, topics, clients) and each state change its own small diagram, with every box and arrow labelled. Keep the text around a diagram to what the diagram cannot show; a table or a list beats a paragraph.
- **Much less text.** Specs should be engaging and clear, never a blob of text.
  - A spec is diagrams, tables and short lists.
  - Start each section with what the reader gets from it.
  - Give a concrete example (a real Node, Group or request) before the general rule.
  - No paragraph longer than three lines: split it into a list, a table or a diagram.
  - No sentence that repeats a diagram, a table, Swagger or another spec.
  - When updating a spec, tighten the sections you touch if needed.
- Markdown tables for data models and per-column semantics.
- Concrete identifiers, not placeholders — real table names (`rmng-user-endpoints`), real topics, real key formats (`<integration_id>#<endpoint_id>`).
- Endpoint details live in the spec's `APIs`/`Endpoints` section **and** in swagger; keep them consistent, with swagger authoritative for exact schemas.
- **No implementation detail.** Out: Go snippets; handler, function, class and struct names (`HandleAcceptGrant`, `CapabilityHandler`, `flipRule`); source paths and `**File:**` / `**Files:**` / `**Defined in:**` blocks. Answer "where is this enforced" in words, not with a path. In: AWS/CDK config literals, IAM policy detail, JSON payload and shadow shapes, DynamoDB attribute names, MQTT topics and event names, HTTP routes, IoT rule SQL, CLI examples.
- **Describe the present, not a diff.** No "an earlier design…", "previously…", "no longer…", "this feature introduces…", or `not X` parentheticals correcting an old name. Rationale is welcome as a property of the design, not as a rejection of what shipped before.
- **Say each thing once.** Do not repeat the same content in two specs: it lives in the spec that owns it, and the other links to that section.
- **Say why, and why not.** Each decision gives its reason, and the alternatives considered with why each was not chosen, so nobody proposes a rejected option again. An alternative is something weighed for this design, not an older version that shipped.
- The product is **ESP RainMaker Neo** in prose — never "RMNG".
- New spec files must be registered in `docs/en/index.md` in **two** places, or Sphinx drops them: (1) the hidden `{toctree}` under the right `:caption:` — *Identity and access*, *Admin Dashboard*, *Node lifecycle*, *Features*, *Voice assistants*, *Platform* — as a path without the `.md` extension (`specs/<name>`), and (2) a prose bullet under the matching `## <Caption>` heading: `- [<name>](specs/<name>.md) — <one line on what it covers>`.

## Procedure

1. **Find what the branch changed**:
   - `git merge-base HEAD origin/main` then `git diff <base>...HEAD --stat` to scope the change.
   - Focus on handler code (`src/`), request/response structs, new routes/lambdas in `cdk/`, and new config keys. Also define how add-on enterprise modules interact with the open version, without any details from the enterprise repo.
2. **Map code changes to doc surfaces**:
   - New/changed endpoint, method, request/response field, error code, or auth scheme → the matching swagger YAML. Follow the file's existing tag organisation and security-scheme declarations (`CognitoAuthorizer`, `sigv4`, etc.).
   - New or renamed product concept (a noun a user or admin works with) → its row in `docs/GLOSSARY.md`.
   - New module, layer, AWS service, client, or relationship between glossary nouns → the matching diagram in `ARCHITECTURE.md`. A picture's source is `docs/diagrams/<name>.mmd`: edit it and run `make diagrams`.
   - New/changed feature behaviour, flows, limits, or architecture → the matching file in `docs/en/specs/` (create a new spec file only when no existing one covers the area; mirror the tone and structure of neighbouring specs).
3. **Cross-check both directions**:
   - Every endpoint the branch adds/modifies appears in swagger with accurate schemas (verify field names/types against the actual Go request/response structs, do not guess).
   - Every user-visible behaviour change is reflected in the relevant spec.
   - Every glossary noun the branch adds is a box in the Service layer diagram, and every box there has a glossary row.
   - Remove/adjust doc content for anything the branch deleted or renamed.
4. **Validate**: if the swagger YAML was touched, sanity-check it parses (`python3 -c "import yaml,sys; yaml.safe_load(open(sys.argv[1]))" docs/api/<file>`).

## Rules

- Derive schemas from the code (structs, validators, handler logic) — never invent fields.
- Keep swagger `description` text consistent with the file's existing voice; keep the SPDX header intact.
- Do not commit; leave the changes in the working tree and summarise what was synced (endpoint → file mapping) so the user can review.
