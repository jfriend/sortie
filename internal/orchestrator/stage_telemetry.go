package orchestrator

import (
	"log/slog"
	"maps"
	"math"
	"slices"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
)

// stageTelemetry is the resolved stage identity of one run: the bounded
// label values its token, cost, run, and runtime samples carry, and the
// values stored on its run_history row. BillingMode here is the mode
// known while the run is in flight; recordStageTelemetry re-resolves it
// once the run's price source is known.
type stageTelemetry struct {
	Kind        string
	Name        string
	Provider    string
	BillingMode string

	// explicitBilling is true when BillingMode came from configuration
	// rather than the agent-kind default, so exit-time resolution keeps
	// it instead of re-deriving from the price source.
	explicitBilling bool
}

// stageTelemetry resolves the entry's stage identity, deriving every
// unset field from the dispatch the entry already carries.
func (e *RunningEntry) stageTelemetry() stageTelemetry {
	return resolveStageTelemetry(e, "", "")
}

// resolveStageTelemetry resolves a run's stage identity. An explicit
// value on the entry wins, then the configured provider and billing mode
// in force for the exit, then the derivation from the agent kind, job
// kind, reaction kind, and dispatch rule the entry carries.
func resolveStageTelemetry(entry *RunningEntry, configuredProvider, configuredBillingMode string) stageTelemetry {
	kind := domain.NormalizeStageKind(entry.StageKind)
	if entry.StageKind == "" {
		kind = domain.StageKindForRun(entry.JobKind, entry.ReactionKind, storage.ReviewReactionKinds(), storage.FixReactionKinds())
	}
	provider := domain.NormalizeProvider(entry.Provider)
	if entry.Provider == "" {
		if configured := domain.NormalizeProvider(configuredProvider); configuredProvider != "" {
			provider = configured
		} else {
			provider = domain.ProviderForAgentKind(entry.AgentKind)
		}
	}
	billing := domain.NormalizeBillingMode(entry.BillingMode)
	explicit := billing != domain.BillingModeUnknown
	if billing == domain.BillingModeUnknown && configuredBillingMode != "" {
		billing = domain.NormalizeBillingMode(configuredBillingMode)
		explicit = billing != domain.BillingModeUnknown
	}
	if billing == domain.BillingModeUnknown {
		billing = domain.BillingModeForAgentKind(entry.AgentKind)
	}
	name := domain.NormalizeStageName(entry.StageName, kind)
	if entry.StageName == "" && entry.RuleName != "" {
		name = domain.NormalizeStageName(entry.RuleName, kind)
	}
	return stageTelemetry{
		Kind:            kind,
		Name:            name,
		Provider:        provider,
		BillingMode:     billing,
		explicitBilling: explicit,
	}
}

// inheritConfiguredTelemetry returns the provider and billing mode a run
// of agentKind inherits from the top-level agent configuration, whose
// values belong to configuredKind. A run under any other kind -- a
// dispatch rule's override kind, a refinement kind, a retry under a
// different default -- inherits nothing and derives both labels from its
// own kind instead, so one kind's billing configuration never
// misattributes another kind's spend.
func inheritConfiguredTelemetry(agentKind, configuredKind, provider, billingMode string) (string, string) {
	if configuredKind != "" && agentKind == configuredKind {
		return provider, billingMode
	}
	return "", ""
}

// priceSourceOfRun returns the price source a finished run's cost came
// from: the source of its first priced model part by model name, the
// operator kind rates when a kind-level price carries no parts, and
// empty when the run has no price.
func priceSourceOfRun(row *storage.RunHistory) string {
	for _, model := range slices.Sorted(maps.Keys(row.ModelCosts)) {
		part := row.ModelCosts[model]
		if part.EstimatedCostUSD != nil && *part.EstimatedCostUSD >= 0 && part.PriceSource != "" {
			return domain.NormalizeCostSource(part.PriceSource)
		}
	}
	if row.EstimatedCostUSD != nil && len(row.ModelCosts) == 0 {
		return domain.CostSourceOperator
	}
	return ""
}

// stageRunTelemetry records one finished run's stage cost, run, and
// runtime samples and emits its canonical structured log event. Call it
// once per completed run, after the run's cost is recorded and before
// any exit branch returns, so every stage reports the same way. It
// returns the billing mode it resolved, for the run's stored row.
func stageRunTelemetry(log *slog.Logger, metrics domain.Metrics, tele stageTelemetry, row *storage.RunHistory, exitType, model, sessionID string, elapsedSeconds float64) string {
	priceSource := priceSourceOfRun(row)
	if tele.Provider == "unknown" && row.AgentAdapter != "" {
		tele.Provider = domain.ProviderForAgentKind(row.AgentAdapter)
	}
	billing := tele.BillingMode
	if !tele.explicitBilling {
		billing = domain.ResolveBillingMode("", row.AgentAdapter, priceSource)
	}

	if len(row.ModelCosts) > 0 {
		for _, partModel := range slices.Sorted(maps.Keys(row.ModelCosts)) {
			part := row.ModelCosts[partModel]
			if part.EstimatedCostUSD == nil {
				continue
			}
			metrics.AddStageCost(tele.Kind, tele.Name, tele.Provider, billing, part.PriceSource, partModel, *part.EstimatedCostUSD)
		}
	} else if row.EstimatedCostUSD != nil {
		metrics.AddStageCost(tele.Kind, tele.Name, tele.Provider, billing, priceSource, model, *row.EstimatedCostUSD)
	}
	metrics.IncStageRuns(tele.Kind, tele.Name, tele.Provider, billing, row.CostStatus, exitType)
	metrics.AddStageRuntime(tele.Kind, tele.Name, tele.Provider, model, elapsedSeconds)

	log.Info("stage run telemetry", stageRunTelemetryAttrs(tele, billing, row, exitType, model, sessionID, priceSource, elapsedSeconds)...)
	return billing
}

func stageRunTelemetryAttrs(tele stageTelemetry, billing string, row *storage.RunHistory, exitType, model, sessionID, priceSource string, elapsedSeconds float64) []any {
	var costAttr slog.Attr
	if row.EstimatedCostUSD != nil {
		costAttr = slog.Float64("cost_usd", *row.EstimatedCostUSD)
	} else {
		costAttr = slog.Any("cost_usd", nil)
	}
	attrs := []any{
		slog.String("issue_id", row.IssueID),
		slog.String("issue_identifier", row.Identifier),
		slog.String("dispatch_id", stringVal(row.DispatchID)),
		slog.String("session_id", sessionID),
		slog.Int("attempt", row.Attempt),
		slog.String("stage_kind", tele.Kind),
		slog.String("stage_name", tele.Name),
		slog.String("job_kind", row.JobKind),
		slog.String("rule_name", row.RuleName),
		slog.String("template_id", row.TemplateID),
		slog.String("exit_type", exitType),
		slog.String("status", row.Status),
		slog.String("agent_adapter", row.AgentAdapter),
		slog.String("provider", tele.Provider),
		slog.String("billing_mode", billing),
		slog.String("model", model),
		slog.String("configured_model", row.ConfiguredModel),
		slog.String("configured_effort", row.ConfiguredEffort),
		slog.Float64("duration_seconds", elapsedSeconds),
		slog.Int("turns_completed", row.TurnsCompleted),
		slog.Bool("tokens_measured", row.TokensMeasured),
		slog.Int64("input_tokens", row.InputTokens),
		slog.Int64("output_tokens", row.OutputTokens),
		slog.Int64("cache_read_tokens", row.CacheReadTokens),
		slog.Int64("cache_write_tokens", row.CacheWriteTokens),
		slog.Int64("total_tokens", row.TotalTokens),
		slog.Int("unaccounted_turns", row.UnaccountedTurns),
		costAttr,
		slog.String("cost_status", domain.NormalizeCostStatus(row.CostStatus)),
		slog.String("price_source", priceSource),
	}
	if len(row.ModelCosts) > 0 {
		group := make([]any, 0, len(row.ModelCosts)*2)
		for _, partModel := range slices.Sorted(maps.Keys(row.ModelCosts)) {
			part := row.ModelCosts[partModel]
			var partCost slog.Attr
			if part.EstimatedCostUSD != nil && !math.IsNaN(*part.EstimatedCostUSD) && !math.IsInf(*part.EstimatedCostUSD, 0) {
				partCost = slog.Float64("cost_usd", *part.EstimatedCostUSD)
			} else {
				partCost = slog.Any("cost_usd", nil)
			}
			tokens := row.ModelUsage[partModel]
			group = append(group,
				slog.Group(partModel,
					slog.Int64("input_tokens", tokens.InputTokens),
					slog.Int64("output_tokens", tokens.OutputTokens),
					slog.Int64("cache_read_tokens", tokens.CacheReadTokens),
					slog.Int64("cache_write_tokens", tokens.CacheWriteTokens),
					partCost,
					slog.String("cost_status", domain.NormalizeCostStatus(part.CostStatus)),
					slog.String("price_source", part.PriceSource),
				))
		}
		attrs = append(attrs, slog.Group("model_costs", group...))
	}
	return attrs
}

// stringVal returns *p, or "" when p is nil.
func stringVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
