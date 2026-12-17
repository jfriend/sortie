---
status: accepted
date: 2026-12-05
decision-makers: Maintainers
---

# Scope a Run to Named Issues

## Context and Problem Statement

Operators piloting Sortie, or debugging one ticket, need a run that touches one issue and then stops. Two mechanisms look like they already do this, and neither does.

`tracker.query_filter` narrows the candidate poll only. `RecoverPendingReactions` still rebuilds watches for every issue in the handoff state whose latest successful run is inside the lookback, so a process started to look at one ticket recovers the others and the reconcile passes act on them.

`sortie --once` finishes the work of one poll and exits, and it sets the reconcile pass to skip every pull request reaction and label-command step. A one-shot run therefore cannot take an issue through review feedback or a CI fix. The process exits while those watches are still unseeded, and a later long-running process is what recovers them.

What does a process-level allowlist of issue identifiers cover, how does it combine with `--once`, when does that combination exit, and what does an identifier the tracker cannot run mean at startup?

## Decision Drivers

1. **The named issues are the whole run.** Dispatch, retries, and reaction recovery and reconciliation ignore every other issue for the life of the process. A watch rebuilt at startup for an unnamed issue is the failure this record exists to close.
2. **Plain `--once` stays as it is.** A workflow that already uses `--once`, including a CI job that writes one issue into the file tracker, keeps its exit status and its skipped reactions.
3. **A one-shot run can finish the pull request.** `--once` together with the allowlist runs review and CI reactions and leaves only when the named issues are stable for this run, or a deadline passes.
4. **A bad name fails before any session.** An identifier the tracker does not know, or an issue the run cannot take, is a startup error with a non-zero exit. An empty poll is not the signal.
5. **The allowlist is orchestrator policy.** Tracker adapters keep the query they have. The scope is not a `WORKFLOW.md` setting and not a per-adapter filter.
6. **Existing budgets and watches still bind the work.** `agent.max_sessions`, the token and money ceilings, the instance spend ceilings, the usage-limit hold, and each reaction's watch window and attempt ceiling apply as they do in a long-running process.

## Considered Options

- An orchestrator allowlist, `--issue`, that filters dispatch, retries, and reaction recovery, and that opts a `--once` run into reactions until the named issues are stable or a deadline passes
- Folding the names into `tracker.query_filter` for the life of the process
- A new one-shot mode that replaces `--once`
- Accepting the names without a startup check, and treating a name the poll does not return as an empty success

## Decision Outcome

Chosen option: **an orchestrator allowlist named `--issue`**, because it is the only option that covers recovery and retries as well as the poll (driver 1), leaves plain `--once` untouched (driver 2), and stays inside the orchestrator (driver 5).

### The flag

`--issue IDENTIFIER` names one issue. The flag repeats. One occurrence accepts a comma-separated list. Whitespace around each identifier is removed, duplicates collapse to the first spelling, and an empty identifier is a startup error with exit status `1`. Comparison with the tracker's identifier is exact.

The scope is a field of the orchestrator, set from the flag and empty when the flag is absent. An empty scope is today's behavior on every path. `--dry-run` accepts the flag and reports only the named candidates. `--timeout` does not: it is accepted only together with `--once` and `--issue`.

### Startup

Before reaction recovery and before the event loop, Sortie reads the state of every named identifier.

- An identifier the read omits is unknown.
- A state in `terminal_states`, an empty state, or any state that is neither an active state nor `tracker.handoff_state` is ineligible.
- An active issue the candidate fetch does not return is ineligible. The tracker query excluded it, and dispatch would have nothing to start.
- An issue that holds a park record is ineligible until a person releases the park. A dry run applies the same rule. It reads an existing database and never creates one. A missing database holds no parks. A park a person has already released does not count.
- An issue in `tracker.handoff_state` is eligible, including when the candidate fetch does not return it. Reactions run after the handoff, which is the point of combining the flag with `--once`.

Any unknown or ineligible identifier fails startup. The message names each identifier and the reason. The exit status is `1`. The check runs with `--once`, without it, and with `--dry-run`.

### What the scope ignores

After every candidate fetch, issues outside the scope are dropped before sorting, the budget rebuild, park evaluation, and dispatch. The tracker query is unchanged, so unnamed issues are fetched and then ignored.

Persisted retries outside the scope are not loaded and their timers are not armed. The rows stay in the database, so a later run without the flag resumes them. A timer that fires for an out-of-scope entry is dropped the same way, without deleting the row.

`RecoverPendingReactions` rebuilds watches only for the named identifiers. The escalation restore that follows it does the same, and it does not end a standing escalation that belongs to an unnamed issue. In-memory park records, stage-hop records, pending reactions, and retry entries outside the scope are removed from the runtime maps at startup and at each tick. Their persisted rows stay.

Workspace retention cleanup is unchanged. It removes a workspace that is already in a terminal state, and it starts no session.

### `--issue` without `--once`

The long-running service runs under the limits above. It does not exit when the named issues become stable, and it has no overall deadline.

### `--once` with `--issue`

The pull request reaction steps and the label-command steps run. Plain `--once` continues to skip them.

The run keeps reconciling until every named issue is stable, or the deadline passes. The first tick is still the only candidate poll, as in plain `--once`; later ticks run the reaction and label-command steps and do not dispatch an issue that poll did not return. An issue is stable when the single poll has run, the issue is not running, claimed, waiting for a retry, or deferred, and every pending reaction it holds has a standing escalation. A reaction waiting for its next check, for review, or for CI is not stable. A standing escalation is stable, because the run does not wait for a person: the issue's latest outcome becomes `escalated` when it had none or `succeeded`, and the exit status is `2`. A `failed`, `stopped`, or `cancelled` outcome stays as it is.

The per-issue budgets, the instance spend ceilings, the usage-limit hold, and each reaction's watch window and attempt ceiling apply as they do without the flag. Under `--once`, a spend ceiling or a usage-limit hold still releases the claim instead of waiting for the window to reset. A chained issue still moves one stage forward, and the run still does not dispatch the next stage.

The deadline is `--timeout`, a Go duration, measured from the start of the event loop. When the flag is omitted the deadline is 15 minutes. `--timeout 0` disables it, and the run then ends when the named issues are stable or a signal arrives. A deadline that elapses takes the same shutdown path as a settled run, logs the issues still open, sets `TimedOut` on the once result, and exits `2`. A signal is an interruption and outranks the deadline.

### Plain `--once`

A run that does not name `--issue` keeps today's once-mode rules. Reactions stay skipped, pending reactions do not keep the process alive, startup does not resolve any identifier, and there is no deadline.

### Considered Options in Detail

**Folding the names into `tracker.query_filter`.** Rejected on drivers 1 and 5. The filter is tracker-specific, and recovery does not read it. A process that only narrowed the poll would still rebuild watches for every other handed-off issue.

**A new one-shot mode that replaces `--once`.** Rejected on driver 2. Callers of `--once` would change meaning, or the codebase would carry two one-shot modes that differ by a boolean.

**No startup check.** Rejected on driver 4. An unknown identifier, or an active issue the query excludes, would produce an empty poll and exit `0`. That is the same status as a run that did the work.

**No overall deadline, only the reaction watch windows.** Rejected on driver 3. The default CI watch is 24 hours, a watch window of `0` does not elapse, and a standing escalation keeps its watch. A one-shot process would wait for a person. The deadline is the bound the watch windows do not give, and `--timeout 0` leaves the watches in charge for an operator who wants that.

## Consequences

### Positive

- One process can take a named issue through dispatch, review, and CI, and then exit.
- Unnamed issues are not dispatched, retried, or given a recovered watch.
- Plain `--once` keeps its exit status and its skipped reactions.
- An unknown or ineligible name fails before a session starts.

### Negative

- The candidate fetch still reads issues the scope then drops. The cost is one poll's listing, which the tracker adapters already bound.
- A scoped run removes unnamed park and stage-hop records from memory and leaves the rows stored. Those issues are not released or advanced until a run without the flag.
- The 15 minute default deadline can elapse while CI is still pending. `--timeout` lengthens it, and `--timeout 0` waits until the issues are stable.
- A standing escalation ends the one-shot run with outcome `escalated` and exit status `2`, even when the coding run itself succeeded.
- Identifiers match exactly. A spelling that differs in case from the tracker is unknown.

### Confirmation

The orchestrator tests cover a scope that dispatches and recovers one issue out of two, a `--once` run that follows reactions and one that still skips them, settlement on a standing escalation as `escalated` (including over a succeeded coding run), and a deadline that has already passed. The startup check covers an unknown identifier, a terminal state, an active issue the query omits, a handoff issue, and a parked issue. The command tests cover the flag grammar, a one-issue run beside a second candidate, the non-zero exits, and a dry run that refuses a parked named issue and accepts one whose park a person has released.
