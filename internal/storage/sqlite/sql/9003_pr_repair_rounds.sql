CREATE TABLE pr_repair_rounds (
    owner             TEXT    NOT NULL,
    repo              TEXT    NOT NULL,
    pr_number         INTEGER NOT NULL CHECK (pr_number > 0),
    issue_id          TEXT    NOT NULL,
    identifier        TEXT    NOT NULL,
    rounds            INTEGER NOT NULL DEFAULT 0 CHECK (rounds >= 0),
    last_trigger      TEXT    NOT NULL DEFAULT '',
    fingerprint       TEXT    NOT NULL DEFAULT '',
    head_sha          TEXT    NOT NULL DEFAULT '',
    dispatched_at     TEXT,
    escalated_at      TEXT,
    escalation_reason TEXT    NOT NULL DEFAULT '',
    label_applied     INTEGER NOT NULL DEFAULT 0,
    comment_posted    INTEGER NOT NULL DEFAULT 0,
    updated_at        TEXT    NOT NULL,
    PRIMARY KEY (owner, repo, pr_number)
);

CREATE INDEX idx_pr_repair_rounds_issue ON pr_repair_rounds (issue_id);
