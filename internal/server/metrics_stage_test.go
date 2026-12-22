package server

import (
	"math"
	"testing"
)

func TestPromMetrics_StageMetrics(t *testing.T) {
	t.Parallel()
	m := newTestMetrics(t)

	m.AddTokens("input", "model-a", 10)
	m.AddStageTokens("input", "spec_refine", "refine_primary", "anthropic", "subscription_equivalent", "model-a", 7)
	m.AddStageTokens("output", "spec_eval", "", "openrouter", "cash", "model-b", 3)
	m.AddStageCost("spec_refine", "refine_primary", "anthropic", "subscription_equivalent", "agent", "model-a", 1.5)
	m.AddStageCost("implement", "", "openrouter", "cash", "agent", "model-b", 0.25)
	m.IncStageRuns("implement", "", "openrouter", "cash", "estimated", "normal")
	m.IncStageRuns("spec_eval", "eval", "anthropic", "unknown", "unpriced", "error")
	m.AddStageRuntime("implement", "", "openrouter", "model-b", 12.5)

	families := gatherFamilies(t, m)

	// Existing series are unchanged.
	if got := counterValue(t, families, "sortie_tokens_total", map[string]string{"type": "input", "model": "model-a"}); got != 10 {
		t.Errorf("sortie_tokens_total = %v, want 10", got)
	}
	if got := counterValue(t, families, "sortie_stage_tokens_total", map[string]string{
		"type": "input", "stage_kind": "spec_refine", "stage_name": "refine_primary",
		"provider": "anthropic", "billing_mode": "subscription_equivalent", "model": "model-a",
	}); got != 7 {
		t.Errorf("stage tokens spec_refine = %v, want 7", got)
	}
	if got := counterValue(t, families, "sortie_stage_tokens_total", map[string]string{
		"type": "output", "stage_kind": "spec_eval", "stage_name": "spec_eval",
		"provider": "openrouter", "billing_mode": "cash", "model": "model-b",
	}); got != 3 {
		t.Errorf("stage tokens spec_eval with default name = %v, want 3", got)
	}
	if got := counterValue(t, families, "sortie_stage_cost_usd_total", map[string]string{
		"stage_kind": "spec_refine", "stage_name": "refine_primary", "provider": "anthropic",
		"billing_mode": "subscription_equivalent", "cost_source": "agent", "model": "model-a",
	}); got != 1.5 {
		t.Errorf("stage cost = %v, want 1.5", got)
	}
	if got := counterValue(t, families, "sortie_stage_runs_total", map[string]string{
		"stage_kind": "spec_eval", "stage_name": "eval", "provider": "anthropic",
		"billing_mode": "unknown", "cost_status": "unpriced", "exit_type": "error",
	}); got != 1 {
		t.Errorf("stage runs unpriced = %v, want 1", got)
	}
	if got := counterValue(t, families, "sortie_stage_runtime_seconds_total", map[string]string{
		"stage_kind": "implement", "stage_name": "implement", "provider": "openrouter", "model": "model-b",
	}); got != 12.5 {
		t.Errorf("stage runtime = %v, want 12.5", got)
	}
}

func TestPromMetrics_StageMetricsClampAndNormalize(t *testing.T) {
	t.Parallel()
	m := newTestMetrics(t)

	// Unusable amounts record nothing instead of panicking the counter.
	m.AddStageCost("implement", "", "anthropic", "cash", "agent", "model-a", math.NaN())
	m.AddStageCost("implement", "", "anthropic", "cash", "agent", "model-a", math.Inf(1))
	m.AddStageCost("implement", "", "anthropic", "cash", "agent", "model-a", -3)
	m.AddStageCost("implement", "", "anthropic", "cash", "agent", "model-a", 0)
	m.AddStageTokens("input", "implement", "", "anthropic", "cash", "model-a", -5)
	m.AddStageRuntime("implement", "", "anthropic", "model-a", math.NaN())
	m.AddStageRuntime("implement", "", "anthropic", "model-a", -1)
	// An unknown token type records nothing.
	m.AddStageTokens("bogus", "implement", "", "anthropic", "cash", "model-a", 5)

	families := gatherFamilies(t, m)
	for _, name := range []string{"sortie_stage_cost_usd_total", "sortie_stage_tokens_total", "sortie_stage_runtime_seconds_total"} {
		if got := len(families[name].GetMetric()); got != 0 {
			// A family may be absent from gather when it holds no series; a
			// present family holds only the zero from registration, which
			// carries no children.
			t.Errorf("%s holds %d series after clamped writes, want 0", name, got)
		}
	}

	// Unbounded label values normalize into the bounded sets.
	m.AddStageTokens("input", "ISSUE-12345", "not a slug!", "Not A Provider!", "bogus-mode", "", 4)
	m.IncStageRuns("bogus", "x", "y", "bogus", "bogus", "bogus")
	families = gatherFamilies(t, m)
	if got := counterValue(t, families, "sortie_stage_tokens_total", map[string]string{
		"type": "input", "stage_kind": "other", "stage_name": "other",
		"provider": "unknown", "billing_mode": "unknown", "model": "<none>",
	}); got != 4 {
		t.Errorf("normalized stage tokens = %v, want 4", got)
	}
	if got := counterValue(t, families, "sortie_stage_runs_total", map[string]string{
		"stage_kind": "other", "stage_name": "x", "provider": "y",
		"billing_mode": "unknown", "cost_status": "unmeasured", "exit_type": "error",
	}); got != 1 {
		t.Errorf("normalized stage runs = %v, want 1", got)
	}
}
