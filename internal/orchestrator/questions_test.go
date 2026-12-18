package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/storage/sqlite"
)

func openQuestionDB(t *testing.T) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return s
}

func questionReconcileParams(t *testing.T, store *sqlite.Store, label string) ReconcileParams {
	t.Helper()
	return ReconcileParams{
		Store:          store,
		StallTimeoutMS: 60_000,
		OnRetryFire:    noopRetryFire,
		NowFunc:        func() time.Time { return reconcileBaseTime },
		Ctx:            t.Context(),
		Logger:         discardLogger(),
		SkipReactions:  true,
		Questions: &QuestionWatch{
			Directory: store,
			Label:     label,
		},
	}
}

func runningQuestionEntry(cc *cancelCounter) *RunningEntry {
	return &RunningEntry{
		Identifier:         "PROJ-1",
		Issue:              domain.Issue{ID: "issue-1", Identifier: "PROJ-1", State: "In Progress", DisplayID: "PROJ-1"},
		SessionID:          "sess-1",
		StartedAt:          reconcileBaseTime.Add(-30 * time.Second),
		LastAgentTimestamp: reconcileBaseTime.Add(-90 * time.Second),
		CancelFunc:         cc.cancel,
		AgentKind:          "claude-code",
	}
}

func insertQuestion(t *testing.T, store *sqlite.Store, q storage.Question) {
	t.Helper()
	if _, err := store.CreateQuestion(t.Context(), q); err != nil {
		t.Fatalf("CreateQuestion %s: %v", q.ID, err)
	}
}

func TestReconcileQuestionWaitPausesStall(t *testing.T) {
	t.Parallel()

	store := openQuestionDB(t)
	insertQuestion(t, store, storage.Question{
		ID: "q-wait", IssueID: "issue-1", SessionID: "sess-1", Question: "Which name?",
		CreatedAt: reconcileBaseTime.Add(-2 * time.Minute),
		ExpiresAt: reconcileBaseTime.Add(time.Hour),
	})
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	cc := &cancelCounter{}
	state.Running["issue-1"] = runningQuestionEntry(cc)

	ReconcileRunningIssues(state, questionReconcileParams(t, store, "needs-input"))

	if cc.count != 0 {
		t.Fatalf("CancelFunc called %d times while a question was pending, want 0", cc.count)
	}
	if _, parked := state.Parked["issue-1"]; parked {
		t.Fatal("pending question parked the issue")
	}
}

func TestReconcileQuestionAnswerResumesStall(t *testing.T) {
	t.Parallel()

	store := openQuestionDB(t)
	insertQuestion(t, store, storage.Question{
		ID: "q-done", IssueID: "issue-1", SessionID: "sess-1", Question: "Which name?",
		CreatedAt: reconcileBaseTime.Add(-2 * time.Minute),
		ExpiresAt: reconcileBaseTime.Add(time.Hour),
	})
	if _, err := store.AnswerQuestion(t.Context(), "q-done", "west", "ada", reconcileBaseTime.Add(-10*time.Second)); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	cc := &cancelCounter{}
	state.Running["issue-1"] = runningQuestionEntry(cc)

	ReconcileRunningIssues(state, questionReconcileParams(t, store, "needs-input"))
	if cc.count != 0 {
		t.Fatalf("CancelFunc called %d times, want 0 while the answer is inside the stall window", cc.count)
	}
}

func TestReconcileQuestionAnswerOlderThanStallWindow(t *testing.T) {
	t.Parallel()

	store := openQuestionDB(t)
	insertQuestion(t, store, storage.Question{
		ID: "q-old-answer", IssueID: "issue-1", SessionID: "sess-1", Question: "Which name?",
		CreatedAt: reconcileBaseTime.Add(-2 * time.Minute),
		ExpiresAt: reconcileBaseTime.Add(time.Hour),
	})
	if _, err := store.AnswerQuestion(t.Context(), "q-old-answer", "west", "ada", reconcileBaseTime.Add(-90*time.Second)); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	cc := &cancelCounter{}
	state.Running["issue-1"] = runningQuestionEntry(cc)

	ReconcileRunningIssues(state, questionReconcileParams(t, store, "needs-input"))
	if cc.count != 1 {
		t.Fatalf("CancelFunc called %d times, want 1 once the answer is older than the stall timeout", cc.count)
	}
}

func TestReconcileQuestionTimeoutParks(t *testing.T) {
	t.Parallel()

	store := openQuestionDB(t)
	insertQuestion(t, store, storage.Question{
		ID: "q-due", IssueID: "issue-1", SessionID: "sess-1", Question: "Which name?",
		CreatedAt: reconcileBaseTime.Add(-time.Hour),
		ExpiresAt: reconcileBaseTime.Add(-time.Second),
	})
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	cc := &cancelCounter{}
	state.Running["issue-1"] = runningQuestionEntry(cc)
	tracker := newRecordingHandoffTracker()
	tracker.fetchStatesFn = func(context.Context, []string) (map[string]string, error) {
		return map[string]string{"issue-1": "In Progress"}, nil
	}
	params := questionReconcileParams(t, store, "awaiting-operator")
	params.TrackerAdapter = tracker
	params.ActiveStates = []string{"In Progress"}

	ReconcileRunningIssues(state, params)
	state.TrackerOpsWg.Wait()

	entry := state.Parked["issue-1"]
	if entry == nil {
		t.Fatal("timed-out question did not park the issue")
	}
	if entry.Reason != parkReasonQuestionTimeout {
		t.Fatalf("Reason = %q, want %q", entry.Reason, parkReasonQuestionTimeout)
	}
	if entry.Label != "awaiting-operator" {
		t.Fatalf("Label = %q, want awaiting-operator", entry.Label)
	}
	if cc.count != 0 {
		t.Fatalf("CancelFunc called %d times, want 0 so the timeout does not count as a stall", cc.count)
	}
	labels := tracker.labels()
	if len(labels) != 1 || labels[0].issueID != "issue-1" || labels[0].label != "awaiting-operator" {
		t.Fatalf("label writes = %+v", labels)
	}
	needing, err := store.ListQuestionsNeedingPark(t.Context())
	if err != nil {
		t.Fatalf("ListQuestionsNeedingPark: %v", err)
	}
	if len(needing) != 0 {
		t.Fatalf("questions still awaiting a park: %+v", needing)
	}

	// A second pass must not replace the park or write the label again.
	delete(state.Parked, "issue-1")
	state.Parked["issue-1"] = &ParkedEntry{Reason: parkReasonAgentBlocked, Label: "needs-human"}
	ReconcileRunningIssues(state, params)
	state.TrackerOpsWg.Wait()
	if state.Parked["issue-1"].Reason != parkReasonAgentBlocked {
		t.Fatalf("Reason after a second pass = %q, want the existing park kept", state.Parked["issue-1"].Reason)
	}
	if len(tracker.labels()) != 1 {
		t.Fatalf("label writes after a second pass = %+v, want the first write only", tracker.labels())
	}
}

func TestReconcileExpiredQuestionDoesNotParkAgain(t *testing.T) {
	t.Parallel()

	store := openQuestionDB(t)
	if _, err := store.ExpireQuestion(t.Context(), mustQuestion(t, store), reconcileBaseTime.Add(-time.Hour)); err != nil {
		t.Fatalf("ExpireQuestion: %v", err)
	}
	if err := store.MarkQuestionsParked(t.Context(), []string{"q-old"}); err != nil {
		t.Fatalf("MarkQuestionsParked: %v", err)
	}
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	cc := &cancelCounter{}
	state.Running["issue-1"] = runningQuestionEntry(cc)

	ReconcileRunningIssues(state, questionReconcileParams(t, store, "needs-input"))
	if _, parked := state.Parked["issue-1"]; parked {
		t.Fatal("an already handled timeout parked the issue again")
	}
}

func mustQuestion(t *testing.T, store *sqlite.Store) string {
	t.Helper()
	insertQuestion(t, store, storage.Question{
		ID: "q-old", IssueID: "issue-1", SessionID: "sess-1", Question: "Already asked",
		CreatedAt: reconcileBaseTime.Add(-2 * time.Hour),
		ExpiresAt: reconcileBaseTime.Add(-time.Hour),
	})
	return "q-old"
}

func TestParkQuestionTimeoutsDefaultsLabel(t *testing.T) {
	t.Parallel()

	store := &stubStore{}
	state := NewState(1000, 1, 0, nil, AgentTotals{})
	ParkQuestionTimeouts(state, []storage.Question{{
		ID: "q-1", IssueID: "issue-1", Status: storage.QuestionExpired,
	}}, QuestionParkParams{
		Store:   store,
		Metrics: &domain.NoopMetrics{},
		Logger:  discardLogger(),
		Ctx:     context.Background(),
	})
	entry := state.Parked["issue-1"]
	if entry == nil {
		t.Fatal("issue not parked")
	}
	if entry.Label != "needs-input" {
		t.Fatalf("Label = %q, want needs-input", entry.Label)
	}
	if entry.Reason != parkReasonQuestionTimeout {
		t.Fatalf("Reason = %q", entry.Reason)
	}
}
