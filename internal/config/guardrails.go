package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sortie-ai/sortie/internal/pathglob"
)

// DefaultEscalationLabel is the tracker label Sortie applies when a
// workflow asks for a person and does not name a different label.
const DefaultEscalationLabel = "needs-human"

// GuardrailsConfig is the guardrails section of a workflow. ProtectedPaths
// are repository-relative globs. An empty list disables the check.
// EscalationLabel empty means [DefaultEscalationLabel].
type GuardrailsConfig struct {
	ProtectedPaths  []string
	EscalationLabel string
}

// Enabled reports whether the post-run check has any pattern to apply.
func (g GuardrailsConfig) Enabled() bool {
	return len(g.ProtectedPaths) > 0
}

// EffectiveLabel returns the label a violation applies. An empty
// configuration returns [DefaultEscalationLabel].
func (g GuardrailsConfig) EffectiveLabel() string {
	if strings.TrimSpace(g.EscalationLabel) == "" {
		return DefaultEscalationLabel
	}
	return g.EscalationLabel
}

// Clone returns a copy a run can freeze. Later edits to the source do not
// change the copy.
func (g GuardrailsConfig) Clone() GuardrailsConfig {
	g.ProtectedPaths = slices.Clone(g.ProtectedPaths)
	return g
}

func buildGuardrailsConfig(raw map[string]any) (GuardrailsConfig, error) {
	v, ok := raw["guardrails"]
	if !ok || v == nil {
		return GuardrailsConfig{}, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return GuardrailsConfig{}, &ConfigError{
			Field:   "guardrails",
			Message: fmt.Sprintf("expected a map, got %s", describeExtensionValue(v)),
		}
	}
	for key := range m {
		switch key {
		case "protected_paths", "escalation_label":
		default:
			return GuardrailsConfig{}, &ConfigError{
				Field:   "guardrails." + key,
				Message: "unknown key",
			}
		}
	}
	patterns, err := stringListField(m, "protected_paths", "guardrails.protected_paths")
	if err != nil {
		return GuardrailsConfig{}, err
	}
	for i, pattern := range patterns {
		if err := pathglob.Validate(pattern); err != nil {
			return GuardrailsConfig{}, &ConfigError{
				Field:   fmt.Sprintf("guardrails.protected_paths[%d]", i),
				Message: err.Error(),
			}
		}
	}
	label := ""
	if v, exists := m["escalation_label"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return GuardrailsConfig{}, &ConfigError{
				Field:   "guardrails.escalation_label",
				Message: fmt.Sprintf("expected a string, got %s", describeExtensionValue(v)),
			}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return GuardrailsConfig{}, &ConfigError{
				Field:   "guardrails.escalation_label",
				Message: "must not be empty",
			}
		}
		label = s
	}
	return GuardrailsConfig{ProtectedPaths: patterns, EscalationLabel: label}, nil
}
