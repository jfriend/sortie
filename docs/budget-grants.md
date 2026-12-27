# Budget grants

`agent.max_sessions` stays one ceiling for every issue. A budget grant adds sessions for one issue the daemon has already seen. With no grant, the session ceiling and the JSON that reports it are unchanged. Grants are off until an admin token hash is configured.

A grant does not raise `agent.max_cost_usd` or `agent.max_tokens`. Those ceilings stay the configured values. An unlimited session base (`0`) stays unlimited: grants never create a finite ceiling from an unlimited one, and they never lower a finite one. The effective session ceiling is the configured base plus the sum of that issue's active grants.

## Configure the daemon

The hashes and the bounds are process configuration. They do not belong in `WORKFLOW.md`, because an agent that can edit that file must not be able to add its own key.

Generate a token and its SHA-256. The hash is of the token bytes with no trailing newline:

```sh
token=$(python3 -c 'import secrets; print(secrets.token_urlsafe(32))')
printf '%s' "$token" | openssl dgst -sha256
```

Keep the token. Give the daemon only the hash, with a key id that will be recorded as `granted_by` and `revoked_by`:

```sh
export SORTIE_ADMIN_GRANT_TOKENS='[{"id":"supervisor","sha256":"<64 hex characters>"}]'
```

Or write that JSON array to a file and start the daemon with `--admin-grant-tokens-file`. The file replaces the environment variable. The daemon logs the key ids when grants are enabled, and logs that grants are disabled when no hash is configured. It never logs the token or the hash.

The bounds default to 3 sessions per grant and 6 active per issue. Override them with:

| Variable | Default | Meaning |
| --- | --- | --- |
| `SORTIE_ADMIN_GRANT_MAX_SESSIONS` | 3 | Most sessions one grant may add |
| `SORTIE_ADMIN_GRANT_MAX_SESSIONS_ACTIVE` | 6 | Most active session grants may add to one issue |

A per-grant bound above the active bound fails startup. A request past either bound is rejected.

## Grant, list, and revoke

`sortie grant` is a client of the daemon's HTTP API. It does not open the database. Add and revoke are accepted only when the client is on a loopback address.

```sh
export SORTIE_URL=http://127.0.0.1:7678
export SORTIE_GRANT_TOKEN="$token"

sortie grant add --issue MT-1 --sessions 2 --reason "one more pass after review" --approved-by alice
sortie grant list --issue MT-1
sortie grant revoke 7 --reason "landed" --approved-by alice
```

`--base-url` overrides `SORTIE_URL`. `--token-file` reads the token from a file and overrides `SORTIE_GRANT_TOKEN`. The command never prints the token. A reason or an approver that is empty or only whitespace is refused before any request. `sessions` must be a positive whole number. `--approved-by` names the person who approved the grant or the revocation. It is not the token key id.

The same routes are `POST /api/v1/budget-grants`, `DELETE /api/v1/budget-grants/{id}`, and `GET /api/v1/budget-grants`. The first two require a loopback client and `Authorization: Bearer`. `GET` does not, and `GET` is not limited to loopback. The issue key is an id or an identifier Sortie has already seen. A key it has never seen is `404`. A grant or revoke answers as soon as its row is written, without waiting for the daemon's poll tick; the state the API publishes catches up on the loop's next iteration.

A create body is `{"issue","sessions","reason","approved_by","source"}`. `source` is `api` or `cli` and defaults to `api`. A revoke body is `{"reason","approved_by"}`.

A revoke marks the row. It does not delete it, and it does not overwrite the grant's own reason or approver. `GET` returns revoked rows with the active ones, newest id first. Each row includes `approved_by`, `granted_by`, `reason`, `created_at`, and `revoked_at`. A revoked row also includes `revoked_by`, `revoke_reason`, and `revoke_approved_by`. Times are UTC.

## What changes on the issue

The state API keeps `budget_sessions` and `budget_usd` as the configured bases. `budget_usd` is `agent.max_cost_usd` and a grant does not change it. When a session grant is active and the session base is set, the state also returns `granted_sessions`, `effective_sessions`, the grant notes, and a phrase such as `approved by alice: one more pass`. The dashboard shows the used count against the effective session ceiling, for example `6 of 7 (5 + 2 approved by alice: one more pass)`.

A session hold says it clears when `agent.max_sessions` is raised or removed, or after a budget grant raises the ceiling. A money hold says it clears when `agent.max_cost_usd` is raised or removed. The token hold does not mention a grant.

The agent's `cost_budget` tool reports the effective session ceiling in `budget_sessions`. With no grant that number is the configured base. When a grant is active the tool also reports `base_sessions` and `granted_sessions`. `budget_usd` is the configured `agent.max_cost_usd` and is not raised by a grant. The tool cannot create or revoke a grant.

## Isolation

The loopback check and the bearer check stop an agent that can only call the API, including one that can reach a daemon bound to a non-loopback address. They do not stop an agent that can write the database file. For real isolation, run the daemon as its own unix user and keep the database file mode at `640`, so the agent's user cannot read or write it. Sortie does not change the file mode. The grant ledger is not a substitute for that separation.
