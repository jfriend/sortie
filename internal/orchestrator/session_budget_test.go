package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
)

func TestShouldDispatch_SessionTypeBlocked(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "1", Identifier: "MT-1", Title: "title", State: "To Do"}
	active := []string{"To Do"}
	terminal := []string{"Done"}
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	noteSessionTypeBlocked(state, issue.ID, storage.SessionTypeReview)
	if !ShouldDispatch(issue, state, active, terminal) {
		t.Fatal("a spent review cap blocked an implementation dispatch")
	}
	noteSessionTypeBlocked(state, issue.ID, storage.SessionTypeImplementation)
	if ShouldDispatch(issue, state, active, terminal) {
		t.Fatal("a spent implementation cap allowed an implementation dispatch")
	}
	state.BudgetExhausted[issue.ID] = &BudgetExhaustedEntry{Reason: budgetReasonSession}
	if ShouldDispatch(issue, state, active, terminal) {
		t.Fatal("a shared budget hold allowed dispatch")
	}
}

func TestHandleTick_SessionTypeCaps(t *testing.T) {
	t.Parallel()

	impl := domain.Issue{ID: "impl", Identifier: "MT-1", Title: "impl", State: "To Do"}
	review := domain.Issue{ID: "review", Identifier: "MT-2", Title: "review", State: "To Do"}
	wm := budgetTickConfig(10)
	wm.config.Agent.MaxSessionsByType = map[string]int{
		storage.SessionTypeImplementation: 1,
		storage.SessionTypeReview:         1,
	}
	store := &stubStore{sessionsByType: map[string]map[string]int{
		impl.ID:   {storage.SessionTypeImplementation: 1},
		review.ID: {storage.SessionTypeReview: 1, storage.SessionTypeImplementation: 0},
	}}
	tracker := &candidateTrackerAdapter{
		mockTrackerAdapter: &mockTrackerAdapter{},
		fetchCandidatesFn:  func(context.Context) ([]domain.Issue, error) { return []domain.Issue{impl, review}, nil },
	}
	state := NewState(60000, 10, 0, nil, AgentTotals{})
	budgetOrchestrator(state, wm, store, tracker).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{impl, review})

	if _, blocked := state.SessionTypeBlocked[impl.ID][storage.SessionTypeImplementation]; !blocked {
		t.Fatalf("implementation hold = %v, want implementation blocked", state.SessionTypeBlocked[impl.ID])
	}
	if _, blocked := state.SessionTypeBlocked[review.ID][storage.SessionTypeReview]; !blocked {
		t.Fatalf("review hold = %v, want review blocked", state.SessionTypeBlocked[review.ID])
	}
	if _, blocked := state.SessionTypeBlocked[review.ID][storage.SessionTypeImplementation]; blocked {
		t.Fatal("review exhaustion blocked implementation")
	}
	if len(state.BudgetExhausted) != 0 {
		t.Fatalf("BudgetExhausted = %v, want empty", state.BudgetExhausted)
	}
	active := []string{"To Do"}
	terminal := []string{"Done"}
	if ShouldDispatch(impl, state, active, terminal) {
		t.Fatal("implementation issue dispatched at its cap")
	}
	if !ShouldDispatch(review, state, active, terminal) {
		t.Fatal("review-capped issue was blocked from an implementation dispatch")
	}
}

func TestHandleRetryTimer_SessionTypeCap(t *testing.T) {
	t.Parallel()

	t.Run("review cap holds the review retry and keeps the attempt", func(t *testing.T) {
		t.Parallel()
		id := "ISS-REVIEW"
		state := retryState(t, id, "MT-1", 1)
		state.RetryAttempts[id].ReactionKind = ReactionKindReview
		state.ReactionAttempts[ReactionKey(id, ReactionKindReview)] = 2
		store := &mockRetryStore{sessionsByType: map[string]int{storage.SessionTypeReview: 2}}
		tracker := &mockRetryTracker{}
		params := defaultRetryParams(t, store, tracker)
		params.MaxSessions = 10
		params.PollIntervalMS = 5000
		params.SessionCaps = map[string]int{storage.SessionTypeReview: 2, storage.SessionTypeImplementation: 3}
		if released := HandleRetryTimer(state, id, params); released {
			t.Fatal("hold reported a released retry")
		}

		entry, queued := state.RetryAttempts[id]
		if !queued {
			t.Fatal("held review retry was dropped")
		}
		if entry.ReactionKind != ReactionKindReview || entry.Attempt != 1 || !entry.holdRearmed {
			t.Fatalf("held retry = %+v, want the review retry re-armed with attempt 1", entry)
		}
		if _, claimed := state.Claimed[id]; !claimed {
			t.Fatal("held retry lost its claim")
		}
		if len(store.deletedIssueID) != 0 {
			t.Fatalf("DeleteRetryEntry calls = %v, want none", store.deletedIssueID)
		}
		if _, held := state.BudgetExhausted[id]; held {
			t.Fatal("type hold wrote BudgetExhausted")
		}
		if got := state.ReactionAttempts[ReactionKey(id, ReactionKindReview)]; got != 2 {
			t.Fatalf("review attempts = %d, want 2", got)
		}
		if _, blocked := state.SessionTypeBlocked[id][storage.SessionTypeReview]; !blocked {
			t.Fatal("review type was not recorded blocked")
		}

		// Once the review cap no longer binds, the held retry dispatches
		// when its re-armed timer fires.
		entry.scheduledAt = time.Now().Add(-time.Minute)
		store.sessionsByType[storage.SessionTypeReview] = 1
		params.TrackerAdapter = &mockRetryTracker{fetchedIssue: candidateIssue(id, "MT-1", "In Progress")}
		HandleRetryTimer(state, id, params)
		if _, running := state.Running[id]; !running {
			t.Fatalf("review retry did not dispatch after the hold lifted; retry=%+v", state.RetryAttempts[id])
		}
	})

	t.Run("review cap under ReleaseHeld releases the claim and keeps the retry row", func(t *testing.T) {
		t.Parallel()
		id := "ISS-REVIEW-ONCE"
		state := retryState(t, id, "MT-4", 1)
		state.RetryAttempts[id].ReactionKind = ReactionKindReview
		store := &mockRetryStore{sessionsByType: map[string]int{storage.SessionTypeReview: 2}}
		params := defaultRetryParams(t, store, &mockRetryTracker{})
		params.SessionCaps = map[string]int{storage.SessionTypeReview: 2}
		params.ReleaseHeld = true
		if released := HandleRetryTimer(state, id, params); !released {
			t.Fatal("ReleaseHeld did not report the held retry")
		}
		if _, claimed := state.Claimed[id]; claimed {
			t.Fatal("claim still held")
		}
		if _, queued := state.RetryAttempts[id]; queued {
			t.Fatal("retry re-armed under ReleaseHeld")
		}
		if len(store.deletedIssueID) != 0 {
			t.Fatalf("DeleteRetryEntry calls = %v, want none", store.deletedIssueID)
		}
	})

	t.Run("implementation cap does not stop a review retry under its own cap", func(t *testing.T) {
		t.Parallel()
		id := "ISS-IMPL"
		state := retryState(t, id, "MT-2", 1)
		state.RetryAttempts[id].ReactionKind = ReactionKindReview
		store := &mockRetryStore{sessionsByType: map[string]int{
			storage.SessionTypeImplementation: 3,
			storage.SessionTypeReview:         0,
		}}
		tracker := &mockRetryTracker{fetchedIssue: candidateIssue(id, "MT-2", "In Progress")}
		params := defaultRetryParams(t, store, tracker)
		params.SessionCaps = map[string]int{
			storage.SessionTypeImplementation: 1,
			storage.SessionTypeReview:         2,
		}
		HandleRetryTimer(state, id, params)
		if _, running := state.Running[id]; !running {
			entry := state.RetryAttempts[id]
			t.Fatalf("review retry was not dispatched; retry=%+v blocked=%v", entry, state.SessionTypeBlocked[id])
		}
		if _, held := state.BudgetExhausted[id]; held {
			t.Fatal("BudgetExhausted set")
		}
	})

	t.Run("shared ceiling still blocks every type", func(t *testing.T) {
		t.Parallel()
		id := "ISS-TOTAL"
		state := retryState(t, id, "MT-3", 1)
		state.RetryAttempts[id].ReactionKind = ReactionKindCI
		store := &mockRetryStore{runHistoryCount: 4, sessionsByType: map[string]int{storage.SessionTypeFix: 1}}
		params := defaultRetryParams(t, store, &mockRetryTracker{})
		params.MaxSessions = 4
		params.SessionCaps = map[string]int{storage.SessionTypeFix: 3}
		HandleRetryTimer(state, id, params)
		entry, held := state.BudgetExhausted[id]
		if !held || entry.Reason != budgetReasonSession {
			t.Fatalf("BudgetExhausted = %+v, want session hold", entry)
		}
	})
}

func TestHandleTick_SessionBudgetsByLabel(t *testing.T) {
	t.Parallel()

	labelBudgets := map[string]int{"risk:r0": 8, "risk:r1": 12, "security": 16}

	t.Run("single label match holds at the label ceiling", func(t *testing.T) {
		t.Parallel()
		issue := domain.Issue{ID: "r0", Identifier: "MT-1", Title: "title", State: "To Do", Labels: []string{"RISK:R0"}}
		wm := budgetTickConfig(10)
		wm.config.Agent.MaxSessionsByLabel = labelBudgets
		store := &stubStore{budgetExhaustedIDs: map[string]int{issue.ID: 8}}
		state := NewState(60000, 10, 0, nil, AgentTotals{})
		budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})
		entry, held := state.BudgetExhausted[issue.ID]
		if !held || entry.BudgetSessions != 8 {
			t.Fatalf("BudgetExhausted = %+v, want a hold at 8", entry)
		}
	})

	t.Run("multi-label match uses the maximum", func(t *testing.T) {
		t.Parallel()
		issue := domain.Issue{ID: "both", Identifier: "MT-2", Title: "title", State: "To Do", Labels: []string{"risk:R1", "Security"}}
		wm := budgetTickConfig(10)
		wm.config.Agent.MaxSessionsByLabel = labelBudgets
		store := &stubStore{budgetExhaustedIDs: map[string]int{issue.ID: 12}}
		state := NewState(60000, 10, 0, nil, AgentTotals{})
		budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})
		if _, held := state.BudgetExhausted[issue.ID]; held {
			t.Fatal("count 12 held an issue whose matched labels resolve to 16")
		}
		store.budgetExhaustedIDs[issue.ID] = 16
		budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})
		entry, held := state.BudgetExhausted[issue.ID]
		if !held || entry.BudgetSessions != 16 {
			t.Fatalf("BudgetExhausted = %+v, want a hold at 16", entry)
		}
	})

	t.Run("no label match falls back to max_sessions", func(t *testing.T) {
		t.Parallel()
		issue := domain.Issue{ID: "plain", Identifier: "MT-3", Title: "title", State: "To Do", Labels: []string{"docs"}}
		wm := budgetTickConfig(10)
		wm.config.Agent.MaxSessionsByLabel = labelBudgets
		wm.config.Agent.MaxSessionsByType = map[string]int{storage.SessionTypeImplementation: 3}
		store := &stubStore{
			budgetExhaustedIDs: map[string]int{issue.ID: 10},
			sessionsByType:     map[string]map[string]int{issue.ID: {storage.SessionTypeImplementation: 3}},
		}
		state := NewState(60000, 10, 0, nil, AgentTotals{})
		budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})
		entry, held := state.BudgetExhausted[issue.ID]
		if !held || entry.BudgetSessions != 10 {
			t.Fatalf("BudgetExhausted = %+v, want a hold at max_sessions 10", entry)
		}
		if _, blocked := state.SessionTypeBlocked[issue.ID][storage.SessionTypeImplementation]; !blocked {
			t.Fatal("unmatched issue lost the implementation type cap")
		}
	})

	t.Run("session grant raises the label ceiling", func(t *testing.T) {
		t.Parallel()
		issue := domain.Issue{ID: "grant", Identifier: "MT-4", Title: "title", State: "To Do", Labels: []string{"risk:R0"}}
		wm := budgetTickConfig(10)
		wm.config.Agent.MaxSessionsByLabel = labelBudgets
		store := &stubStore{
			budgetExhaustedIDs: map[string]int{issue.ID: 8},
			budgetGrantStub:    budgetGrantStub{activeGrants: map[string]storage.IssueGrantView{issue.ID: {Sessions: 1}}},
		}
		state := NewState(60000, 10, 0, nil, AgentTotals{})
		budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})
		if _, held := state.BudgetExhausted[issue.ID]; held {
			t.Fatal("a session grant did not raise the label-resolved ceiling")
		}
	})
}

func TestHandleRetryTimer_SessionBudgetsByLabel(t *testing.T) {
	t.Parallel()

	labelBudgets := map[string]int{"risk:r0": 8, "risk:r1": 12, "security": 16}

	t.Run("case-insensitive label match holds the retry", func(t *testing.T) {
		t.Parallel()
		id := "ISS-LABEL"
		state := retryState(t, id, "MT-L", 1)
		state.RetryAttempts[id].IssueIdentity.Labels = []string{"Risk:R0"}
		store := &mockRetryStore{runHistoryCount: 8}
		params := defaultRetryParams(t, store, &mockRetryTracker{})
		params.MaxSessions = 10
		params.SessionBudgetsByLabel = labelBudgets
		HandleRetryTimer(state, id, params)
		entry, held := state.BudgetExhausted[id]
		if !held || entry.BudgetSessions != 8 {
			t.Fatalf("BudgetExhausted = %+v, want a hold at 8", entry)
		}
	})

	t.Run("unread labels wait for the fetch", func(t *testing.T) {
		t.Parallel()
		id := "ISS-FETCH"
		state := retryState(t, id, "MT-F", 1)
		store := &mockRetryStore{runHistoryCount: 8}
		issue := candidateIssue(id, "MT-F", "To Do")
		issue.Labels = []string{"risk:R1"}
		tracker := &mockRetryTracker{fetchedIssue: issue}
		params := defaultRetryParams(t, store, tracker)
		params.MaxSessions = 4
		params.SessionBudgetsByLabel = labelBudgets
		HandleRetryTimer(state, id, params)
		if _, held := state.BudgetExhausted[id]; held {
			t.Fatal("unread labels used max_sessions before the fetch")
		}
		if _, running := state.Running[id]; !running {
			t.Fatalf("retry did not dispatch after the fetched labels raised the ceiling; retry=%+v", state.RetryAttempts[id])
		}
	})

	t.Run("session grant raises the label ceiling", func(t *testing.T) {
		t.Parallel()
		id := "ISS-LABEL-GRANT"
		state := retryState(t, id, "MT-G", 1)
		state.RetryAttempts[id].IssueIdentity.Labels = []string{"risk:R0"}
		store := &mockRetryStore{
			runHistoryCount: 8,
			budgetGrantStub: budgetGrantStub{grantView: storage.IssueGrantView{Sessions: 1}},
		}
		issue := candidateIssue(id, "MT-G", "To Do")
		issue.Labels = []string{"risk:R0"}
		params := defaultRetryParams(t, store, &mockRetryTracker{fetchedIssue: issue})
		params.MaxSessions = 10
		params.SessionBudgetsByLabel = labelBudgets
		HandleRetryTimer(state, id, params)
		if _, held := state.BudgetExhausted[id]; held {
			t.Fatal("a session grant did not raise the label-resolved ceiling")
		}
		if _, running := state.Running[id]; !running {
			t.Fatalf("granted retry did not dispatch; retry=%+v", state.RetryAttempts[id])
		}
	})
}
