package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/sortie-ai/sortie/internal/storage"
)

func TestRefinementRecordSurvivesReopen(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sortie.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	migrateOrFatal(t, s)
	want := storage.RefinementRecord{
		IssueID:   "iss-1",
		Status:    storage.RefinementRefined,
		Spec:      "<!-- sortie:refined-spec -->\n\nspec",
		UpdatedAt: "2026-12-07T00:00:00Z",
	}
	if err := s.PutRefinement(ctx, want); err != nil {
		t.Fatalf("PutRefinement: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { closeStore(t, reopened) })
	got, ok, err := reopened.GetRefinement(ctx, want.IssueID)
	if err != nil || !ok {
		t.Fatalf("GetRefinement ok=%v err=%v", ok, err)
	}
	if got != want {
		t.Fatalf("record = %+v, want %+v", got, want)
	}
}

func TestRefinementRunCountsTowardUsage(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	run := newTestRun(1)
	run.JobKind = "refinement"
	run.Status = "succeeded"
	run.TotalTokens = 40
	run.InputTokens = 25
	run.OutputTokens = 15
	run.TokensMeasured = true
	appendOrFatal(t, s, run)

	usage, err := s.TokenUsageByIssue(context.Background(), run.IssueID)
	if err != nil {
		t.Fatalf("TokenUsageByIssue: %v", err)
	}
	if usage.TotalTokens != 40 || usage.Sessions != 1 {
		t.Fatalf("usage = %+v, want the refinement session's tokens and one session", usage)
	}
	rows, err := s.QueryRunHistory(context.Background(), storage.RunHistoryFilter{Limit: 10})
	if err != nil {
		t.Fatalf("QueryRunHistory: %v", err)
	}
	if len(rows) != 1 || rows[0].JobKind != "refinement" {
		t.Fatalf("runs = %+v, want job_kind refinement", rows)
	}
}
