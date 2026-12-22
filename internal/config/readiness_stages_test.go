package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stageGateRaw(stages []any) map[string]any {
	return map[string]any{
		"readiness": map[string]any{
			"gate": map[string]any{
				"enabled": true,
				"lanes":   []any{"implement"},
				"stages":  stages,
			},
		},
	}
}

func validStage(name, kind string) map[string]any {
	return map[string]any{
		"name": name,
		"kind": kind,
		"agent": map[string]any{
			"kind": "claude-code",
		},
		"max_turns":    4,
		"max_cost_usd": 0.5,
	}
}

func TestReadinessStagesParse(t *testing.T) {
	t.Parallel()
	scoreBelow := 2.0
	_ = scoreBelow
	cfg, err := NewServiceConfig(map[string]any{
		"readiness": map[string]any{
			"gate": map[string]any{
				"enabled": true,
				"lanes":   []any{"implement"},
				"stages": []any{
					map[string]any{
						"name":            "eval",
						"kind":            "spec_eval",
						"agent":           map[string]any{"kind": "agent-client-protocol", "model": "m1", "effort": "medium", "args": []any{"--x"}, "provider": "anthropic", "billing_mode": "cash"},
						"prompt":          "",
						"turn_timeout_ms": 180000,
						"max_turns":       8,
						"max_cost_usd":    0.25,
						"max_tokens":      100000,
						"checkout":        true,
						"on_error":        "refine",
						"when": map[string]any{
							"deterministic_verdicts": []any{"ready", "borderline"},
							"labels_any":             []any{"security"},
							"score_below":            2.0,
						},
					},
					map[string]any{
						"name":         "refine-primary",
						"kind":         "spec_refine",
						"agent":        map[string]any{"kind": "claude-code", "effort": "high"},
						"max_turns":    12,
						"max_cost_usd": 0.5,
						"when": map[string]any{
							"prior_verdicts": []any{"refine"},
							"prior_stage":    "eval",
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stages := cfg.Readiness.Gate.Stages
	if len(stages) != 2 {
		t.Fatalf("stages = %+v, want 2", stages)
	}
	eval := stages[0]
	if eval.Name != "eval" || eval.Kind != StageKindSpecEval || !eval.Enabled {
		t.Fatalf("eval stage = %+v", eval)
	}
	if eval.Agent.Kind != "agent-client-protocol" || eval.Agent.Model != "m1" || eval.Agent.Effort != "medium" || len(eval.Agent.Args) != 1 {
		t.Fatalf("eval agent = %+v", eval.Agent)
	}
	if eval.Agent.Provider != "anthropic" || eval.Agent.BillingMode != "cash" {
		t.Fatalf("eval agent telemetry = %q/%q, want anthropic/cash", eval.Agent.Provider, eval.Agent.BillingMode)
	}
	if eval.TurnTimeoutMS != 180000 || eval.MaxTurns != 8 || eval.MaxCostUSD != 0.25 || eval.MaxTokens != 100000 {
		t.Fatalf("eval budgets = %+v", eval)
	}
	if eval.Checkout == nil || !*eval.Checkout || eval.OnError != StageOnErrorRefine {
		t.Fatalf("eval checkout/on_error = %+v", eval)
	}
	if eval.When.ScoreBelow == nil || *eval.When.ScoreBelow != 2.0 {
		t.Fatalf("score_below = %+v", eval.When)
	}
	if eval.When.DeterministicVerdicts[0] != "ready" || len(eval.When.LabelsAny) != 1 {
		t.Fatalf("eval when = %+v", eval.When)
	}
	refine := stages[1]
	if refine.OnError != StageOnErrorPark {
		t.Fatalf("on_error default = %q, want park", refine.OnError)
	}
	if refine.When.PriorStage != "eval" || len(refine.When.PriorVerdicts) != 1 {
		t.Fatalf("refine when = %+v", refine.When)
	}
	if refine.Checkout != nil {
		t.Fatalf("checkout default = %v, want nil (inherit)", *refine.Checkout)
	}
}

func TestReadinessStagesLegacyNormalization(t *testing.T) {
	t.Parallel()
	cfg, err := NewServiceConfig(map[string]any{
		"readiness": map[string]any{
			"gate": map[string]any{
				"enabled": true,
				"lanes":   []any{"implement"},
				"trigger": "borderline",
				"refine_agent": map[string]any{
					"kind":         "claude-code",
					"model":        "strong",
					"provider":     "anthropic",
					"billing_mode": "subscription_equivalent",
					"args":         []any{"--flag"},
					"max_turns":    3,
					"max_cost_usd": 1.5,
					"prompt":       "Refine {{ .issue.title }} with {{ .readiness.score }}",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gate := cfg.Readiness.Gate
	if len(gate.Stages) != 1 {
		t.Fatalf("stages = %+v, want the legacy stage", gate.Stages)
	}
	stage := gate.Stages[0]
	if stage.Name != "refine" || stage.Kind != StageKindSpecRefine || !stage.Enabled {
		t.Fatalf("stage = %+v", stage)
	}
	if stage.Agent.Kind != "claude-code" || stage.Agent.Model != "strong" || len(stage.Agent.Args) != 1 {
		t.Fatalf("stage agent = %+v", stage.Agent)
	}
	if stage.Agent.Provider != "anthropic" || stage.Agent.BillingMode != "subscription_equivalent" {
		t.Fatalf("stage agent telemetry = %q/%q, want the legacy refine_agent labels copied", stage.Agent.Provider, stage.Agent.BillingMode)
	}
	if stage.MaxTurns != 3 || stage.MaxCostUSD != 1.5 || stage.OnError != StageOnErrorPark {
		t.Fatalf("stage budgets = %+v", stage)
	}
	if len(stage.When.DeterministicVerdicts) != 2 || stage.When.DeterministicVerdicts[1] != "borderline" {
		t.Fatalf("when = %+v, want not_ready+borderline from the trigger", stage.When)
	}
	// The prompt template compiles against the readiness context.
	g := cfg.Readiness.Gate
	if err := ResolveReadinessGate(&g, t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
	if g.Stages[0].Prompt == "" || g.RefineAgent.Prompt == "" {
		t.Fatalf("resolved prompts = %+v / %+v", g.Stages[0].Prompt, g.RefineAgent.Prompt)
	}
}

func TestReadinessStagesMutualExclusion(t *testing.T) {
	t.Parallel()
	raw := stageGateRaw([]any{validStage("refine", "spec_refine")})
	raw["readiness"].(map[string]any)["gate"].(map[string]any)["refine_agent"] = map[string]any{"kind": "claude-code"}
	_, err := NewServiceConfig(raw)
	assertConfigErrorField(t, err, "readiness.gate.stages")
}

func TestReadinessStagesValidation(t *testing.T) {
	t.Parallel()
	mutate := func(stage map[string]any, key string, value any) map[string]any {
		stage[key] = value
		return stage
	}
	tests := []struct {
		name      string
		stages    []any
		wantField string
	}{
		{name: "duplicate name", stages: []any{validStage("a", "spec_refine"), validStage("a", "spec_refine")}, wantField: "readiness.gate.stages[1].name"},
		{name: "bad name", stages: []any{validStage("a b", "spec_refine")}, wantField: "readiness.gate.stages[0].name"},
		{name: "missing name", stages: []any{map[string]any{"kind": "spec_refine"}}, wantField: "readiness.gate.stages[0].name"},
		{name: "bad kind", stages: []any{validStage("a", "other")}, wantField: "readiness.gate.stages[0].kind"},
		{name: "missing agent kind", stages: []any{mutate(validStage("a", "spec_refine"), "agent", map[string]any{"model": "m"})}, wantField: "readiness.gate.stages[0].agent.kind"},
		{name: "missing agent", stages: []any{map[string]any{"name": "a", "kind": "spec_refine", "max_turns": 1, "max_cost_usd": 1.0}}, wantField: "readiness.gate.stages[0].agent.kind"},
		{name: "zero max turns", stages: []any{mutate(validStage("a", "spec_refine"), "max_turns", 0)}, wantField: "readiness.gate.stages[0].max_turns"},
		{name: "zero max cost", stages: []any{mutate(validStage("a", "spec_refine"), "max_cost_usd", 0)}, wantField: "readiness.gate.stages[0].max_cost_usd"},
		{name: "bad turn timeout", stages: []any{mutate(validStage("a", "spec_refine"), "turn_timeout_ms", -1)}, wantField: "readiness.gate.stages[0].turn_timeout_ms"},
		{name: "bad on error", stages: []any{mutate(validStage("a", "spec_refine"), "on_error", "ignore")}, wantField: "readiness.gate.stages[0].on_error"},
		{name: "refine on_error on spec_refine", stages: []any{mutate(validStage("a", "spec_refine"), "on_error", "refine")}, wantField: "readiness.gate.stages[0].on_error"},
		{name: "unknown stage key", stages: []any{mutate(validStage("a", "spec_refine"), "bogus", true)}, wantField: "readiness.gate.stages[0].bogus"},
		{name: "bad deterministic verdict", stages: []any{mutate(validStage("a", "spec_refine"), "when", map[string]any{"deterministic_verdicts": []any{"meh"}})}, wantField: "readiness.gate.stages[0].when.deterministic_verdicts[0]"},
		{name: "bad failed criterion", stages: []any{mutate(validStage("a", "spec_refine"), "when", map[string]any{"failed_criteria_any": []any{"nope"}})}, wantField: "readiness.gate.stages[0].when.failed_criteria_any[0]"},
		{name: "bad prior verdict", stages: []any{mutate(validStage("a", "spec_refine"), "when", map[string]any{"prior_verdicts": []any{"meh"}})}, wantField: "readiness.gate.stages[0].when.prior_verdicts[0]"},
		{name: "score below out of range", stages: []any{mutate(validStage("a", "spec_refine"), "when", map[string]any{"score_below": 9.0})}, wantField: "readiness.gate.stages[0].when.score_below"},
		{name: "prior stage self", stages: []any{mutate(validStage("a", "spec_refine"), "when", map[string]any{"prior_stage": "a"})}, wantField: "readiness.gate.stages[0].when.prior_stage"},
		{name: "prior stage forward", stages: []any{
			mutate(validStage("a", "spec_refine"), "when", map[string]any{"prior_stage": "b"}),
			validStage("b", "spec_refine"),
		}, wantField: "readiness.gate.stages[0].when.prior_stage"},
		{name: "prior stage unknown", stages: []any{mutate(validStage("a", "spec_refine"), "when", map[string]any{"prior_stage": "ghost"})}, wantField: "readiness.gate.stages[0].when.prior_stage"},
		{name: "bad stage billing mode", stages: []any{mutate(validStage("a", "spec_refine"), "agent", map[string]any{"kind": "claude-code", "billing_mode": "free"})}, wantField: "readiness.gate.stages[0].agent.billing_mode"},
		{name: "bad stage provider", stages: []any{mutate(validStage("a", "spec_refine"), "agent", map[string]any{"kind": "claude-code", "provider": "Not A Slug!"})}, wantField: "readiness.gate.stages[0].agent.provider"},
		{name: "stages not a list", stages: nil, wantField: "readiness.gate.stages"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			raw := stageGateRaw(tt.stages)
			if tt.name == "stages not a list" {
				raw["readiness"].(map[string]any)["gate"].(map[string]any)["stages"] = "nope"
			}
			_, err := NewServiceConfig(raw)
			assertConfigErrorField(t, err, tt.wantField)
		})
	}
}

func TestReadinessStagesDisabledSkipsAgentRequirement(t *testing.T) {
	t.Parallel()
	stage := map[string]any{"name": "off", "kind": "spec_eval", "enabled": false}
	cfg, err := NewServiceConfig(stageGateRaw([]any{stage, validStage("on", "spec_refine")}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Readiness.Gate.Stages[0].Enabled {
		t.Fatalf("stage 0 = %+v, want disabled", cfg.Readiness.Gate.Stages[0])
	}
	if cfg.Readiness.Gate.Stages[0].OnError != StageOnErrorPark {
		t.Fatalf("on_error = %q, want park default", cfg.Readiness.Gate.Stages[0].OnError)
	}
}

func TestReadinessStagePromptResolution(t *testing.T) {
	t.Parallel()
	dir := mkDispatchDir(t)
	if err := os.WriteFile(filepath.Join(dir, "stage.md"), []byte("Stage {{ .readiness.stage_name }} sees {{ .issue.title }}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	known := func(kind string) bool { return kind == "claude-code" }

	stage := validStage("refine", "spec_refine")
	stage["prompt"] = "stage.md"
	cfg, err := NewServiceConfig(stageGateRaw([]any{stage}))
	if err != nil {
		t.Fatal(err)
	}
	gate := cfg.Readiness.Gate
	if err := ResolveReadinessGate(&gate, dir, known); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gate.Stages[0].Prompt, "Stage {{ .readiness.stage_name }}") {
		t.Fatalf("prompt = %q, want the file body", gate.Stages[0].Prompt)
	}

	// Unknown agent kind is rejected with the stage field.
	stage2 := validStage("refine", "spec_refine")
	stage2["agent"] = map[string]any{"kind": "not-an-agent"}
	cfg2, err := NewServiceConfig(stageGateRaw([]any{stage2}))
	if err != nil {
		t.Fatal(err)
	}
	gate2 := cfg2.Readiness.Gate
	err = ResolveReadinessGate(&gate2, dir, known)
	assertConfigErrorField(t, err, "readiness.gate.stages[0].agent.kind")

	// A template naming an unknown readiness key fails the load.
	stage3 := validStage("refine", "spec_refine")
	stage3["prompt"] = "Refine now {{ .readiness.bogus }}"
	cfg3, err := NewServiceConfig(stageGateRaw([]any{stage3}))
	if err != nil {
		t.Fatal(err)
	}
	gate3 := cfg3.Readiness.Gate
	err = ResolveReadinessGate(&gate3, dir, known)
	assertConfigErrorField(t, err, "readiness.gate.stages[0].prompt")
}
