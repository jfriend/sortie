package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sortie-ai/sortie/internal/storage"
)

func (s *Store) GetRefinement(ctx context.Context, issueID string) (storage.RefinementRecord, bool, error) {
	var rec storage.RefinementRecord
	var completedJSON string
	err := s.db.QueryRowContext(ctx,
		`SELECT issue_id, status, detail, spec, updated_at, current_stage, completed_stages_json FROM issue_refinements WHERE issue_id = ?`,
		issueID,
	).Scan(&rec.IssueID, &rec.Status, &rec.Detail, &rec.Spec, &rec.UpdatedAt, &rec.CurrentStage, &completedJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.RefinementRecord{}, false, nil
	}
	if err != nil {
		return storage.RefinementRecord{}, false, fmt.Errorf("get refinement %q: %w", issueID, err)
	}
	rec.CompletedStages = decodeCompletedStages(completedJSON)
	return rec, true, nil
}

func (s *Store) PutRefinement(ctx context.Context, rec storage.RefinementRecord) error {
	completedJSON, err := encodeCompletedStages(rec.CompletedStages)
	if err != nil {
		return fmt.Errorf("put refinement %q: %w", rec.IssueID, err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO issue_refinements (issue_id, status, detail, spec, updated_at, current_stage, completed_stages_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(issue_id) DO UPDATE SET
		   status = excluded.status,
		   detail = excluded.detail,
		   spec = excluded.spec,
		   updated_at = excluded.updated_at,
		   current_stage = excluded.current_stage,
		   completed_stages_json = excluded.completed_stages_json`,
		rec.IssueID, rec.Status, rec.Detail, rec.Spec, rec.UpdatedAt, rec.CurrentStage, completedJSON,
	)
	if err != nil {
		return fmt.Errorf("put refinement %q: %w", rec.IssueID, err)
	}
	return nil
}

func (s *Store) DeleteRefinement(ctx context.Context, issueID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM issue_refinements WHERE issue_id = ?`, issueID); err != nil {
		return fmt.Errorf("delete refinement %q: %w", issueID, err)
	}
	return nil
}

func encodeCompletedStages(stages []storage.CompletedStage) (string, error) {
	if len(stages) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(stages)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func decodeCompletedStages(raw string) []storage.CompletedStage {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var stages []storage.CompletedStage
	if err := json.Unmarshal([]byte(raw), &stages); err != nil {
		return nil
	}
	return stages
}
