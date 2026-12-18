package config

import (
	"errors"
	"testing"
)

func TestMaxSessionsByType(t *testing.T) {
	t.Parallel()

	t.Run("absent key leaves the map nil", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{"max_sessions": 4},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if cfg.Agent.MaxSessionsByType != nil {
			t.Fatalf("MaxSessionsByType = %v, want nil", cfg.Agent.MaxSessionsByType)
		}
		if cfg.Agent.TypedSessionCaps() {
			t.Fatal("TypedSessionCaps = true, want false")
		}
		if cap, ok := cfg.Agent.SessionTypeCap("implementation"); ok || cap != 0 {
			t.Fatalf("SessionTypeCap(implementation) = %d, %v, want 0, false", cap, ok)
		}
	})

	t.Run("explicit values and an omitted type", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{
				"max_sessions": 6,
				"max_sessions_by_type": map[string]any{
					"implementation": 3,
					"review":         0,
				},
			},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if got, ok := cfg.Agent.SessionTypeCap("implementation"); !ok || got != 3 {
			t.Fatalf("implementation cap = %d, %v, want 3, true", got, ok)
		}
		if got, ok := cfg.Agent.SessionTypeCap("review"); ok || got != 0 {
			t.Fatalf("review cap = %d, %v, want unlimited", got, ok)
		}
		if got, ok := cfg.Agent.SessionTypeCap("fix"); !ok || got != 6 {
			t.Fatalf("fix cap = %d, %v, want fallback 6, true", got, ok)
		}
	})

	t.Run("empty map is present and every type falls back", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{
				"max_sessions":         2,
				"max_sessions_by_type": map[string]any{},
			},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if cfg.Agent.MaxSessionsByType == nil {
			t.Fatal("MaxSessionsByType = nil, want empty map")
		}
		if got, ok := cfg.Agent.SessionTypeCap("review"); !ok || got != 2 {
			t.Fatalf("review cap = %d, %v, want 2, true", got, ok)
		}
	})

	t.Run("unknown key", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{
				"max_sessions_by_type": map[string]any{"triage": 1},
			},
		})
		assertConfigErrorField(t, err, "agent.max_sessions_by_type.triage")
	})

	t.Run("negative value", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{
				"max_sessions_by_type": map[string]any{"fix": -1},
			},
		})
		assertConfigErrorField(t, err, "agent.max_sessions_by_type.fix")
		var ce *ConfigError
		if !errors.As(err, &ce) {
			t.Fatalf("error = %v, want ConfigError", err)
		}
		if ce.Message != "must be non-negative" {
			t.Fatalf("message = %q, want must be non-negative", ce.Message)
		}
	})

	t.Run("non integer", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{
				"max_sessions_by_type": map[string]any{"review": "many"},
			},
		})
		assertConfigErrorField(t, err, "agent.max_sessions_by_type.review")
	})

	t.Run("not a mapping", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"agent": map[string]any{"max_sessions_by_type": 3},
		})
		assertConfigErrorField(t, err, "agent.max_sessions_by_type")
	})
}
