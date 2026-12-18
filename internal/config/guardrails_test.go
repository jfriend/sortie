package config

import "testing"

func TestGuardrailsConfigAbsent(t *testing.T) {
	t.Parallel()
	cfg, err := NewServiceConfig(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Guardrails.Enabled() {
		t.Fatal("absent guardrails should be disabled")
	}
	if cfg.Guardrails.EffectiveLabel() != DefaultEscalationLabel {
		t.Fatalf("label = %q, want %q", cfg.Guardrails.EffectiveLabel(), DefaultEscalationLabel)
	}
}

func TestGuardrailsConfigPatternsAndLabel(t *testing.T) {
	t.Parallel()
	cfg, err := NewServiceConfig(map[string]any{
		"guardrails": map[string]any{
			"protected_paths":  []any{".github/workflows/**", "deploy/**/*.yaml"},
			"escalation_label": "hold",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Guardrails.Enabled() {
		t.Fatal("patterns should enable the check")
	}
	if cfg.Guardrails.EffectiveLabel() != "hold" {
		t.Fatalf("label = %q, want hold", cfg.Guardrails.EffectiveLabel())
	}
	cfg.Guardrails.ProtectedPaths[0] = "mutated"
	cloned := cfg.Guardrails.Clone()
	cloned.ProtectedPaths[0] = "other"
	if cfg.Guardrails.ProtectedPaths[0] == "other" {
		t.Fatal("Clone shared the pattern slice")
	}
}

func TestGuardrailsConfigRejectsBadPatterns(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		value any
		field string
	}{
		{name: "not a map", value: []any{".github/**"}, field: "guardrails"},
		{name: "unknown key", value: map[string]any{"paths": []any{"a"}}, field: "guardrails.paths"},
		{name: "absolute", value: map[string]any{"protected_paths": []any{"/etc/passwd"}}, field: "guardrails.protected_paths[0]"},
		{name: "parent", value: map[string]any{"protected_paths": []any{"../secret"}}, field: "guardrails.protected_paths[0]"},
		{name: "empty label", value: map[string]any{"escalation_label": "  "}, field: "guardrails.escalation_label"},
		{name: "label type", value: map[string]any{"escalation_label": true}, field: "guardrails.escalation_label"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewServiceConfig(map[string]any{"guardrails": tc.value})
			assertConfigErrorField(t, err, tc.field)
		})
	}
}
