package orchestrator

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/notify/route"
	"github.com/sortie-ai/sortie/internal/storage"
)

func escalationChain(ceiling int) config.DispatchConfig {
	return config.DispatchConfig{
		MaxConsecutiveHops: ceiling,
		Rules: []config.DispatchRule{
			{Name: "implement", IsCatchAll: true, EscalateTo: "stronger"},
			{Name: "stronger", EscalationOnly: true, EscalateTo: "strongest"},
			{Name: "strongest", EscalationOnly: true},
		},
	}
}

func TestRebuildBudgetExhausted_EscalatesToTheNextRule(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "iss-1", Identifier: "MT-1", Title: "title", State: "To Do"}
	wm := budgetTickConfig(3)
	wm.config.Dispatch = escalationChain(10)
	store := &stubStore{
		budgetExhaustedIDs: map[string]int{issue.ID: 3},
		sessionsByRule: map[string]map[string]int{
			"implement": {issue.ID: 3},
		},
	}
	state := NewState(60000, 10, 0, nil, AgentTotals{})
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	orch := budgetOrchestratorWithLogger(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}, logger)
	spy := &notifierSpy{}
	orch.router = mustRouter(t, orch.trackerAdapter, spyLookup(spy), route.Inputs{
		Entries: []config.NotificationBackend{subscribe("slack", domain.EventBudgetEscalated)},
	})

	orch.rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})
	state.TrackerOpsWg.Wait()

	hop := state.StageHops[issue.ID]
	if hop == nil || hop.TargetRule != "stronger" || hop.Count != 1 || hop.PreviousOutcome != stageOutcomeExhausted || !hop.TargetObserved || hop.TargetLabel != "" {
		t.Fatalf("hop = %+v, want a move to stronger with an exhausted outcome", hop)
	}
	if _, held := state.BudgetExhausted[issue.ID]; held {
		t.Fatal("the target rule was held after the source rule's budget was spent")
	}
	notes := spy.notifications()
	if len(notes) != 1 || notes[0].Envelope.EventType != domain.EventBudgetEscalated {
		t.Fatalf("notifications = %+v, want one budget.escalated", notes)
	}
	facts, ok := notes[0].Message.Facts.(domain.BudgetEscalatedFacts)
	if !ok || facts.SourceRule != "implement" || facts.TargetRule != "stronger" || facts.SessionType != "" || facts.Count != 3 || facts.Cap != 3 {
		t.Fatalf("facts = %+v, want implement to stronger at 3 of 3", notes[0].Message.Facts)
	}
	if !strings.Contains(buf.String(), "rule escalated on session budget") {
		t.Fatalf("log = %q, want the escalation record", buf.String())
	}
}

func TestRebuildBudgetExhausted_FinalRuleKeepsTheHold(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "iss-1", Identifier: "MT-1", Title: "title", State: "To Do"}
	wm := budgetTickConfig(3)
	wm.config.Dispatch = config.DispatchConfig{
		MaxConsecutiveHops: 10,
		Rules: []config.DispatchRule{
			{Name: "implement", IsCatchAll: true, EscalateTo: "stronger"},
			{Name: "stronger", EscalationOnly: true},
		},
	}
	store := &stubStore{
		budgetExhaustedIDs: map[string]int{issue.ID: 6},
		sessionsByRule: map[string]map[string]int{
			"implement": {issue.ID: 3},
			"stronger":  {issue.ID: 3},
		},
	}
	state := NewState(60000, 10, 0, nil, AgentTotals{})
	budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})

	hop := state.StageHops[issue.ID]
	if hop == nil || hop.TargetRule != "stronger" {
		t.Fatalf("hop = %+v, want the final rule", hop)
	}
	held := state.BudgetExhausted[issue.ID]
	if held == nil || held.Reason != budgetReasonSession || held.UsedSessions != 3 {
		t.Fatalf("hold = %+v, want the final rule's own 3 sessions", held)
	}
}

func TestRebuildBudgetExhausted_CountsOnlyTheCurrentRule(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "iss-1", Identifier: "MT-1", Title: "title", State: "To Do"}
	wm := budgetTickConfig(3)
	wm.config.Dispatch = escalationChain(10)
	store := &stubStore{
		budgetExhaustedIDs: map[string]int{issue.ID: 5},
		sessionsByRule: map[string]map[string]int{
			"other": {issue.ID: 5},
		},
	}
	state := NewState(60000, 10, 0, nil, AgentTotals{})
	state.StageHops[issue.ID] = &StageHopEntry{TargetRule: "stronger", TargetObserved: true, Count: 1}
	budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})

	if state.StageHops[issue.ID].TargetRule != "stronger" || state.StageHops[issue.ID].Count != 1 {
		t.Fatalf("hop = %+v, want the current rule kept", state.StageHops[issue.ID])
	}
	if _, held := state.BudgetExhausted[issue.ID]; held {
		t.Fatal("sessions recorded under another rule held the current rule")
	}
}

func TestRebuildBudgetExhausted_HopCeilingStopsTheChain(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "iss-1", Identifier: "MT-1", Title: "title", State: "To Do"}
	wm := budgetTickConfig(3)
	wm.config.Dispatch = escalationChain(1)
	store := &stubStore{
		budgetExhaustedIDs: map[string]int{issue.ID: 6},
		sessionsByRule: map[string]map[string]int{
			"implement": {issue.ID: 3},
			"stronger":  {issue.ID: 3},
		},
	}
	state := NewState(60000, 10, 0, nil, AgentTotals{})
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	budgetOrchestratorWithLogger(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}, logger).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})
	state.TrackerOpsWg.Wait()

	hop := state.StageHops[issue.ID]
	if hop == nil || hop.TargetRule != "stronger" || hop.Count != 1 {
		t.Fatalf("hop = %+v, want one hop to stronger", hop)
	}
	held := state.BudgetExhausted[issue.ID]
	if held == nil || held.UsedSessions != 3 {
		t.Fatalf("hold = %+v, want the rule the ceiling stopped on", held)
	}
	if !strings.Contains(buf.String(), "rule escalation not made") || !strings.Contains(buf.String(), "reason=ceiling") {
		t.Fatalf("log = %q, want the ceiling refusal", buf.String())
	}
}

func TestRebuildBudgetExhausted_TypeCapEscalates(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "iss-1", Identifier: "MT-1", Title: "title", State: "To Do"}
	wm := budgetTickConfig(0)
	wm.config.Agent.MaxSessionsByType = map[string]int{storage.SessionTypeReview: 1}
	wm.config.Dispatch = config.DispatchConfig{
		MaxConsecutiveHops: 10,
		Rules: []config.DispatchRule{
			{Name: "implement", IsCatchAll: true, EscalateTo: "stronger"},
			{Name: "stronger", EscalationOnly: true},
		},
	}
	store := &stubStore{
		sessionsByType: map[string]map[string]int{
			issue.ID: {storage.SessionTypeReview: 2},
		},
		sessionsByRuleType: map[string]map[string]map[string]int{
			"implement": {storage.SessionTypeReview: {issue.ID: 2}},
		},
	}
	state := NewState(60000, 10, 0, nil, AgentTotals{})
	budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})

	hop := state.StageHops[issue.ID]
	if hop == nil || hop.TargetRule != "stronger" {
		t.Fatalf("hop = %+v, want a move after the review cap", hop)
	}
	if _, blocked := state.SessionTypeBlocked[issue.ID][storage.SessionTypeReview]; blocked {
		t.Fatal("the target rule was blocked by the source rule's review sessions")
	}
}

func TestRebuildBudgetExhausted_GrantKeepsTheChainRule(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "iss-1", Identifier: "MT-1", Title: "title", State: "To Do"}
	wm := budgetTickConfig(3)
	wm.config.Dispatch = escalationChain(10)
	store := &stubStore{
		budgetExhaustedIDs: map[string]int{issue.ID: 4},
		sessionsByRule:     map[string]map[string]int{"implement": {issue.ID: 4}},
		sessionGrants:      map[string]int{issue.ID: 2},
	}
	state := NewState(60000, 10, 0, nil, AgentTotals{})
	budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})

	if state.StageHops[issue.ID] != nil {
		t.Fatalf("hop = %+v, want none: 4 sessions are under a ceiling of 5", state.StageHops[issue.ID])
	}
	if _, held := state.BudgetExhausted[issue.ID]; held {
		t.Fatal("a grant still held the chain rule")
	}
}

func TestRebuildBudgetExhausted_NoEscalationStaysIssueWide(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "iss-1", Identifier: "MT-1", Title: "title", State: "To Do"}
	wm := budgetTickConfig(3)
	wm.config.Dispatch = config.DispatchConfig{
		Rules: []config.DispatchRule{{Name: "implement", IsCatchAll: true}},
	}
	store := &stubStore{budgetExhaustedIDs: map[string]int{issue.ID: 4}}
	state := NewState(60000, 10, 0, nil, AgentTotals{})
	budgetOrchestrator(state, wm, store, &candidateTrackerAdapter{mockTrackerAdapter: &mockTrackerAdapter{}}).rebuildBudgetExhausted(context.Background(), wm.Config(), []domain.Issue{issue})

	held := state.BudgetExhausted[issue.ID]
	if held == nil || held.UsedSessions != 4 {
		t.Fatalf("hold = %+v, want the issue-wide count", held)
	}
	if state.StageHops[issue.ID] != nil {
		t.Fatal("a workflow without on_exhausted recorded a hop")
	}
}

func TestResolveRule_EmptyHopLabelSelectsTheTarget(t *testing.T) {
	t.Parallel()

	dispatch := escalationChain(10)
	issue := domain.Issue{ID: "iss-1", Identifier: "MT-1"}
	got := ResolveRule(issue, dispatch, HopRoute{TargetRule: "stronger"}, "kind", "")
	if got.RuleName != "stronger" {
		t.Fatalf("ResolveRule() = %q, want stronger", got.RuleName)
	}
	plain := ResolveRule(issue, dispatch, HopRoute{}, "kind", "")
	if plain.RuleName != "implement" {
		t.Fatalf("ResolveRule() without a hop = %q, want implement", plain.RuleName)
	}
}

func TestHandleRetryTimer_EscalatesOnTheRuleBudget(t *testing.T) {
	t.Parallel()

	const issueID = "ISS-ESC"
	store := &mockRetryStore{sessionsByRule: map[string]int{"implement": 3}}
	tracker := &mockRetryTracker{fetchedIssue: candidateIssue(issueID, "MT-1", "To Do")}
	state := retryState(t, issueID, "MT-1", 1)
	params := defaultRetryParams(t, store, tracker)
	params.MaxSessions = 3
	params.DefaultAgentKind = "kind"
	params.Dispatch = config.DispatchConfig{
		MaxConsecutiveHops: 10,
		Rules: []config.DispatchRule{
			{Name: "implement", IsCatchAll: true, EscalateTo: "stronger", Selection: config.DispatchSelection{AgentKind: "kind"}},
			{Name: "stronger", EscalationOnly: true, Selection: config.DispatchSelection{AgentKind: "kind"}},
		},
	}
	params.ResolveSelection = func(frozen DispatchResolution, issue domain.Issue) DispatchResolution {
		selection, _ := retrySelection(config.ServiceConfig{
			Agent:    config.AgentConfig{Kind: "kind"},
			Dispatch: params.Dispatch,
		}, func(string) bool { return true }, frozen, issue, hopRouteOf(state, issue.ID))
		return selection
	}

	if held := HandleRetryTimer(state, issueID, params); held {
		t.Fatal("HandleRetryTimer returned held after an escalation")
	}
	state.WorkerWg.Wait()

	hop := state.StageHops[issueID]
	if hop == nil || hop.TargetRule != "stronger" || hop.PreviousOutcome != stageOutcomeExhausted {
		t.Fatalf("hop = %+v, want a move to stronger", hop)
	}
	if _, blocked := state.BudgetExhausted[issueID]; blocked {
		t.Fatal("the target rule was marked budget-exhausted")
	}
	if len(store.recordedHops) != 1 || store.recordedHops[0].TargetRule != "stronger" {
		t.Fatalf("recorded hops = %+v, want one", store.recordedHops)
	}
	running := state.Running[issueID]
	if running == nil || running.RuleName != "stronger" {
		t.Fatalf("running rule = %v, want stronger", running)
	}
}

func TestHandleRetryTimer_FinalRuleStillBlocks(t *testing.T) {
	t.Parallel()

	const issueID = "ISS-FINAL"
	store := &mockRetryStore{sessionsByRule: map[string]int{"implement": 3, "stronger": 3}}
	tracker := &mockRetryTracker{}
	state := retryState(t, issueID, "MT-1", 1)
	params := defaultRetryParams(t, store, tracker)
	params.MaxSessions = 3
	params.Dispatch = config.DispatchConfig{
		MaxConsecutiveHops: 10,
		Rules: []config.DispatchRule{
			{Name: "implement", IsCatchAll: true, EscalateTo: "stronger"},
			{Name: "stronger", EscalationOnly: true},
		},
	}

	HandleRetryTimer(state, issueID, params)

	held := state.BudgetExhausted[issueID]
	if held == nil || held.UsedSessions != 3 {
		t.Fatalf("hold = %+v, want the final rule's 3 sessions", held)
	}
	if state.StageHops[issueID] == nil || state.StageHops[issueID].TargetRule != "stronger" {
		t.Fatalf("hop = %+v, want the final rule", state.StageHops[issueID])
	}
}
