package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

func TestRunHistoryStageTelemetry_MultiStageRowsAppendDistinctly(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	ctx := context.Background()

	const issueID = "ISS-STAGES"
	mk := func(dispatchID, stageKind, stageName, provider, billing, jobKind string, seq int) storage.RunHistory {
		run := newTestRun(seq)
		run.IssueID = issueID
		run.DispatchID = &dispatchID
		run.StageKind = stageKind
		run.StageName = stageName
		run.Provider = provider
		run.BillingMode = billing
		run.JobKind = jobKind
		run.TokensMeasured = true
		run.InputTokens = 10
		run.TotalTokens = 10
		return run
	}

	rows := []storage.RunHistory{
		mk("dispatch-eval", "spec_eval", "eval", "anthropic", "subscription_equivalent", "", 1),
		mk("dispatch-refine", "spec_refine", "spec_refine", "anthropic", "subscription_equivalent", storage.RefinementJobKind, 2),
		mk("dispatch-impl", "implement", "implement", "openrouter", "cash", "", 3),
	}
	for _, run := range rows {
		if _, err := s.AppendRunHistory(ctx, run); err != nil {
			t.Fatalf("AppendRunHistory(%s): %v", run.StageKind, err)
		}
	}

	got, err := s.QueryRunHistoryByIssue(ctx, issueID)
	if err != nil {
		t.Fatalf("QueryRunHistoryByIssue: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("rows for issue = %d, want 3 distinct stage rows", len(got))
	}
	byKind := map[string]storage.RunHistory{}
	for _, row := range got {
		byKind[row.StageKind] = row
	}
	for _, want := range rows {
		row, ok := byKind[want.StageKind]
		if !ok {
			t.Errorf("missing row for stage %s", want.StageKind)
			continue
		}
		if row.StageName != want.StageName || row.Provider != want.Provider || row.BillingMode != want.BillingMode || row.JobKind != want.JobKind {
			t.Errorf("stage %s row = %q/%q/%q job %q, want %q/%q/%q job %q", want.StageKind, row.StageName, row.Provider, row.BillingMode, row.JobKind, want.StageName, want.Provider, want.BillingMode, want.JobKind)
		}
	}

	// The filtered read selects dispatch IDs, so it keys each row to its dispatch.
	filtered, err := s.QueryRunHistory(ctx, storage.RunHistoryFilter{IssueID: issueID, Limit: 10})
	if err != nil {
		t.Fatalf("QueryRunHistory: %v", err)
	}
	byDispatch := map[string]storage.RunHistory{}
	for _, row := range filtered {
		if row.DispatchID != nil {
			byDispatch[*row.DispatchID] = row
		}
	}
	for _, want := range rows {
		row, ok := byDispatch[*want.DispatchID]
		if !ok {
			t.Errorf("missing row for dispatch %s (got %v)", *want.DispatchID, byDispatch)
			continue
		}
		if row.StageKind != want.StageKind || row.StageName != want.StageName || row.Provider != want.Provider || row.BillingMode != want.BillingMode {
			t.Errorf("dispatch %s stage = %q/%q/%q/%q, want %q/%q/%q/%q",
				*want.DispatchID, row.StageKind, row.StageName, row.Provider, row.BillingMode,
				want.StageKind, want.StageName, want.Provider, want.BillingMode)
		}
		if row.JobKind != want.JobKind {
			t.Errorf("dispatch %s JobKind = %q, want %q (preserved)", *want.DispatchID, row.JobKind, want.JobKind)
		}
	}

	if len(filtered) != 3 {
		t.Fatalf("filtered rows = %d, want 3", len(filtered))
	}
	for _, row := range filtered {
		if row.StageKind == "" || row.Provider == "" || row.BillingMode == "" {
			t.Errorf("filtered row missing stage telemetry: %+v", row)
		}
	}
}

func TestRunHistoryStageTelemetry_LegacyRowsReadThroughJobKind(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	ctx := context.Background()

	// A row written with no stage columns populated, as a pre-migration
	// writer left it: empty stage_kind reads from job_kind.
	refine := newTestRun(41)
	refine.IssueID = "ISS-LEGACY"
	refine.JobKind = storage.RefinementJobKind
	if _, err := s.AppendRunHistory(ctx, refine); err != nil {
		t.Fatalf("append legacy refinement row: %v", err)
	}
	plain := newTestRun(42)
	plain.IssueID = "ISS-LEGACY"
	if _, err := s.AppendRunHistory(ctx, plain); err != nil {
		t.Fatalf("append legacy implement row: %v", err)
	}

	got, err := s.QueryRunHistoryByIssue(ctx, "ISS-LEGACY")
	if err != nil {
		t.Fatalf("QueryRunHistoryByIssue: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	byAttempt := map[int]storage.RunHistory{}
	for _, row := range got {
		byAttempt[row.Attempt] = row
	}
	if row := byAttempt[41]; row.EffectiveStageKind() != "spec_refine" || row.EffectiveStageName() != "spec_refine" || row.StageKind != "spec_refine" {
		t.Errorf("legacy refinement row reads as %q/%q (stored %q), want spec_refine", row.EffectiveStageKind(), row.EffectiveStageName(), row.StageKind)
	}
	if row := byAttempt[42]; row.EffectiveStageKind() != "implement" || row.StageKind != "implement" {
		t.Errorf("legacy implement row reads as %q (stored %q), want implement", row.EffectiveStageKind(), row.StageKind)
	}
}

func TestRunHistoryStageTelemetry_RunEventsPruningKeepsRunHistory(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := mustOpenStore(t)

	seeds := []struct {
		dispatch    string
		completedAt string
	}{
		{"dispatch-old", "2026-03-19T11:00:00Z"},
		{"dispatch-fresh", "2026-03-20T11:00:00Z"},
	}
	for i, seed := range seeds {
		run := runWithDispatch(seed.dispatch, seed.completedAt)
		run.IssueID = "ISS-PRUNE"
		run.Attempt = i + 1
		if _, err := s.AppendRunHistoryWithEvents(ctx, run, twoEvents(), unboundedRunEvents); err != nil {
			t.Fatalf("seed %s: %v", seed.dispatch, err)
		}
	}

	// A tight byte cap prunes the older run's events on the next write;
	// no run_history row may be removed with them.
	limits := storage.RunEventLimits{MaxAge: 24 * time.Hour, MaxBytes: 1, MaxExpiredRuns: 4}
	written := runWithDispatch("dispatch-written", "2026-03-20T12:00:00Z")
	written.IssueID = "ISS-PRUNE"
	written.Attempt = 3
	if _, err := s.AppendRunHistoryWithEvents(ctx, written, twoEvents(), limits); err != nil {
		t.Fatalf("write under tight limits: %v", err)
	}

	if got := storedEventRuns(t, s); len(got) != 1 {
		t.Fatalf("stored event runs after pruning = %v, want only the written run", got)
	}
	got, err := s.QueryRunHistoryByIssue(ctx, "ISS-PRUNE")
	if err != nil {
		t.Fatalf("QueryRunHistoryByIssue: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("run_history rows after event pruning = %d, want 3 (non-destructive)", len(got))
	}
}
