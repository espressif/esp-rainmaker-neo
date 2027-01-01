---
description: Gitflow Workflow Rules
---

# Git Workflow

## Branches
- **main**: Production-ready code only. No direct commits. No force pushes. No deletions.
- **feat/**: Branch from main, merge to main. Format: `feat/descriptive-name`
- **hotfix/**: Urgent production fixes. Format: `hotfix/*`
- Delete feature/hotfix branches after merge

## Commits
Format: `type(scope): description`
- `feat`: New feature
- `fix`: Bug fix  
- `docs`: Documentation
- `refactor`: Code refactoring
- `test`: Adding tests
- `chore`: Maintenance tasks
- Each commit on main builds and passes the unit tests on its own. Commits on a branch need not, as long as they are squashed before or at merge.
- Once an MR has reviewers, commits that address review comments stay as separate commits on top of the feature commits; do not fold them in until the author asks.
- Don't break lines in the commit message. You can logically break into list/paragraph breaks if needed.

## Versioning
Semantic versioning: MAJOR.MINOR.PATCH
- MAJOR: Breaking API changes
- MINOR: Backwards-compatible features
- PATCH: Backwards-compatible fixes

## Pull Requests
- All changes via PRs
- Minimum 1 approval required
- CI checks must pass
- Branch must be up-to-date: rebase it on main (`git pull --rebase origin main`); if a lot of conflicts and complications, merge main into it
- No direct commits to main
- Do not commit transient files (plans, test READMEs, one-off notes, reviews, test files)
- Add third-party code the repository includes or redistributes (bundled files, copied or generated code) to `NOTICE` in the same change
- One cohesive feature or module per PR. Split a change that covers more into separate PRs

## Nothing deployment-specific or personal in a tracked file
This repository publishes to GitHub. Code, tests, docs, comments and throwaway scripts must not carry a real email, an AWS account id or ARN, an API Gateway or IoT endpoint, a Cognito pool id, a key or a token — not even a dev-only one. Read the value from an env var with no baked-in default and fail loudly when it is unset, or use a placeholder (`example.com`, `<account-id>`, `YOUR_API_BASE`); test fixtures use `example.com` addresses and the conventional fake account ids. `.gitleaks.toml` enforces this in CI and in the `make githooks` pre-commit hook. A genuine false positive goes in that file as a value-scoped allowlist on the rule it trips, with a comment saying why.

## Add-on code stays out of rmng
rmng builds, deploys and passes its tests without `../addon_modules`. It never imports, names or describes an add-on's code, tables, APIs or design, in code, comments or commit messages, except the add-on list in `cdk/Stackfile.yaml`; it offers a hook (like `register_espuser` in `cdk/apps/espuser.py`) that the add-on registers into. Moving add-on code into rmng makes it open source, so do it only when asked.
