package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

const prRepairColumns = `owner, repo, pr_number, issue_id, identifier, rounds, last_trigger, fingerprint, head_sha,
	dispatched_at, escalated_at, escalation_reason, label_applied, comment_posted, updated_at`

func formatPRRepairTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parsePRRepairTime(ns sql.NullString) (time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, ns.String)
}

func scanPRRepairRecord(row interface{ Scan(...any) error }) (storage.PRRepairRecord, error) {
	var (
		rec                         storage.PRRepairRecord
		dispatchedAt, escalatedAt   sql.NullString
		updatedAt                   string
		labelApplied, commentPosted int
	)
	if err := row.Scan(&rec.Owner, &rec.Repo, &rec.PRNumber, &rec.IssueID, &rec.Identifier, &rec.Rounds,
		&rec.LastTrigger, &rec.Fingerprint, &rec.HeadSHA, &dispatchedAt, &escalatedAt, &rec.EscalationReason,
		&labelApplied, &commentPosted, &updatedAt); err != nil {
		return storage.PRRepairRecord{}, err
	}
	var err error
	if rec.DispatchedAt, err = parsePRRepairTime(dispatchedAt); err != nil {
		return storage.PRRepairRecord{}, fmt.Errorf("parse dispatched_at: %w", err)
	}
	if rec.EscalatedAt, err = parsePRRepairTime(escalatedAt); err != nil {
		return storage.PRRepairRecord{}, fmt.Errorf("parse escalated_at: %w", err)
	}
	if rec.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return storage.PRRepairRecord{}, fmt.Errorf("parse updated_at: %w", err)
	}
	rec.LabelApplied = labelApplied != 0
	rec.CommentPosted = commentPosted != 0
	return rec, nil
}

// GetPRRepairRecord returns the repair record of one pull request.
func (s *Store) GetPRRepairRecord(ctx context.Context, owner, repo string, prNumber int) (storage.PRRepairRecord, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+prRepairColumns+` FROM pr_repair_rounds
		WHERE owner = ? AND repo = ? AND pr_number = ?`, owner, repo, prNumber)
	rec, err := scanPRRepairRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.PRRepairRecord{}, false, nil
	}
	if err != nil {
		return storage.PRRepairRecord{}, false, fmt.Errorf("get pr repair record %s/%s#%d: %w", owner, repo, prNumber, err)
	}
	return rec, true, nil
}

// RecordPRRepairRound adds one round to the pull request's count in a
// single statement, so two writers never lose a round.
func (s *Store) RecordPRRepairRound(ctx context.Context, rec storage.PRRepairRecord) (storage.PRRepairRecord, error) {
	now := formatPRRepairTime(rec.DispatchedAt)
	if now == nil {
		now = time.Now().UTC().Format(time.RFC3339Nano)
	}
	row := s.db.QueryRowContext(ctx, `
		INSERT INTO pr_repair_rounds (
			owner, repo, pr_number, issue_id, identifier, rounds, last_trigger, fingerprint, head_sha, dispatched_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?)
		ON CONFLICT (owner, repo, pr_number) DO UPDATE SET
			issue_id      = excluded.issue_id,
			identifier    = excluded.identifier,
			rounds        = pr_repair_rounds.rounds + 1,
			last_trigger  = excluded.last_trigger,
			fingerprint   = excluded.fingerprint,
			head_sha      = excluded.head_sha,
			dispatched_at = excluded.dispatched_at,
			updated_at    = excluded.updated_at
		RETURNING `+prRepairColumns,
		rec.Owner, rec.Repo, rec.PRNumber, rec.IssueID, rec.Identifier, rec.LastTrigger, rec.Fingerprint, rec.HeadSHA, now, now)
	out, err := scanPRRepairRecord(row)
	if err != nil {
		return storage.PRRepairRecord{}, fmt.Errorf("record pr repair round %s/%s#%d: %w", rec.Owner, rec.Repo, rec.PRNumber, err)
	}
	return out, nil
}

// MarkPRRepairEscalated records the escalation once. A record already
// escalated is left as it is and newly is false.
func (s *Store) MarkPRRepairEscalated(ctx context.Context, rec storage.PRRepairRecord) (bool, error) {
	at := formatPRRepairTime(rec.EscalatedAt)
	if at == nil {
		at = time.Now().UTC().Format(time.RFC3339Nano)
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO pr_repair_rounds (
			owner, repo, pr_number, issue_id, identifier, escalated_at, escalation_reason, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (owner, repo, pr_number) DO UPDATE SET
			escalated_at      = excluded.escalated_at,
			escalation_reason = excluded.escalation_reason,
			updated_at        = excluded.updated_at
		WHERE pr_repair_rounds.escalated_at IS NULL`,
		rec.Owner, rec.Repo, rec.PRNumber, rec.IssueID, rec.Identifier, at, rec.EscalationReason, at)
	if err != nil {
		return false, fmt.Errorf("mark pr repair escalated %s/%s#%d: %w", rec.Owner, rec.Repo, rec.PRNumber, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark pr repair escalated %s/%s#%d: %w", rec.Owner, rec.Repo, rec.PRNumber, err)
	}
	return n > 0, nil
}

// MarkPRRepairEscalationApplied sets the label and comment flags that are
// true and leaves the others unchanged.
func (s *Store) MarkPRRepairEscalationApplied(ctx context.Context, owner, repo string, prNumber int, label, comment bool) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE pr_repair_rounds SET
			label_applied  = CASE WHEN ? THEN 1 ELSE label_applied END,
			comment_posted = CASE WHEN ? THEN 1 ELSE comment_posted END,
			updated_at     = ?
		WHERE owner = ? AND repo = ? AND pr_number = ?`,
		label, comment, time.Now().UTC().Format(time.RFC3339Nano), owner, repo, prNumber)
	if err != nil {
		return fmt.Errorf("mark pr repair escalation applied %s/%s#%d: %w", owner, repo, prNumber, err)
	}
	return nil
}
