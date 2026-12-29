package prompt

import (
	"strings"
	"testing"
)

func TestWithReadinessRendersStageContext(t *testing.T) {
	t.Parallel()
	tmpl, err := Parse("score={{ .readiness.score }} verdict={{ .readiness.verdict }} stage={{ .readiness.stage_name }}/{{ .readiness.stage_kind }} unsettled={{ .readiness.design_unsettled }} failed={{ range .readiness.failed_criteria }}{{ .id }}:{{ .grade }} {{ end }}gaps={{ range .readiness.prior_gaps }}{{ .stage }}/{{ .category }}/{{ .severity }}:{{ .description }} files={{ join \",\" .files }} {{ end }}spec={{ .readiness.current_spec }} prior={{ range .readiness.prior_stages }}{{ .name }}={{ .verdict }} {{ end }}", "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	rc := ReadinessContext{
		Score:           1.5,
		Verdict:         "not_ready",
		DesignUnsettled: true,
		StageName:       "refine-primary",
		StageKind:       "spec_refine",
		CurrentSpec:     "draft spec",
		Criteria: []ReadinessCriterion{
			{ID: "acceptance", Name: "Acceptance", Grade: "fail", Gap: "add outcomes"},
			{ID: "files", Name: "Files", Grade: "pass"},
		},
		PriorStages: []ReadinessPriorStage{{
			Name: "eval", Kind: "spec_eval", Verdict: "refine", Summary: "s",
			Gaps: []ReadinessGap{{Stage: "eval", Category: "files", Severity: "major", Description: "missing refs", Files: []string{"a.go", "b.go"}}},
		}},
	}
	out, err := tmpl.Render(map[string]any{"title": "t"}, nil, RunContext{TurnNumber: 1, MaxTurns: 1}, WithReadiness(rc))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"score=1.5", "verdict=not_ready", "stage=refine-primary/spec_refine",
		"unsettled=true", "failed=acceptance:fail", "eval/files/major:missing refs files=a.go,b.go",
		"spec=draft spec", "prior=eval=refine",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered %q, want substring %q", out, want)
		}
	}
}

func TestBaseBranchDefaultsAndOverrides(t *testing.T) {
	t.Parallel()
	tmpl, err := Parse("base='{{ .base_branch }}'", "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := tmpl.Render(map[string]any{}, nil, RunContext{})
	if err != nil {
		t.Fatal(err)
	}
	if out != "base=''" {
		t.Fatalf("default rendered %q, want empty base_branch", out)
	}
	out, err = tmpl.Render(map[string]any{}, nil, RunContext{}, WithBaseBranch("epic/PROJ-1"))
	if err != nil {
		t.Fatal(err)
	}
	if out != "base='epic/PROJ-1'" {
		t.Fatalf("with branch rendered %q", out)
	}
	if warnings := AnalyzeTemplate(tmpl); len(warnings) != 0 {
		t.Fatalf("AnalyzeTemplate warnings = %v, want none for base_branch", warnings)
	}
}

func TestReadinessDefaultsRenderEmpty(t *testing.T) {
	t.Parallel()
	tmpl, err := Parse("failed={{ len .readiness.failed_criteria }} gaps={{ len .readiness.prior_gaps }} spec='{{ .readiness.current_spec }}'", "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	// No WithReadiness: the seeded empty context keeps missingkey=error happy.
	out, err := tmpl.Render(map[string]any{}, nil, RunContext{})
	if err != nil {
		t.Fatal(err)
	}
	if out != "failed=0 gaps=0 spec=''" {
		t.Fatalf("rendered %q", out)
	}
}
