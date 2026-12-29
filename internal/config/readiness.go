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
	// Stages is the ordered readiness pipeline. A workflow sets either
	// Stages or RefineAgent, never both; loading a legacy RefineAgent
	// normalizes it into a single spec_refine stage here.
	Stages []ReadinessStageConfig

	// RefineCheckout gives the refinement session a read-only working copy
	// of the repository by running the workflow's after_create hook in its
	// scratch directory. On by default; it does nothing when the workflow
	// has no after_create hook.
	RefineCheckout bool

	// BaseBranch is the default target branch: the branch prompts name
	// as {{ .base_branch }} and hooks receive as SORTIE_TARGET_BRANCH
	// when an issue declares none. Default is [DefaultBaseBranch].
	BaseBranch string

	// TargetBranchFromIssueBody, when true, lets a `Target branch:`
	// declaration in the issue description override BaseBranch as the
	// dispatch's target branch. Off by default; declarations are then
	// ignored entirely.
	TargetBranchFromIssueBody bool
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

// Readiness stage kinds.
const (
	StageKindSpecEval   = "spec_eval"
	StageKindSpecRefine = "spec_refine"
)

// Readiness stage on_error policies.
const (
	StageOnErrorPark   = "park"
	StageOnErrorRefine = "refine"
)

// ReadinessStageAgent is the agent one readiness stage runs.
type ReadinessStageAgent struct {
	Kind   string
	Model  string
	Effort string
	Args   []string
	// Provider and BillingMode are the stage telemetry labels.
	// Empty derives them from the kind and the run's price source,
	// inheriting the top-level agent labels only when the stage runs
	// the top-level agent kind.
	Provider    string
	BillingMode string
}

// StageConditions gates one readiness stage. Every populated field
// must match (AND) for the stage to run.
type StageConditions struct {
	LabelsAny             []string
	LabelsNone            []string
	RiskTiers             []string
	ScoreBelow            *float64
	DeterministicVerdicts []string
	FailedCriteriaAny     []string
	PriorVerdicts         []string
	PriorStage            string
}

// ReadinessStageConfig is one stage of the readiness pipeline. Prompt
// holds the configured value until [ResolveReadinessGate] resolves a
// workflow-relative path to its body.
type ReadinessStageConfig struct {
	Name          string
	Kind          string
	Enabled       bool
	Agent         ReadinessStageAgent
	Prompt        string
	TurnTimeoutMS int
	MaxTurns      int
	MaxCostUSD    float64
	MaxTokens     int
	Checkout      *bool
	OnError       string
	When          StageConditions
}

// EffectiveStages returns the configured stages, or the single stage a
// legacy RefineAgent normalizes into.
func (g ReadinessGate) EffectiveStages() []ReadinessStageConfig {
	if len(g.Stages) > 0 {
		return g.Stages
	}
	if refineAgentConfigured(g.RefineAgent) {
		return []ReadinessStageConfig{legacyRefineStage(g.RefineAgent, g.Trigger)}
	}
	return nil
}

func refineAgentConfigured(agent RefineAgentConfig) bool {
	return agent.Kind != "" || agent.Model != "" || agent.Args != nil ||
		agent.MaxTurns > 0 || agent.MaxCostUSD > 0 || agent.Prompt != ""
}

func legacyRefineStage(agent RefineAgentConfig, trigger string) ReadinessStageConfig {
	verdicts := []string{GateTriggerNotReady}
	if trigger == GateTriggerBorderline {
		verdicts = []string{GateTriggerNotReady, GateTriggerBorderline}
	}
	return ReadinessStageConfig{
		Name:    "refine",
		Kind:    StageKindSpecRefine,
		Enabled: true,
		Agent: ReadinessStageAgent{
			Kind:        agent.Kind,
			Model:       agent.Model,
			Args:        agent.Args,
			Provider:    agent.Provider,
			BillingMode: agent.BillingMode,
		},
		Prompt:     agent.Prompt,
		MaxTurns:   agent.MaxTurns,
		MaxCostUSD: agent.MaxCostUSD,
		OnError:    StageOnErrorPark,
		When:       StageConditions{DeterministicVerdicts: verdicts},
	}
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

// ReadinessCriteria holds the optional per-criterion additions and
// built-in overrides. Each additive list is extra signal on top of the
// built-in checks. An Override field, when non-nil, replaces the
// corresponding built-in list; an override pointing at an empty slice
// disables that built-in list. A nil Override keeps the default.
type ReadinessCriteria struct {
	Acceptance ReadinessPattern
	Files      ReadinessFiles
	TestPlan   ReadinessTestPlan
	Scope      ReadinessScope
	Questions  ReadinessQuestions
}

// ReadinessPattern is an optional set of extra headings and regular
// expressions for one criterion. A matching pattern is another way for
// that criterion to pass. HeadingsOverride replaces the built-in
// acceptance headings when set.
type ReadinessPattern struct {
	Headings         []string
	Patterns         []string
	HeadingsOverride *[]string
}

// ReadinessFiles is the files criterion: additive patterns plus
// overrides for each built-in classifier group.
type ReadinessFiles struct {
	Patterns                  []string
	FileExtPatternsOverride   *[]string
	NamedAreaPatternsOverride *[]string
	VagueAreaPatternsOverride *[]string
}

// ReadinessTestPlan is the test-plan criterion: additive headings and
// patterns plus overrides for the built-in headings and classifier
// pattern groups.
type ReadinessTestPlan struct {
	Headings                      []string
	Patterns                      []string
	HeadingsOverride              *[]string
	VerifyCommandPatternsOverride *[]string
	TestWordPatternsOverride      *[]string
}

// ReadinessScope is the oversized-scope cutoff plus extra patterns that
// count as oversized when they match, ignore patterns removed before
// the scope classifiers run, and overrides for the built-in scope
// classifier patterns.
type ReadinessScope struct {
	MaxBodyChars            int
	MaxChecklistItems       int
	MaxAreas                int
	Patterns                []string
	IgnorePatterns          []string
	AndAlsoPatternsOverride *[]string
	EpicPatternsOverride    *[]string
}

// ReadinessQuestions is the extra open-question markers and patterns.
// A match counts as an unresolved question. MarkersOverride replaces
// the built-in markers; the Design* overrides replace the built-in
// design classifier lists.
type ReadinessQuestions struct {
	Markers                       []string
	Patterns                      []string
	MarkersOverride               *[]string
	UnsettledPatternsOverride     *[]string
	SettledHeadingsOverride       *[]string
	SettledInlinePatternsOverride *[]string
	NegatedBeforePatternsOverride *[]string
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
	if err := rejectUnknownKeys("readiness.gate", g, "enabled", "lanes", "trigger", "park_label", "refine_checkout", "base_branch", "target_branch_from_issue_body", "refine_agent", "stages"); err != nil {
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
	targetFromBody, err := boolField(g, "target_branch_from_issue_body", "readiness.gate.target_branch_from_issue_body", cfg.Gate.TargetBranchFromIssueBody)
	if err != nil {
		return err
	}
	_, hasRefineAgent := g["refine_agent"]
	if v, ok := g["refine_agent"]; ok && v == nil {
		hasRefineAgent = false
	}
	_, hasStages := g["stages"]
	if v, ok := g["stages"]; ok && v == nil {
		hasStages = false
	}
	if hasRefineAgent && hasStages {
		return &ConfigError{Field: "readiness.gate.stages", Message: "must not be set together with readiness.gate.refine_agent"}
	}
	agent, err := fillRefineAgent(g)
	if err != nil {
		return err
	}
	stages, err := fillReadinessStages(g)
	if err != nil {
		return err
	}
	if enabled && len(stages) == 0 {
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
	if len(stages) == 0 && refineAgentConfigured(agent) {
		stages = []ReadinessStageConfig{legacyRefineStage(agent, trigger)}
	}
	cfg.Gate = ReadinessGate{
		Enabled:     enabled,
		Lanes:       lanes,
		Trigger:     trigger,
		ParkLabel:   label,
		RefineAgent: agent,
		Stages:      stages,

		RefineCheckout:            checkout,
		BaseBranch:                branch,
		TargetBranchFromIssueBody: targetFromBody,
	}
	return nil
}

var stageNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func fillReadinessStages(parent map[string]any) ([]ReadinessStageConfig, error) {
	v, ok := parent["stages"]
	if !ok || v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, &ConfigError{Field: "readiness.gate.stages", Message: fmt.Sprintf("expected list, got %T", v)}
	}
	seen := map[string]bool{}
	var stages []ReadinessStageConfig
	for i, elem := range list {
		field := fmt.Sprintf("readiness.gate.stages[%d]", i)
		m, ok := elem.(map[string]any)
		if !ok {
			return nil, &ConfigError{Field: field, Message: fmt.Sprintf("expected map, got %T", elem)}
		}
		if err := rejectUnknownKeys(field, m, "name", "kind", "enabled", "agent", "prompt", "turn_timeout_ms", "max_turns", "max_cost_usd", "max_tokens", "checkout", "on_error", "when"); err != nil {
			return nil, err
		}
		stage, err := fillReadinessStage(m, field, seen)
		if err != nil {
			return nil, err
		}
		stages = append(stages, stage)
		seen[stage.Name] = true
	}
	return stages, nil
}

func fillReadinessStage(m map[string]any, field string, earlier map[string]bool) (ReadinessStageConfig, error) {
	name, err := optionalString(m, "name", field+".name")
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	if name == "" {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".name", Message: "must be set"}
	}
	if !stageNamePattern.MatchString(name) {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".name", Message: "must match [a-zA-Z0-9_-]+"}
	}
	if earlier[name] {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".name", Message: fmt.Sprintf("duplicate stage name %q", name)}
	}
	kind, err := optionalString(m, "kind", field+".kind")
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	if kind != StageKindSpecEval && kind != StageKindSpecRefine {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".kind", Message: "must be spec_eval or spec_refine"}
	}
	enabled, err := boolField(m, "enabled", field+".enabled", true)
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	agent, err := fillStageAgent(m, field, enabled)
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	promptText, err := optionalString(m, "prompt", field+".prompt")
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	turnTimeout, err := optionalPositiveInt(m, "turn_timeout_ms", field+".turn_timeout_ms")
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	maxTurns, err := optionalPositiveInt(m, "max_turns", field+".max_turns")
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	if enabled && maxTurns <= 0 {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".max_turns", Message: "must be greater than 0 when the stage is enabled"}
	}
	cost, err := coerceNonNegativeFiniteFloat(m, "max_cost_usd", field+".max_cost_usd")
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	if _, set := m["max_cost_usd"]; set && m["max_cost_usd"] != nil && cost == 0 {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".max_cost_usd", Message: "must be greater than 0"}
	}
	if enabled && cost <= 0 {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".max_cost_usd", Message: "must be greater than 0 when the stage is enabled"}
	}
	maxTokens, err := optionalPositiveInt(m, "max_tokens", field+".max_tokens")
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	var checkout *bool
	if raw, set := m["checkout"]; set && raw != nil {
		b, ok := raw.(bool)
		if !ok {
			return ReadinessStageConfig{}, &ConfigError{Field: field + ".checkout", Message: fmt.Sprintf("expected bool, got %T", raw)}
		}
		checkout = &b
	}
	onError, err := optionalString(m, "on_error", field+".on_error")
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	if onError == "" {
		onError = StageOnErrorPark
	}
	if onError != StageOnErrorPark && onError != StageOnErrorRefine {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".on_error", Message: "must be park or refine"}
	}
	if onError == StageOnErrorRefine && kind != StageKindSpecEval {
		return ReadinessStageConfig{}, &ConfigError{Field: field + ".on_error", Message: "refine is only valid on a spec_eval stage"}
	}
	when, err := fillStageConditions(m, field, earlier)
	if err != nil {
		return ReadinessStageConfig{}, err
	}
	return ReadinessStageConfig{
		Name:          name,
		Kind:          kind,
		Enabled:       enabled,
		Agent:         agent,
		Prompt:        promptText,
		TurnTimeoutMS: turnTimeout,
		MaxTurns:      maxTurns,
		MaxCostUSD:    cost,
		MaxTokens:     maxTokens,
		Checkout:      checkout,
		OnError:       onError,
		When:          when,
	}, nil
}

func fillStageAgent(m map[string]any, field string, stageEnabled bool) (ReadinessStageAgent, error) {
	v, ok := m["agent"]
	if !ok || v == nil {
		if stageEnabled {
			return ReadinessStageAgent{}, &ConfigError{Field: field + ".agent.kind", Message: "must be set when the stage is enabled"}
		}
		return ReadinessStageAgent{}, nil
	}
	am, ok := v.(map[string]any)
	if !ok {
		return ReadinessStageAgent{}, &ConfigError{Field: field + ".agent", Message: fmt.Sprintf("expected map, got %T", v)}
	}
	af := field + ".agent"
	if err := rejectUnknownKeys(af, am, "kind", "model", "effort", "args", "provider", "billing_mode"); err != nil {
		return ReadinessStageAgent{}, err
	}
	kind, err := optionalString(am, "kind", af+".kind")
	if err != nil {
		return ReadinessStageAgent{}, err
	}
	if stageEnabled && kind == "" {
		return ReadinessStageAgent{}, &ConfigError{Field: af + ".kind", Message: "must be set when the stage is enabled"}
	}
	model, err := optionalString(am, "model", af+".model")
	if err != nil {
		return ReadinessStageAgent{}, err
	}
	effort, err := optionalString(am, "effort", af+".effort")
	if err != nil {
		return ReadinessStageAgent{}, err
	}
	args, err := stringListField(am, "args", af+".args")
	if err != nil {
		return ReadinessStageAgent{}, err
	}
	provider, billingMode, err := parseStageTelemetryFields(am, af)
	if err != nil {
		return ReadinessStageAgent{}, err
	}
	// An explicit empty args list must survive stringListField, which
	// returns nil for an absent key and a non-nil slice otherwise.
	if _, set := am["args"]; set && am["args"] != nil && args == nil {
		args = []string{}
	}
	return ReadinessStageAgent{Kind: kind, Model: model, Effort: effort, Args: args, Provider: provider, BillingMode: billingMode}, nil
}

var (
	validDeterministicVerdicts = map[string]bool{"ready": true, "borderline": true, "not_ready": true}
	validFailedCriteria        = map[string]bool{"acceptance": true, "files": true, "test_plan": true, "scope": true, "questions": true, "design_unsettled": true}
	validPriorVerdicts         = map[string]bool{"pass": true, "refine": true, "refined": true, "park": true, "failed": true, "open_question": true}
)

func fillStageConditions(m map[string]any, field string, earlier map[string]bool) (StageConditions, error) {
	v, ok := m["when"]
	if !ok || v == nil {
		return StageConditions{}, nil
	}
	wm, ok := v.(map[string]any)
	if !ok {
		return StageConditions{}, &ConfigError{Field: field + ".when", Message: fmt.Sprintf("expected map, got %T", v)}
	}
	wf := field + ".when"
	if err := rejectUnknownKeys(wf, wm, "labels_any", "labels_none", "risk_tiers", "score_below", "deterministic_verdicts", "failed_criteria_any", "prior_verdicts", "prior_stage"); err != nil {
		return StageConditions{}, err
	}
	var out StageConditions
	var err error
	if out.LabelsAny, err = stringListField(wm, "labels_any", wf+".labels_any"); err != nil {
		return StageConditions{}, err
	}
	if out.LabelsNone, err = stringListField(wm, "labels_none", wf+".labels_none"); err != nil {
		return StageConditions{}, err
	}
	if out.RiskTiers, err = stringListField(wm, "risk_tiers", wf+".risk_tiers"); err != nil {
		return StageConditions{}, err
	}
	if raw, set := wm["score_below"]; set && raw != nil {
		f, ferr := coerceFloat(raw)
		if ferr != nil {
			return StageConditions{}, &ConfigError{Field: wf + ".score_below", Message: ferr.Error()}
		}
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 5 {
			return StageConditions{}, &ConfigError{Field: wf + ".score_below", Message: "must be between 0 and 5"}
		}
		out.ScoreBelow = &f
	}
	if out.DeterministicVerdicts, err = stringListField(wm, "deterministic_verdicts", wf+".deterministic_verdicts"); err != nil {
		return StageConditions{}, err
	}
	if err := validateEnumList(out.DeterministicVerdicts, validDeterministicVerdicts, wf+".deterministic_verdicts"); err != nil {
		return StageConditions{}, err
	}
	if out.FailedCriteriaAny, err = stringListField(wm, "failed_criteria_any", wf+".failed_criteria_any"); err != nil {
		return StageConditions{}, err
	}
	if err := validateEnumList(out.FailedCriteriaAny, validFailedCriteria, wf+".failed_criteria_any"); err != nil {
		return StageConditions{}, err
	}
	if out.PriorVerdicts, err = stringListField(wm, "prior_verdicts", wf+".prior_verdicts"); err != nil {
		return StageConditions{}, err
	}
	if err := validateEnumList(out.PriorVerdicts, validPriorVerdicts, wf+".prior_verdicts"); err != nil {
		return StageConditions{}, err
	}
	if out.PriorStage, err = optionalString(wm, "prior_stage", wf+".prior_stage"); err != nil {
		return StageConditions{}, err
	}
	if out.PriorStage != "" && !earlier[out.PriorStage] {
		return StageConditions{}, &ConfigError{Field: wf + ".prior_stage", Message: fmt.Sprintf("must reference an earlier stage name, got %q", out.PriorStage)}
	}
	return out, nil
}

func validateEnumList(values []string, allowed map[string]bool, field string) error {
	for i, value := range values {
		if !allowed[strings.ToLower(value)] {
			return &ConfigError{Field: fmt.Sprintf("%s[%d]", field, i), Message: fmt.Sprintf("invalid value %q", value)}
		}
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
	for i := range gate.Stages {
		stage := &gate.Stages[i]
		if err := validateStageKind(stage, i, kindKnown); err != nil {
			return err
		}
	}
	// A prompt path is checked against the canonical workflow directory.
	// On Windows the caller path can be an 8.3 short name while the file
	// resolves to the long name, and the containment check would then
	// reject a file that is inside the tree.
	dir := workflowDir
	needsDir := gate.RefineAgent.Prompt != "" && isRefinePromptPath(gate.RefineAgent.Prompt)
	for i := range gate.Stages {
		if p := gate.Stages[i].Prompt; p != "" && isRefinePromptPath(p) {
			needsDir = true
		}
	}
	if needsDir {
		resolved, err := resolveWorkflowDir(workflowDir)
		if err != nil {
			return &ConfigError{Field: refinePromptField, Message: fmt.Sprintf("cannot resolve workflow directory: %v", err)}
		}
		dir = resolved
	}
	// Resolve the legacy prompt first: a stage normalized from
	// refine_agent shares its raw value, and its errors keep the
	// legacy field name.
	rawLegacyPrompt := gate.RefineAgent.Prompt
	legacyBody := ""
	if rawLegacyPrompt != "" {
		body, err := resolveRefinePrompt(rawLegacyPrompt, dir)
		if err != nil {
			return err
		}
		legacyBody = body
		gate.RefineAgent.Prompt = body
	}
	for i := range gate.Stages {
		stage := &gate.Stages[i]
		if rawLegacyPrompt != "" && stage.Prompt == rawLegacyPrompt {
			stage.Prompt = legacyBody
			continue
		}
		field := fmt.Sprintf("readiness.gate.stages[%d].prompt", i)
		body, err := resolveRefinePromptFor(stage.Prompt, dir, field)
		if err != nil {
			return err
		}
		stage.Prompt = body
	}
	return nil
}

func validateStageKind(stage *ReadinessStageConfig, index int, known func(string) bool) error {
	kind := strings.TrimSpace(stage.Agent.Kind)
	if kind == "" || known == nil || known(kind) {
		return nil
	}
	return &ConfigError{
		Field:   fmt.Sprintf("readiness.gate.stages[%d].agent.kind", index),
		Message: fmt.Sprintf("unknown agent kind %q", kind),
	}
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
	return resolveRefinePromptFor(raw, workflowDir, refinePromptField)
}

func resolveRefinePromptFor(raw, workflowDir, field string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !isRefinePromptPath(raw) {
		if err := compileRefinePrompt(raw, field, field); err != nil {
			return "", err
		}
		return raw, nil
	}
	resolved, err := resolveTemplatePath(raw, workflowDir, field)
	if err != nil {
		return "", err
	}
	body, err := os.ReadFile(resolved) //nolint:gosec // path was resolved under the workflow directory
	if err != nil {
		return "", &ConfigError{Field: field, Message: fmt.Sprintf("cannot read template: %v", err)}
	}
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	if refinePromptHasFrontMatter(body) {
		return "", &ConfigError{Field: field, Message: "prompt file must not carry front matter"}
	}
	text := string(body)
	if strings.TrimSpace(text) == "" {
		return "", &ConfigError{Field: field, Message: "must not be empty"}
	}
	if err := compileRefinePrompt(text, resolved, field); err != nil {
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

func compileRefinePrompt(body, source, field string) error {
	tmpl, err := prompt.Parse(body, source, 0)
	if err != nil {
		return &ConfigError{Field: field, Message: err.Error()}
	}
	issue := domain.Issue{Title: "t", Description: "d"}
	synthetic := prompt.ReadinessContext{
		Score:           1,
		Verdict:         "not_ready",
		DesignUnsettled: true,
		Criteria: []prompt.ReadinessCriterion{
			{ID: "acceptance", Name: "Acceptance criteria", Grade: "fail", Reason: "r", Gap: "g"},
		},
		PriorStages: []prompt.ReadinessPriorStage{{
			Name: "eval", Kind: StageKindSpecEval, Verdict: "refine", Summary: "s",
			Gaps: []prompt.ReadinessGap{{
				Stage: "eval", Category: "files", Severity: "major", Description: "d",
				Files: []string{"a.go"}, Symbols: []string{"F"},
			}},
		}},
		CurrentSpec: "spec",
		StageName:   "refine",
		StageKind:   StageKindSpecRefine,
	}
	if _, err := tmpl.Render(issue.ToTemplateMap(), nil, prompt.RunContext{TurnNumber: 1, MaxTurns: 1}, prompt.WithBaseBranch(DefaultBaseBranch), prompt.WithReadiness(synthetic)); err != nil {
		return &ConfigError{Field: field, Message: err.Error()}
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
	cfg.Criteria.Acceptance, err = patternBlock(c, "acceptance")
	if err != nil {
		return err
	}
	if err := filesBlock(c, &cfg.Criteria.Files); err != nil {
		return err
	}
	if err := testPlanBlock(c, &cfg.Criteria.TestPlan); err != nil {
		return err
	}
	if err := scopeBlock(c, &cfg.Criteria.Scope); err != nil {
		return err
	}
	return questionBlock(c, &cfg.Criteria.Questions)
}

func criteriaSubmap(parent map[string]any, name string) (map[string]any, string, error) {
	field := "readiness.criteria." + name
	v, ok := parent[name]
	if !ok || v == nil {
		return nil, field, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, field, &ConfigError{Field: field, Message: fmt.Sprintf("expected map, got %T", v)}
	}
	return m, field, nil
}

// stringOverrideField returns nil when key is absent, and a pointer to
// the list (possibly empty) when key is set, so an explicit empty
// override is distinguishable from no override.
func stringOverrideField(m map[string]any, key, field string) (*[]string, error) {
	if _, ok := m[key]; !ok || m[key] == nil {
		return nil, nil
	}
	list, err := stringListField(m, key, field)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []string{}
	}
	return &list, nil
}

func patternOverrideField(m map[string]any, key, field string) (*[]string, error) {
	if _, ok := m[key]; !ok || m[key] == nil {
		return nil, nil
	}
	list, err := patternListField(m, key, field)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []string{}
	}
	return &list, nil
}

func patternBlock(parent map[string]any, name string) (ReadinessPattern, error) {
	m, field, err := criteriaSubmap(parent, name)
	if err != nil || m == nil {
		return ReadinessPattern{}, err
	}
	if err := rejectUnknownKeys(field, m, "headings", "patterns", "headings_override"); err != nil {
		return ReadinessPattern{}, err
	}
	var out ReadinessPattern
	if out.Headings, err = stringListField(m, "headings", field+".headings"); err != nil {
		return ReadinessPattern{}, err
	}
	if out.Patterns, err = patternListField(m, "patterns", field+".patterns"); err != nil {
		return ReadinessPattern{}, err
	}
	if out.HeadingsOverride, err = stringOverrideField(m, "headings_override", field+".headings_override"); err != nil {
		return ReadinessPattern{}, err
	}
	return out, nil
}

func filesBlock(parent map[string]any, dst *ReadinessFiles) error {
	m, field, err := criteriaSubmap(parent, "files")
	if err != nil || m == nil {
		return err
	}
	if err := rejectUnknownKeys(field, m, "patterns", "file_ext_patterns_override", "named_area_patterns_override", "vague_area_patterns_override"); err != nil {
		return err
	}
	if dst.Patterns, err = patternListField(m, "patterns", field+".patterns"); err != nil {
		return err
	}
	if dst.FileExtPatternsOverride, err = patternOverrideField(m, "file_ext_patterns_override", field+".file_ext_patterns_override"); err != nil {
		return err
	}
	if dst.NamedAreaPatternsOverride, err = patternOverrideField(m, "named_area_patterns_override", field+".named_area_patterns_override"); err != nil {
		return err
	}
	if dst.VagueAreaPatternsOverride, err = patternOverrideField(m, "vague_area_patterns_override", field+".vague_area_patterns_override"); err != nil {
		return err
	}
	return nil
}

func testPlanBlock(parent map[string]any, dst *ReadinessTestPlan) error {
	m, field, err := criteriaSubmap(parent, "test_plan")
	if err != nil || m == nil {
		return err
	}
	if err := rejectUnknownKeys(field, m, "headings", "patterns", "headings_override", "verify_command_patterns_override", "test_word_patterns_override"); err != nil {
		return err
	}
	if dst.Headings, err = stringListField(m, "headings", field+".headings"); err != nil {
		return err
	}
	if dst.Patterns, err = patternListField(m, "patterns", field+".patterns"); err != nil {
		return err
	}
	if dst.HeadingsOverride, err = stringOverrideField(m, "headings_override", field+".headings_override"); err != nil {
		return err
	}
	if dst.VerifyCommandPatternsOverride, err = patternOverrideField(m, "verify_command_patterns_override", field+".verify_command_patterns_override"); err != nil {
		return err
	}
	if dst.TestWordPatternsOverride, err = patternOverrideField(m, "test_word_patterns_override", field+".test_word_patterns_override"); err != nil {
		return err
	}
	return nil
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
	if err := rejectUnknownKeys(field, m, "max_body_chars", "max_checklist_items", "max_areas", "patterns", "ignore_patterns", "and_also_patterns_override", "epic_patterns_override"); err != nil {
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
	ignore, err := patternListField(m, "ignore_patterns", field+".ignore_patterns")
	if err != nil {
		return err
	}
	andAlso, err := patternOverrideField(m, "and_also_patterns_override", field+".and_also_patterns_override")
	if err != nil {
		return err
	}
	epicOverride, err := patternOverrideField(m, "epic_patterns_override", field+".epic_patterns_override")
	if err != nil {
		return err
	}
	dst.MaxBodyChars = body
	dst.MaxChecklistItems = items
	dst.MaxAreas = areas
	dst.Patterns = patterns
	dst.IgnorePatterns = ignore
	dst.AndAlsoPatternsOverride = andAlso
	dst.EpicPatternsOverride = epicOverride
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
	if err := rejectUnknownKeys(field, m, "markers", "patterns", "markers_override", "unsettled_patterns_override", "settled_headings_override", "settled_inline_patterns_override", "negated_before_patterns_override"); err != nil {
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
	markersOverride, err := stringOverrideField(m, "markers_override", field+".markers_override")
	if err != nil {
		return err
	}
	unsettled, err := patternOverrideField(m, "unsettled_patterns_override", field+".unsettled_patterns_override")
	if err != nil {
		return err
	}
	settledHeadings, err := stringOverrideField(m, "settled_headings_override", field+".settled_headings_override")
	if err != nil {
		return err
	}
	settledInline, err := patternOverrideField(m, "settled_inline_patterns_override", field+".settled_inline_patterns_override")
	if err != nil {
		return err
	}
	negated, err := patternOverrideField(m, "negated_before_patterns_override", field+".negated_before_patterns_override")
	if err != nil {
		return err
	}
	dst.Markers = markers
	dst.Patterns = patterns
	dst.MarkersOverride = markersOverride
	dst.UnsettledPatternsOverride = unsettled
	dst.SettledHeadingsOverride = settledHeadings
	dst.SettledInlinePatternsOverride = settledInline
	dst.NegatedBeforePatternsOverride = negated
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
			return nil, &ConfigError{Field: fmt.Sprintf("%s[%d]", field, i), Message: fmt.Sprintf("invalid regular expression %q: %v", p, err)}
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
