package config

import (
	"errors"
	"testing"
)

func TestMaxSessionsByLabel(t *testing.T) {
	t.Parallel()

	t.Run("absent key leaves the map nil", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{"max_sessions": 4},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if cfg.Agent.MaxSessionsByLabel != nil {
			t.Fatalf("MaxSessionsByLabel = %v, want nil", cfg.Agent.MaxSessionsByLabel)
		}
		if cfg.Agent.SessionBudget([]string{"risk:R1"}) != 4 {
			t.Fatalf("SessionBudget = %d, want fallback 4", cfg.Agent.SessionBudget([]string{"risk:R1"}))
		}
	})

	t.Run("valid map stores lowercase keys", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{
				"max_sessions": 10,
				"max_sessions_by_label": map[string]any{
					"risk:R0":  8,
					"risk:R1":  12,
					"security": 16,
				},
			},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if got := cfg.Agent.MaxSessionsByLabel["risk:r1"]; got != 12 {
			t.Fatalf("risk:r1 = %d, want 12", got)
		}
		if got := cfg.Agent.SessionBudget([]string{"RISK:R1"}); got != 12 {
			t.Fatalf("case-insensitive match = %d, want 12", got)
		}
		if got := cfg.Agent.SessionBudget([]string{"risk:R1", "Security"}); got != 16 {
			t.Fatalf("multi-label max = %d, want 16", got)
		}
		if got := cfg.Agent.SessionBudget([]string{"docs"}); got != 10 {
			t.Fatalf("no match = %d, want 10", got)
		}
	})

	t.Run("non-positive value", func(t *testing.T) {
		t.Parallel()
		for _, value := range []int{0, -1} {
			_, err := NewServiceConfig(map[string]any{
				"agent": map[string]any{
					"max_sessions_by_label": map[string]any{"security": value},
				},
			})
			assertConfigErrorField(t, err, "agent.max_sessions_by_label.security")
			var ce *ConfigError
			if !errors.As(err, &ce) {
				t.Fatalf("error = %v, want ConfigError", err)
			}
			if ce.Message != "must be a positive integer" {
				t.Fatalf("message = %q, want must be a positive integer", ce.Message)
			}
		}
	})

	t.Run("empty key", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{
				"max_sessions_by_label": map[string]any{"  ": 8},
			},
		})
		assertConfigErrorField(t, err, "agent.max_sessions_by_label")
	})

	t.Run("case-insensitive duplicate keys", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{
				"max_sessions_by_label": map[string]any{
					"security": 16,
					"Security": 8,
				},
			},
		})
		if err == nil {
			t.Fatal("NewServiceConfig succeeded, want duplicate-key error")
		}
		var ce *ConfigError
		if !errors.As(err, &ce) {
			t.Fatalf("error = %v, want ConfigError", err)
		}
		if ce.Field != "agent.max_sessions_by_label.Security" && ce.Field != "agent.max_sessions_by_label.security" {
			t.Fatalf("field = %q, want a max_sessions_by_label key", ce.Field)
		}
	})

	t.Run("not a mapping", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{"max_sessions_by_label": 3},
		})
		assertConfigErrorField(t, err, "agent.max_sessions_by_label")
	})
}

func TestSessionBudgetFallbackToTypeAndDefault(t *testing.T) {
	t.Parallel()

	cfg, err := NewServiceConfig(map[string]any{
		"agent": map[string]any{
			"max_sessions": 6,
			"max_sessions_by_type": map[string]any{
				"implementation": 3,
			},
			"max_sessions_by_label": map[string]any{
				"risk:R2": 16,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewServiceConfig: %v", err)
	}
	if got := cfg.Agent.SessionBudget([]string{"risk:R2"}); got != 16 {
		t.Fatalf("label match = %d, want 16", got)
	}
	if got := cfg.Agent.SessionBudget(nil); got != 6 {
		t.Fatalf("no label = %d, want max_sessions 6", got)
	}
	if cap, ok := cfg.Agent.SessionTypeCap("implementation"); !ok || cap != 3 {
		t.Fatalf("implementation cap = %d, %v, want 3, true", cap, ok)
	}
	if cap, ok := cfg.Agent.SessionTypeCap("review"); !ok || cap != 6 {
		t.Fatalf("review fallback = %d, %v, want 6, true", cap, ok)
	}
}
