package orchestrator

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/prompt"
	"github.com/sortie-ai/sortie/internal/readiness"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/workspace"
)

const (
	originalBody = "ORIGINAL-BODY"
	refinedSpec  = "REFINED_SPEC\n## Acceptance criteria\n- the report lists the total\n## Files and areas\n- internal/report\n## Test plan\n- go test ./internal/report\n"
	openQuestion = "OPEN_QUESTION\n- which account owns the data\n"
)

type scriptScorer struct {
	mu       sync.Mutex
	verdicts []readiness.Verdict
	err      error
	calls    int
}

func (s *scriptScorer) Score(context.Context, readiness.Input, readiness.Settings) (readiness.Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return readiness.Report{}, s.err
	}
	verdict := readiness.VerdictNotReady
	if n := len(s.verdicts); n > 0 {
		i := s.calls - 1
		if i >= n {
			i = n - 1
		}
		verdict = s.verdicts[i]
	}
	return readiness.Report{
		Score:   1,
		Verdict: verdict,
		Criteria: []readiness.Criterion{{
			Name:  "acceptance",
			Grade: readiness.GradeFail,
			Gap:   "acceptance criteria",
		}},
	}, nil
}

func (s *scriptScorer) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type gateEnv struct {
	o       *Orchestrator
	store   *stubStore
	tracker *candidateTrackerAdapter
	issue   *domain.Issue
	scorer  *scriptScorer
	refine  *mockAgentAdapter
	lane    *mockAgentAdapter
	prompts []string
	root    string
}

func newGateEnv(t *testing.T, gate config.ReadinessGate, scorer *scriptScorer) *gateEnv {
	t.Helper()
	return newGateEnvWith(t, gate, scorer, config.HooksConfig{}, "")
}

// newGateEnvWith is newGateEnv with workflow hooks and a workflow path. A
// non-empty workflowPath is what turns MCP config generation on for a
// dispatch, so a test of a read-only session can see it stay off.
func newGateEnvWith(t *testing.T, gate config.ReadinessGate, scorer *scriptScorer, hooks config.HooksConfig, workflowPath string) *gateEnv {
	t.Helper()
	issue := &domain.Issue{
		ID:          "iss-dsh",
		Identifier:  "DSH-1",
		Title:       "Add the report",
		Description: originalBody,
		State:       "To Do",
		Labels:      []string{"lane:dsh"},
	}
	env := &gateEnv{issue: issue, scorer: scorer, store: &stubStore{}, root: t.TempDir()}
	env.refine = &mockAgentAdapter{runTurnFn: func(_ context.Context, _ domain.Session, params domain.RunTurnParams) (domain.TurnResult, error) {
		env.prompts = append(env.prompts, params.Prompt)
		return domain.TurnResult{SessionID: "sess-refine", ExitReason: domain.EventTurnCompleted, Output: refinedSpec, Usage: domain.TokenUsage{TotalTokens: 40, InputTokens: 25, OutputTokens: 15}, UsageMeasured: true}, nil
	}}
	env.lane = &mockAgentAdapter{runTurnFn: func(_ context.Context, _ domain.Session, params domain.RunTurnParams) (domain.TurnResult, error) {
		env.prompts = append(env.prompts, params.Prompt)
		return domain.TurnResult{SessionID: "sess-lane", ExitReason: domain.EventTurnCompleted}, nil
	}}
	env.tracker = &candidateTrackerAdapter{
		mockTrackerAdapter: &mockTrackerAdapter{},
		fetchCandidatesFn: func(context.Context) ([]domain.Issue, error) {
			return []domain.Issue{*env.issue}, nil
		},
	}
	cfg := config.ServiceConfig{
		Tracker: config.TrackerConfig{
			Kind:           "mock",
			ActiveStates:   []string{"To Do"},
			TerminalStates: []string{"Done"},
		},
		Polling:   config.PollingConfig{IntervalMS: 1000},
		Agent:     config.AgentConfig{Kind: "mock", MaxConcurrentAgents: 5},
		Workspace: config.WorkspaceConfig{Root: env.root},
		Dispatch: config.DispatchConfig{Rules: []config.DispatchRule{
			{Name: "dsh", Match: config.DispatchMatch{Labels: []string{"lane:dsh"}}, Selection: config.DispatchSelection{AgentKind: "mock"}},
			{Name: "other", Match: config.DispatchMatch{Labels: []string{"lane:other"}}, Selection: config.DispatchSelection{AgentKind: "mock"}},
		}},
		Readiness: config.DefaultReadinessConfig(),
		Hooks:     hooks,
	}
	cfg.Readiness.Gate = gate
	tmpl := mustParseTemplate(t, "work on {{ .issue.title }}")
	pf := passingPreflightRegistries()
	pf.ReloadWorkflow = func() error { return nil }
	pf.ConfigFunc = func() config.ServiceConfig { return cfg }
	env.o = NewOrchestrator(OrchestratorParams{
		State:          NewState(1000, 5, 0, nil, AgentTotals{}),
		Logger:         discardLogger(),
		TrackerAdapter: env.tracker,
		AgentAdapter:   env.lane,
		AgentAdapterByKind: func(kind string) (domain.AgentAdapter, error) {
			switch kind {
			case "mock":
				return env.lane, nil
			case "refine":
				return env.refine, nil
			default:
				return nil, errUnknownKind(kind)
			}
		},
		WorkflowManager: &stubWorkflowManager{config: cfg, template: tmpl, absPath: workflowPath},
		Store:           env.store,
		PreflightParams: pf,
	})
	env.o.readinessScorer = scorer
	return env
}

type kindError string

func (e kindError) Error() string { return string(e) }

func errUnknownKind(kind string) error { return kindError("unknown kind " + kind) }

func armedGate() config.ReadinessGate {
	return config.ReadinessGate{
		Enabled:   true,
		Lanes:     []string{"lane:dsh"},
		Trigger:   config.GateTriggerNotReady,
		ParkLabel: config.DefaultParkLabel,
		RefineAgent: config.RefineAgentConfig{
			Kind: "refine", Model: "strong-model", MaxTurns: 1, MaxCostUSD: 2,
		},
	}
}

func (e *gateEnv) tick(t *testing.T) {
	t.Helper()
	e.o.handleTick(context.Background())
}

func (e *gateEnv) finish(t *testing.T) WorkerResult {
	t.Helper()
	e.o.state.WorkerWg.Wait()
	select {
	case result := <-e.o.workerExitCh:
		e.o.handleWorkerExit(context.Background(), result)
		e.o.state.TrackerOpsWg.Wait()
		return result
	default:
		t.Fatal("worker produced no exit")
		return WorkerResult{}
	}
}

func (e *gateEnv) running() *RunningEntry {
	return e.o.state.Running[e.issue.ID]
}

func (e *gateEnv) record() (storage.RefinementRecord, bool) {
	rec, ok, err := e.store.GetRefinement(context.Background(), e.issue.ID)
	if err != nil {
		panic(err)
	}
	return rec, ok
}

func (e *gateEnv) comments() []string {
	e.tracker.commentMu.Lock()
	defer e.tracker.commentMu.Unlock()
	out := make([]string, len(e.tracker.commentCalls))
	for i, call := range e.tracker.commentCalls {
		out[i] = call.Text
	}
	return out
}

func (e *gateEnv) labels() []string {
	e.tracker.commentMu.Lock()
	defer e.tracker.commentMu.Unlock()
	out := make([]string, len(e.tracker.labelCalls))
	for i, call := range e.tracker.labelCalls {
		out[i] = call.Label
	}
	return out
}

func TestRefinementGateOffIsANoOp(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, config.DefaultReadinessGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	env.tick(t)
	entry := env.running()
	if entry == nil || entry.AgentKind != "mock" || entry.JobKind != "" {
		t.Fatalf("running = %+v, want the lane agent and no refinement", entry)
	}
	if _, ok := env.record(); ok {
		t.Fatal("gate off wrote a refinement record")
	}
	env.finish(t)
	if env.issue.Description != originalBody {
		t.Fatalf("description = %q", env.issue.Description)
	}
}

func TestRefinementGateLeavesOtherLanesAlone(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	env.issue.Labels = []string{"lane:other"}
	env.tick(t)
	entry := env.running()
	if entry == nil || entry.RuleName != "other" || entry.JobKind != "" {
		t.Fatalf("running = %+v, want the other lane and no refinement", entry)
	}
	if _, ok := env.record(); ok {
		t.Fatal("a non-dsh lane wrote a refinement record")
	}
	env.finish(t)
}

func TestRefinementGateRefinesThenDispatches(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictReady, readiness.VerdictReady}})
	env.tick(t)
	entry := env.running()
	if entry == nil || entry.JobKind != storage.SpecRefineJobKind || entry.AgentKind != "refine" {
		t.Fatalf("running = %+v, want one refinement session", entry)
	}
	if env.issue.Description != originalBody {
		t.Fatalf("description changed to %q", env.issue.Description)
	}
	result := env.finish(t)
	if result.ExitKind != WorkerExitNormal {
		t.Fatalf("refinement exit = %s %v", result.ExitKind, result.Error)
	}
	rec, ok := env.record()
	if !ok || rec.Status != storage.RefinementRefined || !strings.Contains(rec.Spec, readiness.RefinedHeading) {
		t.Fatalf("record = %+v", rec)
	}
	if len(env.labels()) != 0 {
		t.Fatalf("labels = %v, want none when the spec scores ready", env.labels())
	}
	var sawSpec, sawBody bool
	for _, text := range env.comments() {
		if strings.Contains(text, readiness.RefinedMarker) && strings.Contains(text, readiness.RefinedHeading) {
			sawSpec = true
		}
		if text == originalBody {
			t.Fatal("a comment replaced the original body")
		}
	}
	if !sawSpec {
		t.Fatalf("comments = %v, want the refined spec", env.comments())
	}
	if len(env.prompts) == 0 || !strings.Contains(env.prompts[0], originalBody) {
		t.Fatalf("refinement prompt = %q, want the original body", env.prompts)
	}
	if len(env.store.runHistories) != 1 || env.store.runHistories[0].JobKind != storage.SpecRefineJobKind {
		t.Fatalf("run history = %+v, want one refinement run", env.store.runHistories)
	}

	env.tick(t)
	lane := env.running()
	if lane == nil || lane.AgentKind != "mock" || lane.JobKind != "" {
		t.Fatalf("second dispatch = %+v, want the lane agent and no second refinement", lane)
	}
	env.finish(t)
	after, _ := env.record()
	if after.Status != storage.RefinementRefined {
		t.Fatalf("status after the lane dispatch = %s, want the one pass kept", after.Status)
	}
	sawBody = strings.Contains(strings.Join(env.prompts, "\n"), readiness.RefinedMarker)
	if !sawBody {
		t.Fatal("the lane prompt did not include the refined spec")
	}
}

func TestRefinementGateScratchThenCodingDispatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hooks use a POSIX shell and git")
	}
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictReady, readiness.VerdictReady}})
	wm := env.o.workflowManager.(*stubWorkflowManager)
	wm.mu.Lock()
	wm.config.Tracker.HandoffState = "Human Review"
	wm.config.Tracker.HandoffEvidence = config.HandoffEvidenceStrict
	wm.config.Agent.MaxConsecutiveAbsences = 3
	wm.config.Hooks.TimeoutMS = 15000
	wm.config.Hooks.AfterCreate = "git init -q && git config commit.gpgsign false && git config user.email test@example.com && git config user.name Test && git commit --allow-empty -m initial"
	wm.config.Hooks.BeforeRun = "git rev-parse --is-inside-work-tree"
	root := wm.config.Workspace.Root
	wm.mu.Unlock()

	var logs bytes.Buffer
	env.o.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	env.tick(t)
	env.store.mu.Lock()
	queriesBeforeExit := env.store.absenceQueryCalls
	env.store.mu.Unlock()

	env.o.state.WorkerWg.Wait()
	refine := env.finish(t)
	if refine.ExitKind != WorkerExitNormal {
		t.Fatalf("refinement exit = %s %v", refine.ExitKind, refine.Error)
	}
	env.store.mu.Lock()
	queriesAfterExit := env.store.absenceQueryCalls
	env.store.mu.Unlock()
	if queriesAfterExit != queriesBeforeExit {
		t.Errorf("absence queries = %d after refinement exit, want %d", queriesAfterExit, queriesBeforeExit)
	}
	if strings.Contains(logs.String(), "handoff withheld by evidence policy") || strings.Contains(logs.String(), "handoff evidence") {
		t.Errorf("refinement logged an evidence-policy decision\nlogs: %s", logs.String())
	}
	if len(env.store.runHistories) != 1 || env.store.runHistories[0].JobKind != storage.SpecRefineJobKind {
		t.Fatalf("run history = %+v, want one refinement run", env.store.runHistories)
	}
	if env.store.runHistories[0].Status != "succeeded" || env.store.runHistories[0].Error != nil {
		t.Fatalf("refinement run = status %q error %v, want succeeded with no error", env.store.runHistories[0].Status, env.store.runHistories[0].Error)
	}

	coding := filepath.Join(root, "DSH-1")
	if _, err := os.Stat(coding); !os.IsNotExist(err) {
		t.Fatalf("coding workspace stat = %v, want the refinement session not to create it", err)
	}
	if !strings.Contains(refine.WorkspacePath, string(filepath.Separator)+workspace.RefineScratchDir+string(filepath.Separator)) {
		t.Fatalf("refinement workspace = %q, want a scratch under %s", refine.WorkspacePath, workspace.RefineScratchDir)
	}
	if _, err := os.Stat(refine.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("refinement scratch stat = %v, want it removed", err)
	}

	env.tick(t)
	lane := env.running()
	if lane == nil || lane.JobKind != "" {
		t.Fatalf("second dispatch = %+v, want the lane agent", lane)
	}
	codingResult := env.finish(t)
	if codingResult.ExitKind != WorkerExitNormal {
		t.Fatalf("coding exit = %s %v, want after_create and before_run to succeed", codingResult.ExitKind, codingResult.Error)
	}
	if codingResult.WorkspacePath != coding {
		resolved, err := filepath.EvalSymlinks(coding)
		if err != nil || codingResult.WorkspacePath != resolved {
			t.Fatalf("coding workspace = %q, want %q", codingResult.WorkspacePath, coding)
		}
	}
	if _, err := os.Stat(filepath.Join(codingResult.WorkspacePath, ".git")); err != nil {
		t.Fatalf("coding checkout: %v", err)
	}
}

func TestRefinementGateParksWhenStillNotReady(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	env.tick(t)
	env.finish(t)
	rec, _ := env.record()
	if rec.Status != storage.RefinementParked {
		t.Fatalf("status = %s, want parked", rec.Status)
	}
	if !slices.Contains(env.labels(), config.DefaultParkLabel) {
		t.Fatalf("labels = %v", env.labels())
	}
	if !commentHas(env.comments(), readiness.ParkMarker) {
		t.Fatalf("comments = %v, want a park comment", env.comments())
	}
	env.issue.Labels = append(env.issue.Labels, config.DefaultParkLabel)
	before := env.scorer.Calls()
	env.tick(t)
	if env.running() != nil {
		t.Fatal("a parked issue dispatched")
	}
	if env.scorer.Calls() != before {
		t.Fatal("a parked issue was scored again")
	}
}

func TestRefinementGateParksAnOpenQuestion(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictReady}})
	env.refine.runTurnFn = func(context.Context, domain.Session, domain.RunTurnParams) (domain.TurnResult, error) {
		return domain.TurnResult{SessionID: "sess-refine", ExitReason: domain.EventTurnCompleted, Output: openQuestion}, nil
	}
	env.tick(t)
	env.finish(t)
	rec, _ := env.record()
	if rec.Status != storage.RefinementOpenQuestion || !strings.Contains(rec.Detail, "which account owns the data") {
		t.Fatalf("record = %+v", rec)
	}
	if !slices.Contains(env.labels(), config.DefaultParkLabel) || !commentHas(env.comments(), "which account owns the data") {
		t.Fatalf("labels %v comments %v", env.labels(), env.comments())
	}
}

func TestRefinementGateFailureParks(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	env.refine.runTurnFn = func(context.Context, domain.Session, domain.RunTurnParams) (domain.TurnResult, error) {
		return domain.TurnResult{SessionID: "sess-refine", ExitReason: domain.EventTurnCompleted, Output: "I redesigned it."}, nil
	}
	env.tick(t)
	env.finish(t)
	rec, _ := env.record()
	if rec.Status != storage.RefinementFailed || !slices.Contains(env.labels(), config.DefaultParkLabel) {
		t.Fatalf("record = %+v labels %v", rec, env.labels())
	}
	env.issue.Labels = append(env.issue.Labels, config.DefaultParkLabel)
	env.tick(t)
	if env.running() != nil {
		t.Fatal("a failed pass refined again")
	}
}

func TestRefinementGateOnePassSurvivesRestart(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	if err := env.store.PutRefinement(context.Background(), storage.RefinementRecord{
		IssueID: env.issue.ID, Status: storage.RefinementStarted, UpdatedAt: "2026-12-07T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	env.tick(t)
	if env.running() != nil {
		t.Fatal("a restarted started pass dispatched again")
	}
	rec, _ := env.record()
	if rec.Status != storage.RefinementFailed || !slices.Contains(env.labels(), config.DefaultParkLabel) {
		t.Fatalf("record = %+v labels %v", rec, env.labels())
	}
}

func TestRefinementGateRemovedLabelRescoresWithoutASecondPass(t *testing.T) {
	t.Parallel()

	t.Run("ready dispatches the lane", func(t *testing.T) {
		t.Parallel()
		env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictReady}})
		if err := env.store.PutRefinement(context.Background(), storage.RefinementRecord{
			IssueID: env.issue.ID, Status: storage.RefinementRefined,
			Spec: readiness.RenderSpecComment("## Acceptance criteria\n- done"), UpdatedAt: "2026-12-07T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		env.tick(t)
		entry := env.running()
		if entry == nil || entry.AgentKind != "mock" || entry.JobKind != "" {
			t.Fatalf("running = %+v, want the lane agent", entry)
		}
		env.finish(t)
		rec, _ := env.record()
		if rec.Status != storage.RefinementRefined {
			t.Fatalf("status = %s, want the original pass kept", rec.Status)
		}
	})

	t.Run("still not ready parks again", func(t *testing.T) {
		t.Parallel()
		env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
		if err := env.store.PutRefinement(context.Background(), storage.RefinementRecord{
			IssueID: env.issue.ID, Status: storage.RefinementRefined, UpdatedAt: "2026-12-07T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		env.tick(t)
		if env.running() != nil {
			t.Fatal("a still not-ready issue started a second refinement")
		}
		rec, _ := env.record()
		if rec.Status != storage.RefinementParked || !slices.Contains(env.labels(), config.DefaultParkLabel) {
			t.Fatalf("record = %+v labels %v", rec, env.labels())
		}
	})
}

func TestRefinementGateReleaseSkipsTheGate(t *testing.T) {
	t.Parallel()

	for _, status := range []string{storage.RefinementParked, storage.RefinementOpenQuestion, storage.RefinementFailed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
			metrics := &spyMetrics{}
			var logs bytes.Buffer
			env.o.metrics = metrics
			env.o.logger = slog.New(slog.NewTextHandler(&logs, nil))
			if err := env.store.PutRefinement(context.Background(), storage.RefinementRecord{
				IssueID: env.issue.ID, Status: status, Detail: "still open", UpdatedAt: "2026-12-07T00:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}
			env.tick(t)
			entry := env.running()
			if entry == nil || entry.JobKind != "" || entry.AgentKind != "mock" {
				t.Fatalf("running = %+v, want the lane agent", entry)
			}
			rec, _ := env.record()
			if rec.Status != storage.RefinementReleased {
				t.Fatalf("status = %s, want released", rec.Status)
			}
			env.o.state.TrackerOpsWg.Wait()
			if env.scorer.Calls() == 0 {
				t.Fatal("a released issue was not scored")
			}
			if !commentHas(env.comments(), "Report only.") {
				t.Fatalf("comments = %v, want a report-only readiness comment", env.comments())
			}
			if slices.Contains(env.labels(), config.DefaultParkLabel) {
				t.Fatalf("labels = %v, want the park label left off", env.labels())
			}
			if got := metrics.refinements; len(got) != 1 || got[0] != "released" {
				t.Fatalf("refinement metrics = %v, want [released]", got)
			}
			env.finish(t)
			if !strings.Contains(logs.String(), "refinement park released") {
				t.Fatalf("logs = %s, want a release record", logs.String())
			}
			before := len(metrics.refinements)
			cfg := env.o.workflowManager.Config()
			plan := env.o.planRefinement(context.Background(), *env.issue, DispatchResolution{RuleName: "dsh", AgentKind: "mock"}, cfg, env.o.logger)
			if plan.Action != refineNone {
				t.Fatalf("plan after release = %d, want the gate skipped", plan.Action)
			}
			if len(metrics.refinements) != before {
				t.Fatalf("refinement metrics = %v, want no second release count", metrics.refinements)
			}
			rec, _ = env.record()
			if rec.Status != storage.RefinementReleased {
				t.Fatalf("status after the second check = %s, want released", rec.Status)
			}
		})
	}
}

func TestRefinementGateRespectsTheSessionCap(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	cfg := env.o.workflowManager.Config()
	cfg.Agent.MaxSessions = 1
	env.o.workflowManager.(*stubWorkflowManager).config = cfg
	env.store.budgetExhaustedIDs = map[string]int{env.issue.ID: 1}
	env.tick(t)
	if env.running() != nil {
		t.Fatal("an exhausted issue started a refinement")
	}
	if _, ok := env.record(); ok {
		t.Fatal("an exhausted issue consumed the refinement pass")
	}
}

func TestRefinementGateStripsBranchHistory(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictReady, readiness.VerdictReady}})
	env.refine.runTurnFn = func(_ context.Context, _ domain.Session, params domain.RunTurnParams) (domain.TurnResult, error) {
		env.prompts = append(env.prompts, params.Prompt)
		out := "REFINED_SPEC\n## Acceptance criteria\n- the report lists the total\n## Files and areas\n- internal/report\n- rebase on the latest origin/main\n## Test plan\n- go test ./internal/report\n"
		return domain.TurnResult{SessionID: "sess-refine", ExitReason: domain.EventTurnCompleted, Output: out, Usage: domain.TokenUsage{TotalTokens: 40, InputTokens: 25, OutputTokens: 15}, UsageMeasured: true}, nil
	}
	var logs bytes.Buffer
	env.o.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	metrics := &spyMetrics{}
	env.o.metrics = metrics

	env.tick(t)
	env.finish(t)
	if len(env.prompts) == 0 || !strings.Contains(env.prompts[0], "merge origin/main into the branch") {
		t.Fatalf("refinement prompt = %q", env.prompts)
	}

	rec, ok := env.record()
	if !ok {
		t.Fatal("no refinement record")
	}
	for _, text := range append([]string{rec.Spec}, env.comments()...) {
		if strings.Contains(strings.ToLower(text), "rebase on the latest origin/main") {
			t.Fatalf("instruction kept: %s", text)
		}
	}
	if !strings.Contains(rec.Spec, readiness.RemovedHistoryNote) || !commentHas(env.comments(), readiness.RemovedHistoryNote) {
		t.Fatalf("note missing from record %q comments %v", rec.Spec, env.comments())
	}
	if !strings.Contains(logs.String(), "refinement output sanitized") || !strings.Contains(logs.String(), "count=1") {
		t.Fatalf("log = %s", logs.String())
	}
	metrics.mu.Lock()
	gotN := metrics.refinementSanitized
	metrics.mu.Unlock()
	if gotN != 1 {
		t.Fatalf("sanitized count = %d, want 1", gotN)
	}

	env.tick(t)
	env.finish(t)
	lane := env.prompts[len(env.prompts)-1]
	if strings.Contains(strings.ToLower(lane), "rebase on the latest origin/main") || !strings.Contains(lane, readiness.RemovedHistoryNote) {
		t.Fatalf("lane prompt = %s", lane)
	}
}

func TestAppendRefinedSpec(t *testing.T) {
	t.Parallel()

	spec := readiness.RenderSpecComment("body")
	if !strings.Contains(appendRefinedSpec("prompt", spec, "main"), readiness.RefinedMarker) {
		t.Fatal("spec was not appended")
	}
	if strings.Count(appendRefinedSpec("prompt\n"+spec, spec, "main"), readiness.RefinedMarker) != 1 {
		t.Fatal("spec was appended twice")
	}
	dirty := readiness.RenderSpecComment("## Acceptance criteria\n- rebase on the latest origin/main\n")
	cleaned := appendRefinedSpec("prompt", dirty, "main")
	if strings.Contains(strings.ToLower(cleaned), "rebase on the latest origin/main") || !strings.Contains(cleaned, readiness.RemovedHistoryNote) {
		t.Fatalf("appended spec = %s", cleaned)
	}
}

func TestTargetBranchInvalidDeclarationHoldsBeforeHooks(t *testing.T) {
	t.Parallel()

	gate := armedGate()
	gate.TargetBranchFromIssueBody = true
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	env.issue.Description = "body\nTarget branch: epic/x;rm\n"
	markerDir := t.TempDir()
	wm := env.o.workflowManager.(*stubWorkflowManager)
	wm.mu.Lock()
	wm.config.Hooks.TimeoutMS = 5000
	wm.config.Hooks.AfterCreate = "touch " + filepath.Join(markerDir, "after_create")
	wm.config.Hooks.BeforeRun = "touch " + filepath.Join(markerDir, "before_run")
	wm.mu.Unlock()

	env.tick(t)
	if entry := env.running(); entry != nil {
		t.Fatalf("running = %+v, want no dispatch for an invalid declaration", entry)
	}
	if _, ok := env.record(); ok {
		t.Fatal("invalid declaration consumed a refinement pass")
	}
	if len(env.prompts) != 0 {
		t.Fatalf("prompts = %q, want no session", env.prompts)
	}
	for _, marker := range []string{"after_create", "before_run"} {
		if _, err := os.Stat(filepath.Join(markerDir, marker)); !os.IsNotExist(err) {
			t.Errorf("hook marker %q exists (stat err %v), want no hook run", marker, err)
		}
	}
}

func TestTargetBranchDeclarationIgnoredWhenSettingOff(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, config.DefaultReadinessGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	env.issue.Description = "body\nTarget branch: epic/x;rm\n"
	env.tick(t)
	entry := env.running()
	if entry == nil || entry.AgentKind != "mock" {
		t.Fatalf("running = %+v, want the lane agent (declaration ignored)", entry)
	}
	env.finish(t)
}

func TestTargetBranchDeclaredReachesRefinementAndCodingHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hooks use a POSIX shell")
	}
	t.Parallel()

	gate := armedGate()
	gate.TargetBranchFromIssueBody = true
	gate.BaseBranch = "main"
	gate.RefineCheckout = true
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictReady, readiness.VerdictReady}})
	env.issue.Description = originalBody + "\n\nTarget branch: epic/DSH-1\n"
	outDir := t.TempDir()
	refineEnvOut := filepath.Join(outDir, "refine-target.txt")
	codingEnvOut := filepath.Join(outDir, "coding-target.txt")
	wm := env.o.workflowManager.(*stubWorkflowManager)
	wm.mu.Lock()
	wm.config.Hooks.TimeoutMS = 5000
	wm.config.Hooks.AfterCreate = "mkdir -p src && printf \"%s\" \"$SORTIE_TARGET_BRANCH\" > " + refineEnvOut
	wm.config.Hooks.BeforeRun = "printf \"%s\" \"$SORTIE_TARGET_BRANCH\" > " + codingEnvOut
	wm.mu.Unlock()

	env.tick(t)
	entry := env.running()
	if entry == nil || entry.JobKind != storage.SpecRefineJobKind {
		t.Fatalf("running = %+v, want a refinement session", entry)
	}
	env.finish(t)
	if data, err := os.ReadFile(refineEnvOut); err != nil || string(data) != "epic/DSH-1" {
		t.Fatalf("refinement hook target = %q (err %v), want epic/DSH-1", data, err)
	}
	if len(env.prompts) == 0 || !strings.Contains(env.prompts[0], "cut from epic/DSH-1") || !strings.Contains(env.prompts[0], "merge origin/epic/DSH-1 into the branch") {
		t.Fatalf("refinement prompt does not name the declared branch:\n%v", env.prompts)
	}

	env.tick(t)
	lane := env.running()
	if lane == nil || lane.AgentKind != "mock" {
		t.Fatalf("second dispatch = %+v, want the lane agent", lane)
	}
	env.finish(t)
	if data, err := os.ReadFile(codingEnvOut); err != nil || string(data) != "epic/DSH-1" {
		t.Fatalf("coding hook target = %q (err %v), want epic/DSH-1", data, err)
	}
}

func commentHas(comments []string, fragment string) bool {
	for _, text := range comments {
		if strings.Contains(text, fragment) {
			return true
		}
	}
	return false
}

func (e *gateEnv) seedRun(t *testing.T, jobKind, status string) {
	t.Helper()
	if _, err := e.store.AppendRunHistory(context.Background(), storage.RunHistory{
		IssueID: e.issue.ID, Identifier: e.issue.Identifier, JobKind: jobKind, Status: status,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRefinementGateSkipsAResumedIssueWithACodingRun(t *testing.T) {
	t.Parallel()

	t.Run("refined spec is kept and nothing is scored or parked", func(t *testing.T) {
		t.Parallel()
		env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
		if err := env.store.PutRefinement(context.Background(), storage.RefinementRecord{
			IssueID: env.issue.ID, Status: storage.RefinementRefined,
			Spec: readiness.RenderSpecComment("## Acceptance criteria\n- done"), UpdatedAt: "2026-12-07T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		env.seedRun(t, "", "succeeded")
		env.tick(t)
		entry := env.running()
		if entry == nil || entry.AgentKind != "mock" || entry.JobKind != "" {
			t.Fatalf("running = %+v, want the lane agent", entry)
		}
		env.finish(t)
		if got := env.scorer.Calls(); got != 0 {
			t.Fatalf("scorer calls = %d, want none for a resumed issue", got)
		}
		if slices.Contains(env.labels(), config.DefaultParkLabel) {
			t.Fatalf("labels = %v, want the park label left off", env.labels())
		}
		rec, _ := env.record()
		if rec.Status != storage.RefinementRefined {
			t.Fatalf("status = %s, want the refined record kept", rec.Status)
		}
		if !strings.Contains(strings.Join(env.prompts, "\n"), readiness.RefinedMarker) {
			t.Fatalf("prompts = %q, want the saved refined spec", env.prompts)
		}
	})

	t.Run("no refinement record", func(t *testing.T) {
		t.Parallel()
		env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
		env.seedRun(t, "", "succeeded")
		env.tick(t)
		entry := env.running()
		if entry == nil || entry.AgentKind != "mock" || entry.JobKind != "" {
			t.Fatalf("running = %+v, want the lane agent and no refinement", entry)
		}
		env.finish(t)
		if got := env.scorer.Calls(); got != 0 {
			t.Fatalf("scorer calls = %d, want none for a resumed issue", got)
		}
		if _, ok := env.record(); ok {
			t.Fatal("a refinement record was written for a resumed issue")
		}
		if len(env.labels()) != 0 {
			t.Fatalf("labels = %v, want none", env.labels())
		}
	})

	t.Run("a refinement run alone still goes through the gate", func(t *testing.T) {
		t.Parallel()
		env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
		if err := env.store.PutRefinement(context.Background(), storage.RefinementRecord{
			IssueID: env.issue.ID, Status: storage.RefinementRefined, UpdatedAt: "2026-12-07T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		env.seedRun(t, jobKindRefinement, "succeeded")
		env.tick(t)
		if env.running() != nil {
			t.Fatal("a still not-ready issue dispatched after only a refinement run")
		}
		rec, _ := env.record()
		if rec.Status != storage.RefinementParked || !slices.Contains(env.labels(), config.DefaultParkLabel) {
			t.Fatalf("record = %+v labels %v, want parked", rec, env.labels())
		}
		if env.scorer.Calls() == 0 {
			t.Fatal("the post-refinement score did not run")
		}
	})

	t.Run("CI verdict rows are not coding runs", func(t *testing.T) {
		t.Parallel()
		env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
		if err := env.store.PutRefinement(context.Background(), storage.RefinementRecord{
			IssueID: env.issue.ID, Status: storage.RefinementRefined, UpdatedAt: "2026-12-07T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		env.seedRun(t, "", "ci_failed")
		env.seedRun(t, "", "usage_limited")
		env.seedRun(t, "", "provider_transient")
		env.tick(t)
		if env.running() != nil || env.scorer.Calls() == 0 {
			t.Fatalf("running = %+v scorer calls = %d, want the gate to score and park", env.running(), env.scorer.Calls())
		}
	})
}

func TestHasCodingRunPagesThroughRefinementRows(t *testing.T) {
	t.Parallel()
	env := newGateEnv(t, armedGate(), &scriptScorer{})
	env.seedRun(t, "", "succeeded")
	for range 60 {
		env.seedRun(t, jobKindRefinement, "succeeded")
	}
	got, err := env.o.hasCodingRun(context.Background(), env.issue.ID)
	if err != nil || !got {
		t.Fatalf("hasCodingRun = %v, %v, want true past the first page", got, err)
	}
	other, err := env.o.hasCodingRun(context.Background(), "other-issue")
	if err != nil || other {
		t.Fatalf("hasCodingRun(other) = %v, %v, want false", other, err)
	}
}

// RefineAgent.MaxTurns bounds the agent CLI's internal tool steps, not
// Sortie's outer worker loop. A read-only refinement session answers in one
// outer turn, so the loop must stop after it even when MaxTurns is 25.
func TestRefinementRunsASingleOuterTurn(t *testing.T) {
	t.Parallel()

	gate := armedGate()
	gate.RefineAgent.MaxTurns = 25

	planEnv := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	cfg := planEnv.o.workflowManager.Config()
	plan := planEnv.o.planRefinement(context.Background(), *planEnv.issue, DispatchResolution{RuleName: "dsh", AgentKind: "mock"}, cfg, planEnv.o.logger)
	if plan.Action != refineSession || plan.Override == nil {
		t.Fatalf("plan = %+v, want a refinement session", plan)
	}
	if plan.Override.MaxTurns != 1 {
		t.Errorf("outer MaxTurns = %d, want 1", plan.Override.MaxTurns)
	}
	if got := plan.Settings.Settings.Passthrough["max_turns"]; got != 25 {
		t.Errorf("agent CLI max_turns = %v, want 25", got)
	}

	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictReady}})
	var mu sync.Mutex
	turns := 0
	env.refine.runTurnFn = func(context.Context, domain.Session, domain.RunTurnParams) (domain.TurnResult, error) {
		mu.Lock()
		turns++
		mu.Unlock()
		return domain.TurnResult{SessionID: "sess-refine", ExitReason: domain.EventTurnCompleted, Output: openQuestion}, nil
	}
	env.tick(t)
	if entry := env.running(); entry == nil || entry.JobKind != storage.SpecRefineJobKind {
		t.Fatalf("running = %+v, want a refinement session", entry)
	}
	result := env.finish(t)
	if result.ExitKind != WorkerExitNormal {
		t.Fatalf("refinement exit = %s %v", result.ExitKind, result.Error)
	}
	mu.Lock()
	got := turns
	mu.Unlock()
	if got != 1 {
		t.Fatalf("refinement RunTurn calls = %d, want exactly 1", got)
	}
	if result.TurnsCompleted != 1 {
		t.Errorf("turns completed = %d, want 1", result.TurnsCompleted)
	}
	rec, _ := env.record()
	if rec.Status != storage.RefinementOpenQuestion {
		t.Fatalf("record = %+v, want open question", rec)
	}
}

func TestTargetBranchRecordIgnoredWhenSettingOff(t *testing.T) {
	t.Parallel()
	env := newGateEnv(t, config.DefaultReadinessGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictReady}})
	seeded, err := workspace.Prepare(context.Background(), workspace.PrepareParams{
		Root: env.root, Identifier: "DSH-1", IssueID: "iss-dsh", Attempt: 1,
		AfterCreate:          "mkdir -p src && echo x > src/file.go",
		HookTimeoutMS:        5000,
		TargetBranch:         "epic/OLD",
		EnforceTargetBranch:  true,
		ConfiguredBaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("seed Prepare: %v", err)
	}

	env.tick(t)
	entry := env.running()
	if entry == nil || entry.AgentKind != "mock" {
		t.Fatalf("running = %+v, want the lane agent (record must not strand the workspace while the setting is off)", entry)
	}
	result := env.finish(t)
	if result.ExitKind != WorkerExitNormal {
		t.Fatalf("exit = %s %v, want normal", result.ExitKind, result.Error)
	}
	if got := workspace.TargetBranchRecord(seeded.Path); got != "epic/OLD" {
		t.Errorf("record = %q, want epic/OLD preserved untouched while off", got)
	}
}

// TestTargetBranchRecordOnOffOnStaleRecordBlocksWrongBranch verifies
// the on-off-on cycle: a record written while the setting was on is
// ignored while off, and enforced again when the setting returns, so
// a stale record cannot permit a wrong branch.
func TestTargetBranchRecordOnOffOnStaleRecordBlocksWrongBranch(t *testing.T) {
	t.Parallel()
	gate := armedGate()
	gate.TargetBranchFromIssueBody = true
	gate.BaseBranch = "main"
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictReady, readiness.VerdictReady, readiness.VerdictReady}})
	env.issue.Description = "body\nTarget branch: epic/NEW-1\n"
	seeded, err := workspace.Prepare(context.Background(), workspace.PrepareParams{
		Root: env.root, Identifier: "DSH-1", IssueID: "iss-dsh", Attempt: 1,
		AfterCreate:          "mkdir -p src && echo x > src/file.go",
		HookTimeoutMS:        5000,
		TargetBranch:         "epic/OLD",
		EnforceTargetBranch:  true,
		ConfiguredBaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("seed Prepare: %v", err)
	}
	wm := env.o.workflowManager.(*stubWorkflowManager)
	setEnforced := func(on bool) {
		wm.mu.Lock()
		wm.config.Readiness.Gate.TargetBranchFromIssueBody = on
		wm.mu.Unlock()
	}

	// The error exit claims the issue for a retry; clear that between
	// phases so the next tick polls the issue again.
	resetClaim := func() {
		delete(env.o.state.Claimed, env.issue.ID)
		if err := env.store.DeleteRetryEntry(context.Background(), env.issue.ID); err != nil {
			t.Fatal(err)
		}
	}

	// On: the stale record mismatches the declaration, so preparation
	// refuses before any session.
	env.tick(t)
	if result := env.finish(t); result.ExitKind == WorkerExitNormal {
		t.Fatalf("on phase exit = normal, want a refusal (stale record epic/OLD vs declared epic/NEW-1)")
	}
	resetClaim()
	if len(env.prompts) != 0 {
		t.Fatalf("on phase prompts = %q, want no session", env.prompts)
	}

	// Off: the record is neither enforced nor rewritten, and the run
	// proceeds exactly as before the setting existed.
	setEnforced(false)
	env.tick(t)
	if result := env.finish(t); result.ExitKind != WorkerExitNormal {
		t.Fatalf("off phase exit = %s %v, want normal", result.ExitKind, result.Error)
	}
	if got := workspace.TargetBranchRecord(seeded.Path); got != "epic/OLD" {
		t.Fatalf("record after off phase = %q, want epic/OLD untouched", got)
	}
	resetClaim()

	// On again: the stale record is enforced again and still refuses
	// the wrong branch instead of permitting it.
	setEnforced(true)
	env.tick(t)
	if result := env.finish(t); result.ExitKind == WorkerExitNormal {
		t.Fatalf("second on phase exit = normal, want a refusal (stale record must not permit a wrong branch)")
	}
	if got := workspace.TargetBranchRecord(seeded.Path); got != "epic/OLD" {
		t.Errorf("record = %q, want epic/OLD still untouched", got)
	}
}

func TestTargetBranchDeclaredCheckoutFailureHoldsWithoutSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hooks use a POSIX shell")
	}
	t.Parallel()

	gate := armedGate()
	gate.TargetBranchFromIssueBody = true
	gate.BaseBranch = "main"
	gate.RefineCheckout = true
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictReady, readiness.VerdictReady}})
	env.issue.Description = originalBody + "\n\nTarget branch: epic/DSH-1\n"
	counter := filepath.Join(t.TempDir(), "clone-attempts")
	wm := env.o.workflowManager.(*stubWorkflowManager)
	wm.mu.Lock()
	wm.config.Hooks.TimeoutMS = 5000
	wm.config.Hooks.AfterCreate = "printf x >> " + counter + " && exit 1"
	wm.mu.Unlock()

	env.tick(t)
	result := env.finish(t)
	if len(env.prompts) != 0 {
		t.Fatalf("prompts = %q, want no refinement session after the declared-branch checkout failed", env.prompts)
	}
	if result.ExitKind == WorkerExitNormal {
		t.Fatalf("exit = normal, want a typed hold")
	}
	if rec, found := env.record(); found && rec.Status == storage.RefinementStarted {
		t.Fatalf("record = %+v, want the pre-dispatch state restored (no started pass)", rec)
	}

	// The bounded backoff holds the next tick without re-running the hook.
	env.tick(t)
	if entry := env.running(); entry != nil {
		t.Fatalf("running = %+v, want a backoff hold on the next tick", entry)
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 1 {
		t.Errorf("clone attempts = %d, want 1 (no re-clone on the held tick)", len(data))
	}
}

// TestTargetBranchDeclaredCheckoutFailureBackoffGrows verifies the
// checkout backoff grows across repeated failures (it is cleared only
// after a successful checkout, not when a dispatch is planned) and
// clears once a checkout succeeds.
func TestTargetBranchDeclaredCheckoutFailureBackoffGrows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hooks use a POSIX shell")
	}
	t.Parallel()

	gate := armedGate()
	gate.TargetBranchFromIssueBody = true
	gate.BaseBranch = "main"
	gate.RefineCheckout = true
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictReady}})
	env.issue.Description = originalBody + "\n\nTarget branch: epic/DSH-1\n"
	counter := filepath.Join(t.TempDir(), "clone-attempts")
	wm := env.o.workflowManager.(*stubWorkflowManager)
	wm.mu.Lock()
	wm.config.Hooks.TimeoutMS = 5000
	wm.config.Hooks.AfterCreate = "printf x >> " + counter + " && exit 1"
	wm.mu.Unlock()

	env.tick(t)
	env.finish(t)
	first := env.o.refineCheckoutHoldUntil[env.issue.ID]
	if d := time.Until(first); d < 9*time.Second {
		t.Fatalf("first hold = %s away, want roughly the 10s base backoff", d)
	}

	// Expire the hold and fail the checkout again: the backoff must
	// have grown, not restarted at the base delay.
	env.o.refineCheckoutHoldUntil[env.issue.ID] = time.Now().Add(-time.Second)
	env.tick(t)
	env.finish(t)
	second := env.o.refineCheckoutHoldUntil[env.issue.ID]
	if d := time.Until(second); d < 15*time.Second {
		t.Fatalf("second hold = %s away, want a grown backoff (roughly 20s)", d)
	}

	// A successful checkout clears the backoff.
	wm.mu.Lock()
	wm.config.Hooks.AfterCreate = "printf x >> " + counter + " && echo ok > f.txt"
	wm.mu.Unlock()
	env.o.refineCheckoutHoldUntil[env.issue.ID] = time.Now().Add(-time.Second)
	env.tick(t)
	env.finish(t)
	if len(env.o.refineCheckoutHoldUntil) != 0 || len(env.o.refineCheckoutHoldCount) != 0 {
		t.Fatalf("holds after a successful checkout = %v/%v, want cleared",
			env.o.refineCheckoutHoldUntil, env.o.refineCheckoutHoldCount)
	}
}

// TestRefineCheckoutBackoffClearedWhenDeclarationChanges verifies an
// edited declaration is tried on the next poll instead of waiting out
// the backoff held for the previous declaration.
func TestRefineCheckoutBackoffClearedWhenDeclarationChanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hooks use a POSIX shell")
	}
	t.Parallel()

	gate := armedGate()
	gate.TargetBranchFromIssueBody = true
	gate.BaseBranch = "main"
	gate.RefineCheckout = true
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictReady}})
	env.issue.Description = originalBody + "\n\nTarget branch: epic/DSH-1\n"
	counter := filepath.Join(t.TempDir(), "clone-attempts")
	wm := env.o.workflowManager.(*stubWorkflowManager)
	wm.mu.Lock()
	wm.config.Hooks.TimeoutMS = 5000
	wm.config.Hooks.AfterCreate = "printf x >> " + counter + " && exit 1"
	wm.mu.Unlock()

	env.tick(t)
	env.finish(t)

	env.issue.Description = originalBody + "\n\nTarget branch: epic/OTHER-1\n"
	env.tick(t)
	if entry := env.running(); entry == nil {
		t.Fatal("running = nil, want the edited declaration tried on the next poll despite the backoff")
	}
	env.finish(t)
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 2 {
		t.Errorf("clone attempts = %d, want 2 (the edited declaration re-ran the checkout)", len(data))
	}
}

// TestHoldRefinementCheckoutRestoresLaterStageRecord verifies the
// pre-dispatch snapshot restored after a declared-branch checkout
// failure includes a later stage's completed prior stages.
func TestHoldRefinementCheckoutRestoresLaterStageRecord(t *testing.T) {
	t.Parallel()
	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictReady}})
	ctx := context.Background()
	started := storage.RefinementRecord{
		IssueID: env.issue.ID, Status: storage.RefinementStarted, CurrentStage: "stage2",
		CompletedStages: []storage.CompletedStage{{Name: "stage1", Kind: config.StageKindSpecRefine, Verdict: "refined"}},
	}
	if err := env.store.PutRefinement(ctx, started); err != nil {
		t.Fatal(err)
	}
	snapshot := storage.RefinementRecord{
		IssueID: env.issue.ID, Status: storage.RefinementInProgress, CurrentStage: "stage2",
		CompletedStages: []storage.CompletedStage{{Name: "stage1", Kind: config.StageKindSpecRefine, Verdict: "refined"}},
		Spec:            "the spec so far",
	}
	entry := &RunningEntry{Issue: *env.issue, RefinementSnapshot: &snapshot, RefinementSnapshotFound: true}
	env.o.holdRefinementCheckout(ctx, entry)

	rec, ok := env.record()
	if !ok {
		t.Fatal("record missing after restore")
	}
	if rec.Status != snapshot.Status || rec.CurrentStage != snapshot.CurrentStage || rec.Spec != snapshot.Spec ||
		len(rec.CompletedStages) != 1 || rec.CompletedStages[0].Name != "stage1" {
		t.Fatalf("restored record = %+v, want the later-stage snapshot %+v", rec, snapshot)
	}
}

// TestParkRefinementCheckoutFailurePreservesEarlierStages verifies
// the exhausted park lands on the restored pre-dispatch record: the
// earlier completed stage and spec survive, and no new stage is
// recorded complete.
func TestParkRefinementCheckoutFailurePreservesEarlierStages(t *testing.T) {
	t.Parallel()
	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictReady}})
	ctx := context.Background()
	started := storage.RefinementRecord{
		IssueID: env.issue.ID, Status: storage.RefinementStarted, CurrentStage: "stage2",
		CompletedStages: []storage.CompletedStage{{Name: "stage1", Kind: config.StageKindSpecRefine, Verdict: "refined"}},
	}
	if err := env.store.PutRefinement(ctx, started); err != nil {
		t.Fatal(err)
	}
	snapshot := storage.RefinementRecord{
		IssueID: env.issue.ID, Status: storage.RefinementInProgress, CurrentStage: "stage2",
		CompletedStages: []storage.CompletedStage{{Name: "stage1", Kind: config.StageKindSpecRefine, Verdict: "refined"}},
		Spec:            "the spec so far",
	}
	entry := &RunningEntry{Issue: *env.issue, RefinementSnapshot: &snapshot, RefinementSnapshotFound: true}
	env.o.parkRefinementCheckoutFailure(ctx, entry, "timeout", 3)

	rec, ok := env.record()
	if !ok {
		t.Fatal("record missing after checkout park")
	}
	if rec.Status != storage.RefinementCheckoutFailed {
		t.Fatalf("status = %q, want checkout_failed", rec.Status)
	}
	if rec.Spec != snapshot.Spec || len(rec.CompletedStages) != 1 || rec.CompletedStages[0].Name != "stage1" {
		t.Fatalf("record = %+v, want the snapshot's spec and completed stage preserved", rec)
	}
	if !strings.Contains(rec.Detail, "attempts: 3") || !strings.Contains(rec.Detail, "no refinement session ran") {
		t.Fatalf("detail = %q, want the attempt count and that no session ran", rec.Detail)
	}
	if !slices.Contains(env.labels(), config.DefaultParkLabel) {
		t.Fatalf("labels = %v, want the park label", env.labels())
	}
}

func TestTargetBranchHoldLoggedOncePerChange(t *testing.T) {
	t.Parallel()
	gate := config.DefaultReadinessGate()
	gate.TargetBranchFromIssueBody = true
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictReady}})
	var logs bytes.Buffer
	env.o.logger = slog.New(slog.NewTextHandler(&logs, nil))
	env.issue.Description = "body\nTarget branch: epic/x;rm\n"

	env.tick(t)
	env.tick(t)
	if n := strings.Count(logs.String(), "target branch declaration invalid"); n != 1 {
		t.Fatalf("hold log lines after two ticks = %d, want 1\nlogs:\n%s", n, logs.String())
	}

	env.issue.Description = "body\nTarget branch: epic/y;rm\n"
	env.tick(t)
	if n := strings.Count(logs.String(), "target branch declaration invalid"); n != 2 {
		t.Fatalf("hold log lines after the declaration changed = %d, want 2\nlogs:\n%s", n, logs.String())
	}
}

func TestPlanRefinement_DispatchBlockerRead(t *testing.T) {
	t.Parallel()

	countIssue := func(env *gateEnv) domain.Issue {
		issue := *env.issue
		issue.BlockersUnresolved = true
		open, total := 0, 2
		issue.OpenBlockerCount = &open
		issue.TotalBlockerCount = &total
		return issue
	}

	t.Run("session failure writes no started record and surfaces the error", func(t *testing.T) {
		t.Parallel()

		gate := armedGate()
		gate.RefineAgent.Prompt = "Blockers:{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}"
		env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
		readErr := &domain.TrackerError{Kind: domain.ErrTrackerNotFound, Status: 404}
		env.o.blockerResolver = countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = true
			return issue, readErr
		})
		cfg := env.o.workflowManager.Config()
		plan := env.o.planRefinement(context.Background(), countIssue(env), DispatchResolution{RuleName: "dsh", AgentKind: "mock"}, cfg, env.o.logger)
		if plan.Action != refineHold {
			t.Fatalf("plan action = %v, want refineHold", plan.Action)
		}
		if plan.BlockerReadErr == nil {
			t.Fatal("plan.BlockerReadErr = nil, want the read failure")
		}
		if rec, found := env.record(); found && rec.Status == storage.RefinementStarted {
			t.Errorf("record status = %q, want no started record after a failed dispatch read", rec.Status)
		}
	})

	t.Run("session success carries the resolved issue on the plan", func(t *testing.T) {
		t.Parallel()

		gate := armedGate()
		gate.RefineAgent.Prompt = "Blockers:{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}"
		env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
		env.o.blockerResolver = countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = false
			issue.BlockedBy = []domain.BlockerRef{{ID: "b", Identifier: "b", State: "Done"}}
			return issue, nil
		})
		cfg := env.o.workflowManager.Config()
		plan := env.o.planRefinement(context.Background(), countIssue(env), DispatchResolution{RuleName: "dsh", AgentKind: "mock"}, cfg, env.o.logger)
		if plan.Action != refineSession {
			t.Fatalf("plan action = %v, want refineSession (BlockerReadErr=%v)", plan.Action, plan.BlockerReadErr)
		}
		if len(plan.Issue.BlockedBy) != 1 {
			t.Errorf("plan.Issue.BlockedBy = %+v, want the resolved list", plan.Issue.BlockedBy)
		}
		if rec, found := env.record(); !found || rec.Status != storage.RefinementStarted {
			t.Errorf("record = %+v found=%t, want a started record after a successful read", rec, found)
		}
	})
}

func TestRefinementStagePromptControlsDispatchRead(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, stagePrompt, ruleTemplate string) (*gateEnv, *atomic.Int32) {
		t.Helper()
		gate := armedGate()
		gate.RefineAgent.Prompt = stagePrompt
		env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
		wm, ok := env.o.workflowManager.(*stubWorkflowManager)
		if !ok {
			t.Fatalf("workflow manager = %T, want *stubWorkflowManager", env.o.workflowManager)
		}
		wm.setTemplate(mustParseTemplate(t, ruleTemplate))
		open, total := 0, 2
		env.issue.OpenBlockerCount = &open
		env.issue.TotalBlockerCount = &total
		env.issue.BlockersUnresolved = true
		var calls atomic.Int32
		env.o.blockerResolver = countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			calls.Add(1)
			issue.BlockersUnresolved = false
			issue.BlockedBy = []domain.BlockerRef{{ID: "b1", Identifier: "b1", State: "Done"}}
			return issue, nil
		})
		return env, &calls
	}

	t.Run("stage prompt uses blockers reads once at planning", func(t *testing.T) {
		t.Parallel()
		env, calls := setup(t, "Blockers:{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}", "work on {{ .issue.title }}")
		env.tick(t)
		env.finish(t)
		if got := calls.Load(); got != 1 {
			t.Errorf("resolver calls = %d, want 1 dispatch read for the stage prompt", got)
		}
		if len(env.prompts) == 0 || !strings.Contains(env.prompts[0], "Blockers: b1") {
			t.Errorf("stage prompt renders = %v, want the resolved blocker list", env.prompts)
		}
	})

	t.Run("stage prompt replaces a rule prompt that uses blockers", func(t *testing.T) {
		t.Parallel()
		env, calls := setup(t, "stage {{ .issue.title }}", "Blockers:{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}")
		env.tick(t)
		env.finish(t)
		if got := calls.Load(); got != 0 {
			t.Errorf("resolver calls = %d, want 0: the final prompt is the stage prompt, which does not use the list", got)
		}
		if rec, found := env.record(); !found || rec.Status == storage.RefinementStarted {
			t.Errorf("record = %+v found=%t, want the stage pass consumed", rec, found)
		}
	})
}

func TestBuiltinRefinementPromptsDoNotUseBlockedBy(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"refinement":      refinementPromptBody,
		"spec_evaluation": specEvalPromptBody,
	} {
		tmpl, err := prompt.Parse(body, name, 0)
		if err != nil {
			t.Fatalf("parse %s built-in prompt: %v", name, err)
		}
		if tmpl.UsesBlockedBy() {
			t.Errorf("built-in %s prompt uses issue.blocked_by", name)
		}
	}
}
