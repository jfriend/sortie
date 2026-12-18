package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

func TestCountSessionsByType(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)

	rows := []storage.RunHistory{
		{IssueID: "ISS-1", Status: "succeeded"},
		{IssueID: "ISS-1", Status: "failed", ReactionKind: "review"},
		{IssueID: "ISS-1", Status: "succeeded", ReactionKind: "bot-review"},
		{IssueID: "ISS-1", Status: "ci_failed", ReactionKind: "ci"},
		{IssueID: "ISS-1", Status: "succeeded", ReactionKind: "ci"},
		{IssueID: "ISS-1", Status: "usage_limited", ReactionKind: "merge-conflict"},
		{IssueID: "ISS-1", Status: "provider_transient", ReactionKind: "pr-repair"},
		{IssueID: "ISS-1", Status: "succeeded", ReactionKind: "label-fix"},
		{IssueID: "ISS-1", Status: "succeeded", ReactionKind: "label-review"},
		{IssueID: "ISS-1", Status: "succeeded", ReactionKind: "merge"},
		{IssueID: "ISS-1", Status: "succeeded", JobKind: storage.RefinementJobKind},
		{IssueID: "ISS-2", Status: "succeeded", ReactionKind: "review"},
	}
	for i, run := range rows {
		run.Identifier = "MT-1"
		run.Attempt = i + 1
		run.StartedAt = "2026-03-19T10:00:00Z"
		run.CompletedAt = "2026-03-19T10:01:00Z"
		appendOrFatal(t, s, run)
	}

	ctx := context.Background()
	got := map[string]int{}
	for _, sessionType := range storage.SessionTypes() {
		n, err := s.CountSessionsByType(ctx, "ISS-1", sessionType)
		if err != nil {
			t.Fatalf("CountSessionsByType(%s): %v", sessionType, err)
		}
		got[sessionType] = n
	}
	want := map[string]int{
		storage.SessionTypeImplementation: 1,
		storage.SessionTypeReview:         3,
		storage.SessionTypeFix:            2,
	}
	for sessionType, n := range want {
		if got[sessionType] != n {
			t.Errorf("count %s = %d, want %d", sessionType, got[sessionType], n)
		}
	}

	total, err := s.CountRunHistoryByIssue(ctx, "ISS-1")
	if err != nil {
		t.Fatalf("CountRunHistoryByIssue: %v", err)
	}
	// implementation, two review kinds, label-review, ci, label-fix, merge, refinement
	if total != 8 {
		t.Errorf("total sessions = %d, want 8", total)
	}
}

func TestQueryBudgetExhaustedIssues_ByType(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)

	for i, kind := range []string{"", "", "review", "ci", "ci"} {
		run := newTestRun(i + 1)
		run.IssueID = "ISS-MIX"
		run.ReactionKind = kind
		appendOrFatal(t, s, run)
	}
	reviewOnly := newTestRun(6)
	reviewOnly.IssueID = "ISS-REVIEW"
	reviewOnly.ReactionKind = "review"
	appendOrFatal(t, s, reviewOnly)

	ctx := context.Background()
	ids := []string{"ISS-MIX", "ISS-REVIEW"}

	impl, err := s.QueryBudgetExhaustedIssues(ctx, ids, 99, storage.SessionBudgetFilter{
		Type: storage.SessionTypeImplementation, Cap: 2,
	})
	if err != nil {
		t.Fatalf("implementation query: %v", err)
	}
	if impl["ISS-MIX"] != 2 {
		t.Errorf("implementation exhausted = %v, want ISS-MIX: 2", impl)
	}
	if _, ok := impl["ISS-REVIEW"]; ok {
		t.Errorf("review-only issue is in the implementation result: %v", impl)
	}

	review, err := s.QueryBudgetExhaustedIssues(ctx, ids, 99, storage.SessionBudgetFilter{
		Type: storage.SessionTypeReview, Cap: 1,
	})
	if err != nil {
		t.Fatalf("review query: %v", err)
	}
	if review["ISS-MIX"] != 1 || review["ISS-REVIEW"] != 1 {
		t.Errorf("review exhausted = %v, want both issues at 1", review)
	}

	fix, err := s.QueryBudgetExhaustedIssues(ctx, ids, 99, storage.SessionBudgetFilter{
		Type: storage.SessionTypeFix, Cap: 2,
	})
	if err != nil {
		t.Fatalf("fix query: %v", err)
	}
	if fix["ISS-MIX"] != 2 || len(fix) != 1 {
		t.Errorf("fix exhausted = %v, want only ISS-MIX at 2", fix)
	}

	open, err := s.QueryBudgetExhaustedIssues(ctx, ids, 99, storage.SessionBudgetFilter{
		Type: storage.SessionTypeFix, Cap: 0,
	})
	if err != nil {
		t.Fatalf("unlimited query: %v", err)
	}
	if len(open) != 0 {
		t.Errorf("cap 0 result = %v, want empty", open)
	}

	if _, err := s.InsertBudgetGrant(ctx, storage.BudgetGrant{
		IssueID: "ISS-MIX", Identifier: "MT-9", Kind: storage.BudgetGrantSessions,
		Amount: 5, Reason: "more", ApprovedBy: "alice", GrantedBy: "supervisor", CreatedAt: time.Now().UTC(), Source: storage.BudgetGrantSourceCLI,
	}); err != nil {
		t.Fatalf("InsertBudgetGrant: %v", err)
	}
	still, err := s.QueryBudgetExhaustedIssues(ctx, []string{"ISS-MIX"}, 99, storage.SessionBudgetFilter{
		Type: storage.SessionTypeImplementation, Cap: 2,
	})
	if err != nil {
		t.Fatalf("typed query after grant: %v", err)
	}
	if still["ISS-MIX"] != 2 {
		t.Errorf("grant changed the typed cap: %v", still)
	}
}

func TestQueryBudgetExhaustedIssues_ByRule(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)

	for i, rule := range []string{"implement", "implement", "stronger", "implement"} {
		run := newTestRun(i + 1)
		run.IssueID = "ISS-RULE"
		run.RuleName = rule
		if i == 3 {
			run.ReactionKind = "review"
		}
		appendOrFatal(t, s, run)
	}
	other := newTestRun(5)
	other.IssueID = "ISS-OTHER"
	other.RuleName = "implement"
	appendOrFatal(t, s, other)

	ctx := context.Background()
	implement := "implement"
	got, err := s.QueryBudgetExhaustedIssues(ctx, []string{"ISS-RULE", "ISS-OTHER"}, 2, storage.SessionBudgetFilter{RuleName: &implement})
	if err != nil {
		t.Fatalf("QueryBudgetExhaustedIssues: %v", err)
	}
	if got["ISS-RULE"] != 3 || len(got) != 1 {
		t.Errorf("per-rule exhausted = %v, want only ISS-RULE at 3", got)
	}

	review := storage.SessionBudgetFilter{Type: storage.SessionTypeReview, Cap: 1, RuleName: &implement}
	typed, err := s.QueryBudgetExhaustedIssues(ctx, []string{"ISS-RULE"}, 99, review)
	if err != nil {
		t.Fatalf("typed per-rule query: %v", err)
	}
	if typed["ISS-RULE"] != 1 {
		t.Errorf("typed per-rule = %v, want ISS-RULE at 1", typed)
	}

	if _, err := s.InsertBudgetGrant(ctx, storage.BudgetGrant{
		IssueID: "ISS-RULE", Identifier: "MT-9", Kind: storage.BudgetGrantSessions,
		Amount: 2, Reason: "more", ApprovedBy: "alice", GrantedBy: "supervisor", CreatedAt: time.Now().UTC(), Source: storage.BudgetGrantSourceCLI,
	}); err != nil {
		t.Fatalf("InsertBudgetGrant: %v", err)
	}
	raised, err := s.QueryBudgetExhaustedIssues(ctx, []string{"ISS-RULE"}, 2, storage.SessionBudgetFilter{RuleName: &implement})
	if err != nil {
		t.Fatalf("per-rule query after grant: %v", err)
	}
	if _, ok := raised["ISS-RULE"]; ok {
		t.Errorf("grant did not raise the per-rule ceiling: %v", raised)
	}
	typedAfter, err := s.QueryBudgetExhaustedIssues(ctx, []string{"ISS-RULE"}, 99, review)
	if err != nil {
		t.Fatalf("typed per-rule query after grant: %v", err)
	}
	if typedAfter["ISS-RULE"] != 1 {
		t.Errorf("grant changed the typed per-rule cap: %v", typedAfter)
	}
}
