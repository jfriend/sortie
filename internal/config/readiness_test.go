package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildReadinessConfig(t *testing.T) {
	t.Parallel()

	t.Run("absent key is on with comments", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if cfg.Readiness.Enabled != true || cfg.Readiness.Comment != true {
			t.Errorf("Readiness = %+v, want enabled with comments", cfg.Readiness)
		}
		if cfg.Readiness.Thresholds != (ReadinessThresholds{Ready: 4, Borderline: 2.5}) {
			t.Errorf("thresholds = %+v", cfg.Readiness.Thresholds)
		}
		if cfg.Readiness.Criteria.Scope.MaxBodyChars != 8000 ||
			cfg.Readiness.Criteria.Scope.MaxChecklistItems != 15 ||
			cfg.Readiness.Criteria.Scope.MaxAreas != 6 {
			t.Errorf("scope = %+v", cfg.Readiness.Criteria.Scope)
		}
		if _, ok := cfg.extensions["readiness"]; ok {
			t.Error("readiness leaked into extensions")
		}
	})

	t.Run("empty block keeps the defaults", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{"readiness": map[string]any{}})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if !cfg.Readiness.Enabled || !cfg.Readiness.Comment || cfg.Readiness.Thresholds.Ready != 4 {
			t.Errorf("Readiness = %+v, want defaults", cfg.Readiness)
		}
	})

	t.Run("enabled false still validates the rest", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"readiness": map[string]any{
				"enabled": false,
				"thresholds": map[string]any{
					"ready":      1,
					"borderline": 4,
				},
			},
		})
		assertConfigErrorField(t, err, "readiness.thresholds.ready")
	})

	t.Run("comment false leaves scoring on", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"readiness": map[string]any{"comment": false},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if !cfg.Readiness.Enabled || cfg.Readiness.Comment {
			t.Errorf("Readiness = %+v, want enabled with comments off", cfg.Readiness)
		}
	})

	t.Run("thresholds and extra patterns", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"readiness": map[string]any{
				"thresholds": map[string]any{"ready": 5, "borderline": 0},
				"criteria": map[string]any{
					"acceptance": map[string]any{"headings": []any{"Ready when"}},
					"files":      map[string]any{"patterns": []any{"WORKFLOW"}},
					"scope":      map[string]any{"max_body_chars": float64(100)},
					"questions":  map[string]any{"markers": []any{"WIP"}},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if cfg.Readiness.Thresholds.Ready != 5 || cfg.Readiness.Thresholds.Borderline != 0 {
			t.Errorf("thresholds = %+v", cfg.Readiness.Thresholds)
		}
		if len(cfg.Readiness.Criteria.Acceptance.Headings) != 1 || cfg.Readiness.Criteria.Acceptance.Headings[0] != "Ready when" {
			t.Errorf("headings = %v", cfg.Readiness.Criteria.Acceptance.Headings)
		}
		if cfg.Readiness.Criteria.Scope.MaxBodyChars != 100 {
			t.Errorf("max body = %d, want 100", cfg.Readiness.Criteria.Scope.MaxBodyChars)
		}
	})

	t.Run("zero value stays off", func(t *testing.T) {
		t.Parallel()
		var cfg ServiceConfig
		if cfg.Readiness.Enabled || cfg.Readiness.Comment {
			t.Errorf("zero Readiness = %+v, want off", cfg.Readiness)
		}
	})
}

func TestBuildReadinessGate(t *testing.T) {
	t.Parallel()

	cfg, err := NewServiceConfig(map[string]any{})
	if err != nil {
		t.Fatalf("NewServiceConfig: %v", err)
	}
	if cfg.Readiness.Gate.Enabled || len(cfg.Readiness.Gate.Lanes) != 0 || cfg.Readiness.Gate.Trigger != GateTriggerNotReady || cfg.Readiness.Gate.ParkLabel != DefaultParkLabel {
		t.Fatalf("default gate = %+v, want off", cfg.Readiness.Gate)
	}
	if cfg.Readiness.Gate.AppliesTo("dsh", []string{"lane:dsh"}) {
		t.Fatal("default gate applied to a lane")
	}

	armed, err := NewServiceConfig(map[string]any{"readiness": map[string]any{"gate": map[string]any{
		"enabled": true,
		"lanes":   []any{"lane:dsh"},
		"refine_agent": map[string]any{
			"kind": "claude-code", "model": "strong-model", "max_turns": 4, "max_cost_usd": 2,
		},
	}}})
	if err != nil {
		t.Fatalf("armed: %v", err)
	}
	gate := armed.Readiness.Gate
	if !gate.Enabled || !gate.AppliesTo("dsh", []string{"lane:dsh"}) || gate.AppliesTo("other", []string{"lane:other"}) {
		t.Fatalf("armed gate = %+v", gate)
	}
	if gate.Triggers("ready") || gate.Triggers("borderline") || !gate.Triggers("not_ready") {
		t.Fatalf("default trigger held the wrong verdicts: %+v", gate)
	}
	if gate.RefineAgent.Kind != "claude-code" || gate.RefineAgent.Model != "strong-model" || gate.RefineAgent.MaxTurns != 4 || gate.RefineAgent.MaxCostUSD != 2 {
		t.Fatalf("refine agent = %+v", gate.RefineAgent)
	}
}

func TestBuildReadinessConfigErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		raw       map[string]any
		wantField string
	}{
		{name: "not a map", raw: map[string]any{"readiness": "yes"}, wantField: "readiness"},
		{name: "unknown key", raw: map[string]any{"readiness": map[string]any{"score": true}}, wantField: "readiness.score"},
		{name: "enabled not a bool", raw: map[string]any{"readiness": map[string]any{"enabled": "yes"}}, wantField: "readiness.enabled"},
		{name: "ready below borderline", raw: map[string]any{"readiness": map[string]any{"thresholds": map[string]any{"ready": 1, "borderline": 2}}}, wantField: "readiness.thresholds.ready"},
		{name: "ready above 5", raw: map[string]any{"readiness": map[string]any{"thresholds": map[string]any{"ready": 6}}}, wantField: "readiness.thresholds.ready"},
		{name: "bad pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"files": map[string]any{"patterns": []any{"("}}}}}, wantField: "readiness.criteria.files.patterns[0]"},
		{name: "bad scope ignore pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"scope": map[string]any{"ignore_patterns": []any{"("}}}}}, wantField: "readiness.criteria.scope.ignore_patterns[0]"},
		{name: "bad epic override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"scope": map[string]any{"epic_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.scope.epic_patterns_override[0]"},
		{name: "bad and also override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"scope": map[string]any{"and_also_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.scope.and_also_patterns_override[0]"},
		{name: "bad file ext override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"files": map[string]any{"file_ext_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.files.file_ext_patterns_override[0]"},
		{name: "bad named area override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"files": map[string]any{"named_area_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.files.named_area_patterns_override[0]"},
		{name: "bad vague area override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"files": map[string]any{"vague_area_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.files.vague_area_patterns_override[0]"},
		{name: "bad verify command override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"test_plan": map[string]any{"verify_command_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.test_plan.verify_command_patterns_override[0]"},
		{name: "bad test word override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"test_plan": map[string]any{"test_word_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.test_plan.test_word_patterns_override[0]"},
		{name: "bad unsettled override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"questions": map[string]any{"unsettled_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.questions.unsettled_patterns_override[0]"},
		{name: "bad settled inline override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"questions": map[string]any{"settled_inline_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.questions.settled_inline_patterns_override[0]"},
		{name: "bad negated before override pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"questions": map[string]any{"negated_before_patterns_override": []any{"("}}}}}, wantField: "readiness.criteria.questions.negated_before_patterns_override[0]"},
		{name: "unknown scope override key", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"scope": map[string]any{"epic_override": []any{"x"}}}}}, wantField: "readiness.criteria.scope.epic_override"},
		{name: "blank marker", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"questions": map[string]any{"markers": []any{"  "}}}}}, wantField: "readiness.criteria.questions.markers[0]"},
		{name: "marker not a string", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"questions": map[string]any{"markers": []any{1}}}}}, wantField: "readiness.criteria.questions.markers[0]"},
		{name: "files headings rejected", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"files": map[string]any{"headings": []any{"Files"}}}}}, wantField: "readiness.criteria.files.headings"},
		{name: "scope not positive", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"scope": map[string]any{"max_areas": 0}}}}, wantField: "readiness.criteria.scope.max_areas"},
		{name: "gate trigger", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"trigger": "ready"}}}, wantField: "readiness.gate.trigger"},
		{name: "gate enabled without kind", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"enabled": true, "refine_agent": map[string]any{"max_turns": 1, "max_cost_usd": 1}}}}, wantField: "readiness.gate.refine_agent.kind"},
		{name: "gate enabled without turns", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"enabled": true, "refine_agent": map[string]any{"kind": "claude-code", "max_cost_usd": 1}}}}, wantField: "readiness.gate.refine_agent.max_turns"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewServiceConfig(tt.raw)
			assertConfigErrorField(t, err, tt.wantField)
		})
	}
}

func TestReadinessGateRefineCheckout(t *testing.T) {
	t.Parallel()

	build := func(gate map[string]any) (ServiceConfig, error) {
		return NewServiceConfig(map[string]any{"readiness": map[string]any{"gate": gate}})
	}
	def, err := NewServiceConfig(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if !def.Readiness.Gate.RefineCheckout {
		t.Error("refine_checkout default = false, want true")
	}
	on, err := build(map[string]any{"enabled": false})
	if err != nil || !on.Readiness.Gate.RefineCheckout {
		t.Errorf("gate without the key: checkout = %v err = %v, want true", on.Readiness.Gate.RefineCheckout, err)
	}
	off, err := build(map[string]any{"refine_checkout": false})
	if err != nil || off.Readiness.Gate.RefineCheckout {
		t.Errorf("refine_checkout false: checkout = %v err = %v", off.Readiness.Gate.RefineCheckout, err)
	}
	if _, err := build(map[string]any{"refine_checkout": "yes"}); err == nil || !strings.Contains(err.Error(), "readiness.gate.refine_checkout") {
		t.Errorf("a non-bool refine_checkout error = %v", err)
	}
}

func TestReadinessGateTargetBranchFromIssueBody(t *testing.T) {
	t.Parallel()

	build := func(gate map[string]any) (ServiceConfig, error) {
		return NewServiceConfig(map[string]any{"readiness": map[string]any{"gate": gate}})
	}
	def, err := NewServiceConfig(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if def.Readiness.Gate.TargetBranchFromIssueBody {
		t.Error("target_branch_from_issue_body default = true, want false")
	}
	on, err := build(map[string]any{"target_branch_from_issue_body": true})
	if err != nil || !on.Readiness.Gate.TargetBranchFromIssueBody {
		t.Errorf("target_branch_from_issue_body true: got %v err = %v", on.Readiness.Gate.TargetBranchFromIssueBody, err)
	}
	off, err := build(map[string]any{"target_branch_from_issue_body": false})
	if err != nil || off.Readiness.Gate.TargetBranchFromIssueBody {
		t.Errorf("target_branch_from_issue_body false: got %v err = %v", off.Readiness.Gate.TargetBranchFromIssueBody, err)
	}
	if _, err := build(map[string]any{"target_branch_from_issue_body": "yes"}); err == nil || !strings.Contains(err.Error(), "readiness.gate.target_branch_from_issue_body") {
		t.Errorf("a non-bool target_branch_from_issue_body error = %v", err)
	}
}

func TestRefineAgentPromptAndArgs(t *testing.T) {
	t.Parallel()

	known := func(kind string) bool { return kind == "claude-code" || kind == "agent-client-protocol" }

	t.Run("inline prompt and args", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{"readiness": map[string]any{"gate": map[string]any{
			"base_branch": "release/2.0",
			"refine_agent": map[string]any{
				"kind":   "claude-code",
				"args":   []any{"--deny-tool", "shell"},
				"prompt": "Refine {{ .issue.title }} on {{ .base_branch }}\n",
			},
		}}})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if cfg.Readiness.Gate.BaseBranch != "release/2.0" {
			t.Fatalf("base branch = %q", cfg.Readiness.Gate.BaseBranch)
		}
		gate := cfg.Readiness.Gate
		if err := ResolveReadinessGate(&gate, t.TempDir(), known); err != nil {
			t.Fatalf("ResolveReadinessGate: %v", err)
		}
		if gate.RefineAgent.Prompt != "Refine {{ .issue.title }} on {{ .base_branch }}" {
			t.Fatalf("prompt = %q", gate.RefineAgent.Prompt)
		}
		if len(gate.RefineAgent.Args) != 2 || gate.RefineAgent.Args[0] != "--deny-tool" || gate.RefineAgent.Args[1] != "shell" {
			t.Fatalf("args = %#v", gate.RefineAgent.Args)
		}
	})

	t.Run("prompt file", func(t *testing.T) {
		t.Parallel()
		dir := mkDispatchDir(t)
		body := "File prompt for {{ .issue.title }} on {{ .base_branch }}\n"
		if err := os.WriteFile(filepath.Join(dir, "refine.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := NewServiceConfig(map[string]any{"readiness": map[string]any{"gate": map[string]any{
			"refine_agent": map[string]any{"prompt": "refine.md"},
		}}})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		gate := cfg.Readiness.Gate
		if err := ResolveReadinessGate(&gate, dir, known); err != nil {
			t.Fatalf("ResolveReadinessGate: %v", err)
		}
		if gate.RefineAgent.Prompt != body {
			t.Fatalf("prompt = %q, want the file body", gate.RefineAgent.Prompt)
		}
		if gate.BaseBranch != DefaultBaseBranch {
			t.Fatalf("base branch = %q, want %q", gate.BaseBranch, DefaultBaseBranch)
		}
	})

	t.Run("default prompt stays empty", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		gate := cfg.Readiness.Gate
		if err := ResolveReadinessGate(&gate, t.TempDir(), known); err != nil {
			t.Fatal(err)
		}
		if gate.RefineAgent.Prompt != "" || gate.BaseBranch != DefaultBaseBranch {
			t.Fatalf("gate = %+v, want the built-in prompt and the default branch", gate)
		}
	})
}

func TestRefineAgentPromptAndKindErrors(t *testing.T) {
	t.Parallel()

	known := func(kind string) bool { return kind == "claude-code" }

	dir := mkDispatchDir(t)
	if err := os.WriteFile(filepath.Join(dir, "broken.md"), []byte("Hello {{ .not_a_field }}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "front.md"), []byte("---\ntitle: x\n---\nHi {{ .issue.title }}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		raw       map[string]any
		wantField string
		resolve   bool
	}{
		{name: "prompt not a string", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"prompt": 1}}}}, wantField: "readiness.gate.refine_agent.prompt"},
		{name: "empty prompt", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"prompt": "  "}}}}, wantField: "readiness.gate.refine_agent.prompt"},
		{name: "args not a list", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"args": "--x"}}}}, wantField: "readiness.gate.refine_agent.args"},
		{name: "empty arg", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"args": []any{"--x", ""}}}}}, wantField: "readiness.gate.refine_agent.args[1]"},
		{name: "base branch blank", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"base_branch": "  "}}}, wantField: "readiness.gate.base_branch"},
		{name: "base branch has a space", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"base_branch": "release 2"}}}, wantField: "readiness.gate.base_branch"},
		{name: "unknown prompt key", raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"system": "x"}}}}, wantField: "readiness.gate.refine_agent.system"},
		{name: "inline prompt does not parse", resolve: true, raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"prompt": "Hello {{ .not_a_field }}"}}}}, wantField: "readiness.gate.refine_agent.prompt"},
		{name: "prompt file missing", resolve: true, raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"prompt": "missing.md"}}}}, wantField: "readiness.gate.refine_agent.prompt"},
		{name: "prompt path is absolute", resolve: true, raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"prompt": "/tmp/refine.md"}}}}, wantField: "readiness.gate.refine_agent.prompt"},
		{name: "prompt file has an unknown field", resolve: true, raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"prompt": "broken.md"}}}}, wantField: "readiness.gate.refine_agent.prompt"},
		{name: "prompt file has front matter", resolve: true, raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"prompt": "front.md"}}}}, wantField: "readiness.gate.refine_agent.prompt"},
		{name: "unknown kind", resolve: true, raw: map[string]any{"readiness": map[string]any{"gate": map[string]any{"refine_agent": map[string]any{"kind": "not-an-agent"}}}}, wantField: "readiness.gate.refine_agent.kind"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := NewServiceConfig(tt.raw)
			if !tt.resolve {
				assertConfigErrorField(t, err, tt.wantField)
				return
			}
			if err != nil {
				t.Fatalf("NewServiceConfig: %v", err)
			}
			gate := cfg.Readiness.Gate
			err = ResolveReadinessGate(&gate, dir, known)
			assertConfigErrorField(t, err, tt.wantField)
			if tt.name == "unknown kind" && (err == nil || !strings.Contains(err.Error(), `unknown agent kind "not-an-agent"`)) {
				t.Errorf("error = %v, want the unknown kind named", err)
			}
		})
	}
}

func TestReadinessOverridesConfig(t *testing.T) {
	t.Parallel()

	t.Run("absent overrides stay nil", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		c := cfg.Readiness.Criteria
		if c.Acceptance.HeadingsOverride != nil || c.Files.FileExtPatternsOverride != nil ||
			c.Files.NamedAreaPatternsOverride != nil || c.Files.VagueAreaPatternsOverride != nil ||
			c.TestPlan.HeadingsOverride != nil || c.TestPlan.VerifyCommandPatternsOverride != nil ||
			c.TestPlan.TestWordPatternsOverride != nil || c.Scope.EpicPatternsOverride != nil ||
			c.Scope.AndAlsoPatternsOverride != nil || c.Questions.MarkersOverride != nil ||
			c.Questions.UnsettledPatternsOverride != nil || c.Questions.SettledHeadingsOverride != nil ||
			c.Questions.SettledInlinePatternsOverride != nil || c.Questions.NegatedBeforePatternsOverride != nil {
			t.Errorf("absent overrides = %+v, want all nil so defaults apply", c)
		}
		if len(c.Scope.IgnorePatterns) != 0 {
			t.Errorf("ignore patterns = %v, want empty", c.Scope.IgnorePatterns)
		}
	})

	t.Run("overrides and explicit empty overrides", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"readiness": map[string]any{
				"criteria": map[string]any{
					"acceptance": map[string]any{
						"headings":          []any{"Extra heading"},
						"headings_override": []any{},
					},
					"files": map[string]any{
						"patterns":                   []any{"WORKFLOW"},
						"file_ext_patterns_override": []any{`\.txt$`},
					},
					"test_plan": map[string]any{
						"headings_override":                []any{"Manual check"},
						"verify_command_patterns_override": []any{`runme`},
						"test_word_patterns_override":      []any{},
					},
					"scope": map[string]any{
						"ignore_patterns":            []any{`epic/\S+`},
						"epic_patterns_override":     []any{`(?i)\bmega\b`},
						"and_also_patterns_override": []any{},
					},
					"questions": map[string]any{
						"markers":                          []any{"WIP"},
						"markers_override":                 []any{"UNKNOWN"},
						"unsettled_patterns_override":      []any{`probe`},
						"settled_headings_override":        []any{"Plan"},
						"settled_inline_patterns_override": []any{`(?im)^Plan:[ \t]*(\S.*)$`},
						"negated_before_patterns_override": []any{`(?i)\bskip\b`},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		c := cfg.Readiness.Criteria
		if c.Acceptance.HeadingsOverride == nil || len(*c.Acceptance.HeadingsOverride) != 0 {
			t.Errorf("acceptance headings_override = %v, want non-nil empty", c.Acceptance.HeadingsOverride)
		}
		if len(c.Acceptance.Headings) != 1 || c.Acceptance.Headings[0] != "Extra heading" {
			t.Errorf("acceptance additive headings = %v, want [Extra heading]", c.Acceptance.Headings)
		}
		if c.Files.FileExtPatternsOverride == nil || len(*c.Files.FileExtPatternsOverride) != 1 {
			t.Errorf("file_ext override = %v, want one pattern", c.Files.FileExtPatternsOverride)
		}
		if c.TestPlan.TestWordPatternsOverride == nil || len(*c.TestPlan.TestWordPatternsOverride) != 0 {
			t.Errorf("test_word override = %v, want non-nil empty", c.TestPlan.TestWordPatternsOverride)
		}
		if len(c.Scope.IgnorePatterns) != 1 || c.Scope.IgnorePatterns[0] != `epic/\S+` {
			t.Errorf("scope ignore_patterns = %v, want [epic/\\S+]", c.Scope.IgnorePatterns)
		}
		if c.Scope.AndAlsoPatternsOverride == nil || len(*c.Scope.AndAlsoPatternsOverride) != 0 {
			t.Errorf("and_also override = %v, want non-nil empty", c.Scope.AndAlsoPatternsOverride)
		}
		if c.Questions.MarkersOverride == nil || len(*c.Questions.MarkersOverride) != 1 || (*c.Questions.MarkersOverride)[0] != "UNKNOWN" {
			t.Errorf("markers_override = %v, want [UNKNOWN]", c.Questions.MarkersOverride)
		}
		if len(c.Questions.Markers) != 1 || c.Questions.Markers[0] != "WIP" {
			t.Errorf("additive markers = %v, want [WIP]", c.Questions.Markers)
		}
		if c.Questions.UnsettledPatternsOverride == nil || c.Questions.SettledHeadingsOverride == nil ||
			c.Questions.SettledInlinePatternsOverride == nil || c.Questions.NegatedBeforePatternsOverride == nil {
			t.Errorf("design overrides = %+v, want all set", c.Questions)
		}
	})
}
