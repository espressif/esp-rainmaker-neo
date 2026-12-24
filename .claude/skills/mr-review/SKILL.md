---
name: mr-review
description: Build a reading guide that helps a human review a merge request - why the MR exists, where to start reading, what each change does, whether it is correct, and what tests cover it. Use when the user asks for help reviewing an MR, says the diff is too big to review, or asks to go through an MR or its commits.
argument-hint: <MR URL or IID> [full | commits]
allowed-tools: Bash, Read, Grep, Glob
---

Help the user review a merge request they did not write. Produce **one guide per MR** and keep updating that same guide. Never post to GitLab, approve, or change the user's checkout.

## 1. Before you start

1. If the user did not name the MR, ask which one. Do not assume the current branch.
2. Mode: `full` reviews the whole MR at once; `commits` goes one commit at a time and moves to the next commit only after the user says the current one is done. If the user gave no mode, ask.
3. Fetch the source and target branches and read from git objects (`git show`, `git diff <target>...<source>`). Re-fetch before answering a later question: the branch may have been force-pushed.
4. Commits below the target branch are not part of the MR.
5. In `full` mode, mention a problem in a single commit (for example a commit that fails tests on its own) only as a history note.
6. When the user says the MR is review-only and will not be merged, skip merge-readiness verdicts.
7. Read all the affected code, not just the diff hunks.

## 2. What the guide contains

Write it as an artifact, or when the Artifact tool is not available as `mr-review-<branch>.md` in the directory above the repository, so it is never committed.

**Header (once per MR)**
- MR title and MR description
- Why this MR exists: what it solves, what was wrong or what it introduces, in plain English
- Say so if the description no longer matches the commits

**For the whole MR in `full` mode, or for each commit in `commits` mode**
- Commit id and commit message
- What it does
- A reading order: the file to start from, then the next, each with a summary of what changed there
- A snippet of the diff when the file's diff fits on one screen (about 40 lines). When it is longer, give `path:lines` for the user to open locally
- Why the developer made the change, and whether it is correct
- Flow diagrams for any flow that changes
- Interface and abstraction shapes for every API, CLI command, MQTT topic or exported function that is added or changed. Flag naming inconsistencies
- Rules: check each rule in `.claude/rules/` that covers the changed files against the MR. List each violation with its rule file and section, and name the rule files checked
- AWS cost delta: resources, calls or storage added or removed
- Tests: whether unit and integration tests cover each change

**End of the guide: review record**
- Every changed file with one of: reviewed, skimmed, not reviewed (generated, vendored)
- Every rule file checked
- Open questions for the author
- Each thread closed without a code change links a work item or a `TODO:` in the code

## 3. Intent

Say a change was intended only when the commit message, the MR description, a code comment or a test shows it. Otherwise say you are unsure. Never guess why the developer did something. A stated reason shows intent, not correctness: check that its premise is true before accepting it.

## 4. Checks you run

- When the MR has a pipeline, read its result. Do not re-run lint or tests locally.
- Reading the MR title, description and pipeline needs the GitLab MCP server. When it is not present in the session, skip that step and ask the user to paste the title and description and to tell you the pipeline result.
- Trial-merge against the current target branch with `git merge-tree` and report conflicts.
- Read the resolved threads too, and check each fix still holds in the current code.
- When the user asks you to reply on or resolve threads, resolve only one whose change the code shows; leave a thread that holds an opinion or a decision open for its author.
