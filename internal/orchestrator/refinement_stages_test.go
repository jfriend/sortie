package orchestrator

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/agent/usage"
	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/pricing"
	"github.com/sortie-ai/sortie/internal/readiness"
	"github.com/sortie-ai/sortie/internal/registry"
	"github.com/sortie-ai/sortie/internal/storage"
)

const evalRefineJSON = `{"verdict":"refine","summary":"the named package does not exist","gaps":[{"category":"files","severity":"major","description":"missing file refs: internal/report is not a package","files":["internal/report"],"symbols":["Report"]}]}`

// stageTestRates prices the two stage agent kinds this file dispatches.
func stageTestRates(t *testing.T) *pricing.Rates {
	t.Helper()
	entry := fixtureRateEntries(10)["k"]
	cfg, err := config.NewServiceConfig(map[string]any{"token_rates": map[string]any{
		"claude-code": entry, "stage": entry,
	}})
	if err != nil {
		t.Fatalf("NewServiceConfig: %v", err)
	}
	rates, _, err := pricing.LoadRates(cfg, pricing.LoadInput{IsKind: func(string) bool { return true }})
	if err != nil {
		t.Fatalf("LoadRates: %v", err)
	}
	return rates
}

func stagesGate() config.ReadinessGate {
	return config.ReadinessGate{
		Enabled:        true,
		Lanes:          []string{"lane:dsh"},
		Trigger:        config.GateTriggerNotReady,
		ParkLabel:      config.DefaultParkLabel,
		RefineCheckout: false,
		Stages: []config.ReadinessStageConfig{
			{
				Name:    "eval",
				Kind:    config.StageKindSpecEval,
				Enabled: true,
				Agent:   config.ReadinessStageAgent{Kind: "stage"},
				// scriptScorer criteria carry no ID, so gate on the
				// deterministic verdict here.
				MaxTurns:   4,
				MaxCostUSD: 1,
				OnError:    config.StageOnErrorPark,
				When:       config.StageConditions{DeterministicVerdicts: []string{"not_ready"}},
			},
			{
				Name:       "refine-primary",
				Kind:       config.StageKindSpecRefine,
				Enabled:    true,
				Agent:      config.ReadinessStageAgent{Kind: "stage", Effort: "high"},
				MaxTurns:   4,
				MaxCostUSD: 1,
				OnError:    config.StageOnErrorPark,
				When:       config.StageConditions{PriorVerdicts: []string{"refine"}},
			},
		},
	}
}

// stageAdapter answers eval JSON on its first call and a refined spec
// after that, recording every prompt it receives.
func stageAdapter(prompts *[]string, evalOutput string) *mockAgentAdapter {
	calls := 0
	return &mockAgentAdapter{runTurnFn: func(_ context.Context, _ domain.Session, params domain.RunTurnParams) (domain.TurnResult, error) {
		*prompts = append(*prompts, params.Prompt)
		calls++
		out := refinedSpec
		if calls == 1 {
			out = evalOutput
		}
		return domain.TurnResult{SessionID: "sess-stage", ExitReason: domain.EventTurnCompleted, Output: out, UsageMeasured: true}, nil
	}}
}

func TestReadinessStagesEvalThenRefine(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, stagesGate(), &scriptScorer{verdicts: []readiness.Verdict{
		readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictReady,
	}})
	var prompts []string
	stage := stageAdapter(&prompts, evalRefineJSON)
	origByKind := env.o.agentAdapterByKind
	env.o.agentAdapterByKind = func(kind string) (domain.AgentAdapter, error) {
		if kind == "stage" {
			return stage, nil
		}
		return origByKind(kind)
	}
	var results []ReadinessStageResult
	env.o.OnStageResult = func(r ReadinessStageResult) { results = append(results, r) }

	env.tick(t)
	entry := env.running()
	if entry == nil || entry.JobKind != storage.SpecEvalJobKind || entry.StageName != "eval" || entry.StageKind != config.StageKindSpecEval {
		rec, _ := env.record()
		t.Fatalf("running = %+v, want the eval stage (record=%+v labels=%v comments=%v)", entry, rec, env.labels(), env.comments())
	}
	env.o.state.WorkerWg.Wait()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "Deterministic readiness score:") {
		t.Fatalf("eval prompts = %v, want the built-in eval prompt with the score", prompts)
	}
	env.finish(t)

	rec, ok := env.record()
	if !ok || rec.Status != storage.RefinementInProgress || rec.CurrentStage != "refine-primary" {
		t.Fatalf("record = %+v ok=%v, want in_progress at refine-primary", rec, ok)
	}
	if len(rec.CompletedStages) != 1 || rec.CompletedStages[0].Verdict != "refine" || len(rec.CompletedStages[0].Gaps) != 1 {
		t.Fatalf("completed = %+v, want the eval refine verdict with its gap", rec.CompletedStages)
	}

	env.tick(t)
	entry = env.running()
	if entry == nil || entry.JobKind != storage.SpecRefineJobKind || entry.StageName != "refine-primary" {
		t.Fatalf("running = %+v, want the refine stage", entry)
	}
	env.o.state.WorkerWg.Wait()
	if len(prompts) != 2 {
		t.Fatalf("prompts = %d, want eval + refine", len(prompts))
	}
	if !strings.Contains(prompts[1], "missing file refs") {
		t.Errorf("refine prompt missing the evaluator gap:\n%s", prompts[1])
	}
	if !strings.Contains(prompts[1], "acceptance criteria") {
		t.Errorf("refine prompt missing the failed deterministic criterion:\n%s", prompts[1])
	}
	env.finish(t)

	env.tick(t)
	entry = env.running()
	if entry == nil || entry.JobKind != "" || entry.AgentKind != "mock" {
		t.Fatalf("running = %+v, want the lane agent after the pipeline", entry)
	}
	specComments := 0
	for _, c := range env.comments() {
		if strings.Contains(c, readiness.RefinedMarker) {
			specComments++
		}
	}
	if specComments != 1 {
		t.Fatalf("refined spec comments = %d, want exactly one (%v)", specComments, env.comments())
	}
	rec, _ = env.record()
	if rec.Status != storage.RefinementRefined || len(rec.CompletedStages) != 2 {
		t.Fatalf("record = %+v, want refined with two completed stages", rec)
	}
	if len(results) != 2 || results[0].StageKind != config.StageKindSpecEval || results[0].Verdict != "refine" ||
		results[1].StageKind != config.StageKindSpecRefine || results[1].Verdict != "refined" || results[1].StageName != "refine-primary" {
		t.Fatalf("stage results = %+v", results)
	}
	env.finish(t)
}

func TestReadinessStageEvalGarbageParks(t *testing.T) {
	t.Parallel()

	gate := stagesGate()
	gate.Stages = gate.Stages[:1]
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	var prompts []string
	stage := stageAdapter(&prompts, "not json at all")
	origByKind := env.o.agentAdapterByKind
	env.o.agentAdapterByKind = func(kind string) (domain.AgentAdapter, error) {
		if kind == "stage" {
			return stage, nil
		}
		return origByKind(kind)
	}

	env.tick(t)
	if entry := env.running(); entry == nil || entry.JobKind != storage.SpecEvalJobKind {
		t.Fatalf("running = %+v, want the eval stage", entry)
	}
	env.finish(t)

	rec, ok := env.record()
	if !ok || rec.Status != storage.RefinementFailed {
		t.Fatalf("record = %+v ok=%v, want failed (parked)", rec, ok)
	}
	if !strings.Contains(strings.Join(env.labels(), ","), config.DefaultParkLabel) {
		t.Fatalf("labels = %v, want the park label", env.labels())
	}
	parked := false
	for _, c := range env.comments() {
		if strings.Contains(c, readiness.ParkMarker) {
			parked = true
		}
	}
	if !parked {
		t.Fatalf("comments = %v, want the park comment", env.comments())
	}
}

func TestReadinessStageCrashParksWithProgress(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, stagesGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
	env.store.refinements = map[string]storage.RefinementRecord{
		env.issue.ID: {
			IssueID:   env.issue.ID,
			Status:    storage.RefinementStarted,
			UpdatedAt: "2026-12-22T00:00:00Z",
			CompletedStages: []storage.CompletedStage{
				{Name: "eval", Kind: config.StageKindSpecEval, Verdict: "refine"},
			},
			CurrentStage: "refine-primary",
		},
	}
	env.tick(t)
	if entry := env.running(); entry != nil {
		t.Fatalf("running = %+v, want no dispatch after a crashed started stage", entry)
	}
	rec, _ := env.record()
	if rec.Status != storage.RefinementFailed {
		t.Fatalf("record = %+v, want failed after the crash park", rec)
	}
	if len(rec.CompletedStages) != 1 {
		t.Fatalf("completed = %+v, want the eval progress preserved", rec.CompletedStages)
	}
}

func TestStageWhenMatches(t *testing.T) {
	t.Parallel()

	report := readiness.Report{
		Score:           2,
		Verdict:         readiness.VerdictBorderline,
		DesignUnsettled: true,
		Criteria: []readiness.Criterion{
			{ID: "acceptance", Grade: readiness.GradeFail},
			{ID: "files", Grade: readiness.GradePass},
		},
	}
	completed := []storage.CompletedStage{{Name: "eval", Kind: config.StageKindSpecEval, Verdict: "refine"}}
	done := map[string]storage.CompletedStage{"eval": completed[0]}
	labels := []string{"Security", "risk:R2"}

	scoreBelow1, scoreBelow2, scoreBelow3 := 1.0, 2.0, 3.0
	tests := []struct {
		name string
		when config.StageConditions
		want bool
	}{
		{name: "empty matches", when: config.StageConditions{}, want: true},
		{name: "labels any fold", when: config.StageConditions{LabelsAny: []string{"security"}}, want: true},
		{name: "labels any miss", when: config.StageConditions{LabelsAny: []string{"backend"}}, want: false},
		{name: "labels none hit", when: config.StageConditions{LabelsNone: []string{"security"}}, want: false},
		{name: "labels none miss", when: config.StageConditions{LabelsNone: []string{"backend"}}, want: true},
		{name: "risk tier prefixed", when: config.StageConditions{RiskTiers: []string{"R2"}}, want: true},
		{name: "risk tier bare", when: config.StageConditions{RiskTiers: []string{"r3"}}, want: false},
		{name: "score below", when: config.StageConditions{ScoreBelow: &scoreBelow3}, want: true},
		{name: "score not below", when: config.StageConditions{ScoreBelow: &scoreBelow2}, want: false},
		{name: "deterministic verdict", when: config.StageConditions{DeterministicVerdicts: []string{"borderline"}}, want: true},
		{name: "failed criterion", when: config.StageConditions{FailedCriteriaAny: []string{"acceptance"}}, want: true},
		{name: "passed criterion", when: config.StageConditions{FailedCriteriaAny: []string{"files"}}, want: false},
		{name: "design unsettled", when: config.StageConditions{FailedCriteriaAny: []string{"design_unsettled"}}, want: true},
		{name: "prior verdict last", when: config.StageConditions{PriorVerdicts: []string{"refine"}}, want: true},
		{name: "prior verdict miss", when: config.StageConditions{PriorVerdicts: []string{"pass"}}, want: false},
		{name: "prior stage verdict", when: config.StageConditions{PriorStage: "eval", PriorVerdicts: []string{"refine"}}, want: true},
		{name: "prior stage missing", when: config.StageConditions{PriorStage: "ghost"}, want: false},
		{name: "and semantics", when: config.StageConditions{LabelsAny: []string{"security"}, ScoreBelow: &scoreBelow1}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := stageWhenMatches(tt.when, report, labels, completed, done); got != tt.want {
				t.Fatalf("stageWhenMatches(%+v) = %v, want %v", tt.when, got, tt.want)
			}
		})
	}
	// Bare risk tier label also matches.
	if !riskTierMatches([]string{"R2"}, []string{"r2"}) {
		t.Fatal("bare R2 label should match tier r2")
	}
	// Prior verdicts with no completed stage never match.
	if stageWhenMatches(config.StageConditions{PriorVerdicts: []string{"refine"}}, report, labels, nil, done) {
		t.Fatal("prior verdicts without a prior stage must not match")
	}
}

// TestReadinessStagesEmitStageTelemetry drives a spec_eval then a
// spec_refine stage with distinct provider/billing labels and checks
// that both stages emit stage token/cost/run/runtime metrics, the
// canonical structured log, and run_history rows with their exact
// stage identity. The eval stage runs claude-code under a top-level
// "mock" agent carrying its own provider: the top-level labels must
// not bleed onto the stage.
func TestReadinessStagesEmitStageTelemetry(t *testing.T) {
	t.Parallel()

	gate := config.ReadinessGate{
		Enabled:        true,
		Lanes:          []string{"lane:dsh"},
		Trigger:        config.GateTriggerNotReady,
		ParkLabel:      config.DefaultParkLabel,
		RefineCheckout: false,
		Stages: []config.ReadinessStageConfig{
			{
				Name:    "eval",
				Kind:    config.StageKindSpecEval,
				Enabled: true,
				Agent: config.ReadinessStageAgent{
					Kind:        "claude-code",
					BillingMode: domain.BillingModeCash,
				},
				MaxTurns:   4,
				MaxCostUSD: 1,
				OnError:    config.StageOnErrorPark,
				When:       config.StageConditions{DeterministicVerdicts: []string{"not_ready"}},
			},
			{
				Name:    "refine-primary",
				Kind:    config.StageKindSpecRefine,
				Enabled: true,
				Agent: config.ReadinessStageAgent{
					Kind:        "stage",
					Provider:    "anthropic",
					BillingMode: domain.BillingModeSubscriptionEquivalent,
				},
				MaxTurns:   4,
				MaxCostUSD: 1,
				OnError:    config.StageOnErrorPark,
				When:       config.StageConditions{PriorVerdicts: []string{"refine"}},
			},
		},
	}
	env := newGateEnv(t, gate, &scriptScorer{verdicts: []readiness.Verdict{
		readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictReady,
	}})
	// The stub registry declares no usage source, which makes the worker
	// discard token figures; give every kind a live token source so the
	// stages' measured usage reaches the exit path.
	if stubReg, ok := env.o.preflightParams.AgentRegistry.(*stubAgentRegistry); ok {
		stubReg.metaFunc = func(string) (registry.AgentMeta, bool) {
			return registry.AgentMeta{UsageSources: usage.Sources{Live: usage.Source{
				Category: usage.SourceOutput, Strategy: usage.StrategyLive,
				Spend: usage.SpendDeclaration{Shape: usage.SpendProcessCumulative},
			}}}, true
		}
	}

	// Top-level agent labels belong to the lane kind ("mock") only.
	stub := env.o.workflowManager.(*stubWorkflowManager)
	stub.config.Agent.Provider = "top-provider"
	stub.config.Agent.BillingMode = domain.BillingModeSubscriptionEquivalent

	spy := &spyMetrics{}
	env.o.metrics = spy
	var logs bytes.Buffer
	env.o.logger = debugLogger(t, &logs)
	var results []ReadinessStageResult
	env.o.OnStageResult = func(r ReadinessStageResult) { results = append(results, r) }

	var prompts []string
	stage := &mockAgentAdapter{runTurnFn: func(_ context.Context, _ domain.Session, params domain.RunTurnParams) (domain.TurnResult, error) {
		prompts = append(prompts, params.Prompt)
		out := refinedSpec
		if len(prompts) == 1 {
			out = evalRefineJSON
		}
		return domain.TurnResult{
			SessionID:     "sess-stage",
			ExitReason:    domain.EventTurnCompleted,
			Output:        out,
			Usage:         stageUsage(),
			UsageMeasured: true,
		}, nil
	}}
	origByKind := env.o.agentAdapterByKind
	env.o.agentAdapterByKind = func(kind string) (domain.AgentAdapter, error) {
		if kind == "stage" || kind == "claude-code" {
			return stage, nil
		}
		return origByKind(kind)
	}

	env.tick(t)
	entry := env.running()
	if entry == nil || entry.StageKind != config.StageKindSpecEval || entry.StageName != "eval" {
		t.Fatalf("running = %+v, want the eval stage", entry)
	}
	if entry.Provider != "" {
		t.Fatalf("entry.Provider = %q, want empty (no top-level bleed onto a claude-code stage)", entry.Provider)
	}
	if entry.BillingMode != domain.BillingModeCash {
		t.Fatalf("entry.BillingMode = %q, want cash from the stage config", entry.BillingMode)
	}
	// The tick resets state rates from the stub workflow manager.
	env.o.state.Rates = stageTestRates(t)
	env.finish(t)

	env.tick(t)
	entry = env.running()
	if entry == nil || entry.StageKind != config.StageKindSpecRefine || entry.StageName != "refine-primary" {
		t.Fatalf("running = %+v, want the refine stage", entry)
	}
	if entry.Provider != "anthropic" || entry.BillingMode != domain.BillingModeSubscriptionEquivalent {
		t.Fatalf("entry telemetry = %q/%q, want anthropic/subscription_equivalent", entry.Provider, entry.BillingMode)
	}
	env.o.state.Rates = stageTestRates(t)
	env.finish(t)

	if len(env.store.runHistories) != 2 {
		t.Fatalf("run histories = %d, want one row per stage", len(env.store.runHistories))
	}
	evalRow, refineRow := env.store.runHistories[0], env.store.runHistories[1]
	if evalRow.JobKind != storage.SpecEvalJobKind || evalRow.StageKind != "spec_eval" || evalRow.StageName != "eval" ||
		evalRow.Provider != "anthropic" || evalRow.BillingMode != domain.BillingModeCash {
		t.Errorf("eval row = job_kind=%q stage=%q/%q provider=%q billing=%q, want spec_eval/spec_eval/eval/anthropic/cash",
			evalRow.JobKind, evalRow.StageKind, evalRow.StageName, evalRow.Provider, evalRow.BillingMode)
	}
	if refineRow.JobKind != storage.SpecRefineJobKind || refineRow.StageKind != "spec_refine" || refineRow.StageName != "refine-primary" ||
		refineRow.Provider != "anthropic" || refineRow.BillingMode != domain.BillingModeSubscriptionEquivalent {
		t.Errorf("refine row = job_kind=%q stage=%q/%q provider=%q billing=%q, want spec_refine/spec_refine/refine-primary/anthropic/subscription_equivalent",
			refineRow.JobKind, refineRow.StageKind, refineRow.StageName, refineRow.Provider, refineRow.BillingMode)
	}

	foundCost := map[string]bool{}
	for _, call := range spy.stageCosts {
		foundCost[call.stageKind] = true
		if call.usd <= 0 {
			t.Errorf("stage cost = %+v, want a positive priced amount", call)
		}
	}
	if !foundCost["spec_eval"] || !foundCost["spec_refine"] {
		t.Errorf("stage costs = %v, want calls for both stage kinds", spy.stageCosts)
	}
	tokenKinds := map[string]map[string]int64{}
	for _, call := range spy.stageTokens {
		if tokenKinds[call.stageKind] == nil {
			tokenKinds[call.stageKind] = map[string]int64{}
		}
		tokenKinds[call.stageKind][call.tokenType] += call.count
	}
	for _, kind := range []string{"spec_eval", "spec_refine"} {
		for _, typ := range []string{"input", "output", "cache_read", "cache_write"} {
			if tokenKinds[kind][typ] <= 0 {
				t.Errorf("stage tokens[%s][%s] = %d, want every class recorded", kind, typ, tokenKinds[kind][typ])
			}
		}
	}
	runKinds := map[string]bool{}
	for _, call := range spy.stageRuns {
		runKinds[call.stageKind] = true
	}
	if !runKinds["spec_eval"] || !runKinds["spec_refine"] {
		t.Errorf("stage runs = %v, want both stage kinds", spy.stageRuns)
	}
	if len(spy.stageRuntimes) < 2 {
		t.Errorf("stage runtimes = %v, want one sample per stage", spy.stageRuntimes)
	}

	out := logs.String()
	for _, want := range []string{
		"stage run telemetry", "stage_kind=spec_eval", "stage_name=eval", "billing_mode=cash",
		"stage_kind=spec_refine", "stage_name=refine-primary", "billing_mode=subscription_equivalent",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("logs missing %q\nlogs:\n%s", want, out)
		}
	}
	if strings.Contains(out, "provider=top-provider") {
		t.Errorf("top-level provider bled onto a stage run\nlogs:\n%s", out)
	}

	if len(results) != 2 || results[0].Provider != "anthropic" || results[0].StageKind != "spec_eval" ||
		results[1].Provider != "anthropic" || results[1].StageKind != "spec_refine" {
		t.Fatalf("stage results = %+v", results)
	}
	for _, r := range results {
		if r.CostUSD == nil || *r.CostUSD <= 0 || r.CostStatus != "estimated" {
			t.Errorf("stage result cost = %v/%q, want the forwarded priced run cost and status", r.CostUSD, r.CostStatus)
		}
	}
}
