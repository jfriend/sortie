---
status: accepted
date: 2026-12-29
decision-makers: Maintainers
---

# Record Unapplied Park Labels in the Refinement Status

## Context and Problem Statement

Parking an issue writes a refinement record, posts one comment, and adds the park label. Only the label call's result was not recorded anywhere. When the tracker refused the label, the next poll read the missing label as a person having removed it: a `checkout_failed` park reran its checkout and posted another park comment on every poll, and an older park reason released the issue to the coding lane unrefined. The one-pass gate makes both misreads expensive, so the applied state of the label has to be part of the persisted record, including across restarts.

## Decision Drivers

1. **Absence of the label is ambiguous.** It means either "never applied" or "applied, then removed by a person". Only the first may be retried silently; the second is the documented release.
2. **No schema change.** Current releases rely on the refinement schema being unchanged for rollback. The applied state must ride in data an older binary already reads, and degrade sensibly there.
3. **One park, one comment.** Retrying the label must never rerun the parked work (a checkout, a session) or post a second park comment.
4. **Never stuck.** A label call that errors but actually applied, and records written before this decision, must both resolve without operator surgery.

## Decisions

- **The marker rides in the status value.** A park whose label call has not succeeded is stored with the `|label_pending` suffix on its parked status (`checkout_failed|label_pending`, `open_question|label_pending`, and so on). The status column is plain text with no constraint, so this needs no migration: an older binary reads the row, does not recognise the suffixed value as parked, and falls back to its previous planning behaviour for that issue. It degrades, but it neither errors nor sticks.
- **Pending parks retry only the label.** While the marker stands, planning holds the issue and makes one label attempt per poll. No checkout reruns, no session starts, and no second park comment posts. When the label is read back on the issue, or the retry succeeds, the marker is rewritten away and ordinary label-removal behaviour applies from then on.
- **Applied-despite-error confirms by read-back.** If the label call errored but the label is present on the next poll, planning rewrites the marker away without another label call. A person removing the label afterwards still releases or retries the stage exactly as before.
- **Unmarked records keep legacy meaning.** A plain parked status with no label present is read as a person having removed the label, as it always was. Records written before this decision therefore behave sensibly and are never stuck; at most one legacy cycle can occur before the marker governs.
- **Shared across park reasons.** The marker is written by the one parking function, so every park reason gets the same protection, including the older reasons where a misread would have released the issue to coding unrefined.

## Consequences

- A tracker that refuses a park label now produces one park comment, a held issue, and one label retry per poll, instead of a checkout-and-comment loop or an unrefined release.
- The stored status value is occasionally visible with its suffix (for example in the persistence schema documentation); planning always compares the base status.
- Rolling back to a binary without the marker makes a pending park degrade to that binary's previous behaviour for one cycle; rolling forward again resumes the marker handling from the same row.
- Park record writes on the checkout-failure exit paths now ignore caller cancellation, matching the cancellation abort path, so a cancelled dispatch cannot leave a record in `started`.
