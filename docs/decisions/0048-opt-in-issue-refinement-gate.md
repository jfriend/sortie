---
status: accepted
date: 2026-12-17
decision-makers: Maintainers
---

# Opt-In Pre-Dispatch Issue Refinement Gate

The readiness check in the report-only scorer scores every issue and does not change dispatch. This gate is an opt-in exception for selected dispatch lanes. It is off unless a workflow turns it on. With the gate off, or on a lane the gate does not name, behavior is the report-only check: the same score, the same comment, the same dispatch.

The gate does not edit an issue's title or body. It posts comments and, when it parks an issue, adds one label.

The gate runs only after the lane's own dispatch checks have passed: the lane agent is available, the lane template exists, and the lane's settings are not refused. An issue that lane could not have dispatched is not refined. A host that cannot be acquired is the existing capacity hold, and it does not consume the one pass. A reaction retry is not a lane dispatch, and the gate leaves it alone.

## When it applies

After a dispatch rule has been chosen, and only then, Sortie asks whether the gate applies to that rule. It applies when `readiness.gate.enabled` is true and the rule is one of `readiness.gate.lanes`. A lane string matches the rule's name, or a label in the rule's `match.labels`. `lanes: ["lane:auto"]` therefore selects the rule that matches the `lane:auto` label (rule names cannot contain a colon). An empty `lanes` list matches nothing.

Every other rule, the dispatch default, and the workflow-wide fallback stay report-only.

## Trigger

The gate reads the same score as the report. The score includes the title, the body, the labels, and comments already loaded, except the readiness comment and the park comment. The park comment restates the gap, so leaving it in the score would keep an issue not ready after a person had fixed the body and removed the label. When a refined-spec comment or a stored spec from the one pass exists, that text is part of the score too.

`readiness.gate.trigger` chooses which verdicts hold the lane agent back:

| Value | Holds the lane agent |
| --- | --- |
| `not_ready` (default) | `not_ready` only. `ready` and `borderline` dispatch as they do today. |
| `borderline` | `not_ready` and `borderline`. Only `ready` dispatches without a pass. |

A verdict that does not trigger dispatches the lane agent. The readiness comment is still posted.

## One refinement pass

A triggering issue that has no refinement record is not sent to the lane agent. Sortie writes one row in `issue_refinements` keyed by the issue id, with status `started`, and then dispatches one refinement session through the same dispatch path as any other session (`DispatchIssue`, the worker, run history). The row is written before the session starts, so a restart cannot start a second one.

The session uses `readiness.gate.refine_agent`:

- `kind` selects the adapter. It must name a registered agent kind. An unknown kind fails the workflow load, with the field `readiness.gate.refine_agent.kind`, instead of failing when the session is about to start. A load that has no agent-kind probe accepts any kind, the same rule as dispatch validation; startup wires the probe to the registry.
- `model`, when set, is that session's model. On `agent-client-protocol` it is the session option the runtime must confirm. A model the runtime lists and does not confirm fails the session start. The value is not copied into `args`.
- `args`, when set, replaces that kind's launch arguments for this session. The list is not appended to the inherited list. An absent key inherits the kind's arguments. An empty list clears them. On `agent-client-protocol` the elements are the launch arguments, a separate carrier from `model`, so a runtime that takes its model only from the launch writes that model here and leaves `model` empty.
- `max_turns` is the session's turn limit, in place of `agent.max_turns`.
- `max_cost_usd` is the session's own money budget. For `claude-code` it is passed as `--max-budget-usd`.
- `prompt`, when set, is the session's prompt template. It is inline text, or a path relative to the workflow file with the same rules as a dispatch template: no absolute path, no `~`, and the file must stay inside the workflow directory and must not carry front matter. A value with no spaces and no `{{` is a path. Any other value is the template text. Both forms are parsed with the prompt engine, which fails the load on a syntax error or an unknown variable. Absent, the session uses the built-in prompt. The prompt is not the lane's template.

`readiness.gate.base_branch` is the branch the prompt names, default `main`. The built-in prompt renders it as `origin/{{ .base_branch }}`.

The built-in prompt first asks the session to decide whether the design is settled. An open-ended investigation, or an issue whose fix approach is not decided, gets a concrete, minimal design from the session, so the builder implements it and does not invent architecture. When the design or root cause cannot be settled from code the session can reach, or needs a diagnosis-first pass or a human decision, the session returns an open question and Sortie parks the issue. The session is told its working directory holds a read-only checkout of the repository, to ground every path, invariant, and test entry point in files it read, to spend its turns on targeted searches with the read-only tools the session provides, and to treat an empty directory as a failed checkout and describe no code it has not read. A refined spec has these sections: acceptance criteria, files and areas, invariants to preserve (existing behaviour that must stay intact), the production test entry point (the public entry point new tests must exercise), non-goals and keep it minimal, and a test plan. The test plan holds only commands that run in a normal local check of the repository. A check that needs a shared runner or production goes under a separate informational post-merge heading and never into the acceptance criteria. The prompt forbids code, pull requests, and pushes. It also forbids telling the builder how to manage branches or history: no rebase, force-push, reset, squash, or history rewriting. When the work needs the latest base, the spec says to merge `origin/<base_branch>` into the branch.

The session runs in the read-only review posture: no setup or teardown hooks on the per-issue workspace, no issue-state transition, no pull-request creation. Its workspace is a scratch directory at `<workspace.root>/.refine/<sanitized identifier>-<dispatch id>`, removed when the session ends, on success and on failure. It never creates the per-issue coding workspace.

### Read-only checkout

When the workflow has an `hooks.after_create` script and `readiness.gate.refine_checkout` is not `false` (default `true`), Sortie runs that script once in the empty scratch directory before the session starts. That is the script that populates a new coding workspace, typically a clone, so the session reads a fresh checkout of the default branch. The hook sees the usual `SORTIE_*` variables with `SORTIE_WORKSPACE` set to the scratch directory, and `SORTIE_REFINE=1` so a script can tell the two apart. `before_run` does not run, the per-issue workspace is not created or touched, and the directory is deleted with the scratch tree, so the issue's own branch checkout is never affected and nothing is left behind.

A checkout that fails, times out, or is not possible (no `after_create` hook, `refine_checkout: false`, or a remote SSH worker) is logged as `refinement checkout` with a `result`, and the session still runs against an empty directory. A failed hook empties the directory first, so the session never sees half a clone. The prompt tells the session that an empty directory means the checkout failed. It must then describe no code it has not read and return an open question for anything that depends on the code.

For `claude-code` the session's tools are forced to a read-only set whatever the lane configures: `tools` is `Read,Grep,Glob`, so no other built-in tool exists for it; `strict_mcp_config` keeps the CLI from loading MCP servers from the user's own settings; `disallowed_tools` also removes by name the shell, file-editing, sub-agent, and network tools; and Sortie's own tool server and any operator `mcp_config` are not given to the session. This holds under `permission_mode: bypassPermissions`, where an allowed-tools list restricts nothing. A session can still read any file the Sortie user can read, so keep secrets out of the refinement checkout and out of paths the user can read where possible.

The session needs room to search before it answers. For `claude-code` a turn is one tool round trip, and a session that reaches `max_turns` can end without a spec, which parks the issue as failed. A `max_turns` of 4 leaves room for about three file reads. Plan on 25 turns and a 4 dollar `max_cost_usd` for a mid-sized repository.

Handoff evidence is not evaluated for the session, and the issue's consecutive-absence count is left unchanged. `agent-client-protocol` is set to `permissions: deny-all`.

A refinement session counts as one agent session. Its tokens and its recorded cost count toward `agent.max_sessions`, `agent.max_tokens`, `agent.max_cost_usd`, `agent.max_daily_cost_usd` (and the other spend windows), exactly as any other session does. Those caps are applied before the session starts, by the same budget gates that would have blocked the lane agent. The run is stored with `job_kind = refinement`. Logs include `kind=refinement`. The runs API serves `kind: "refinement"`. The counter `sortie_refinement_total{result}` counts each outcome: `started`, `refined`, `open_question`, `parked`, `failed`, and `released`.

## What the session may return

The session's final text is parsed as one of:

- `REFINED_SPEC` followed by the spec. Sortie posts one comment. The comment starts with `<!-- sortie:refined-spec -->` and the heading `Refined spec (added by Sortie refinement, original issue unchanged)`. The record status becomes `refined` and the comment body is stored on the row. The comment is not recorded as one of Sortie's own posted comments, and the comment feed does not drop it the way it drops the readiness comment, so a later prompt can include it. Before that comment is posted, stored, or re-scored, Sortie removes lines that tell the builder to rewrite branch history. See [Branch history](#branch-history).
- `OPEN_QUESTION` followed by a list. Sortie parks the issue. The record status becomes `open_question`.

Anything else, a session that errors, a session that never produces text, or a process restart while the status is still `started`, is a failed pass. The record status becomes `failed`. The pass is still consumed.

## Branch history

The refined spec must not tell the builder how to manage branches or history. The prompt says so. A deterministic pass enforces it, because the spec is copied into later prompts.

Before the spec is posted, stored, or re-scored, and again when a stored spec is appended to a prompt or a refined-spec comment is read into the comment feed, each matching line or bullet is removed and replaced with:

`(Sortie removed a branch-history instruction; merge origin/main into the branch instead of rebasing.)`

A line matches, case-insensitively, on a whole word or phrase:

| Instruction | Matches |
| --- | --- |
| Rebase | `rebase`, `rebasing`, `git rebase` |
| Force-push | `push --force`, `push -f`, `--force-with-lease`, `force-push`, `force push` |
| Hard reset | `reset --hard` |
| Squash history | `squash history`, including `squash the history` and `squash the commit history` |

A match inside a fenced code block is removed the same way. The fence markers stay, because a fenced command is still an instruction the builder can copy.

Past-tense prose stays. `rebased` is not one of the instruction words, so a sentence such as "The earlier attempt rebased onto main and dropped a commit." is left as written. The prompt still forbids telling the builder to rebase; this pass only removes the instruction forms.

A word that only contains those letters stays. `database` does not match `rebase`. `reset the counter` does not match `reset --hard`. `squash merge` does not match `squash history`.

The replacement note contains the word `rebasing`, and a second pass leaves the note in place. When the session output itself is sanitized, Sortie logs one info record, `refinement output sanitized`, with `kind=refinement` and `count` (the number of lines replaced), and adds that count to `sortie_refinement_sanitized_total`. A spec with no matching line logs nothing and adds nothing. A later read of an already posted comment applies the same replacement and does not log again. No configuration key and no migration.

## After the pass

Sortie scores the issue again, body plus the refined spec when one was posted.

- If the verdict no longer triggers, the next dispatch of that issue goes to the lane agent. The prompt is the lane template plus the refined-spec comment: the worker appends the stored spec when the rendered prompt does not already contain the marker. The original title and body are not changed.
- If the verdict still triggers, or the pass was an open question or a failure, Sortie adds `readiness.gate.park_label` (default `needs-input`) and posts one comment that says what is missing, the question, or that the pass failed. It does not dispatch the lane agent.

While the issue carries the park label, later polls score nothing further and do not dispatch. When a person removes the label after that park, the gate is released for the issue. The row status becomes `released`. One info log, `refinement park released`, carries `kind=refinement` and `result=released`, and `sortie_refinement_total{result="released"}` increments once. Later polls score and comment as the report-only check, and dispatch the lane agent, even when the score still triggers. The label is not added back. A second refinement session is not started. A pass whose status is still `refined`, and that has not been parked, is parked on the next poll when the score still triggers. That first park is not a release.

There is no loop between the refinement agent and the lane agent. The lane agent runs after the single pass when the score no longer triggers, and after a person releases a park.

## Fail safe

| Failure | Result |
| --- | --- |
| Scorer error or panic on a gated issue | No dispatch, no refinement session, no pass consumed. The next poll tries the score again. |
| Tracker read error before the score | Same as a scorer error. |
| Budget cap already exhausted | The existing budget hold applies. No refinement session starts. |
| Refinement adapter missing, settings refused, or the session fails | The pass is consumed. The issue is parked with the park label and a comment. |
| Restart while status is `started` | The pass is consumed and the issue is parked. The session is not started again. |
| Posting the spec or the label fails | The pass stays consumed. A park whose label is absent on a later poll releases the gate and dispatches the lane agent; a second session is not started. |

The gate off, a lane that is not listed, and a verdict that does not trigger leave dispatch on the report-only path.

## Configuration

```yaml
readiness:
  gate:
    enabled: false          # default; false or lanes: [] keeps the gate off
    lanes: []               # rule names, or match labels such as lane:auto
    trigger: not_ready      # not_ready (default) or borderline
    park_label: needs-input
    base_branch: main       # rendered as origin/{{ .base_branch }}
    refine_agent:
      kind: claude-code     # must be a registered agent kind when the load has a probe
      model: strong-model   # optional; empty uses the kind's own model
      args: []              # optional; replaces the kind's launch arguments
      max_turns: 4          # required when enabled is true
      max_cost_usd: 2       # required when enabled is true; the session's own budget
      prompt: prompts/refine.md  # optional; inline text or a path, else the built-in prompt
```

Commented example for one lane, left disabled until an operator arms it:

```yaml
# readiness:
#   gate:
#     enabled: true
#     lanes: ["lane:auto"]   # the rule whose match.labels includes lane:auto
#     trigger: not_ready
#     park_label: needs-input
#     base_branch: main
#     refine_agent:
#       kind: claude-code
#       model: strong-model
#       max_turns: 4
#       max_cost_usd: 2
# dispatch:
#   rules:
#     - name: auto
#       match:
#         labels: ["lane:auto"]
```

`enabled: true` requires a non-empty `refine_agent.kind`, `max_turns` greater than 0, and `max_cost_usd` greater than 0. `trigger` must be `not_ready` or `borderline`. `park_label` must be a non-empty string. `base_branch`, when set, must be a branch name without spaces. `refine_agent.kind`, when non-empty, must be a registered agent kind on a load that has a probe. `refine_agent.args` must be a list of non-empty strings. `refine_agent.prompt`, when set, must be non-empty template text or a readable template file, and it must parse. Unknown keys are errors. An absent `gate` is the default: off, `not_ready`, label `needs-input`, base branch `main`.

## Persistence

Migration `9001` creates `issue_refinements`:

| Column | Meaning |
| --- | --- |
| `issue_id` | Primary key. One row per issue, ever. |
| `status` | `started`, `refined`, `open_question`, `failed`, `parked`, or `released`. `released` means a person removed the park label and the gate no longer holds the issue. |
| `detail` | The question, the failure, or what was still missing. Empty when nothing was recorded. |
| `spec` | The refined-spec comment body, empty when the pass did not produce one. |
| `updated_at` | RFC 3339 UTC. |

The same migration adds `run_history.job_kind` (`TEXT NOT NULL DEFAULT ''`). A refinement run stores `refinement`. Every other run stores `''`.

Fork-only migrations are numbered starting at `9001` so future upstream sequential migrations never collide.
