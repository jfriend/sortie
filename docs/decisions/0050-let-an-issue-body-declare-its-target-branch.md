---
status: accepted
date: 2026-12-29
decision-makers: Maintainers
---

# Let an Issue Body Declare Its Target Branch

## Context and Problem Statement

`readiness.gate.base_branch` (default `main`) named only the branch the refinement prompt talked about. It did not choose a checkout: Sortie performs no clone, branch, or pull-request creation itself, and the shipped sample hooks cut the work branch from `origin/main`. Work that belongs on a long-lived epic branch therefore ran from the wrong base, and a refinement session could not see code that exists only on the epic branch.

Some issues know their target branch when they are written. The declaration lives in the issue body an operator already maintains, next to the requirements. Sortie needs a way to honour it without letting issue text steer a checkout unsafely.

## Decision Drivers

1. **Opt-in.** With the setting off, behaviour is exactly as before: no declaration is read, and the configured `base_branch` applies.
2. **One resolved value everywhere.** The refinement scratch checkout, the coding workspace hooks, every prompt template, and the refinement output sanitizer must name the same branch. Divergent values would put the refinement session on one tree and the coding session on another.
3. **Fail closed on a bad declaration.** A malformed, invalid, or ambiguous declaration must stop the dispatch before any hook or session runs, must not consume the refinement pass, and must not fall back to the configured branch. The declared value is untrusted text; it is never logged.
4. **Sortie still does no git.** Cloning, branching, and pull-request creation stay in operator hooks. Sortie supplies the resolved branch; a hook that cannot find it on the remote fails, and nobody substitutes another branch.
5. **An existing workspace is not silently re-targeted.** A workspace prepared for one target branch must refuse a later attempt that resolves to a different one, before any hook runs and with its files untouched.

## Considered Options

- An opt-in `readiness.gate.target_branch_from_issue_body` setting, a strict line parser over the issue description, and the resolved branch widened into `.base_branch` on every template and `SORTIE_TARGET_BRANCH` on every hook
- A per-issue configuration map in `WORKFLOW.md`
- Reading the target branch from a tracker field
- Letting Sortie clone and branch itself when a declaration is present

## Decision Outcome

Chosen option: **the opt-in setting with a widened `base_branch`**, because it leaves every existing workflow unchanged (driver 1), gives the refinement and coding paths one resolved value (driver 2), and keeps checkout mechanics in operator hooks (driver 4). A workflow map cannot be written per issue. A tracker field does not exist on every tracker. Sortie doing the checkout itself would duplicate the hook machinery and its failure modes.

### Parsing and validation

Only the issue description is read. A declaration is a line of its own — `Target branch: <name>` or `Base branch: <name>`, case-insensitive, optionally bulleted, bolded, or wrapped in backticks, with nothing after the value. Lines inside fenced code blocks and quoted lines do not count. One leading `origin/` or `refs/heads/` prefix is stripped. Repeating the same value is accepted; two different values are ambiguous.

The value must be a conservative branch name: an alphanumeric first character, then only letters, digits, `.`, `_`, `/`, and `-`, at most 255 characters, with no `..`, `//`, or `/.`, no trailing `/` or `.`, and no component ending in `.lock`. `HEAD` and the issue's own work branch are rejected. A malformed, invalid, or ambiguous declaration holds the dispatch before any hook or session starts, does not consume the refinement pass, and is logged with its error kind only.

### Where the resolved branch appears

`readiness.gate.base_branch` keeps its name and default but widens in scope. The resolved target branch — the declaration when the setting is on and valid, otherwise `base_branch` — is:

- `SORTIE_TARGET_BRANCH` in every hook, including the refinement scratch `after_create` (which also keeps `SORTIE_REFINE=1`), overriding any value inherited from the Sortie process environment;
- `.base_branch` in every prompt template, refinement and coding alike;
- the branch the built-in refinement prompt names for cutting the work branch and merging the latest base, and the branch the sanitizer note names.

The sample hooks clone shallowly, fetch only the target branch (failing when it does not exist on the remote), detach the refinement scratch at `origin/${SORTIE_TARGET_BRANCH}`, and cut or reuse the work branch from that target on the first attempt. A retry reuses the existing work branch instead of resetting it, so committed work survives. When the target branch does not exist on the remote, the hook fails and the attempt fails; no fallback branch is substituted by Sortie or by the samples.

### Existing workspaces

Preparing a hook-driven or populated workspace records the resolved target branch in it (`.sortie/target-branch`, with `.sortie/` gitignored). A later attempt resolving to a different target fails before any hook runs and leaves the workspace untouched. A workspace that holds a checkout but has no record — created before recording existed — is accepted only when the resolved target equals the configured `base_branch`; it is refused for any other target, because Sortie cannot know what the checkout was cut from. Recording and enforcement happen only while the setting is on: with it off, workspaces behave exactly as before the setting existed and a leftover record is neither enforced nor rewritten, so changing `base_branch` never strands a workspace. Turning the setting back on enforces the record again, so a record written under an older declaration still refuses a different resolved branch rather than permitting it.

## Consequences

- An issue can declare its epic branch in its own body, and the refinement session, the coding hooks, the prompts, and the pull-request base the agent is told to use all agree on it.
- A workflow that never enables the setting sees no change: declarations are ignored and `base_branch` behaves as it did, now also reaching coding templates and hooks.
- A bad declaration costs a held dispatch and a log line naming only the error kind. Fixing the issue body unblocks the next poll; the refinement pass is still available.
- Operators using the feature must update their hooks to branch from `SORTIE_TARGET_BRANCH` and to reuse the work branch on retry. A hook that hardcodes the default branch silently ignores declarations.
- General handling for a failed refinement checkout is unchanged by this decision and remains separate work, with one decided exception: with the setting on and a branch declared, a failed refinement scratch checkout starts no session, consumes no refinement pass (the pre-dispatch record is restored), and holds the issue with a bounded backoff. The clone may have left the repository default branch in place, so running the session would refine against the wrong tree; without a declaration, the session runs against the empty directory as before.
