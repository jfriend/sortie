package config

import (
	"fmt"
	"strings"
	"time"
)

// DefaultQuestionTimeoutMS is the wait used when questions.timeout_ms is
// omitted: thirty minutes.
const DefaultQuestionTimeoutMS = 1_800_000

// DefaultNeedsInputLabel is the tracker label applied when an operator
// question times out and the workflow does not name a different label.
const DefaultNeedsInputLabel = "needs-input"

// QuestionsConfig is the questions section of a workflow. Enabled false,
// the default, leaves sessions without ask_operator and leaves stall
// detection unchanged.
type QuestionsConfig struct {
	Enabled         bool
	TimeoutMS       int
	NeedsInputLabel string
}

// Timeout returns the wait bound. A non-positive TimeoutMS uses
// [DefaultQuestionTimeoutMS].
func (q QuestionsConfig) Timeout() time.Duration {
	ms := q.TimeoutMS
	if ms <= 0 {
		ms = DefaultQuestionTimeoutMS
	}
	return time.Duration(ms) * time.Millisecond
}

// EffectiveLabel returns the label a timed-out question parks with. A blank
// label uses [DefaultNeedsInputLabel].
func (q QuestionsConfig) EffectiveLabel() string {
	if strings.TrimSpace(q.NeedsInputLabel) == "" {
		return DefaultNeedsInputLabel
	}
	return q.NeedsInputLabel
}

func buildQuestionsConfig(raw map[string]any) (QuestionsConfig, error) {
	defaults := QuestionsConfig{
		TimeoutMS:       DefaultQuestionTimeoutMS,
		NeedsInputLabel: DefaultNeedsInputLabel,
	}
	v, ok := raw["questions"]
	if !ok || v == nil {
		return defaults, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return QuestionsConfig{}, &ConfigError{
			Field:   "questions",
			Message: fmt.Sprintf("expected a map, got %s", describeExtensionValue(v)),
		}
	}
	for key := range m {
		switch key {
		case "enabled", "timeout_ms", "needs_input_label":
		default:
			return QuestionsConfig{}, &ConfigError{
				Field:   "questions." + key,
				Message: "unknown key",
			}
		}
	}
	enabled, err := boolField(m, "enabled", "questions.enabled", false)
	if err != nil {
		return QuestionsConfig{}, err
	}
	timeoutMS := DefaultQuestionTimeoutMS
	if _, exists := m["timeout_ms"]; exists && m["timeout_ms"] != nil {
		timeoutMS, err = coerceIntField(m, "timeout_ms", "questions.timeout_ms")
		if err != nil {
			return QuestionsConfig{}, err
		}
		if timeoutMS <= 0 {
			return QuestionsConfig{}, &ConfigError{
				Field:   "questions.timeout_ms",
				Message: "must be positive",
			}
		}
	}
	label := DefaultNeedsInputLabel
	if v, exists := m["needs_input_label"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return QuestionsConfig{}, &ConfigError{
				Field:   "questions.needs_input_label",
				Message: fmt.Sprintf("expected a string, got %s", describeExtensionValue(v)),
			}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return QuestionsConfig{}, &ConfigError{
				Field:   "questions.needs_input_label",
				Message: "must not be empty",
			}
		}
		label = s
	}
	return QuestionsConfig{
		Enabled:         enabled,
		TimeoutMS:       timeoutMS,
		NeedsInputLabel: label,
	}, nil
}
