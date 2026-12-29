package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/registry"
	"github.com/sortie-ai/sortie/internal/waittest"
)

// queryFilterRecordingTracker records every SetQueryFilter call and the
// filter in force when candidates are fetched, so tests can prove the
// tick applies a changed filter before fetching.
type queryFilterRecordingTracker struct {
	*mockTrackerAdapter

	mu           sync.Mutex
	calls        []string
	current      string
	setErr       error
	fetchFilters []string
}

func (t *queryFilterRecordingTracker) SetQueryFilter(raw string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, raw)
	if t.setErr != nil {
		return t.setErr
	}
	t.current = raw
	return nil
}

func (t *queryFilterRecordingTracker) FetchCandidateIssues(context.Context) ([]domain.Issue, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fetchFilters = append(t.fetchFilters, t.current)
	return nil, nil
}

func (t *queryFilterRecordingTracker) snapshot() (calls, fetchFilters []string, current string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.calls...), append([]string(nil), t.fetchFilters...), t.current
}

func newQueryFilterOrchestrator(t *testing.T, cfgTrackerFilter string, tracker *queryFilterRecordingTracker, logger *slog.Logger) (*Orchestrator, *stubWorkflowManager) {
	t.Helper()
	return newQueryFilterOrchestratorWithConstructed(t, cfgTrackerFilter, cfgTrackerFilter, tracker, logger)
}

// newQueryFilterOrchestratorWithConstructed builds an orchestrator whose
// adapter was constructed with constructedFilter while the manager
// already serves cfgTrackerFilter, as after a reload landing in the
// boot window between adapter construction and orchestrator wiring.
func newQueryFilterOrchestratorWithConstructed(t *testing.T, cfgTrackerFilter, constructedFilter string, tracker *queryFilterRecordingTracker, logger *slog.Logger) (*Orchestrator, *stubWorkflowManager) {
	t.Helper()

	cfg := lifecycleConfig(t.TempDir())
	cfg.Tracker.QueryFilter = cfgTrackerFilter
	wm := &stubWorkflowManager{config: cfg}
	regs := passingPreflightRegistries()
	if logger == nil {
		logger = discardLogger()
	}

	o := NewOrchestrator(OrchestratorParams{
		State:              NewState(60000, cfg.Agent.MaxConcurrentAgents, 0, nil, AgentTotals{}),
		Logger:             logger,
		TrackerAdapter:     tracker,
		TrackerQueryFilter: constructedFilter,
		AgentAdapter:       &mockAgentAdapter{},
		WorkflowManager:    wm,
		Store:              &stubStore{},
		PreflightParams: PreflightParams{
			ReloadWorkflow:  func() error { return nil },
			ConfigFunc:      wm.Config,
			TrackerRegistry: regs.TrackerRegistry,
			AgentRegistry:   regs.AgentRegistry,
		},
	})
	return o, wm
}

func TestApplyQueryFilterOnTick(t *testing.T) {
	t.Parallel()

	tracker := &queryFilterRecordingTracker{mockTrackerAdapter: &mockTrackerAdapter{}, current: "label:a"}
	o, wm := newQueryFilterOrchestrator(t, "label:a", tracker, nil)

	setCfgFilter := func(filter string) {
		cfg := wm.Config()
		cfg.Tracker.QueryFilter = filter
		wm.setConfig(cfg)
	}

	// Unchanged filter: no setter call, fetch sees the startup filter.
	o.handleTick(context.Background())
	calls, fetchFilters, _ := tracker.snapshot()
	if len(calls) != 0 {
		t.Fatalf("unchanged tick: setter calls = %v, want none", calls)
	}
	if len(fetchFilters) != 1 || fetchFilters[0] != "label:a" {
		t.Fatalf("unchanged tick: fetch filters = %v, want [label:a]", fetchFilters)
	}

	// Changed filter: applied once, before that tick's fetch.
	setCfgFilter("label:b")
	o.handleTick(context.Background())
	calls, fetchFilters, _ = tracker.snapshot()
	if len(calls) != 1 || calls[0] != "label:b" {
		t.Fatalf("changed tick: setter calls = %v, want [label:b]", calls)
	}
	if fetchFilters[len(fetchFilters)-1] != "label:b" {
		t.Fatalf("changed tick: fetch saw %q, want label:b (applied before fetch)", fetchFilters[len(fetchFilters)-1])
	}

	// Same filter again: no further setter call.
	o.handleTick(context.Background())
	calls, _, _ = tracker.snapshot()
	if len(calls) != 1 {
		t.Fatalf("repeat tick: setter calls = %v, want still [label:b]", calls)
	}

	// Cleared filter: applied like any other change.
	setCfgFilter("")
	o.handleTick(context.Background())
	calls, fetchFilters, _ = tracker.snapshot()
	if len(calls) != 2 || calls[1] != "" {
		t.Fatalf("cleared tick: setter calls = %v, want [label:b ]", calls)
	}
	if fetchFilters[len(fetchFilters)-1] != "" {
		t.Fatalf("cleared tick: fetch saw %q, want cleared", fetchFilters[len(fetchFilters)-1])
	}
}

func TestApplyQueryFilterRejectedKeepsPreviousAndLogsNoValue(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	rejectErr := &domain.TrackerError{Kind: domain.ErrTrackerPayload, Message: "invalid filter SENTINEL_FILTER_VALUE"}
	tracker := &queryFilterRecordingTracker{mockTrackerAdapter: &mockTrackerAdapter{}, current: "label:a", setErr: rejectErr}
	o, wm := newQueryFilterOrchestrator(t, "label:a", tracker, logger)

	cfg := wm.Config()
	cfg.Tracker.QueryFilter = "label:SENTINEL_FILTER_VALUE"
	wm.setConfig(cfg)

	o.handleTick(context.Background())
	calls, fetchFilters, current := tracker.snapshot()
	if len(calls) != 1 || calls[0] != "label:SENTINEL_FILTER_VALUE" {
		t.Fatalf("rejected tick: setter calls = %v, want the new value offered once", calls)
	}
	if current != "label:a" {
		t.Fatalf("rejected tick: adapter filter = %q, want label:a kept", current)
	}
	if fetchFilters[len(fetchFilters)-1] != "label:a" {
		t.Fatalf("rejected tick: fetch saw %q, want label:a", fetchFilters[len(fetchFilters)-1])
	}

	// The same rejected value is not re-offered (or re-warned) next tick.
	o.handleTick(context.Background())
	calls, _, _ = tracker.snapshot()
	if len(calls) != 1 {
		t.Fatalf("repeat rejected tick: setter calls = %v, want still one attempt", calls)
	}

	out := buf.String()
	if strings.Contains(out, "SENTINEL_FILTER_VALUE") {
		t.Errorf("log output contains the rejected filter value:\n%s", out)
	}
	if !strings.Contains(out, "tracker query_filter rejected") {
		t.Errorf("log output = %q, want a query_filter rejection WARN", out)
	}
	if !strings.Contains(out, "tracker.query_filter") {
		t.Errorf("log output = %q, want the setting named", out)
	}

	// Reverting the offered value to the applied one clears the attempt
	// memo without a setter call.
	cfg = wm.Config()
	cfg.Tracker.QueryFilter = "label:a"
	wm.setConfig(cfg)
	o.handleTick(context.Background())
	calls, _, _ = tracker.snapshot()
	if len(calls) != 1 {
		t.Fatalf("reverted tick: setter calls = %v, want no new call", calls)
	}
}

// TestApplyQueryFilter_ReloadBeforeOrchestratorConstruction pins the boot
// window: the adapter was constructed with label:constructed, a reload
// then landed label:reloaded in the manager before the orchestrator was
// built, and the first tick must still push label:reloaded into the
// adapter the process actually serves from.
func TestApplyQueryFilter_ReloadBeforeOrchestratorConstruction(t *testing.T) {
	t.Parallel()

	tracker := &queryFilterRecordingTracker{mockTrackerAdapter: &mockTrackerAdapter{}, current: "label:constructed"}
	o, _ := newQueryFilterOrchestratorWithConstructed(t, "label:reloaded", "label:constructed", tracker, nil)

	o.handleTick(context.Background())
	calls, fetchFilters, current := tracker.snapshot()
	if len(calls) != 1 || calls[0] != "label:reloaded" {
		t.Fatalf("first tick: setter calls = %v, want [label:reloaded] (the adapter was built with label:constructed)", calls)
	}
	if current != "label:reloaded" {
		t.Fatalf("first tick: adapter filter = %q, want label:reloaded", current)
	}
	if len(fetchFilters) != 1 || fetchFilters[0] != "label:reloaded" {
		t.Fatalf("first tick: fetch filters = %v, want [label:reloaded]", fetchFilters)
	}
}

func TestValidateConfigForPromotion_QueryFilterGate(t *testing.T) {
	t.Parallel()

	cfgWithFilter := func(filter string) config.ServiceConfig {
		return config.ServiceConfig{Tracker: config.TrackerConfig{
			Kind:           "test-tracker",
			ActiveStates:   []string{"To Do"},
			TerminalStates: []string{"Done"},
			QueryFilter:    filter,
			Project:        "TEST",
		}}
	}
	metaWithDiag := func(diag registry.ValidationDiag) registry.TrackerMeta {
		return registry.TrackerMeta{
			ValidateTrackerConfig: func(registry.TrackerConfigFields) []registry.ValidationDiag {
				return []registry.ValidationDiag{diag}
			},
		}
	}

	t.Run("query_filter error blocks promotion", func(t *testing.T) {
		t.Parallel()
		// The adapter diagnostic quotes filter text (here the reserved
		// key name); the promotion error reaches runtime logs and the
		// health payload, so it must carry a fixed message instead and
		// keep the detail on the offline validate path.
		meta := metaWithDiag(registry.ValidationDiag{Severity: "error", Check: "tracker.query_filter.invalid", Message: `linear: tracker.query_filter must not contain a reserved key "state"`})
		err := ValidateConfigForPromotion(cfgWithFilter(`{"state": {}}`), meta)
		var cfgErr *config.ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("error = %v, want *config.ConfigError", err)
		}
		if cfgErr.Field != "tracker.query_filter" || cfgErr.Check != "tracker.query_filter.invalid" {
			t.Errorf("ConfigError = %+v, want field tracker.query_filter check tracker.query_filter.invalid", cfgErr)
		}
		if strings.Contains(err.Error(), `"state"`) {
			t.Errorf("error = %q, must not copy filter text from the adapter diagnostic", err.Error())
		}
		if !strings.Contains(cfgErr.Message, "tracker.query_filter") || !strings.Contains(cfgErr.Message, "sortie validate") {
			t.Errorf("message = %q, want the setting named and a pointer to sortie validate", cfgErr.Message)
		}
	})

	t.Run("query_filter warning does not block promotion", func(t *testing.T) {
		t.Parallel()
		meta := metaWithDiag(registry.ValidationDiag{Severity: "warning", Check: "tracker.query_filter.invalid", Message: "bad filter"})
		if err := ValidateConfigForPromotion(cfgWithFilter("bad"), meta); err != nil {
			t.Errorf("error = %v, want nil for warning severity", err)
		}
	})

	t.Run("other tracker errors do not block promotion", func(t *testing.T) {
		t.Parallel()
		meta := metaWithDiag(registry.ValidationDiag{Severity: "error", Check: "tracker.endpoint.invalid", Message: "bad endpoint"})
		if err := ValidateConfigForPromotion(cfgWithFilter("fine"), meta); err != nil {
			t.Errorf("error = %v, want nil (preflight reports it; promotion stays)", err)
		}
	})

	t.Run("no tracker validator passes", func(t *testing.T) {
		t.Parallel()
		if err := ValidateConfigForPromotion(cfgWithFilter("anything"), registry.TrackerMeta{}); err != nil {
			t.Errorf("error = %v, want nil", err)
		}
	})
}

// TestRunningSessionUnaffectedByNarrowedFilter pins the reload contract
// for in-flight work: reconciliation decides from direct by-ID state
// reads only, so an issue a narrower candidate filter would no longer
// return keeps its running session while its state stays active.
func TestRunningSessionUnaffectedByNarrowedFilter(t *testing.T) {
	t.Parallel()

	store := &mockReconcileStore{}
	tracker := &mockReconcileTracker{states: map[string]string{
		"ISSUE-1": "In Progress",
	}}
	params := defaultReconcileParams(t, store, tracker)
	params.StallTimeoutMS = 0

	state := NewState(5000, 4, 0, nil, AgentTotals{})
	cc := &cancelCounter{}
	state.Running["ISSUE-1"] = &RunningEntry{
		Identifier: "ISSUE-1-ident",
		StartedAt:  reconcileBaseTime,
		CancelFunc: cc.cancel,
	}
	state.Claimed["ISSUE-1"] = struct{}{}

	ReconcileRunningIssues(state, params)

	if cc.count != 0 {
		t.Errorf("CancelFunc calls = %d, want 0 (running session kept on active by-ID read)", cc.count)
	}
	if _, ok := state.Running["ISSUE-1"]; !ok {
		t.Error("Running[ISSUE-1] missing after reconcile, want the session kept")
	}
}

// TestPendingRetryUnaffectedByNarrowedFilter pins the same contract for
// queued retries: firing re-validates by direct fetch and state only
// (mockRetryTracker.FetchCandidateIssues panics if consulted), so a
// retry whose issue a narrower filter would exclude still dispatches.
func TestPendingRetryUnaffectedByNarrowedFilter(t *testing.T) {
	t.Parallel()

	store := &mockRetryStore{}
	tracker := &mockRetryTracker{fetchedIssue: candidateIssue("ISS-9", "PROJ-9", "To Do")}
	state := retryState(t, "ISS-9", "PROJ-9", 1)

	params := defaultRetryParams(t, store, tracker)
	dispatched := make(chan struct{}, 1)
	params.MakeWorkerFn = func(_, _, _, _, _, _ string, _ domain.AgentAdapter, _ AttemptSettings) WorkerFunc {
		return func(_ context.Context, _ domain.Issue, _ *int) {
			dispatched <- struct{}{}
		}
	}

	HandleRetryTimer(state, "ISS-9", params)
	waittest.Receive(t, dispatched, "retry worker dispatch")

	if _, ok := state.Running["ISS-9"]; !ok {
		t.Error("Running[ISS-9] missing after retry dispatch, want the retry dispatched")
	}
	if tracker.fetchCount != 1 {
		t.Errorf("FetchIssueByID calls = %d, want 1 (state re-validated by direct read)", tracker.fetchCount)
	}
}
