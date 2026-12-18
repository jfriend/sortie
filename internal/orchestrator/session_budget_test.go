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
