package config

import "testing"

func TestBuildAgentConfig_ProviderAndBillingMode(t *testing.T) {
	t.Parallel()

	cfg, err := buildAgentConfig(map[string]any{
		"kind":         "agent-client-protocol",
		"provider":     "OpenRouter",
		"billing_mode": "cash",
	})
	if err != nil {
		t.Fatalf("buildAgentConfig: %v", err)
	}
	if cfg.Provider != "openrouter" {
		t.Errorf("Provider = %q, want openrouter (normalized)", cfg.Provider)
	}
	if cfg.BillingMode != "cash" {
		t.Errorf("BillingMode = %q, want cash", cfg.BillingMode)
	}

	// Absent keys stay empty so record time derives them.
	cfg, err = buildAgentConfig(map[string]any{"kind": "claude-code"})
	if err != nil {
		t.Fatalf("buildAgentConfig without telemetry keys: %v", err)
	}
	if cfg.Provider != "" || cfg.BillingMode != "" {
		t.Errorf("absent keys = %q/%q, want empty/empty", cfg.Provider, cfg.BillingMode)
	}
}

func TestBuildAgentConfig_StageTelemetryValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  map[string]any
	}{
		{"unknown billing mode", map[string]any{"billing_mode": "free"}},
		{"unknown is not configurable", map[string]any{"billing_mode": "unknown"}},
		{"provider not a slug", map[string]any{"provider": "not a provider"}},
		{"provider wrong type", map[string]any{"provider": 42}},
		{"billing mode wrong type", map[string]any{"billing_mode": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := buildAgentConfig(tc.raw); err == nil {
				t.Errorf("buildAgentConfig(%v) succeeded, want validation error", tc.raw)
			}
		})
	}
}

func TestRefineAgentProviderAndBillingMode(t *testing.T) {
	t.Parallel()

	agent, err := fillRefineAgent(map[string]any{
		"refine_agent": map[string]any{
			"kind":         "claude-code",
			"provider":     "anthropic",
			"billing_mode": "subscription_equivalent",
		},
	})
	if err != nil {
		t.Fatalf("fillRefineAgent: %v", err)
	}
	if agent.Provider != "anthropic" || agent.BillingMode != "subscription_equivalent" {
		t.Errorf("refine telemetry = %q/%q, want anthropic/subscription_equivalent", agent.Provider, agent.BillingMode)
	}

	if _, err := fillRefineAgent(map[string]any{
		"refine_agent": map[string]any{"billing_mode": "bogus"},
	}); err == nil {
		t.Error("invalid refine billing_mode accepted, want error")
	}
}
