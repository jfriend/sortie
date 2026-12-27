package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/waittest"
)

// TestBudgetGrantsCompleteWhileTickBlocked drives a tick that blocks
// inside the tracker candidate fetch, then proves GET, POST, and DELETE
// budget-grant calls complete without the event loop, and that the loop
// folds the writes into the published snapshot once the tick finishes.
func TestBudgetGrantsCompleteWhileTickBlocked(t *testing.T) {
	t.Parallel()

	store := openInMemoryStore(t)
	state := NewState(3600000, 1, 0, nil, AgentTotals{})
	state.Running["ISS-1"] = &RunningEntry{
		Identifier: "MT-1",
		Issue:      domain.Issue{ID: "ISS-1", Identifier: "MT-1"},
	}
	state.BudgetExhausted["ISS-1"] = &BudgetExhaustedEntry{
		Identifier: "MT-1", Reason: budgetReasonSession, UsedSessions: 3, BudgetSessions: 3,
	}

	tickEntered := make(chan struct{})
	releaseTick := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTick) }) }

	tracker := &candidateTrackerAdapter{
		mockTrackerAdapter: &mockTrackerAdapter{},
		fetchCandidatesFn: func(ctx context.Context) ([]domain.Issue, error) {
			enterOnce.Do(func() { close(tickEntered) })
			select {
			case <-releaseTick:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	cfg := defaultWorkerConfig(t.TempDir())
	cfg.Tracker.Kind = "mock"
	cfg.Polling = config.PollingConfig{IntervalMS: 3600000}
	cfg.Agent.MaxSessions = 3
	pf := passingPreflightRegistries()
	pf.ReloadWorkflow = func() error { return nil }
	pf.ConfigFunc = func() config.ServiceConfig { return cfg }

	o := NewOrchestrator(OrchestratorParams{
		State:           state,
		Logger:          slog.New(slog.DiscardHandler),
		TrackerAdapter:  tracker,
		WorkflowManager: &stubWorkflowManager{config: cfg},
		Store:           store,
		GrantBounds:     storage.DefaultGrantBounds(),
		PreflightParams: pf,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		o.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		release()
		cancel()
		<-done
	})

	// The first tick is now blocked inside the provider call.
	waittest.Receive(t, tickEntered, "tick to block in the candidate fetch")

	runWhileBlocked := func(name string, call func() GrantResult) GrantResult {
		t.Helper()
		resultCh := make(chan GrantResult, 1)
		go func() { resultCh <- call() }()
		result, ok := waittest.ReceiveWithin(resultCh, waittest.HangGuard)
		if !ok {
			t.Fatalf("%s did not complete while the tick was blocked", name)
		}
		return result
	}

	grantReq := GrantRequest{
		Issue: "MT-1", Kind: storage.BudgetGrantSessions, Amount: 2,
		Reason: "one more pass", ApprovedBy: "alice", Actor: "supervisor",
	}
	recorded := runWhileBlocked("POST /budget-grants", func() GrantResult {
		return o.GrantFunc()(ctx, grantReq)
	})
	if recorded.Status != GrantRecorded {
		t.Fatalf("grant while blocked = %v %s, want recorded", recorded.Status, recorded.Message)
	}

	listCh := make(chan []storage.BudgetGrant, 1)
	go func() {
		grants, err := o.ListGrantsFunc()(ctx, " MT-1 ")
		if err != nil {
			grants = []storage.BudgetGrant{{ID: -1}}
		}
		listCh <- grants
	}()
	listed, ok := waittest.ReceiveWithin(listCh, waittest.HangGuard)
	if !ok {
		t.Fatal("GET /budget-grants did not complete while the tick was blocked")
	}
	if len(listed) != 1 || listed[0].ID != recorded.Grant.ID {
		t.Fatalf("listed grants = %+v, want the new grant %d", listed, recorded.Grant.ID)
	}

	// The loop has not refreshed yet: the published snapshot still
	// shows no grant for the issue.
	if view := o.SnapshotFunc()().IssueGrants["ISS-1"]; !view.Empty() {
		t.Fatalf("published IssueGrants before loop refresh = %+v, want empty", view)
	}

	release()

	// The loop drains the coalesced refresh and republishes.
	waittest.Until(t, func() error {
		view := o.SnapshotFunc()().IssueGrants["ISS-1"]
		if view.Sessions != 2 {
			return fmt.Errorf("published granted sessions = %d, want 2", view.Sessions)
		}
		return nil
	})
	snap := o.SnapshotFunc()()
	for _, held := range snap.BudgetExhausted {
		if held.IssueID == "ISS-1" {
			t.Errorf("BudgetExhausted still holds ISS-1 after the grant refresh")
		}
	}

	revoked := runWhileBlocked("DELETE /budget-grants/{id}", func() GrantResult {
		return o.RevokeGrantFunc()(ctx, RevokeRequest{
			ID: recorded.Grant.ID, Reason: "landed", ApprovedBy: "alice", Actor: "supervisor",
		})
	})
	if revoked.Status != GrantRecorded || revoked.Grant.RevokedAt == nil {
		t.Fatalf("revoke = %+v, want the row revoked", revoked)
	}
	waittest.Until(t, func() error {
		if view := o.SnapshotFunc()().IssueGrants["ISS-1"]; !view.Empty() {
			return fmt.Errorf("published granted sessions = %d after revoke, want 0", view.Sessions)
		}
		return nil
	})
}

// TestRecordGrantConcurrentBounds proves concurrent off-loop grants
// cannot both pass the bound check: with room for 6 active sessions and
// 3 per grant, exactly two of eight concurrent grants of 3 record.
func TestRecordGrantConcurrentBounds(t *testing.T) {
	t.Parallel()

	store := openInMemoryStore(t)
	state := NewState(1000, 1, 0, nil, AgentTotals{})
	state.Running["ISS-1"] = &RunningEntry{
		Identifier: "MT-1",
		Issue:      domain.Issue{ID: "ISS-1", Identifier: "MT-1"},
	}
	o := NewOrchestrator(OrchestratorParams{
		State:           state,
		Logger:          slog.New(slog.DiscardHandler),
		WorkflowManager: &stubWorkflowManager{config: config.ServiceConfig{Agent: config.AgentConfig{MaxSessions: 3}}},
		Store:           store,
		GrantBounds:     storage.DefaultGrantBounds(),
	})

	const callers = 8
	results := make(chan GrantResult, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- o.GrantFunc()(context.Background(), GrantRequest{
				Issue: "MT-1", Kind: storage.BudgetGrantSessions, Amount: 3,
				Reason: fmt.Sprintf("grant %d", i), ApprovedBy: "alice", Actor: "supervisor",
			})
		}(i)
	}
	wg.Wait()
	close(results)

	recorded, overBound := 0, 0
	for result := range results {
		switch {
		case result.Status == GrantRecorded:
			recorded++
		case result.Status == GrantRejected && result.Code == "grant_over_bound":
			overBound++
		default:
			t.Errorf("unexpected grant result %+v", result)
		}
	}
	if recorded != 2 || overBound != callers-2 {
		t.Fatalf("recorded = %d, over-bound = %d, want 2 and %d", recorded, overBound, callers-2)
	}

	active, err := store.ActiveIssueGrants(context.Background(), "ISS-1")
	if err != nil {
		t.Fatalf("ActiveIssueGrants: %v", err)
	}
	if active.Sessions != 6 {
		t.Errorf("active granted sessions = %d, want 6 (the bound)", active.Sessions)
	}
}
