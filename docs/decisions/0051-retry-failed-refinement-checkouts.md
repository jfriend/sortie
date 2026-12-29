---
status: accepted
date: 2026-12-29
decision-makers: Maintainers
---

# Retry Failed Refinement Checkouts Instead of Running Without Code

## Context and Problem Statement

A refinement stage with an effective checkout runs the workflow's `after_create` hook in a scratch directory so its session reads a fresh, read-only copy of the repository. Sortie deliberately let the session run against the empty directory when that hook failed or timed out, and told the model to report an empty checkout, which usually became an open question. The issue was then parked for a person, and its only refinement pass was consumed by an infrastructure failure. Removing the park label afterwards released the gate permanently, sending the issue to the coding lane without ever being refined.

## Decision Drivers

1. **A checkout failure is infrastructure, not a product question.** The fix for a failing clone hook is in the workflow or the remote, not in the issue text. Presenting it as an open question sends the wrong person to do the wrong work.
2. **No session, no spend, no pass.** A dispatch that never started a session should not count towards session, token, or cost budgets, and must not consume the one refinement pass or record the stage complete.
3. **Retries before giving up.** A clone can fail transiently. The checkout gets bounded retries with the existing exponential backoff, clearing the scratch directory between tries, before anyone is asked to look.
4. **Cancellation is not failure.** Cancelling during a hook or a backoff wait restores the pre-dispatch record silently; the next poll dispatches the stage again. A hard kill keeps the existing restart behaviour.
5. **Hook output stays out of the tracker.** The park comment names the failed checkout and states that no session ran. Raw hook output, which can contain anything the clone printed, stays in the logs.

## Decisions

- **Scope.** The new handling applies when the effective checkout is enabled, an `after_create` hook exists, and the checkout runs locally. A hook error, a hook timeout, and a successful hook that leaves the scratch directory empty are all checkout failures.
- **Retry, then refuse.** The checkout is tried up to three times with the existing exponential backoff (10 s doubling, capped by `agent.max_retry_backoff_ms`), clearing the directory between tries. No refinement session starts after a failed required checkout.
- **Park as infrastructure.** When the retries are exhausted the issue parks with the reason `checkout_failed`, on the pre-dispatch record restored first: no stage is recorded complete, earlier completed stages and any drafted spec are preserved, and no pass is consumed. The comment names the failed checkout, the outcome, and the attempt count, and states that no session ran, without any raw hook output.
- **Label removal retries the stage.** A `checkout_failed` park is not a release. Removing the park label normalizes the record back to its pre-dispatch shape and retries the same stage on the next poll, including after a restart, instead of dispatching the coding lane unrefined.
- **Cancellation restores silently.** Cancelling during a hook or backoff restores the pre-dispatch record with no label, no comment, and no backoff, and always removes the scratch directory. The hold exit writes no run row, so cancelled and exhausted checkouts spend no session, token, or cost budget.
- **Unchanged cases.** Checkout disabled, no `after_create` hook, and a remote host keep the previous behaviour: the session runs against the empty directory.
- **Declared target branches keep their hold.** With `target_branch_from_issue_body` on and a branch declared on the issue, a failed checkout keeps the single-try behaviour decided for that case: no session, the pre-dispatch record restored, and a hold whose backoff grows between polls until a try succeeds. It is the one case where failure is expected to clear itself without a person — the declared branch may simply not exist on the remote yet, and an edited declaration clears the backoff immediately — so it retries automatically instead of parking. It never falls back to running the session against the default branch.
- **Hard kill unchanged.** A process killed mid-checkout leaves the `started` record behind, and the existing restart behaviour parks the unfinished pass. Only a checkout that reports its failure or cancellation restores the record.

## Consequences

- A broken clone hook now surfaces as a `checkout_failed` park with a `sortie_refinement_total{result="checkout_failed"}` increment, instead of an open-question park that looks like a product decision. Fixing the hook and removing the label retries the same stage.
- The refinement pass is spent only by sessions that actually ran, and a stage is recorded complete only when its session ran.
- The declared-branch hold and the general park are two terminal dispositions for the same failure signal. They differ because the declared case can be waited out automatically (and its backoff is invalidated by editing the declaration), while the general case needs a bounded number of tries and then a visible park so a permanently broken hook does not silently hold the issue forever.
- Coding workspaces are unchanged: their `after_create` failure remains fatal with a rollback and the existing retry queue.

## What This Supersedes in Part

- ADR-0048 decided that a checkout which fails, times out, or is not possible leaves the session running against the empty directory, with the prompt reporting an open question, and that such a pass is consumed. That part is superseded by this decision for a required local checkout with a hook present. The rest of ADR-0048 stands, including the one-pass gate, the pre-dispatch `started` record, the park-and-release semantics for passes whose sessions ran, and the unchanged behaviour when checkout is disabled, no hook exists, or the host is remote.
- ADR-0050 left general failed-checkout handling as separate work, with the declared-branch hold as the one decided exception. That exception stands unchanged; the general handling ADR-0050 deferred is the one decided here.
