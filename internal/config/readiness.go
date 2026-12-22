package config

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/prompt"
)

// ReadinessConfig is the report-only issue readiness check, plus the
// optional refinement gate. The zero value is off. [DefaultReadinessConfig]
// is what a workflow gets when the readiness key is absent: the check
// runs on every lane, posts its comment, and the gate is off.
type ReadinessConfig struct {
	Enabled    bool
	Comment    bool
	Thresholds ReadinessThresholds
	Criteria   ReadinessCriteria
	Gate       ReadinessGate
}

// ReadinessGate is the opt-in refinement gate. The zero value is off:
// no lane is gated, and dispatch stays report-only.
type ReadinessGate struct {
	Enabled     bool
	Lanes       []string
	Trigger     string
	ParkLabel   string
	RefineAgent RefineAgentConfig

	// RefineCheckout gives the refinement session a read-only working copy
	// of the repository by running the workflow's after_create hook in its
	// scratch directory. On by default; it does nothing when the workflow
	// has no after_create hook.
	RefineCheckout bool

	// BaseBranch is the branch the refinement prompt tells the builder to
	// merge, rendered as {{ .base_branch }}. Default is [DefaultBaseBranch].
	BaseBranch string
}

// RefineAgentConfig is the agent that runs the one refinement pass.
// Kind is required when the gate is enabled. Model empty uses the
// kind's own model. MaxTurns and MaxCostUSD bound that one session.
// Args, when non-nil, replaces that kind's launch arguments for the
// one session. Prompt is the template body; empty uses the built-in
// prompt. Before [ResolveReadinessGate], Prompt holds the configured
// value, which may still be a file path.
type RefineAgentConfig struct {
	Kind       string
	Model      string
	Args       []string
	MaxTurns   int
	MaxCostUSD float64
	Prompt     string

	// Provider and BillingMode are the stage telemetry labels a
	// refinement session carries. Empty derives them from the kind and
	// the run's price source at record time.
	Provider    string
	BillingMode string
}

// Gate trigger values. TriggerBorderline also holds not_ready.
const (
	GateTriggerNotReady   = "not_ready"
	GateTriggerBorderline = "borderline"
)

// DefaultParkLabel is the label added when a gated issue stays undispatched.
const DefaultParkLabel = "needs-input"

// DefaultBaseBranch is the branch named by the refinement prompt when
// readiness.gate.base_branch is absent.
const DefaultBaseBranch = "main"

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
		Gate: DefaultReadinessGate(),
	}
}

// DefaultReadinessGate is off, holds only not_ready, and parks with needs-input.
func DefaultReadinessGate() ReadinessGate {
	return ReadinessGate{
		Enabled:   false,
		Trigger:   GateTriggerNotReady,
		ParkLabel: DefaultParkLabel,

		RefineCheckout: true,
		BaseBranch:     DefaultBaseBranch,
	}
}

// AppliesTo reports whether the gate holds ruleName or any of matchLabels.
// An empty lanes list matches nothing.
func (g ReadinessGate) AppliesTo(ruleName string, matchLabels []string) bool {
	if !g.Enabled || len(g.Lanes) == 0 {
		return false
	}
	for _, lane := range g.Lanes {
		if lane == ruleName {
			return true
		}
		if slices.Contains(matchLabels, lane) {
			return true
		}
	}
	return false
}

// Triggers reports whether verdict should hold the lane agent.
func (g ReadinessGate) Triggers(verdict string) bool {
	switch g.Trigger {
	case GateTriggerBorderline:
		return verdict == "not_ready" || verdict == "borderline"
	default:
		return verdict == "not_ready"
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
	if err := rejectUnknownKeys("readiness", m, "enabled", "comment", "thresholds", "criteria", "gate"); err != nil {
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
	if err := fillReadinessGate(m, &cfg); err != nil {
		return ReadinessConfig{}, err
	}
	return cfg, nil
}

func fillReadinessGate(m map[string]any, cfg *ReadinessConfig) error {
	v, ok := m["gate"]
	if !ok || v == nil {
		return nil
	}
	g, ok := v.(map[string]any)
	if !ok {
		return &ConfigError{Field: "readiness.gate", Message: fmt.Sprintf("expected map, got %T", v)}
	}
	if err := rejectUnknownKeys("readiness.gate", g, "enabled", "lanes", "trigger", "park_label", "refine_checkout", "base_branch", "refine_agent"); err != nil {
		return err
	}
	enabled, err := boolField(g, "enabled", "readiness.gate.enabled", false)
	if err != nil {
		return err
	}
	lanes, err := stringListField(g, "lanes", "readiness.gate.lanes")
	if err != nil {
		return err
	}
	trigger := cfg.Gate.Trigger
	if raw, ok := g["trigger"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return &ConfigError{Field: "readiness.gate.trigger", Message: fmt.Sprintf("expected string, got %T", raw)}
		}
		s = strings.TrimSpace(s)
		if s != GateTriggerNotReady && s != GateTriggerBorderline {
			return &ConfigError{Field: "readiness.gate.trigger", Message: "must be not_ready or borderline"}
		}
		trigger = s
	}
	label := cfg.Gate.ParkLabel
	if raw, ok := g["park_label"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return &ConfigError{Field: "readiness.gate.park_label", Message: fmt.Sprintf("expected string, got %T", raw)}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return &ConfigError{Field: "readiness.gate.park_label", Message: "must not be empty"}
		}
		label = s
	}
	checkout, err := boolField(g, "refine_checkout", "readiness.gate.refine_checkout", cfg.Gate.RefineCheckout)
	if err != nil {
		return err
	}
	branch := cfg.Gate.BaseBranch
	if raw, ok := g["base_branch"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return &ConfigError{Field: "readiness.gate.base_branch", Message: fmt.Sprintf("expected string, got %T", raw)}
		}
		s = strings.TrimSpace(s)
		if s == "" || strings.ContainsAny(s, " \t\r\n") {
			return &ConfigError{Field: "readiness.gate.base_branch", Message: "must be a branch name without spaces"}
		}
		branch = s
	}
	agent, err := fillRefineAgent(g)
	if err != nil {
		return err
	}
	if enabled {
		if strings.TrimSpace(agent.Kind) == "" {
			return &ConfigError{Field: "readiness.gate.refine_agent.kind", Message: "must be set when readiness.gate.enabled is true"}
		}
		if agent.MaxTurns <= 0 {
			return &ConfigError{Field: "readiness.gate.refine_agent.max_turns", Message: "must be greater than 0 when readiness.gate.enabled is true"}
		}
		if agent.MaxCostUSD <= 0 {
			return &ConfigError{Field: "readiness.gate.refine_agent.max_cost_usd", Message: "must be greater than 0 when readiness.gate.enabled is true"}
		}
	}
	cfg.Gate = ReadinessGate{
		Enabled:     enabled,
		Lanes:       lanes,
		Trigger:     trigger,
		ParkLabel:   label,
		RefineAgent: agent,

		RefineCheckout: checkout,
		BaseBranch:     branch,
	}
	return nil
}

func fillRefineAgent(parent map[string]any) (RefineAgentConfig, error) {
	v, ok := parent["refine_agent"]
	if !ok || v == nil {
		return RefineAgentConfig{}, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return RefineAgentConfig{}, &ConfigError{Field: "readiness.gate.refine_agent", Message: fmt.Sprintf("expected map, got %T", v)}
	}
	if err := rejectUnknownKeys("readiness.gate.refine_agent", m, "kind", "model", "args", "max_turns", "max_cost_usd", "prompt", "provider", "billing_mode"); err != nil {
		return RefineAgentConfig{}, err
	}
	kind, err := optionalString(m, "kind", "readiness.gate.refine_agent.kind")
	if err != nil {
		return RefineAgentConfig{}, err
	}
	model, err := optionalString(m, "model", "readiness.gate.refine_agent.model")
	if err != nil {
		return RefineAgentConfig{}, err
	}
	args, err := stringListField(m, "args", "readiness.gate.refine_agent.args")
	if err != nil {
		return RefineAgentConfig{}, err
	}
	turns, err := optionalPositiveInt(m, "max_turns", "readiness.gate.refine_agent.max_turns")
	if err != nil {
		return RefineAgentConfig{}, err
	}
	cost, err := coerceNonNegativeFiniteFloat(m, "max_cost_usd", "readiness.gate.refine_agent.max_cost_usd")
	if err != nil {
		return RefineAgentConfig{}, err
	}
	if _, set := m["max_cost_usd"]; set && m["max_cost_usd"] != nil && cost == 0 {
		return RefineAgentConfig{}, &ConfigError{Field: "readiness.gate.refine_agent.max_cost_usd", Message: "must be greater than 0"}
	}
	promptText, err := optionalString(m, "prompt", "readiness.gate.refine_agent.prompt")
	if err != nil {
		return RefineAgentConfig{}, err
	}
	if _, set := m["prompt"]; set && m["prompt"] != nil && promptText == "" {
		return RefineAgentConfig{}, &ConfigError{Field: "readiness.gate.refine_agent.prompt", Message: "must not be empty"}
	}
	provider, billingMode, err := parseStageTelemetryFields(m, "readiness.gate.refine_agent")
	if err != nil {
		return RefineAgentConfig{}, err
	}
	return RefineAgentConfig{Kind: kind, Model: model, Args: args, MaxTurns: turns, MaxCostUSD: cost, Prompt: promptText, Provider: provider, BillingMode: billingMode}, nil
}

// ResolveReadinessGate finishes the gate after the workflow directory
// and the agent-kind probe are known. A non-empty kind the probe does
// not recognize is an error. A nil probe accepts every kind, the same
// rule as dispatch validation. prompt is either template text or a
// path relative to workflowDir; a path is read and both forms are
// parsed with the prompt engine. The built-in prompt is left empty.
func ResolveReadinessGate(gate *ReadinessGate, workflowDir string, kindKnown func(string) bool) error {
	if gate == nil {
		return nil
	}
	if err := validateRefineKind(gate.RefineAgent.Kind, kindKnown); err != nil {
		return err
	}
	// A prompt path is checked against the canonical workflow directory.
	// On Windows the caller path can be an 8.3 short name while the file
	// resolves to the long name, and the containment check would then
	// reject a file that is inside the tree.
	dir := workflowDir
	if gate.RefineAgent.Prompt != "" && isRefinePromptPath(gate.RefineAgent.Prompt) {
		resolved, err := resolveWorkflowDir(workflowDir)
		if err != nil {
			return &ConfigError{Field: refinePromptField, Message: fmt.Sprintf("cannot resolve workflow directory: %v", err)}
		}
		dir = resolved
	}
	body, err := resolveRefinePrompt(gate.RefineAgent.Prompt, dir)
	if err != nil {
		return err
	}
	gate.RefineAgent.Prompt = body
	return nil
}

func validateRefineKind(kind string, known func(string) bool) error {
	if strings.TrimSpace(kind) == "" || known == nil {
		return nil
	}
	if known(kind) {
		return nil
	}
	return &ConfigError{
		Field:   "readiness.gate.refine_agent.kind",
		Message: fmt.Sprintf("unknown agent kind %q", kind),
	}
}

const refinePromptField = "readiness.gate.refine_agent.prompt"

// resolveRefinePrompt returns the template body for a configured prompt.
// Empty stays empty, which selects the built-in prompt. A value with no
// spaces, newlines, or template action is a path, resolved like a
// dispatch template. Anything else is the template text.
func resolveRefinePrompt(raw, workflowDir string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !isRefinePromptPath(raw) {
		if err := compileRefinePrompt(raw, refinePromptField); err != nil {
			return "", err
		}
		return raw, nil
	}
	resolved, err := resolveTemplatePath(raw, workflowDir, refinePromptField)
	if err != nil {
		return "", err
	}
	body, err := os.ReadFile(resolved) //nolint:gosec // path was resolved under the workflow directory
	if err != nil {
		return "", &ConfigError{Field: refinePromptField, Message: fmt.Sprintf("cannot read template: %v", err)}
	}
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	if refinePromptHasFrontMatter(body) {
		return "", &ConfigError{Field: refinePromptField, Message: "prompt file must not carry front matter"}
	}
	text := string(body)
	if strings.TrimSpace(text) == "" {
		return "", &ConfigError{Field: refinePromptField, Message: "must not be empty"}
	}
	if err := compileRefinePrompt(text, resolved); err != nil {
		return "", err
	}
	return text, nil
}

func isRefinePromptPath(raw string) bool {
	return !strings.ContainsAny(raw, " \t\r\n") && !strings.Contains(raw, "{{")
}

func refinePromptHasFrontMatter(b []byte) bool {
	trimmed := bytes.TrimLeft(b, " \t\r\n")
	return bytes.HasPrefix(trimmed, []byte("---"))
}

func compileRefinePrompt(body, source string) error {
	tmpl, err := prompt.Parse(body, source, 0)
	if err != nil {
		return &ConfigError{Field: refinePromptField, Message: err.Error()}
	}
	issue := domain.Issue{Title: "t", Description: "d"}
	if _, err := tmpl.Render(issue.ToTemplateMap(), nil, prompt.RunContext{TurnNumber: 1, MaxTurns: 1}, prompt.WithBaseBranch(DefaultBaseBranch)); err != nil {
		return &ConfigError{Field: refinePromptField, Message: err.Error()}
	}
	return nil
}

func optionalString(m map[string]any, key, field string) (string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", &ConfigError{Field: field, Message: fmt.Sprintf("expected string, got %T", v)}
	}
	return strings.TrimSpace(s), nil
}

func optionalPositiveInt(m map[string]any, key, field string) (int, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, nil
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
