package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/sortie-ai/sortie/internal/storage"
)

func (s *Store) GetRefinement(ctx context.Context, issueID string) (storage.RefinementRecord, bool, error) {
	var rec storage.RefinementRecord
	err := s.db.QueryRowContext(ctx,
		`SELECT issue_id, status, detail, spec, updated_at FROM issue_refinements WHERE issue_id = ?`,
		issueID,
	).Scan(&rec.IssueID, &rec.Status, &rec.Detail, &rec.Spec, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.RefinementRecord{}, false, nil
	}
	if err != nil {
		return storage.RefinementRecord{}, false, fmt.Errorf("get refinement %q: %w", issueID, err)
	}
	return rec, true, nil
}

func (s *Store) PutRefinement(ctx context.Context, rec storage.RefinementRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO issue_refinements (issue_id, status, detail, spec, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(issue_id) DO UPDATE SET
		   status = excluded.status,
		   detail = excluded.detail,
		   spec = excluded.spec,
		   updated_at = excluded.updated_at`,
		rec.IssueID, rec.Status, rec.Detail, rec.Spec, rec.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("put refinement %q: %w", rec.IssueID, err)
	}
	return nil
}
