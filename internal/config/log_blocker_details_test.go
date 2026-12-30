package config

import (
	"errors"
	"strings"
	"testing"
)

func TestBuildTrackerConfig_LogBlockerDetails(t *testing.T) {
	t.Run("absent defaults to false", func(t *testing.T) {
		t.Parallel()
		tc, err := buildTrackerConfig(map[string]any{}, nil)
		if err != nil {
			t.Fatalf("buildTrackerConfig: %v", err)
		}
		if tc.LogBlockerDetails {
			t.Error("LogBlockerDetails = true, want false by default")
		}
	})

	t.Run("true and false load", func(t *testing.T) {
		t.Parallel()
		for _, want := range []bool{true, false} {
			tc, err := buildTrackerConfig(map[string]any{"log_blocker_details": want}, nil)
			if err != nil {
				t.Fatalf("buildTrackerConfig(%v): %v", want, err)
			}
			if tc.LogBlockerDetails != want {
				t.Errorf("buildTrackerConfig(%v).LogBlockerDetails = %v, want %v", want, tc.LogBlockerDetails, want)
			}
		}
	})

	t.Run("non-boolean is a load error naming the key", func(t *testing.T) {
		t.Parallel()
		for _, value := range []any{"yes", 1, []any{true}} {
			_, err := buildTrackerConfig(map[string]any{"log_blocker_details": value}, nil)
			assertConfigErrorField(t, err, "tracker.log_blocker_details")
			var ce *ConfigError
			if !errors.As(err, &ce) {
				t.Fatalf("error type = %T, want *ConfigError", err)
			}
			if !strings.HasPrefix(ce.Message, "expected bool, got ") {
				t.Errorf("message = %q, want an expected-bool message", ce.Message)
			}
		}
	})

	t.Run("loads through NewServiceConfig", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"tracker": map[string]any{"kind": "github", "log_blocker_details": true},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if !cfg.Tracker.LogBlockerDetails {
			t.Error("Tracker.LogBlockerDetails = false, want true")
		}
	})

	t.Run("invalid value fails the load through NewServiceConfig", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"tracker": map[string]any{"kind": "github", "log_blocker_details": "true"},
		})
		assertConfigErrorField(t, err, "tracker.log_blocker_details")
	})
}

func TestLogBlockerDetails_EnvOverride(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  string
		want bool
	}{
		{name: "true", set: "true", want: true},
		{name: "TRUE is case-insensitive", set: "TRUE", want: true},
		{name: "1", set: "1", want: true},
		{name: "false overrides a true file value", set: "false", want: false},
		{name: "0", set: "0", want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SORTIE_TRACKER_LOG_BLOCKER_DETAILS", tt.set)
			cfg, err := NewServiceConfig(map[string]any{
				"tracker": map[string]any{"kind": "github", "log_blocker_details": true},
			})
			if err != nil {
				t.Fatalf("NewServiceConfig: %v", err)
			}
			if cfg.Tracker.LogBlockerDetails != tt.want {
				t.Errorf("LogBlockerDetails = %v, want %v", cfg.Tracker.LogBlockerDetails, tt.want)
			}
		})
	}

	t.Run("invalid env value names the variable", func(t *testing.T) {
		t.Setenv("SORTIE_TRACKER_LOG_BLOCKER_DETAILS", "maybe")
		_, err := NewServiceConfig(map[string]any{
			"tracker": map[string]any{"kind": "github"},
		})
		assertEnvOverrideError(t, err, "tracker.log_blocker_details", "SORTIE_TRACKER_LOG_BLOCKER_DETAILS")
	})
}

func TestLogBlockerDetails_Reload(t *testing.T) {
	t.Parallel()

	startup, err := NewServiceConfig(map[string]any{
		"tracker": map[string]any{"kind": "github"},
	})
	if err != nil {
		t.Fatalf("NewServiceConfig startup: %v", err)
	}
	reloaded, err := NewServiceConfig(map[string]any{
		"tracker": map[string]any{"kind": "github", "log_blocker_details": true},
	})
	if err != nil {
		t.Fatalf("NewServiceConfig reloaded: %v", err)
	}
	if !reloaded.Tracker.LogBlockerDetails {
		t.Fatal("reloaded LogBlockerDetails = false, want true on the next load")
	}
	if diffs := RestartOnlyDifferences(startup.RestartOnlySnapshot(), reloaded.RestartOnlySnapshot()); len(diffs) != 0 {
		t.Errorf("RestartOnlyDifferences = %v, want none: the switch applies on the next poll tick", diffs)
	}
}

func TestLogBlockerDetails_Schema(t *testing.T) {
	t.Parallel()

	raw := map[string]any{
		"tracker": map[string]any{"kind": "github", "log_blocker_details": true},
	}
	for _, warning := range ValidateFrontMatter(raw, ServiceConfig{}) {
		if warning.Field == "tracker.log_blocker_details" {
			t.Errorf("ValidateFrontMatter flagged a valid bool: %+v", warning)
		}
	}

	raw["tracker"].(map[string]any)["log_blocker_details"] = "yes"
	found := false
	for _, warning := range ValidateFrontMatter(raw, ServiceConfig{}) {
		if warning.Field == "tracker.log_blocker_details" && warning.Check == "type_mismatch" {
			found = true
		}
	}
	if !found {
		t.Error("ValidateFrontMatter did not flag a string log_blocker_details as a type mismatch")
	}
}
