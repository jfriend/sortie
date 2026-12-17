# DeepSeek Harness on the Agent Client Protocol

Working notes for running DeepSeek Harness (`dsh`) through Sortie's `agent-client-protocol` kind.

Last updated: 2026-12-08. Checked against dsh 0.2.2-rc.5 (`dsh --profile acp`) on Linux. The session-log layout below is that release's persistence catalog. Sortie has not been run against a local `dsh` binary for the sub-agent and exit-flush notes.

## Launch

```yaml
agent:
  kind: agent-client-protocol
  command: dsh --profile acp

agent-client-protocol:
  permissions: deny-all
  env:
    DSH_TELEMETRY_DISABLED: "1"
    DSH_PERMISSION_MODE: read-only
```

`permissions: deny-all` is the kind's refusal, written out so the workflow says so. Sortie answers every permission request with the refusing option. Do not set `approve-all` for an unattended run.

`DSH_TELEMETRY_DISABLED` set to any non-empty value, including `0` or `false`, turns telemetry off. Left unset, the default mode is `FEEDBACK_ONLY`, which can upload a prefix of the session log after feedback.

`DSH_PERMISSION_MODE=read-only` selects the read-only sandbox and keeps approval at `ask`. The presets dsh 0.2.2-rc.5 ships are `read-only`, `workspace-write` (the default), and `danger-full-access`. `danger-full-access` never asks. Do not use it.

Do not launch `--profile sdk-minimal`. That profile is `danger-full-access`, and it turns session-log compression off. It is not the ACP profile.

The `initialize` handshake on 0.2.2-rc.5 answers `protocolVersion` 1, `agentInfo.name` `deepseek-harness-acp`, `agentInfo.version` `0.0.1`, session capabilities `close`, `list`, and `resume`, MCP over HTTP, and `authMethods` `[]`. Sortie selects the usage declaration by `deepseek-harness-acp`.

## Where the session log is

The default `DSH_HOME` is `~/.dsh`. A home that has been started contains `profiles/` and `storages/`. `storages/` is the JSON store. The session log is not under it.

The log is written under `$DSH_HOME/sessions/<project key>/<encoded session id>/`. The current file is `session.v4.jsonl.zstd`. Compression defaults to zstd; `session.v4.jsonl` is the same log with compression off. `sessions/` appears when the first event is written, so a fresh home can show `profiles/` and `storages/` and no `sessions/` yet.

The project key is a shortened form of the session's working directory. Sortie workspaces are full clones, so that directory is the clone and the key cannot be rebuilt reliably. The reader finds the file by the encoded session id. A session id of letters, digits, and `-` is its own directory name.

The same read runs over SSH. The worker shell resolves `DSH_HOME`, or `~/.dsh` when it is unset.

## What is counted

Format version is 4. The first JSONL record is a header, `type` `session` and `version` 4. Sortie decodes a zstd log and a plain log. A torn final record is dropped and the records before it count. A header whose `version` is not 4 is not parsed. Sortie logs that at `Warn`, message `usage records schema unrecognized`, and the turn settles no figure.

Each `assistant/message` row that carries `data.usage` is one request. `inputTokens` is uncached input (cache miss). `cacheReadTokens` is cache-hit input and is added to input. An absent cache counter is zero. `outputTokens` already includes reasoning, so reasoning is not added again. The model id is `data.message.source.model`, the OpenRouter slug when the route is OpenRouter.

An `assistant/attempt` row is a request that produced no message, such as a retry. Its usage is the `usage` chunk in `data.stream`. The message row's own `usage` is the settled request, and the usage chunk inside that message's stream is not counted again.

A sub-agent writes its own session log. The header's `parentSession` is the parent session id, and the parent's log lists direct children in `subagent/catalog` rows (`data.childId`). Sortie reads both: every catalogued child, and every log under `sessions/` whose header names a session already in the figure, and it follows the same links from each child. A session is counted once. Readings from every log are ordered by the row's `time`, then the session id, then `seq`, so a row appended later still sorts after rows an earlier read counted. A catalogued child whose log is missing, unreadable, or whose header names a different parent is not counted, and the figure is a lower bound.

The runtime flushes the log before the next model request and at session close, not when the prompt result is returned. Sortie reads the log again after the process has been reaped. A read whose last line is still incomplete is retried a few times over a short wait; a line that stays incomplete is dropped, and the records before it count.

dsh 0.2.2-rc.5 writes token counts and no dollar cost. When a usage record does carry one, Sortie uses it as the request's reported US-dollar amount (price source `agent`) and estimates from token rates only when it is absent. The cost is `usage.cost` when that is a non-negative number, or `usage.cost.total` when the value is an object and `totalFromProvider` is not false. Otherwise it is `data.response.usage.cost` in the same shapes. A lower-bound amount does not replace a rate that already prices the model. A complete per-kind `token_rates` entry still prices the run and does not consult the amount.

Prices come from the price table in force or from the operator's `token_rates`. Sortie compiles in no dsh-specific rates. A model id that no table in force lists, such as an OpenRouter model slug the shared table does not carry yet, is priced only by a `token_rates` entry for that id or for the agent kind; without one its share is unpriced and the run is `partial`.

## Prompt errors

A failed `session/prompt` is a JSON-RPC internal error. The message is the failure text the harness forwards, and the structured failure code and HTTP status are present only when the error's data carries them. Sortie classifies the error from the JSON-RPC code when that code is an HTTP status, then from `status`, `statusCode`, `httpStatus`, `code`, `errorCode`, and `failureCode` on the data object (and one nested `error`, `failure`, or `data` object). HTTP 429 and 5xx, and the harness codes `RATE_LIMIT` and `SERVER`, are transient provider failures. HTTP 400, 401, and 403, and codes such as `AUTH`, `QUOTA`, and `INVALID_REQUEST`, are not.

When those fields are absent, Sortie reads the same codes and a labeled HTTP status from the message, and otherwise the phrases a rate-limit or 5xx failure uses (`rate limit`, `too many requests`, `internal server error`, `bad gateway`, `service unavailable`, `gateway timeout`). A labeled non-transient status wins over a phrase. A message that carries none of those is an ordinary response error. The session log's turn record is not available when the prompt result returns, so the classification does not wait for it.
