CREATE TABLE issue_budget_grants (
    id                 INTEGER PRIMARY KEY,
    issue_id           TEXT    NOT NULL,
    identifier         TEXT    NOT NULL,
    kind               TEXT    NOT NULL CHECK (kind = 'sessions'),
    amount             INTEGER NOT NULL CHECK (typeof(amount) = 'integer' AND amount >= 1),
    reason             TEXT    NOT NULL CHECK (length(trim(reason)) > 0),
    approved_by        TEXT    NOT NULL CHECK (length(trim(approved_by)) > 0),
    granted_by         TEXT    NOT NULL CHECK (length(granted_by) > 0),
    created_at         TEXT    NOT NULL,
    source             TEXT    NOT NULL CHECK (source IN ('api', 'cli')),
    revoked_at         TEXT,
    revoked_by         TEXT,
    revoke_reason      TEXT,
    revoke_approved_by TEXT,
    CHECK (
        revoked_at IS NULL
        OR (
            length(trim(revoked_by)) > 0
            AND length(trim(revoke_reason)) > 0
            AND length(trim(revoke_approved_by)) > 0
        )
    )
);

CREATE INDEX idx_issue_budget_grants_active
    ON issue_budget_grants (issue_id, kind)
    WHERE revoked_at IS NULL;
