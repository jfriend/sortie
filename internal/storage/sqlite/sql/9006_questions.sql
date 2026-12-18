CREATE TABLE questions (
    id             TEXT    PRIMARY KEY,
    issue_id       TEXT    NOT NULL,
    run_id         TEXT    NOT NULL DEFAULT '',
    session_id     TEXT    NOT NULL DEFAULT '',
    question       TEXT    NOT NULL CHECK (length(question) > 0),
    choices        TEXT    NOT NULL DEFAULT '[]',
    context        TEXT    NOT NULL DEFAULT '',
    status         TEXT    NOT NULL CHECK (status IN ('pending', 'answered', 'expired', 'cancelled')),
    answer         TEXT    NOT NULL DEFAULT '',
    answered_by    TEXT    NOT NULL DEFAULT '',
    created_at     TEXT    NOT NULL,
    answered_at    TEXT,
    expires_at     TEXT    NOT NULL,
    park_requested INTEGER NOT NULL DEFAULT 0 CHECK (park_requested IN (0, 1))
);

CREATE INDEX idx_questions_issue_status ON questions (issue_id, status);

CREATE INDEX idx_questions_pending_expiry ON questions (expires_at) WHERE status = 'pending';

CREATE INDEX idx_questions_needs_park ON questions (id) WHERE park_requested = 1;
