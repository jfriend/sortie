package config

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

// ReadinessConfig is the report-only issue readiness check. The zero
// value is off. [DefaultReadinessConfig] is what a workflow gets when
// the readiness key is absent: the check runs on every lane and posts
// its comment.
type ReadinessConfig struct {
	Enabled    bool
	Comment    bool
	Thresholds ReadinessThresholds
	Criteria   ReadinessCriteria
}

// ReadinessThresholds are the score cutoffs. A score at or above Ready
// is ready. A score at or above Borderline and below Ready is
// borderline. Anything lower is not ready.
type ReadinessThresholds struct {
	Ready      float64
	Borderline float64
}

// ReadinessCriteria holds the optional per-criterion additions. Each
// list is extra signal on top of the built-in checks.
type ReadinessCriteria struct {
	Acceptance ReadinessPattern
	Files      ReadinessPattern
	TestPlan   ReadinessPattern
	Scope      ReadinessScope
	Questions  ReadinessQuestions
}

// ReadinessPattern is an optional set of extra headings and regular
// expressions for one criterion. A matching pattern is another way for
// that criterion to pass.
type ReadinessPattern struct {
	Headings []string
	Patterns []string
}

// ReadinessScope is the oversized-scope cutoff plus extra patterns that
// count as oversized when they match.
type ReadinessScope struct {
	MaxBodyChars      int
	MaxChecklistItems int
	MaxAreas          int
	Patterns          []string
}

// ReadinessQuestions is the extra open-question markers and patterns.
// A match counts as an unresolved question.
type ReadinessQuestions struct {
	Markers  []string
	Patterns []string
}

// DefaultReadinessConfig is the on-by-default policy.
func DefaultReadinessConfig() ReadinessConfig {
	return ReadinessConfig{
		Enabled: true,
		Comment: true,
		Thresholds: ReadinessThresholds{
			Ready:      4,
			Borderline: 2.5,
		},
		Criteria: ReadinessCriteria{
			Scope: ReadinessScope{
				MaxBodyChars:      8000,
				MaxChecklistItems: 15,
				MaxAreas:          6,
			},
		},
	}
}

func buildReadinessConfig(raw map[string]any) (ReadinessConfig, error) {
	v, ok := raw["readiness"]
	if !ok || v == nil {
		return DefaultReadinessConfig(), nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return ReadinessConfig{}, &ConfigError{
			Field:   "readiness",
			Message: fmt.Sprintf("expected map, got %T", v),
		}
	}
	cfg := DefaultReadinessConfig()
	if len(m) == 0 {
		return cfg, nil
	}
	if err := rejectUnknownKeys("readiness", m, "enabled", "comment", "thresholds", "criteria"); err != nil {
		return ReadinessConfig{}, err
	}

	enabled, err := boolField(m, "enabled", "readiness.enabled", true)
	if err != nil {
		return ReadinessConfig{}, err
	}
	comment, err := boolField(m, "comment", "readiness.comment", true)
	if err != nil {
		return ReadinessConfig{}, err
	}
	cfg.Enabled = enabled
	cfg.Comment = comment

	if err := fillReadinessThresholds(m, &cfg); err != nil {
		return ReadinessConfig{}, err
	}
	if err := fillReadinessCriteria(m, &cfg); err != nil {
		return ReadinessConfig{}, err
	}
	return cfg, nil
}

func fillReadinessThresholds(m map[string]any, cfg *ReadinessConfig) error {
	v, ok := m["thresholds"]
	if !ok || v == nil {
		return nil
	}
	t, ok := v.(map[string]any)
	if !ok {
		return &ConfigError{Field: "readiness.thresholds", Message: fmt.Sprintf("expected map, got %T", v)}
	}
	if err := rejectUnknownKeys("readiness.thresholds", t, "ready", "borderline"); err != nil {
		return err
	}
	ready, err := thresholdField(t, "ready", "readiness.thresholds.ready", cfg.Thresholds.Ready)
	if err != nil {
		return err
	}
	borderline, err := thresholdField(t, "borderline", "readiness.thresholds.borderline", cfg.Thresholds.Borderline)
	if err != nil {
		return err
	}
	if ready < borderline {
		return &ConfigError{
			Field:   "readiness.thresholds.ready",
			Message: "must be greater than or equal to readiness.thresholds.borderline",
		}
	}
	cfg.Thresholds.Ready = ready
	cfg.Thresholds.Borderline = borderline
	return nil
}

func thresholdField(m map[string]any, key, field string, def float64) (float64, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	f, err := coerceFloat(v)
	if err != nil {
		return 0, &ConfigError{Field: field, Message: err.Error()}
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, &ConfigError{Field: field, Message: "must be a finite number"}
	}
	if f < 0 || f > 5 {
		return 0, &ConfigError{Field: field, Message: "must be between 0 and 5"}
	}
	return f, nil
}

func fillReadinessCriteria(m map[string]any, cfg *ReadinessConfig) error {
	v, ok := m["criteria"]
	if !ok || v == nil {
		return nil
	}
	c, ok := v.(map[string]any)
	if !ok {
		return &ConfigError{Field: "readiness.criteria", Message: fmt.Sprintf("expected map, got %T", v)}
	}
	if err := rejectUnknownKeys("readiness.criteria", c, "acceptance", "files", "test_plan", "scope", "questions"); err != nil {
		return err
	}
	var err error
	cfg.Criteria.Acceptance, err = patternBlock(c, "acceptance", true)
	if err != nil {
		return err
	}
	cfg.Criteria.Files, err = patternBlock(c, "files", false)
	if err != nil {
		return err
	}
	cfg.Criteria.TestPlan, err = patternBlock(c, "test_plan", true)
	if err != nil {
		return err
	}
	if err := scopeBlock(c, &cfg.Criteria.Scope); err != nil {
		return err
	}
	return questionBlock(c, &cfg.Criteria.Questions)
}

func patternBlock(parent map[string]any, name string, headings bool) (ReadinessPattern, error) {
	field := "readiness.criteria." + name
	v, ok := parent[name]
	if !ok || v == nil {
		return ReadinessPattern{}, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return ReadinessPattern{}, &ConfigError{Field: field, Message: fmt.Sprintf("expected map, got %T", v)}
	}
	allowed := []string{"patterns"}
	if headings {
		allowed = []string{"headings", "patterns"}
	}
	if err := rejectUnknownKeys(field, m, allowed...); err != nil {
		return ReadinessPattern{}, err
	}
	var out ReadinessPattern
	var err error
	if headings {
		out.Headings, err = stringListField(m, "headings", field+".headings")
		if err != nil {
			return ReadinessPattern{}, err
		}
	}
	out.Patterns, err = patternListField(m, "patterns", field+".patterns")
	if err != nil {
		return ReadinessPattern{}, err
	}
	return out, nil
}

func scopeBlock(parent map[string]any, dst *ReadinessScope) error {
	const field = "readiness.criteria.scope"
	v, ok := parent["scope"]
	if !ok || v == nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return &ConfigError{Field: field, Message: fmt.Sprintf("expected map, got %T", v)}
	}
	if err := rejectUnknownKeys(field, m, "max_body_chars", "max_checklist_items", "max_areas", "patterns"); err != nil {
		return err
	}
	body, err := positiveIntField(m, "max_body_chars", field+".max_body_chars", dst.MaxBodyChars)
	if err != nil {
		return err
	}
	items, err := positiveIntField(m, "max_checklist_items", field+".max_checklist_items", dst.MaxChecklistItems)
	if err != nil {
		return err
	}
	areas, err := positiveIntField(m, "max_areas", field+".max_areas", dst.MaxAreas)
	if err != nil {
		return err
	}
	patterns, err := patternListField(m, "patterns", field+".patterns")
	if err != nil {
		return err
	}
	dst.MaxBodyChars = body
	dst.MaxChecklistItems = items
	dst.MaxAreas = areas
	dst.Patterns = patterns
	return nil
}

func questionBlock(parent map[string]any, dst *ReadinessQuestions) error {
	const field = "readiness.criteria.questions"
	v, ok := parent["questions"]
	if !ok || v == nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return &ConfigError{Field: field, Message: fmt.Sprintf("expected map, got %T", v)}
	}
	if err := rejectUnknownKeys(field, m, "markers", "patterns"); err != nil {
		return err
	}
	markers, err := stringListField(m, "markers", field+".markers")
	if err != nil {
		return err
	}
	patterns, err := patternListField(m, "patterns", field+".patterns")
	if err != nil {
		return err
	}
	dst.Markers = markers
	dst.Patterns = patterns
	return nil
}

func positiveIntField(m map[string]any, key, field string, def int) (int, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	n, err := coerceInt(v)
	if err != nil {
		return 0, &ConfigError{Field: field, Message: integerFaultMessage(err, fmt.Sprintf("invalid integer value: %v", v))}
	}
	if n <= 0 {
		return 0, &ConfigError{Field: field, Message: "must be greater than 0"}
	}
	return n, nil
}

func stringListField(m map[string]any, key, field string) ([]string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, &ConfigError{Field: field, Message: fmt.Sprintf("expected list, got %T", v)}
	}
	out := make([]string, 0, len(list))
	for i, elem := range list {
		s, ok := elem.(string)
		if !ok {
			return nil, &ConfigError{Field: fmt.Sprintf("%s[%d]", field, i), Message: fmt.Sprintf("expected string, got %T", elem)}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, &ConfigError{Field: fmt.Sprintf("%s[%d]", field, i), Message: "must not be empty"}
		}
		out = append(out, s)
	}
	return out, nil
}

func patternListField(m map[string]any, key, field string) ([]string, error) {
	list, err := stringListField(m, key, field)
	if err != nil {
		return nil, err
	}
	for i, p := range list {
		if _, err := regexp.Compile(p); err != nil {
			return nil, &ConfigError{Field: fmt.Sprintf("%s[%d]", field, i), Message: "must be a valid regular expression"}
		}
	}
	return list, nil
}

func boolField(m map[string]any, key, field string, def bool) (bool, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, &ConfigError{Field: field, Message: fmt.Sprintf("expected bool, got %T", v)}
	}
	return b, nil
}

func rejectUnknownKeys(field string, m map[string]any, allowed ...string) error {
	known := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		known[key] = true
	}
	for key := range m {
		if !known[key] {
			return &ConfigError{
				Field:   field + "." + key,
				Message: fmt.Sprintf("unknown key %q", key),
			}
		}
	}
	return nil
}
