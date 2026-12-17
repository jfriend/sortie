CREATE TABLE issue_refinements (
    issue_id   TEXT NOT NULL PRIMARY KEY,
    status     TEXT NOT NULL,
    detail     TEXT NOT NULL DEFAULT '',
    spec       TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);

ALTER TABLE run_history ADD COLUMN job_kind TEXT NOT NULL DEFAULT '';
