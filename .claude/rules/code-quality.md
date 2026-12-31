---
description: Code Quality Guidelines
---
# Code Quality Guidelines

## Keep It Simple
Keep it simple in code, interfaces, tests, docs, rules and skills: when two solutions work, choose the one with fewer functions, types, files and options.

## Verify Information
Always verify information before presenting it. Do not make assumptions or speculate without clear evidence.

## Structure
Structure code consistently. Suggest improvements if you see inconsistencies. Group code by feature when it improves clarity and cohesion. Keep logic decoupled from framework-specific code.

## Maintainability
Write maintainable code. Avoid code duplication — refactor when the same logic appears more than once.

## Industry Standards & AI-Friendly Code
Follow industry-standard patterns. Keep code AI-compatible:
- Where a published standard covers the work (OAuth 2.0, OpenID Connect, REST, Matter, etc.), follow it and cite the section that requires the behaviour, such as `RFC 6749 §5.1`.
- Self-documenting names: no single-letter or unreadable names such as `p`, `i` or `o`; a Go method receiver may be one or two letters. When the old and the new value of one thing are both in scope, name them `old…` and `new…`.
- Small focused functions; separate functions (`Create`, `Update`, `Replace`) instead of a boolean parameter that switches behaviour.
- Explicit types, predictable structure.

## Readable as a Map
A reader should be able to hold the change in their head as a map: a few named boxes and what connects them.
- Before writing, list the boxes the change touches (Lambdas, service operations, DB tables, topics, queues) and what calls, reads or writes what. Put that map in the design or the MR.
- Before changing a function, table struct or shared variable, find everything related to it: its callers, what it calls, and every Lambda that reads or writes the table.
- One function works at one level: a handler parses, calls and responds; a service operation reads top to bottom as a short list of named steps; a DB function does one table operation. Do not mix request parsing, business logic and DB expressions in one function.
- Bucket related things: one concept per file; related constants, types and functions next to each other; the entry point first, then what it calls, in call order.
- Put each piece in its layer (`go-rules.md` Layers for Go, `aws-rules.md` Layers for CDK) before making it work.

## Prepare the Codebase First
Before writing any code, refactor the current codebase so the change fits its abstractions.
- List the refactors this change would work better with: an existing abstraction that is wrong or missing for it; nothing more.
- Get a yes on the list before building it.
- Build each refactor first, as its own commit that changes no behaviour and keeps the tests green.
- If any adjoining or related code is not following the rules, ask the author if they would like to refactor it as part of this change.
- Add the feature last, with everything new it brings (tables, handlers, helpers only it uses).
- When you cannot tell whether an approach works, build a working proof of concept (POC) first, then refactor it to match the design, one commit per step.

## Reuse Before Writing
Before writing a function, search for one that already does it: `src/utils/`, `src/awsutils/`, the service package you are in, and `src/test/testutil` for tests. Call it. If it almost fits, extend it instead of adding a near-copy.

## Smallest Change
Write the least code that does what was asked.
- No code that nothing calls: no unused parameters, fields or return values, and no options or flags for a case nobody asked for.
- No result struct, wrapper or filter helper whose output the caller can get from what it already holds.
- Delete what the change leaves without a caller: functions, fields, environment variables, files, and checks that cannot fire. Before deleting a parameter of a hook or CDK helper, check `../addon_modules` for callers too.
- No thin wrapper that only forwards to one function, and no 3 to 5 line function that has a single caller and provides no real abstraction, unless it adds significant readability: write those lines where they are used. Exception: the service-package operation that `go-rules.md` (Layers) puts between a handler and a DB package.
- Count a package's functions as cost: fold a helper into its only caller unless it names a step of the operation, and let one helper serve near-identical cases.
- Change existing code in place. Do not add a second code path next to the old one, and do not keep legacy or backward-compatibility code unless asked or `backend.md` (Compatibility) requires it.

## Commenting
Comment sparingly and only where it earns its place: a non-obvious *why*, a short reason wherever the code departs from a rule or a standard convention, a `TODO:` for a decision deferred to later saying what it waits for, a constraint or gotcha a reader would otherwise trip over, or a reference (doc, spec, ticket, upstream bug). Everything else — what the code does, how it does it, section banners, restated names — gets no comment. Most functions and most lines need none; a file where comments appear every few lines is over-commented, and deleting the surplus is part of the change.
Wherever the code branches (`if`/`else`, `switch` case, early return), put a one-line comment on the branch saying when it runs and why, except a plain `if err != nil` return.
Be crisp: two lines of wrapped text is the ceiling, one sentence the norm. Say the non-obvious point in as few words as it takes and stop; no restating the code, no hedging, no filler. If the *why* genuinely needs a paragraph, it belongs in the commit message or a doc, not the source.
Exception: a file may start with a longer header comment (a Go package comment, a Python module docstring) saying what the file does, how it fits with the rest (its spec, data model, callers), and any rule that holds for the whole file.
Existing long comments in this repo are not the standard to match. Do not lengthen a comment to fit its surroundings.
Do not hard-wrap comments. Editors have word-wrap on, so write each comment as one logical line and let it wrap; never insert manual line breaks to fit a column width.

On a function whose behaviour is not obvious from its signature — a non-trivial transform, a parsing or naming convention, a surprising edge case — put one concrete input and its output in the doc comment. An example is worth more than a paragraph of prose and it shows the edge case the signature hides. Functions whose signature already says everything get no such example.

```go
// SplitChildNode splits a child node ID into its parent and suffix: "node123--light1" -> ("node123", "light1"). A plain ID returns ("", "") — the "--" separator is what marks a child.
func SplitChildNode(id string) (parent, suffix string)
```

Delete — restates the code:
```go
// Loop over the nodes and delete each one.
for _, node := range nodes {
```

Delete — narrates the change or the reasoning that belongs in the commit message:
```go
// Refactored this to use QueryEach instead of a raw client Query, which is safer and avoids the issues we saw earlier with large tables silently truncating results when the data grew past the page size.
err := nodes.QueryEach(ctx, q, collect)
```

Keep — a constraint the reader cannot see from the code:
```go
// DynamoDB caps a single call at 1 MB, so one raw Query call truncates silently as the table grows.
err := nodes.QueryEach(ctx, q, collect)
```

Keep — a reference:
```python
# Bootstrap without --app: the alexa app reads rmng-outputs.json, which does not exist on a first deploy (see docs/en/specs/deploy.md).
```
