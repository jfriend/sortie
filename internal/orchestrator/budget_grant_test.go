package orchestrator

import (
	"context"
	"log/slog"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/storage"
)

func TestRecordGrant_BoundsRevokeAndHold(t *testing.T) {
	t.Parallel()

	store := openInMemoryStore(t)
	state := NewState(1000, 1, 0, nil, AgentTotals{})
	state.Running["ISS-1"] = &RunningEntry{Identifier: "MT-1"}
	state.BudgetExhausted["ISS-1"] = &BudgetExhaustedEntry{
		Identifier: "MT-1", Reason: budgetReasonSession, UsedSessions: 3, BudgetSessions: 3,
	}
	wm := &stubWorkflowManager{config: config.ServiceConfig{Agent: config.AgentConfig{MaxSessions: 3}}}
	o := NewOrchestrator(OrchestratorParams{
		State:           state,
		Logger:          slog.New(slog.DiscardHandler),
		WorkflowManager: wm,
		Store:           store,
		GrantBounds:     storage.DefaultGrantBounds(),
	})

	over := o.recordGrant(context.Background(), GrantRequest{
		Issue: "MT-1", Kind: storage.BudgetGrantSessions, Amount: 4, Reason: "too many", ApprovedBy: "alice", Actor: "supervisor",
	})
	if over.Status != GrantRejected || over.Code != "grant_over_bound" {
		t.Fatalf("over-bound status = %v %s, want rejected grant_over_bound", over.Status, over.Code)
	}

	empty := o.recordGrant(context.Background(), GrantRequest{
		Issue: "MT-1", Kind: storage.BudgetGrantSessions, Amount: 1, Reason: "  ", ApprovedBy: "alice", Actor: "supervisor",
	})
	if empty.Status != GrantRejected || empty.Code != "reason_required" {
		t.Fatalf("blank reason = %v %s, want rejected reason_required", empty.Status, empty.Code)
	}

	unknown := o.recordGrant(context.Background(), GrantRequest{
		Issue: "NO-SUCH", Kind: storage.BudgetGrantSessions, Amount: 1, Reason: "no", ApprovedBy: "alice", Actor: "supervisor",
	})
	if unknown.Status != GrantNotFound {
		t.Fatalf("unknown issue = %v, want not found", unknown.Status)
	}

	blankApprover := o.recordGrant(context.Background(), GrantRequest{
		Issue: "MT-1", Kind: storage.BudgetGrantSessions, Amount: 1, Reason: "one more", ApprovedBy: " ", Actor: "supervisor",
	})
	if blankApprover.Status != GrantRejected || blankApprover.Code != "approved_by_required" {
		t.Fatalf("blank approved_by = %v %s, want rejected approved_by_required", blankApprover.Status, blankApprover.Code)
	}

	recorded := o.recordGrant(context.Background(), GrantRequest{
		Issue: "MT-1", Kind: storage.BudgetGrantSessions, Amount: 2, Reason: "one more pass", ApprovedBy: "alice", Actor: "supervisor", Source: storage.BudgetGrantSourceCLI,
	})
	if recorded.Status != GrantRecorded {
		t.Fatalf("grant = %v %s, want recorded", recorded.Status, recorded.Message)
	}
	o.applyPendingGrantRefreshes(context.Background())
	if _, held := state.BudgetExhausted["ISS-1"]; held {
		t.Error("BudgetExhausted still holds ISS-1, want the grant to clear a 3-of-3 session hold")
	}
	if state.IssueGrants["ISS-1"].Sessions != 2 {
		t.Errorf("IssueGrants sessions = %d, want 2", state.IssueGrants["ISS-1"].Sessions)
	}

	revoked := o.revokeGrant(context.Background(), RevokeRequest{ID: recorded.Grant.ID, Reason: "landed", ApprovedBy: "alice", Actor: "supervisor"})
	if revoked.Status != GrantRecorded || revoked.Grant.RevokedAt == nil {
		t.Fatalf("revoke = %+v, want the row revoked", revoked)
	}
	o.applyPendingGrantRefreshes(context.Background())
	history, err := store.ListBudgetGrants(context.Background(), "ISS-1")
	if err != nil {
		t.Fatalf("ListBudgetGrants: %v", err)
	}
	if len(history) != 1 || history[0].RevokedAt == nil {
		t.Fatalf("history = %+v, want the revoked row kept", history)
	}
	if _, ok := state.IssueGrants["ISS-1"]; ok {
		t.Errorf("IssueGrants = %+v, want the revoked grant gone from the active map", state.IssueGrants)
	}
}

func TestRecordGrant_RaisesLabelSessionBudget(t *testing.T) {
	t.Parallel()

	store := openInMemoryStore(t)
	state := NewState(1000, 1, 0, nil, AgentTotals{})
	state.BudgetExhausted["ISS-1"] = &BudgetExhaustedEntry{
		Identifier:     "MT-1",
		Reason:         budgetReasonSession,
		UsedSessions:   8,
		BudgetSessions: 8,
		IssueIdentity:  IssueIdentity{Labels: []string{"risk:R0"}},
	}
	wm := &stubWorkflowManager{config: config.ServiceConfig{Agent: config.AgentConfig{
		MaxSessions:        10,
		MaxSessionsByLabel: map[string]int{"risk:r0": 8},
	}}}
	o := NewOrchestrator(OrchestratorParams{
		State:           state,
		Logger:          slog.New(slog.DiscardHandler),
		WorkflowManager: wm,
		Store:           store,
		GrantBounds:     storage.DefaultGrantBounds(),
	})

	recorded := o.recordGrant(context.Background(), GrantRequest{
		Issue: "MT-1", Kind: storage.BudgetGrantSessions, Amount: 1, Reason: "one more pass", ApprovedBy: "alice", Actor: "supervisor", Source: storage.BudgetGrantSourceCLI,
	})
	if recorded.Status != GrantRecorded {
		t.Fatalf("grant = %v %s, want recorded", recorded.Status, recorded.Message)
	}
	o.applyPendingGrantRefreshes(context.Background())
	if _, held := state.BudgetExhausted["ISS-1"]; held {
		t.Error("BudgetExhausted still holds ISS-1, want the grant to clear an 8-of-8 label hold")
	}
}
