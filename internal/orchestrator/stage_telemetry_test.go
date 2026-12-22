package orchestrator

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
)

func stageUsage() domain.TokenUsage {
	return domain.TokenUsage{
		InputTokens:      100,
		OutputTokens:     40,
		TotalTokens:      140,
		CacheReadTokens:  10,
		CacheWriteTokens: 5,
	}
}

func TestHandleWorkerExit_StageTelemetryRefinementSubscription(t *testing.T) {
	const issueID = "ST-REFINE-1"
	store := &mockExitStore{}
	spy := &spyMetrics{}
	state := exitStateWithIssue(t, issueID, "In Progress")
	entry := state.Running[issueID]
	entry.JobKind = jobKindRefinement
	entry.AgentKind = "claude-code"
	entry.DispatchID = "dispatch-st-1"
	entry.SessionID = "sess-1"
	entry.ModelName = "model-a"

	params := defaultExitParams(t, store)
	params.Metrics = spy
	var logs bytes.Buffer
	params.Logger = debugLogger(t, &logs)

	HandleWorkerExit(state, WorkerResult{
		IssueID:        issueID,
		Identifier:     issueID + "-ident",
		ExitKind:       WorkerExitNormal,
		TurnsCompleted: 1,
		AgentAdapter:   "claude-code",
		ModelName:      "model-a",
		SessionID:      "sess-1",
		Usage:          stageUsage(),
		UsageMeasured:  true,
		ReportedAmounts: []domain.ReportedAmount{
			{Unit: domain.UnitUSD, Model: "model-a", Amount: 1.5},
		},
	}, params)

	if len(store.runHistories) != 1 {
		t.Fatalf("run histories = %d, want 1", len(store.runHistories))
	}
	row := store.runHistories[0]
	if row.JobKind != jobKindRefinement {
		t.Errorf("JobKind = %q, want %q (preserved)", row.JobKind, jobKindRefinement)
	}
	if row.StageKind != domain.StageKindSpecRefine || row.StageName != domain.StageKindSpecRefine {
		t.Errorf("stage = %q/%q, want spec_refine/spec_refine", row.StageKind, row.StageName)
	}
	if row.Provider != "anthropic" {
		t.Errorf("Provider = %q, want anthropic", row.Provider)
	}
	if row.BillingMode != domain.BillingModeSubscriptionEquivalent {
		t.Errorf("BillingMode = %q, want subscription_equivalent", row.BillingMode)
	}

	if len(spy.stageCosts) != 1 {
		t.Fatalf("stage costs = %v, want 1 call", spy.stageCosts)
	}
	cost := spy.stageCosts[0]
	if cost.stageKind != domain.StageKindSpecRefine || cost.provider != "anthropic" ||
		cost.billingMode != domain.BillingModeSubscriptionEquivalent || cost.costSource != "agent" ||
		cost.model != "model-a" || cost.usd != 1.5 {
		t.Errorf("stage cost = %+v, want spec_refine/anthropic/subscription_equivalent/agent/model-a/1.5", cost)
	}
	if len(spy.stageRuns) != 1 || spy.stageRuns[0].costStatus != "estimated" || spy.stageRuns[0].exitType != exitTypeNormal ||
		spy.stageRuns[0].billingMode != domain.BillingModeSubscriptionEquivalent {
		t.Errorf("stage runs = %v, want one estimated normal subscription run", spy.stageRuns)
	}
	if len(spy.stageRuntimes) != 1 || spy.stageRuntimes[0].seconds != 60 {
		t.Errorf("stage runtimes = %v, want one 60s sample", spy.stageRuntimes)
	}
	// All four token classes reach the stage token counter.
	seen := map[string]int64{}
	for _, call := range spy.stageTokens {
		seen[call.tokenType] += call.count
		if call.stageKind != domain.StageKindSpecRefine || call.provider != "anthropic" || call.billingMode != domain.BillingModeSubscriptionEquivalent {
			t.Errorf("stage token call = %+v, want spec_refine/anthropic/subscription_equivalent", call)
		}
	}
	for typ, want := range map[string]int64{"input": 100, "output": 40, "cache_read": 10, "cache_write": 5} {
		if seen[typ] != want {
			t.Errorf("stage tokens[%s] = %d, want %d (all: %v)", typ, seen[typ], want, seen)
		}
	}
	// The legacy token counter still records alongside.
	legacy := map[string]int64{}
	for _, call := range spy.tokens {
		legacy[call.tokenType] += call.count
	}
	if legacy["input"] != 100 {
		t.Errorf("legacy tokens = %v, want input 100 preserved", legacy)
	}

	out := logs.String()
	for _, want := range []string{
		"stage run telemetry",
		"stage_kind=spec_refine",
		"stage_name=spec_refine",
		"provider=anthropic",
		"billing_mode=subscription_equivalent",
		"cost_usd=1.5",
		"cost_status=estimated",
		"price_source=agent",
		"dispatch_id=dispatch-st-1",
		"session_id=sess-1",
		"input_tokens=100",
		"cache_write_tokens=5",
		"refinement session finished",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q\nlogs:\n%s", want, out)
		}
	}
}

func TestHandleWorkerExit_StageTelemetryCashACPWithConfiguredProvider(t *testing.T) {
	const issueID = "ST-CASH-1"
	store := &mockExitStore{}
	spy := &spyMetrics{}
	state := exitStateWithIssue(t, issueID, "In Progress")
	entry := state.Running[issueID]
	entry.AgentKind = "agent-client-protocol"
	entry.Provider = "openrouter"
	entry.ModelName = "model-b"

	params := defaultExitParams(t, store)
	params.Metrics = spy

	HandleWorkerExit(state, WorkerResult{
		IssueID:        issueID,
		Identifier:     issueID + "-ident",
		ExitKind:       WorkerExitNormal,
		TurnsCompleted: 1,
		AgentAdapter:   "agent-client-protocol",
		ModelName:      "model-b",
		Usage:          stageUsage(),
		UsageMeasured:  true,
		ReportedAmounts: []domain.ReportedAmount{
			{Unit: domain.UnitUSD, Model: "model-b", Amount: 0.25},
		},
	}, params)

	if len(spy.stageCosts) != 1 {
		t.Fatalf("stage costs = %v, want 1", spy.stageCosts)
	}
	cost := spy.stageCosts[0]
	if cost.billingMode != domain.BillingModeCash || cost.provider != "openrouter" || cost.stageKind != domain.StageKindImplement {
		t.Errorf("stage cost = %+v, want implement/openrouter/cash", cost)
	}
	row := store.runHistories[0]
	if row.BillingMode != domain.BillingModeCash || row.Provider != "openrouter" || row.StageKind != domain.StageKindImplement {
		t.Errorf("row stage = %+v, want implement/openrouter/cash", row)
	}
}

func TestHandleWorkerExit_StageTelemetryExplicitStageAndBillingOverride(t *testing.T) {
	const issueID = "ST-EVAL-1"
	store := &mockExitStore{}
	spy := &spyMetrics{}
	state := exitStateWithIssue(t, issueID, "In Progress")
	entry := state.Running[issueID]
	// A follow-up multi-stage pipeline freezes its identity on the entry;
	// telemetry must record it verbatim without re-deriving.
	entry.StageKind = domain.StageKindSpecEval
	entry.StageName = "eval"
	entry.BillingMode = domain.BillingModeEstimated
	entry.AgentKind = "claude-code"
	entry.ModelName = "model-a"

	params := defaultExitParams(t, store)
	params.Metrics = spy
	params.AgentBillingMode = domain.BillingModeCash // entry wins over params
	params.ConfiguredAgentKind = "claude-code"       // params labels belong to this kind

	HandleWorkerExit(state, WorkerResult{
		IssueID:        issueID,
		Identifier:     issueID + "-ident",
		ExitKind:       WorkerExitNormal,
		TurnsCompleted: 1,
		AgentAdapter:   "claude-code",
		ModelName:      "model-a",
		Usage:          stageUsage(),
		UsageMeasured:  true,
		ReportedAmounts: []domain.ReportedAmount{
			{Unit: domain.UnitUSD, Model: "model-a", Amount: 2},
		},
	}, params)

	if len(spy.stageCosts) != 1 {
		t.Fatalf("stage costs = %v, want 1", spy.stageCosts)
	}
	cost := spy.stageCosts[0]
	if cost.stageKind != domain.StageKindSpecEval || cost.stageName != "eval" || cost.billingMode != domain.BillingModeEstimated {
		t.Errorf("stage cost = %+v, want spec_eval/eval/estimated (entry frozen, explicit billing wins)", cost)
	}
	row := store.runHistories[0]
	if row.StageKind != domain.StageKindSpecEval || row.StageName != "eval" || row.BillingMode != domain.BillingModeEstimated {
		t.Errorf("row stage = %q/%q/%q, want spec_eval/eval/estimated", row.StageKind, row.StageName, row.BillingMode)
	}
}

func TestHandleWorkerExit_StageTelemetryMultiModelAndUnpriced(t *testing.T) {
	t.Run("multi-model parts price separately without double counting", func(t *testing.T) {
		const issueID = "ST-MULTI-1"
		store := &mockExitStore{}
		spy := &spyMetrics{}
		state := exitStateWithIssue(t, issueID, "In Progress")
		entry := state.Running[issueID]
		entry.AgentKind = "agent-client-protocol"
		entry.ModelName = "model-a"

		params := defaultExitParams(t, store)
		params.Metrics = spy

		HandleWorkerExit(state, WorkerResult{
			IssueID:        issueID,
			Identifier:     issueID + "-ident",
			ExitKind:       WorkerExitNormal,
			TurnsCompleted: 1,
			AgentAdapter:   "agent-client-protocol",
			ModelName:      "model-a",
			Usage:          stageUsage(),
			UsageByModel: map[string]domain.TokenUsage{
				"model-a": {InputTokens: 60, OutputTokens: 20, TotalTokens: 80},
				"model-b": {InputTokens: 40, OutputTokens: 20, TotalTokens: 60},
			},
			UsageMeasured: true,
			ReportedAmounts: []domain.ReportedAmount{
				{Unit: domain.UnitUSD, Model: "model-a", Amount: 1},
				{Unit: domain.UnitUSD, Model: "model-b", Amount: 2},
			},
		}, params)

		if len(spy.stageCosts) != 2 {
			t.Fatalf("stage costs = %v, want 2 (one per model)", spy.stageCosts)
		}
		byModel := map[string]float64{}
		for _, c := range spy.stageCosts {
			byModel[c.model] = c.usd
		}
		if byModel["model-a"] != 1 || byModel["model-b"] != 2 {
			t.Errorf("stage cost by model = %v, want model-a=1 model-b=2", byModel)
		}
	})

	t.Run("unpriced run records a run sample and no cost sample", func(t *testing.T) {
		const issueID = "ST-UNPRICED-1"
		store := &mockExitStore{}
		spy := &spyMetrics{}
		state := exitStateWithIssue(t, issueID, "In Progress")
		state.Running[issueID].AgentKind = "mock"

		params := defaultExitParams(t, store)
		params.Metrics = spy
		var logs bytes.Buffer
		params.Logger = debugLogger(t, &logs)

		HandleWorkerExit(state, WorkerResult{
			IssueID:        issueID,
			Identifier:     issueID + "-ident",
			ExitKind:       WorkerExitNormal,
			TurnsCompleted: 1,
			AgentAdapter:   "mock",
			ModelName:      "model-a",
			Usage:          stageUsage(),
			UsageMeasured:  true,
		}, params)

		if len(spy.stageCosts) != 0 {
			t.Errorf("stage costs = %v, want none for unpriced run", spy.stageCosts)
		}
		if len(spy.stageRuns) != 1 || spy.stageRuns[0].costStatus != "unpriced" || spy.stageRuns[0].billingMode != domain.BillingModeUnknown {
			t.Errorf("stage runs = %v, want one unpriced/unknown run", spy.stageRuns)
		}
		if !strings.Contains(logs.String(), "stage run telemetry") || !strings.Contains(logs.String(), "cost_status=unpriced") {
			t.Errorf("log missing unpriced stage telemetry\nlogs:\n%s", logs.String())
		}
	})
}

func TestStageTelemetryDerivation(t *testing.T) {
	t.Parallel()
	entry := &RunningEntry{JobKind: jobKindRefinement, AgentKind: "claude-code", RuleName: "backend"}
	tele := entry.stageTelemetry()
	if tele.Kind != domain.StageKindSpecRefine {
		t.Errorf("kind = %q, want spec_refine", tele.Kind)
	}
	if tele.Provider != "anthropic" || tele.BillingMode != domain.BillingModeSubscriptionEquivalent {
		t.Errorf("provider/billing = %q/%q, want anthropic/subscription_equivalent", tele.Provider, tele.BillingMode)
	}

	review := &RunningEntry{ReactionKind: ReactionKindLabelReview, AgentKind: "codex"}
	tele = review.stageTelemetry()
	if tele.Kind != domain.StageKindReview || tele.Provider != "openai" {
		t.Errorf("review kind/provider = %q/%q, want review/openai", tele.Kind, tele.Provider)
	}

	fix := &RunningEntry{ReactionKind: ReactionKindCI, AgentKind: "agent-client-protocol"}
	tele = fix.stageTelemetry()
	if tele.Kind != domain.StageKindRepair || tele.BillingMode != domain.BillingModeCash {
		t.Errorf("repair kind/billing = %q/%q, want repair/cash", tele.Kind, tele.BillingMode)
	}
}

// Regression: top-level agent labels belong to the top-level kind only.
// A refinement run under a different kind must never inherit them at exit
// (its in-flight tokens already derived its own provider/billing).
func TestHandleWorkerExit_StageTelemetryRefinementKindMismatchDoesNotInheritTopLevel(t *testing.T) {
	const issueID = "ST-REFINE-KIND-1"
	store := &mockExitStore{}
	spy := &spyMetrics{}
	state := exitStateWithIssue(t, issueID, "In Progress")
	entry := state.Running[issueID]
	entry.JobKind = jobKindRefinement
	entry.AgentKind = "claude-code"
	entry.DispatchID = "dispatch-st-kind-1"
	entry.ModelName = "model-a"

	// In flight, the entry carries no configured labels (the refine kind
	// differs from the top-level kind), so tokens derive from its kind.
	applyUsageDelta(state, entry, stageUsage(), nil, "model-a", spy)
	if len(spy.stageTokens) == 0 {
		t.Fatal("no in-flight stage tokens recorded")
	}
	for _, call := range spy.stageTokens {
		if call.provider != "anthropic" || call.billingMode != domain.BillingModeSubscriptionEquivalent {
			t.Errorf("in-flight stage token = %+v, want anthropic/subscription_equivalent", call)
		}
	}

	params := defaultExitParams(t, store)
	params.Metrics = spy
	params.AgentProvider = "openrouter"
	params.AgentBillingMode = domain.BillingModeCash
	params.ConfiguredAgentKind = "agent-client-protocol"
	var logs bytes.Buffer
	params.Logger = debugLogger(t, &logs)

	HandleWorkerExit(state, WorkerResult{
		IssueID:         issueID,
		Identifier:      issueID + "-ident",
		ExitKind:        WorkerExitNormal,
		TurnsCompleted:  1,
		AgentAdapter:    "claude-code",
		ModelName:       "model-a",
		Usage:           stageUsage(),
		UsageMeasured:   true,
		ReportedAmounts: []domain.ReportedAmount{{Unit: domain.UnitUSD, Model: "model-a", Amount: 1.5}},
	}, params)

	row := store.runHistories[0]
	if row.Provider != "anthropic" || row.BillingMode != domain.BillingModeSubscriptionEquivalent || row.StageKind != domain.StageKindSpecRefine {
		t.Errorf("row = %q/%q/%q, want anthropic/subscription_equivalent/spec_refine (no top-level contamination)", row.Provider, row.BillingMode, row.StageKind)
	}
	if len(spy.stageCosts) != 1 || spy.stageCosts[0].provider != "anthropic" || spy.stageCosts[0].billingMode != domain.BillingModeSubscriptionEquivalent {
		t.Errorf("stage costs = %v, want one anthropic/subscription_equivalent", spy.stageCosts)
	}
	if len(spy.stageRuns) != 1 || spy.stageRuns[0].provider != "anthropic" || spy.stageRuns[0].billingMode != domain.BillingModeSubscriptionEquivalent {
		t.Errorf("stage runs = %v, want one anthropic/subscription_equivalent", spy.stageRuns)
	}
	out := logs.String()
	if !strings.Contains(out, "provider=anthropic") || !strings.Contains(out, "billing_mode=subscription_equivalent") || strings.Contains(out, "provider=openrouter") {
		t.Errorf("log misattributes refinement run\nlogs:\n%s", out)
	}
}

// Regression: a dispatch rule that overrides the agent kind must not
// inherit the top-level kind's provider/billing at exit either.
func TestHandleWorkerExit_StageTelemetryRuleKindOverrideDoesNotInheritTopLevel(t *testing.T) {
	const issueID = "ST-RULE-KIND-1"
	store := &mockExitStore{}
	spy := &spyMetrics{}
	state := exitStateWithIssue(t, issueID, "In Progress")
	entry := state.Running[issueID]
	entry.AgentKind = "claude-code" // dispatch rule override kind
	entry.RuleName = "claude-lane"
	entry.ModelName = "model-a"

	params := defaultExitParams(t, store)
	params.Metrics = spy
	params.AgentProvider = "openrouter"
	params.AgentBillingMode = domain.BillingModeCash
	params.ConfiguredAgentKind = "agent-client-protocol"

	HandleWorkerExit(state, WorkerResult{
		IssueID:         issueID,
		Identifier:      issueID + "-ident",
		ExitKind:        WorkerExitNormal,
		TurnsCompleted:  1,
		AgentAdapter:    "claude-code",
		ModelName:       "model-a",
		Usage:           stageUsage(),
		UsageMeasured:   true,
		ReportedAmounts: []domain.ReportedAmount{{Unit: domain.UnitUSD, Model: "model-a", Amount: 1}},
	}, params)

	row := store.runHistories[0]
	if row.Provider != "anthropic" || row.BillingMode != domain.BillingModeSubscriptionEquivalent || row.StageKind != domain.StageKindImplement {
		t.Errorf("row = %q/%q/%q, want anthropic/subscription_equivalent/implement", row.Provider, row.BillingMode, row.StageKind)
	}
	if len(spy.stageCosts) != 1 || spy.stageCosts[0].provider != "anthropic" || spy.stageCosts[0].billingMode != domain.BillingModeSubscriptionEquivalent {
		t.Errorf("stage costs = %v, want one anthropic/subscription_equivalent", spy.stageCosts)
	}
}

func TestInheritConfiguredTelemetry(t *testing.T) {
	t.Parallel()
	provider, billing := inheritConfiguredTelemetry("agent-client-protocol", "agent-client-protocol", "openrouter", "cash")
	if provider != "openrouter" || billing != "cash" {
		t.Errorf("matching kind = %q/%q, want openrouter/cash", provider, billing)
	}
	provider, billing = inheritConfiguredTelemetry("claude-code", "agent-client-protocol", "openrouter", "cash")
	if provider != "" || billing != "" {
		t.Errorf("mismatched kind = %q/%q, want empty/empty", provider, billing)
	}
	provider, billing = inheritConfiguredTelemetry("claude-code", "", "openrouter", "cash")
	if provider != "" || billing != "" {
		t.Errorf("no configured kind = %q/%q, want empty/empty", provider, billing)
	}
}

// Regression: a non-refinement retry freezes the configured labels onto
// its entry so in-flight tokens and exit telemetry agree.
func TestHandleRetryTimer_StageTelemetryFrozenOnEntry(t *testing.T) {
	const issueID = "ST-RETRY-1"
	store := &mockRetryStore{}
	tracker := &mockRetryTracker{fetchedIssue: candidateIssue(issueID, issueID, "To Do")}
	state := retryState(t, issueID, issueID, 1)

	params := defaultRetryParams(t, store, tracker)
	params.DefaultAgentKind = "agent-client-protocol"
	params.AgentProvider = "openrouter"
	params.AgentBillingMode = domain.BillingModeCash

	HandleRetryTimer(state, issueID, params)

	entry := state.Running[issueID]
	if entry == nil {
		t.Fatal("retry did not dispatch a running entry")
	}
	if entry.AgentKind != "agent-client-protocol" {
		t.Fatalf("entry AgentKind = %q, want agent-client-protocol", entry.AgentKind)
	}
	if entry.Provider != "openrouter" || entry.BillingMode != domain.BillingModeCash {
		t.Fatalf("entry telemetry = %q/%q, want openrouter/cash frozen at retry dispatch", entry.Provider, entry.BillingMode)
	}

	spy := &spyMetrics{}
	applyUsageDelta(state, entry, stageUsage(), nil, "model-b", spy)
	if len(spy.stageTokens) == 0 {
		t.Fatal("no in-flight stage tokens recorded for retry run")
	}
	for _, call := range spy.stageTokens {
		if call.provider != "openrouter" || call.billingMode != domain.BillingModeCash {
			t.Errorf("in-flight stage token = %+v, want openrouter/cash (must match exit telemetry)", call)
		}
	}
}

func TestStageRunTelemetry_ZeroAgentPriceStillResolvesSourceAndBilling(t *testing.T) {
	t.Parallel()
	zero := 0.0
	row := &storage.RunHistory{
		IssueID:          "ST-ZERO-1",
		AgentAdapter:     "agent-client-protocol",
		CostStatus:       "estimated",
		EstimatedCostUSD: &zero,
		ModelCosts: map[string]storage.ModelCost{
			"model-a": {EstimatedCostUSD: &zero, CostStatus: "estimated", PriceSource: "agent"},
		},
		DispatchID: new("dispatch-zero"),
	}
	if got := priceSourceOfRun(row); got != domain.CostSourceAgent {
		t.Fatalf("priceSourceOfRun($0 agent part) = %q, want agent", got)
	}
	spy := &spyMetrics{}
	tele := stageTelemetry{Kind: domain.StageKindImplement, Name: domain.StageKindImplement, Provider: "acp", BillingMode: domain.BillingModeUnknown}
	billing := stageRunTelemetry(discardLogger(), spy, tele, row, "normal", "model-a", "", 1)
	if billing != domain.BillingModeCash {
		t.Errorf("billing for $0 agent price = %q, want cash", billing)
	}
}
