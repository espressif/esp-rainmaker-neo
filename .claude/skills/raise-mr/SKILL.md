---
name: raise-mr
description: Raise a merge request for the current branch - rebase on main, write a crisp title and description, review once, then push and open the MR after the user confirms. Use only when the user asks to raise, open or create an MR.
disable-model-invocation: true
allowed-tools: Bash, Read, Grep, Glob, Skill
---

Raise a merge request for the **current branch** into `main`.

## 1. Before anything leaves the machine

1. `git rev-parse --abbrev-ref HEAD`: never raise from `main`.
2. `git fetch origin main`. When the branch is behind `origin/main`, tell the user it will be rebased, wait for a yes, then `git pull --rebase origin main`. On a conflict, stop and show it.
3. Run `wingman` unless it already ran on this exact commit. Generate a document for the author to review and fix. Run it again after the author has fixed the issues.

## 2. Title and description

1. Write them with the `mr-template` skill, comparing against `origin/main`, not local `main`.
2. Review the text once against that skill's own checks, and cut what the diff already shows.
3. Under `## Wingman`, link `wingman`'s reviewer document; step 4 puts it in a snippet.

## 3. Work items and labels

1. Search this repository's open work items with a few keywords from the change.
2. For each work item the MR completes, add a `Closes #<iid>` line to the description. For one it only touches, add `Related to #<iid>`. Do not close an item the MR does not finish. An item the firmware or app teams still have to integrate is not finished: use `Related to #<iid>` so it stays open for them. When no work item fits, write `No work item`.
3. Propose the labels to add, from the labels the project already has: the concern (`tech-debt`, `security`, `performance`, ...) and the component label (`component/*`) when the change is outside the backend. Do not create a label.

## 4. Raise

1. `git push -u origin HEAD` (`--force-with-lease` only when the branch was already pushed and the rebase rewrote it).
2. Create a GitLab snippet in this project with `internal` visibility holding `wingman`'s reviewer document, and put its link under `## Wingman`.
3. Open the MR with the title, description and labels.

## 5. After

1. Give the user the MR link.
2. Check the pipeline result and whether GitLab reports conflicts. Report both, and fix what fails.

## Without the GitLab MCP server

Steps 3, 4.2, 4.3 and 5.2 need the GitLab MCP server. When it is not present in the session, skip the step and tell the user what to do by hand: the keywords to search work items with, the reviewer document to put in a snippet, the title, description and labels to paste into the new MR, and where to look for the pipeline and conflicts. 
