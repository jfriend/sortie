package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

func TestBudgetGrants_AppendAndSoftRevoke(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

	written, err := s.InsertBudgetGrant(ctx, storage.BudgetGrant{
		IssueID: "ISS-1", Identifier: "MT-1", Kind: storage.BudgetGrantSessions,
		Amount: 2, Reason: "one more pass", ApprovedBy: "alice", GrantedBy: "supervisor", CreatedAt: now, Source: storage.BudgetGrantSourceAPI,
	})
	if err != nil {
		t.Fatalf("InsertBudgetGrant: %v", err)
	}
	if written.ID == 0 {
		t.Fatal("InsertBudgetGrant returned id 0")
	}

	if _, err := s.InsertBudgetGrant(ctx, storage.BudgetGrant{
		IssueID: "ISS-1", Identifier: "MT-1", Kind: storage.BudgetGrantSessions,
		Amount: 1.5, Reason: "fraction", ApprovedBy: "alice", GrantedBy: "supervisor", CreatedAt: now, Source: storage.BudgetGrantSourceAPI,
	}); err == nil {
		t.Fatal("fractional session grant was stored, want the check to reject it")
	}
	if _, err := s.InsertBudgetGrant(ctx, storage.BudgetGrant{
		IssueID: "ISS-1", Identifier: "MT-1", Kind: storage.BudgetGrantSessions,
		Amount: 1, Reason: "   ", ApprovedBy: "alice", GrantedBy: "supervisor", CreatedAt: now, Source: storage.BudgetGrantSourceAPI,
	}); err == nil {
		t.Fatal("blank reason was stored, want the check to reject it")
	}

	view, err := s.ActiveIssueGrants(ctx, "ISS-1")
	if err != nil {
		t.Fatalf("ActiveIssueGrants: %v", err)
	}
	if view.Sessions != 2 {
		t.Errorf("active sessions = %d, want 2", view.Sessions)
	}

	revoked, err := s.RevokeBudgetGrant(ctx, written.ID, "supervisor", "landed", "alice", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("RevokeBudgetGrant: %v", err)
	}
	if revoked.RevokedAt == nil || !revoked.RevokedAt.Equal(now.Add(time.Minute).UTC()) || revoked.RevokedBy != "supervisor" || revoked.RevokeReason != "landed" || revoked.RevokeApprovedBy != "alice" {
		t.Errorf("revoked row = %+v, want revoked_by supervisor, approved by alice, reason landed", revoked)
	}
	again, err := s.RevokeBudgetGrant(ctx, written.ID, "ada", "again", "ada", now.Add(2*time.Minute))
	if !errors.Is(err, storage.ErrBudgetGrantRevoked) {
		t.Fatalf("second revoke = %v, want ErrBudgetGrantRevoked", err)
	}
	if again.RevokedBy != "supervisor" || again.RevokeReason != "landed" {
		t.Errorf("second revoke changed the row to %+v, want it left as the first revoke", again)
	}

	history, err := s.ListBudgetGrants(ctx, "MT-1")
	if err != nil {
		t.Fatalf("ListBudgetGrants: %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("history = %d rows, want the revoked row kept", len(history))
	}
	active, err := s.ListActiveBudgetGrants(ctx)
	if err != nil {
		t.Fatalf("ListActiveBudgetGrants: %v", err)
	}
	if _, ok := active["ISS-1"]; ok {
		t.Errorf("active grants = %+v, want the revoked row left out", active)
	}
}

func TestQueryBudgetExhaustedIssues_Grants(t *testing.T) {
	t.Parallel()

	const issueID = "ISS-GRANT"
	seed := func(t *testing.T) *Store {
		t.Helper()
		s := openTestStore(t)
		migrateOrFatal(t, s)
		for i, status := range []string{"succeeded", "failed", "cancelled", "ci_failed", "usage_limited"} {
			run := newTestRun(i + 1)
			run.IssueID = issueID
			run.Identifier = "MT-9"
			run.Status = status
			appendOrFatal(t, s, run)
		}
		return s
	}

	t.Run("an active grant raises the ceiling", func(t *testing.T) {
		t.Parallel()
		s := seed(t)
		if _, err := s.InsertBudgetGrant(context.Background(), storage.BudgetGrant{
			IssueID: issueID, Identifier: "MT-9", Kind: storage.BudgetGrantSessions,
			Amount: 1, Reason: "one more", ApprovedBy: "alice", GrantedBy: "supervisor", CreatedAt: time.Now().UTC(), Source: storage.BudgetGrantSourceCLI,
		}); err != nil {
			t.Fatalf("InsertBudgetGrant: %v", err)
		}
		result, err := s.QueryBudgetExhaustedIssues(context.Background(), []string{issueID}, 3, storage.SessionBudgetFilter{})
		if err != nil {
			t.Fatalf("QueryBudgetExhaustedIssues: %v", err)
		}
		if _, ok := result[issueID]; ok {
			t.Errorf("result = %v, want empty: 3 counted sessions are under a ceiling of 4", result)
		}
	})

	t.Run("a revoked grant does not raise the ceiling and ci_failed stays uncounted", func(t *testing.T) {
		t.Parallel()
		s := seed(t)
		written, err := s.InsertBudgetGrant(context.Background(), storage.BudgetGrant{
			IssueID: issueID, Identifier: "MT-9", Kind: storage.BudgetGrantSessions,
			Amount: 2, Reason: "one more", ApprovedBy: "alice", GrantedBy: "supervisor", CreatedAt: time.Now().UTC(), Source: storage.BudgetGrantSourceAPI,
		})
		if err != nil {
			t.Fatalf("InsertBudgetGrant: %v", err)
		}
		if _, err := s.RevokeBudgetGrant(context.Background(), written.ID, "supervisor", "done", "alice", time.Now().UTC()); err != nil {
			t.Fatalf("RevokeBudgetGrant: %v", err)
		}
		result, err := s.QueryBudgetExhaustedIssues(context.Background(), []string{issueID}, 3, storage.SessionBudgetFilter{})
		if err != nil {
			t.Fatalf("QueryBudgetExhaustedIssues: %v", err)
		}
		if got := result[issueID]; got != 3 {
			t.Errorf("result[%s] = %d, want 3 (revoked grant ignored; ci_failed and usage_limited uncounted)", issueID, got)
		}
	})

	t.Run("zero grants keep the configured ceiling", func(t *testing.T) {
		t.Parallel()
		s := seed(t)
		result, err := s.QueryBudgetExhaustedIssues(context.Background(), []string{issueID}, 3, storage.SessionBudgetFilter{})
		if err != nil {
			t.Fatalf("QueryBudgetExhaustedIssues: %v", err)
		}
		if got := result[issueID]; got != 3 {
			t.Errorf("result[%s] = %d, want 3", issueID, got)
		}
	})
}

func TestResolveBudgetIssue(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	run := newTestRun(1)
	run.IssueID = "ISS-1"
	run.Identifier = "MT-1"
	appendOrFatal(t, s, run)

	id, identifier, ok, err := s.ResolveBudgetIssue(context.Background(), "MT-1")
	if err != nil || !ok || id != "ISS-1" || identifier != "MT-1" {
		t.Fatalf("ResolveBudgetIssue(MT-1) = %q %q %v %v, want ISS-1 MT-1 true", id, identifier, ok, err)
	}
	_, _, ok, err = s.ResolveBudgetIssue(context.Background(), "missing")
	if err != nil || ok {
		t.Fatalf("ResolveBudgetIssue(missing) ok=%v err=%v, want false nil", ok, err)
	}
}
