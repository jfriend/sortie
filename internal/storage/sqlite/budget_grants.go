package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

const budgetGrantColumns = `id, issue_id, identifier, kind, amount, reason, approved_by, granted_by, created_at, source, revoked_at, revoked_by, revoke_reason, revoke_approved_by`

// InsertBudgetGrant appends one grant and returns it with its id. The row
// is never updated except by [Store.RevokeBudgetGrant].
func (s *Store) InsertBudgetGrant(ctx context.Context, grant storage.BudgetGrant) (storage.BudgetGrant, error) {
	createdAt := grant.CreatedAt.UTC().Format(time.RFC3339Nano)
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO issue_budget_grants (
			issue_id, identifier, kind, amount, reason, approved_by, granted_by, created_at, source
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		grant.IssueID, grant.Identifier, grant.Kind, grant.Amount, grant.Reason, grant.ApprovedBy, grant.GrantedBy, createdAt, grant.Source,
	).Scan(&id)
	if err != nil {
		return storage.BudgetGrant{}, fmt.Errorf("insert budget grant: %w", err)
	}
	grant.ID = id
	grant.CreatedAt = grant.CreatedAt.UTC()
	return grant, nil
}

// RevokeBudgetGrant marks the grant revoked. A missing id returns
// [storage.ErrBudgetGrantNotFound]. A row that is already revoked returns
// [storage.ErrBudgetGrantRevoked] and is left unchanged.
func (s *Store) RevokeBudgetGrant(ctx context.Context, id int64, revokedBy, revokeReason, revokeApprovedBy string, at time.Time) (storage.BudgetGrant, error) {
	revokedAt := at.UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
		UPDATE issue_budget_grants
		SET revoked_at = ?, revoked_by = ?, revoke_reason = ?, revoke_approved_by = ?
		WHERE id = ? AND revoked_at IS NULL`,
		revokedAt, revokedBy, revokeReason, revokeApprovedBy, id,
	)
	if err != nil {
		return storage.BudgetGrant{}, fmt.Errorf("revoke budget grant %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return storage.BudgetGrant{}, fmt.Errorf("revoke budget grant %d: %w", id, err)
	}
	if n == 0 {
		existing, found, readErr := s.budgetGrantByID(ctx, id)
		if readErr != nil {
			return storage.BudgetGrant{}, readErr
		}
		if !found {
			return storage.BudgetGrant{}, storage.ErrBudgetGrantNotFound
		}
		return existing, storage.ErrBudgetGrantRevoked
	}
	grant, found, err := s.budgetGrantByID(ctx, id)
	if err != nil {
		return storage.BudgetGrant{}, err
	}
	if !found {
		return storage.BudgetGrant{}, storage.ErrBudgetGrantNotFound
	}
	return grant, nil
}

func (s *Store) budgetGrantByID(ctx context.Context, id int64) (storage.BudgetGrant, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+budgetGrantColumns+` FROM issue_budget_grants WHERE id = ?`, id)
	grant, err := scanBudgetGrant(row)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.BudgetGrant{}, false, nil
	}
	if err != nil {
		return storage.BudgetGrant{}, false, fmt.Errorf("read budget grant %d: %w", id, err)
	}
	return grant, true, nil
}

// ListBudgetGrants returns the grant history, newest id first. issue empty
// returns every row. Otherwise a row matches when its issue id or its
// identifier equals issue. Revoked rows are included.
func (s *Store) ListBudgetGrants(ctx context.Context, issue string) ([]storage.BudgetGrant, error) {
	query := `SELECT ` + budgetGrantColumns + ` FROM issue_budget_grants`
	var args []any
	if issue != "" {
		query += ` WHERE issue_id = ? OR identifier = ?`
		args = []any{issue, issue}
	}
	query += ` ORDER BY id DESC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list budget grants: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is non-actionable
	var grants []storage.BudgetGrant
	for rows.Next() {
		grant, err := scanBudgetGrant(rows)
		if err != nil {
			return nil, fmt.Errorf("scan budget grant: %w", err)
		}
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list budget grants: %w", err)
	}
	if grants == nil {
		grants = []storage.BudgetGrant{}
	}
	return grants, nil
}

// ActiveIssueGrants returns the active grants of one issue. An issue with
// none returns the zero view.
func (s *Store) ActiveIssueGrants(ctx context.Context, issueID string) (storage.IssueGrantView, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, amount, reason, approved_by, granted_by
		FROM issue_budget_grants
		WHERE issue_id = ? AND revoked_at IS NULL
		ORDER BY id`, issueID)
	if err != nil {
		return storage.IssueGrantView{}, fmt.Errorf("active budget grants for %q: %w", issueID, err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is non-actionable
	var view storage.IssueGrantView
	for rows.Next() {
		var note storage.GrantNote
		var kind string
		if err := rows.Scan(&note.ID, &kind, &note.Amount, &note.Reason, &note.ApprovedBy, &note.GrantedBy); err != nil {
			return storage.IssueGrantView{}, fmt.Errorf("scan active budget grant: %w", err)
		}
		view.Add(kind, note)
	}
	if err := rows.Err(); err != nil {
		return storage.IssueGrantView{}, fmt.Errorf("active budget grants for %q: %w", issueID, err)
	}
	return view, nil
}

// ListActiveBudgetGrants returns the active grants of every issue that has
// one, keyed by issue id.
func (s *Store) ListActiveBudgetGrants(ctx context.Context) (map[string]storage.IssueGrantView, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT issue_id, id, kind, amount, reason, approved_by, granted_by
		FROM issue_budget_grants
		WHERE revoked_at IS NULL
		ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list active budget grants: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is non-actionable
	views := map[string]storage.IssueGrantView{}
	for rows.Next() {
		var issueID, kind string
		var note storage.GrantNote
		if err := rows.Scan(&issueID, &note.ID, &kind, &note.Amount, &note.Reason, &note.ApprovedBy, &note.GrantedBy); err != nil {
			return nil, fmt.Errorf("scan active budget grant: %w", err)
		}
		view := views[issueID]
		view.Add(kind, note)
		views[issueID] = view
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active budget grants: %w", err)
	}
	return views, nil
}

// ResolveBudgetIssue maps a tracker issue id or identifier onto the pair
// recorded in run history. The newest matching row wins. ok is false when
// no row matches.
func (s *Store) ResolveBudgetIssue(ctx context.Context, key string) (issueID, identifier string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT issue_id, identifier FROM run_history
		WHERE issue_id = ? OR identifier = ?
		ORDER BY id DESC
		LIMIT 1`, key, key).Scan(&issueID, &identifier)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("resolve budget issue %q: %w", key, err)
	}
	return issueID, identifier, true, nil
}

type budgetGrantScanner interface {
	Scan(dest ...any) error
}

func scanBudgetGrant(row budgetGrantScanner) (storage.BudgetGrant, error) {
	var grant storage.BudgetGrant
	var createdAt string
	var revokedAt, revokedBy, revokeReason, revokeApprovedBy sql.NullString
	if err := row.Scan(
		&grant.ID, &grant.IssueID, &grant.Identifier, &grant.Kind, &grant.Amount, &grant.Reason,
		&grant.ApprovedBy, &grant.GrantedBy, &createdAt, &grant.Source,
		&revokedAt, &revokedBy, &revokeReason, &revokeApprovedBy,
	); err != nil {
		return storage.BudgetGrant{}, err
	}
	parsed, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, createdAt)
		if err != nil {
			return storage.BudgetGrant{}, fmt.Errorf("parse created_at %q: %w", createdAt, err)
		}
	}
	grant.CreatedAt = parsed.UTC()
	if revokedAt.Valid {
		revoked, err := time.Parse(time.RFC3339Nano, revokedAt.String)
		if err != nil {
			revoked, err = time.Parse(time.RFC3339, revokedAt.String)
			if err != nil {
				return storage.BudgetGrant{}, fmt.Errorf("parse revoked_at %q: %w", revokedAt.String, err)
			}
		}
		utc := revoked.UTC()
		grant.RevokedAt = &utc
	}
	grant.RevokedBy = revokedBy.String
	grant.RevokeReason = revokeReason.String
	grant.RevokeApprovedBy = revokeApprovedBy.String
	return grant, nil
}

// sessionGrantJoin is the per-issue sum of active session grants, joined
// so the session ceiling is the configured base plus that sum. A revoked
// grant is left out. The join is 1:1 on issue_id.
const sessionGrantJoin = `
LEFT JOIN (
    SELECT issue_id, SUM(amount) AS granted
    FROM issue_budget_grants
    WHERE kind = 'sessions' AND revoked_at IS NULL
    GROUP BY issue_id
) AS session_grants ON session_grants.issue_id = run_history.issue_id`

// sessionGrantCeiling is the effective session ceiling of the grouped
// issue: the bound base plus the active session grants, or the base alone
// when the issue has none.
const sessionGrantCeiling = `? + COALESCE(MAX(session_grants.granted), 0)`
