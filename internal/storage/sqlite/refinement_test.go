package sqlite

import (
	"context"
	"path/filepath"
	"reflect"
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
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("record = %+v, want %+v", got, want)
	}
}

func TestRefinementStagesSurviveReopen(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sortie.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	migrateOrFatal(t, s)
	want := storage.RefinementRecord{
		IssueID:      "iss-2",
		Status:       storage.RefinementInProgress,
		Spec:         "draft",
		UpdatedAt:    "2026-12-22T00:00:00Z",
		CurrentStage: "refine-primary",
		CompletedStages: []storage.CompletedStage{
			{Name: "eval", Kind: "spec_eval", Verdict: "refine", Summary: "gaps", Gaps: []storage.StageGap{
				{Category: "files", Severity: "major", Description: "missing", Files: []string{"a.go"}},
			}},
		},
	}
	if err := s.PutRefinement(ctx, want); err != nil {
		t.Fatalf("PutRefinement: %v", err)
	}
	// A legacy-shaped row written over it keeps the stage columns it sets.
	legacy := storage.RefinementRecord{IssueID: "iss-3", Status: storage.RefinementRefined, UpdatedAt: "2026-12-22T00:00:00Z"}
	if err := s.PutRefinement(ctx, legacy); err != nil {
		t.Fatalf("PutRefinement legacy: %v", err)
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
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("record = %+v, want %+v", got, want)
	}
	legacyGot, ok, err := reopened.GetRefinement(ctx, legacy.IssueID)
	if err != nil || !ok || legacyGot.CurrentStage != "" || len(legacyGot.CompletedStages) != 0 {
		t.Fatalf("legacy record = %+v ok=%v err=%v, want empty stage progress", legacyGot, ok, err)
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
