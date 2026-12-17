# Fork conventions for `jfriend/sortie`

This file applies only to the `jfriend/sortie` fork. It lives on the fork's `main` branch and is not meant for upstream. Upstream's `AGENTS.md` and `CONTRIBUTING.md` still apply to code style, tests, and review; this file adds the fork's branching, migration, hygiene, and agent-routing rules.

## Branching and merging

- `upstream-main` is a strict fast-forward mirror of upstream `main` (the upstream project this repository is forked from). It only ever moves forward to upstream commits. Never commit fork work to `upstream-main`.
- Cut feature branches from `upstream-main`, so each feature is one clean commit that can later be proposed upstream as-is. Stack a branch on another feature branch only when it depends on that feature.
- Squash-merge every pull request into `jfriend/sortie:main`. Each feature becomes exactly one clean commit on `main`, which makes it easy to cherry-pick onto `upstream-main` when proposing it upstream.
- Never rebase or force-push the public `main` branch. Bring in upstream releases with a merge (for example `git merge vX.Y.Z`), keeping history intact.

## Pull request targeting

This repository is a fork, so `gh pr create` targets the upstream parent by default. Always:

```sh
gh repo set-default jfriend/sortie
gh pr create -R jfriend/sortie --base main ...
```

Pass `-R jfriend/sortie --base main` on every `gh pr create`.

## SQLite migrations

- Upstream migrations keep their upstream sequential numbering.
- Fork-only migrations are numbered **9001 and up** (`9001`, `9002`, `9003`, ...), so future upstream sequential migrations never collide with fork migrations.
- Never edit a migration that has already shipped. Add a new migration instead.

## Public hygiene and references

- Keep zero private/internal company, repository, domain, infrastructure, bot, or custom release-tag references in commits, issues, pull requests, docs, tests, or fixtures. Use neutral `example/repo` fixtures and model-agnostic names.
- Do not put bare `#N` references in commit messages. Never write an upstream `#N` reference or an upstream issue or pull request URL, because that creates a cross-repository backlink on the upstream project. Cite upstream changes by commit SHA only.
- Put fork issue links in the pull request body, written as `jfriend/sortie#N` (for example `Closes jfriend/sortie#N`).
- Do not add per-file copyright or license headers — keep all contributions cleanly under upstream's Apache-2.0 `LICENSE`.

## Model-routing labels

Implementation work is labelled with the cheapest capable model. Always use regular speed and never fast mode. Include `[<label>]` in the agent title and in the pull request description.

| Label | Model | Settings |
| --- | --- | --- |
| `composer` | `composer-2.5` | `fast: false` |
| `grok-low` | `grok-4.7` | `reasoning_effort: low`, 256k context, `fast: false` |
| `grok-medium` | `grok-4.7` | `reasoning_effort: medium`, 256k context, `fast: false` |
| `grok-high` | `grok-4.7` | `reasoning_effort: high`, 256k context, `fast: false` |
| `grok-xhigh` | `grok-4.7` | `reasoning_effort: xhigh`, 256k context, `fast: false` |
| `context-500k` | `grok-4.7` | Optional: switch context to 500k |
| `lane:grokbuild` | — | Implemented via a Grok Build cloud agent |
