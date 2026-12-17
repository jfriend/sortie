---
status: accepted
date: 2026-12-06
decision-makers: Maintainers
---

# Grant One Issue Extra Sessions

## Context and Problem Statement

`agent.max_sessions` is one ceiling for every issue. An operator who wants one issue to have another session has to raise the ceiling for every issue or edit the database by hand. Deleting `run_history` rows to make a count smaller is not an acceptable operation: it destroys the ledger the ceilings, the history, and the dashboard read.

The ceiling itself is the right default. Most issues should stop at the configured number. What is missing is a recorded, bounded, revocable way to raise one issue's session ceiling without changing the setting and without a second writer on the database.

## Decision Drivers

1. **The configured ceilings keep their meaning.** `agent.max_sessions` stays workflow-wide. `0` stays unlimited. A deployment that grants nothing behaves as it does today, including the JSON it already serves.
2. **One issue can be raised, and the raise can be taken back.** The extra sessions are attached to one issue. Revoking them stops them counting. The row that recorded them stays, so the raise is auditable.
3. **An agent cannot grant itself budget through the API.** The existing API is unauthenticated and is protected by being on loopback and by cross-origin checks. A route that raises a ceiling needs its own check.
4. **Every site that enforces the session ceiling agrees.** The session count, the retry gate, the poll rebuild, the state API, the attention text, and the agent's `cost_budget` tool must use the same effective limit.
5. **The money and token ceilings are not part of this.** Grants raise sessions only. They do not raise `agent.max_cost_usd` or `agent.max_tokens`.
6. **A grant cannot create a limit where none was configured.** An unlimited base stays unlimited. Grants add to a finite base and never lower it.

## Considered Options

- An append-only grant ledger, summed into the effective ceiling, written only through authenticated routes on the orchestrator's event loop
- A per-issue override map in `WORKFLOW.md`
- Raising `agent.max_sessions` for the workflow
- Deleting or editing `run_history` rows so the count falls back under the ceiling

## Decision Outcome

Chosen option: **an append-only grant ledger**, because it leaves the configured ceilings unchanged (driver 1), records who raised one issue and why (driver 2), and can be refused unless a bearer matches a hash the daemon holds (driver 3). A workflow setting would be editable by the agent that the ceiling is meant to stop. Editing history destroys the ledger.

### The ledger

A table `issue_budget_grants` holds one row per grant: the issue, a kind of `sessions`, the amount, a non-empty reason, who approved it, the key id that granted it, when, and whether the request came from the API or the CLI. A revoke sets `revoked_at`, `revoked_by`, `revoke_reason`, and `revoke_approved_by`. Rows are never deleted. Migration `9002` creates the table.

The effective session ceiling is the configured `agent.max_sessions` plus the sum of the issue's active session grants. A non-positive base stays unlimited, so grants never invent a finite ceiling and never lower a finite one. With no active grant the effective ceiling is the configured base. A grant does not raise `agent.max_cost_usd`.

`ci_failed` and `usage_limited` rows stay out of the session count. A grant does not change which rows count.

### Authority

`POST /api/v1/budget-grants` and `DELETE /api/v1/budget-grants/{id}` require a loopback client and `Authorization: Bearer`. The loopback check uses the connection's remote address and ignores forwarded headers. The daemon stores SHA-256 hashes of admin tokens, each with a key id, in `SORTIE_ADMIN_GRANT_TOKENS` or in the file named by `--admin-grant-tokens-file`. Comparison is constant time. `granted_by` and `revoked_by` are the key id. The token is never logged and never stored. `approved_by` names the person who approved the grant or the revoke.

With no hash configured the mutating routes answer `403` and the feature is off. That is the default. `GET /api/v1/budget-grants` stays unauthenticated, like the rest of the state API, and returns the ledger including revoked rows.

The writes run on the orchestrator's event loop, the same single writer as every other store change. A request that arrives while the loop is busy waits for it. A shutdown that begins first answers that the daemon is draining.

The bounds default to 3 sessions per grant and 6 active per issue. `SORTIE_ADMIN_GRANT_MAX_SESSIONS` and `SORTIE_ADMIN_GRANT_MAX_SESSIONS_ACTIVE` override them. An amount past either bound is rejected. A reason and an approver are required. The hashes and the bounds are daemon configuration, not `WORKFLOW.md` keys.

`sortie grant add`, `sortie grant list`, and `sortie grant revoke` are a client of these routes. They do not open the database. The token comes from the environment or from a file, and the command does not print it.

### What a reader sees

`budget_sessions` and `budget_usd` on the state API stay the configured bases, so existing clients keep their meaning. When a session grant is active and the session base is set, the same objects also carry the granted amount, the effective ceiling, the grant notes, and a short phrase. Those keys are omitted when there is no grant. The dashboard shows the used count against the effective session ceiling and names who approved the extra and why. The attention and notification text for a session hold says the hold clears when the setting is raised or removed, or when a budget grant raises the ceiling. The money and token hold texts are unchanged, because a grant does not raise those ceilings.

The `cost_budget` tool reports the effective session ceiling in `budget_sessions`, which equals the configured base when there is no grant. When a grant is active it also reports the base and the granted amount. `budget_usd` stays the configured `agent.max_cost_usd`. ADR 0013 describes `budget_sessions` as the configured ceiling. That description is accurate when no grant is active, and it is stale when one is: the tool then reports the effective ceiling. This record does not edit that decision.

### Isolation

The loopback check and the bearer check stop an agent that can only call the API. They do not stop an agent that can write the database file. The daemon should run as its own unix user, and the database file mode should be `640`, so the agent's user cannot read or write it. Sortie does not change that mode. The grant ledger is not a substitute for that separation.

## Consequences

- Operators can give one known issue more sessions, and can revoke that extra, without raising the workflow ceiling and without editing `run_history`.
- A deployment that configures no admin token hash has no grant route that can succeed, and its ceilings and JSON are unchanged.
- The session hold text names a budget grant as one way to clear the hold. A client that pinned the previous sentence has to accept the new one. The money and token hold sentences are unchanged.
- An issue Sortie has never seen cannot receive a grant until a run or a poll has recorded it. The key is an issue id or an identifier.
- The money ceiling, `agent.max_cost_usd`, and the token ceiling, `agent.max_tokens`, are not raised by a grant.
