package config

import (
	"errors"
	"testing"
	"time"
)

func TestQuestionsConfig_Defaults(t *testing.T) {
	t.Parallel()

	cfg, err := NewServiceConfig(map[string]any{})
	if err != nil {
		t.Fatalf("NewServiceConfig: %v", err)
	}
	if cfg.Questions.Enabled {
		t.Fatal("Enabled = true, want false when the section is absent")
	}
	if cfg.Questions.TimeoutMS != DefaultQuestionTimeoutMS {
		t.Fatalf("TimeoutMS = %d, want %d", cfg.Questions.TimeoutMS, DefaultQuestionTimeoutMS)
	}
	if cfg.Questions.NeedsInputLabel != DefaultNeedsInputLabel {
		t.Fatalf("NeedsInputLabel = %q, want %q", cfg.Questions.NeedsInputLabel, DefaultNeedsInputLabel)
	}
	if cfg.Questions.Timeout() != 30*time.Minute {
		t.Fatalf("Timeout() = %s, want 30m", cfg.Questions.Timeout())
	}
	if cfg.Questions.EffectiveLabel() != "needs-input" {
		t.Fatalf("EffectiveLabel() = %q, want needs-input", cfg.Questions.EffectiveLabel())
	}
}

func TestQuestionsConfig_EnabledUsesDefaultsForOmittedFields(t *testing.T) {
	t.Parallel()

	cfg, err := NewServiceConfig(map[string]any{
		"questions": map[string]any{"enabled": true},
	})
	if err != nil {
		t.Fatalf("NewServiceConfig: %v", err)
	}
	if !cfg.Questions.Enabled {
		t.Fatal("Enabled = false, want true")
	}
	if cfg.Questions.TimeoutMS != DefaultQuestionTimeoutMS {
		t.Fatalf("TimeoutMS = %d, want %d", cfg.Questions.TimeoutMS, DefaultQuestionTimeoutMS)
	}
	if cfg.Questions.EffectiveLabel() != DefaultNeedsInputLabel {
		t.Fatalf("EffectiveLabel() = %q, want %q", cfg.Questions.EffectiveLabel(), DefaultNeedsInputLabel)
	}
}

func TestQuestionsConfig_ExplicitValues(t *testing.T) {
	t.Parallel()

	cfg, err := NewServiceConfig(map[string]any{
		"questions": map[string]any{
			"enabled":           true,
			"timeout_ms":        5000,
			"needs_input_label": "awaiting-operator",
		},
	})
	if err != nil {
		t.Fatalf("NewServiceConfig: %v", err)
	}
	if cfg.Questions.Timeout() != 5*time.Second {
		t.Fatalf("Timeout() = %s, want 5s", cfg.Questions.Timeout())
	}
	if cfg.Questions.EffectiveLabel() != "awaiting-operator" {
		t.Fatalf("EffectiveLabel() = %q", cfg.Questions.EffectiveLabel())
	}
}

func TestQuestionsConfig_Invalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     map[string]any
		field   string
		message string
	}{
		{
			name:    "not a map",
			raw:     map[string]any{"questions": "yes"},
			field:   "questions",
			message: "expected a map, got a text value",
		},
		{
			name:    "enabled not a bool",
			raw:     map[string]any{"questions": map[string]any{"enabled": "true"}},
			field:   "questions.enabled",
			message: "expected bool, got string",
		},
		{
			name:    "timeout not positive",
			raw:     map[string]any{"questions": map[string]any{"enabled": false, "timeout_ms": 0}},
			field:   "questions.timeout_ms",
			message: "must be positive",
		},
		{
			name:    "timeout negative",
			raw:     map[string]any{"questions": map[string]any{"timeout_ms": -1}},
			field:   "questions.timeout_ms",
			message: "must be positive",
		},
		{
			name:    "timeout fractional",
			raw:     map[string]any{"questions": map[string]any{"timeout_ms": 1.5}},
			field:   "questions.timeout_ms",
			message: "invalid integer value: 1.5",
		},
		{
			name:    "label empty",
			raw:     map[string]any{"questions": map[string]any{"needs_input_label": "  "}},
			field:   "questions.needs_input_label",
			message: "must not be empty",
		},
		{
			name:    "label not a string",
			raw:     map[string]any{"questions": map[string]any{"needs_input_label": 3}},
			field:   "questions.needs_input_label",
			message: "expected a string, got a number",
		},
		{
			name:    "unknown key",
			raw:     map[string]any{"questions": map[string]any{"timeout_label": "needs-input"}},
			field:   "questions.timeout_label",
			message: "unknown key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewServiceConfig(tt.raw)
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("error = %v, want ConfigError", err)
			}
			if cfgErr.Field != tt.field {
				t.Errorf("Field = %q, want %q", cfgErr.Field, tt.field)
			}
			if cfgErr.Message != tt.message {
				t.Errorf("Message = %q, want %q", cfgErr.Message, tt.message)
			}
		})
	}
}

func TestQuestionsConfig_ZeroValueHelpers(t *testing.T) {
	t.Parallel()

	var q QuestionsConfig
	if q.Timeout() != time.Duration(DefaultQuestionTimeoutMS)*time.Millisecond {
		t.Fatalf("Timeout() = %s", q.Timeout())
	}
	if q.EffectiveLabel() != DefaultNeedsInputLabel {
		t.Fatalf("EffectiveLabel() = %q", q.EffectiveLabel())
	}
}
