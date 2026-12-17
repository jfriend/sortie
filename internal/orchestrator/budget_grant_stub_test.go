package orchestrator

import (
	"context"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

// budgetGrantStub is the zero grant ledger embedded by test stores. A test
// sets grantView for one issue's active grants and activeGrants for the
// per-tick map. grantErr fails both reads.
type budgetGrantStub struct {
	grantView    storage.IssueGrantView
	grantErr     error
	activeGrants map[string]storage.IssueGrantView
}

func (s *budgetGrantStub) InsertBudgetGrant(_ context.Context, grant storage.BudgetGrant) (storage.BudgetGrant, error) {
	return grant, s.grantErr
}

func (s *budgetGrantStub) RevokeBudgetGrant(_ context.Context, _ int64, _, _, _ string, _ time.Time) (storage.BudgetGrant, error) {
	return storage.BudgetGrant{}, storage.ErrBudgetGrantNotFound
}

func (s *budgetGrantStub) ListBudgetGrants(context.Context, string) ([]storage.BudgetGrant, error) {
	return nil, s.grantErr
}

func (s *budgetGrantStub) ActiveIssueGrants(context.Context, string) (storage.IssueGrantView, error) {
	return s.grantView, s.grantErr
}

func (s *budgetGrantStub) ListActiveBudgetGrants(context.Context) (map[string]storage.IssueGrantView, error) {
	if s.grantErr != nil {
		return nil, s.grantErr
	}
	if s.activeGrants == nil {
		return map[string]storage.IssueGrantView{}, nil
	}
	return s.activeGrants, nil
}

func (s *budgetGrantStub) ResolveBudgetIssue(context.Context, string) (string, string, bool, error) {
	return "", "", false, s.grantErr
}
