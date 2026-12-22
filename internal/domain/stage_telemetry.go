package domain

import (
	"slices"
	"strings"
)

// Stage kinds label which stage of a multi-stage pipeline a run belongs
// to. The set is closed so the stage_kind label stays bounded; a future
// stage that is not listed here reports as other until it is added.
const (
	StageKindImplement  = "implement"
	StageKindSpecEval   = "spec_eval"
	StageKindSpecRefine = "spec_refine"
	StageKindReview     = "review"
	StageKindRepair     = "repair"
	StageKindOther      = "other"
)

// Billing modes separate incremental cash spend from the API-equivalent
// value a flat-rate subscription reports, from a local rate-table
// estimate, and from a run whose billing mode is not known.
const (
	BillingModeCash                   = "cash"
	BillingModeSubscriptionEquivalent = "subscription_equivalent"
	BillingModeEstimated              = "estimated"
	BillingModeUnknown                = "unknown"
)

// Cost sources name where a run's price came from. They mirror the price
// sources the pricing layer reports, plus the two statuses that carry no
// price at all.
const (
	CostSourceAgent      = "agent"
	CostSourceOperator   = "operator"
	CostSourceFetched    = "fetched"
	CostSourceEmbedded   = "embedded"
	CostSourceUnpriced   = "unpriced"
	CostSourceUnmeasured = "unmeasured"
)

// Cost statuses label how far a recorded cost can be trusted.
const (
	CostStatusEstimated  = "estimated"
	CostStatusPartial    = "partial"
	CostStatusUnpriced   = "unpriced"
	CostStatusUnmeasured = "unmeasured"
)

// StageNameMaxLen bounds a stage_name label value. Stage names come from
// static configuration, so a longer value is a configuration error at
// parse time and an unbounded runtime value at record time.
const StageNameMaxLen = 48

// NormalizeStageKind returns v when it is a known stage kind, other for a
// non-empty value that is not known, and implement for an empty value.
func NormalizeStageKind(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case StageKindImplement, StageKindSpecEval, StageKindSpecRefine, StageKindReview, StageKindRepair, StageKindOther:
		return strings.ToLower(strings.TrimSpace(v))
	case "":
		return StageKindImplement
	default:
		return StageKindOther
	}
}

// ValidStageKind reports whether v is a known stage kind.
func ValidStageKind(v string) bool {
	switch v {
	case StageKindImplement, StageKindSpecEval, StageKindSpecRefine, StageKindReview, StageKindRepair, StageKindOther:
		return true
	}
	return false
}

// NormalizeStageName returns v as a lowercase slug when it fits the bound,
// and fallback (itself normalized through NormalizeStageKind when it is a
// stage kind) otherwise. An empty v also returns the fallback, so a run
// with no configured stage name reports under its stage kind.
func NormalizeStageName(v, fallback string) string {
	slug := strings.ToLower(strings.TrimSpace(v))
	if slug == "" || len(slug) > StageNameMaxLen || !isSlug(slug) {
		fb := strings.ToLower(strings.TrimSpace(fallback))
		if fb == "" || len(fb) > StageNameMaxLen || !isSlug(fb) {
			return StageKindOther
		}
		if ValidStageKind(fb) {
			return fb
		}
		return fb
	}
	return slug
}

// NormalizeProvider returns v as a bounded lowercase slug, or unknown when
// v is empty or holds a character outside the slug set.
func NormalizeProvider(v string) string {
	slug := strings.ToLower(strings.TrimSpace(v))
	if slug == "" || len(slug) > StageNameMaxLen || !isSlug(slug) {
		return "unknown"
	}
	return slug
}

// ProviderForAgentKind derives the provider label for an agent kind when
// no provider is configured. The well-known kinds name their provider;
// any other kind reports under its own normalized name, and an empty or
// unusable kind reports unknown.
func ProviderForAgentKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "":
		return "unknown"
	case "claude-code":
		return "anthropic"
	case "codex":
		return "openai"
	case "agent-client-protocol":
		return "acp"
	default:
		return NormalizeProvider(kind)
	}
}

// NormalizeBillingMode returns v when it is a known billing mode and
// unknown otherwise.
func NormalizeBillingMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case BillingModeCash, BillingModeSubscriptionEquivalent, BillingModeEstimated, BillingModeUnknown:
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return BillingModeUnknown
	}
}

// ValidBillingMode reports whether v is a billing mode an operator may
// configure. Unknown is the absence of a mode, not a configured value, so
// it is not valid configuration.
func ValidBillingMode(v string) bool {
	switch v {
	case BillingModeCash, BillingModeSubscriptionEquivalent, BillingModeEstimated:
		return true
	}
	return false
}

// BillingModeForAgentKind is the billing mode token and runtime samples
// carry while a run is in flight, before its price source is known: the
// subscription-backed CLI reports API-equivalent value, the API-billed
// protocol runtime spends cash, and every other kind is unknown until
// its price is resolved at exit.
func BillingModeForAgentKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "claude-code":
		return BillingModeSubscriptionEquivalent
	case "agent-client-protocol":
		return BillingModeCash
	default:
		return BillingModeUnknown
	}
}

// ResolveBillingMode picks the billing mode for a finished run. An
// explicit configured mode wins. A price the agent reported is cash,
// except for the subscription-backed CLI kind, whose reported amount is
// API-equivalent value. A price from a rate table is an estimate. A run
// with no price is unknown.
func ResolveBillingMode(configured, agentKind, priceSource string) string {
	if mode := NormalizeBillingMode(configured); mode != BillingModeUnknown {
		return mode
	}
	switch priceSource {
	case CostSourceAgent:
		if strings.EqualFold(strings.TrimSpace(agentKind), "claude-code") {
			return BillingModeSubscriptionEquivalent
		}
		return BillingModeCash
	case CostSourceOperator, CostSourceFetched, CostSourceEmbedded:
		return BillingModeEstimated
	default:
		return BillingModeUnknown
	}
}

// NormalizeCostSource returns v when it is a known cost source. An empty
// value stays empty so a caller can tell an unpriced run from a priced one
// whose source was not recorded; any other unknown value reports as
// unpriced.
func NormalizeCostSource(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case CostSourceAgent, CostSourceOperator, CostSourceFetched, CostSourceEmbedded, CostSourceUnpriced, CostSourceUnmeasured:
		return strings.ToLower(strings.TrimSpace(v))
	case "":
		return ""
	default:
		return CostSourceUnpriced
	}
}

// NormalizeCostStatus returns v when it is a known cost status and
// unmeasured otherwise, so an unpriced or unmeasured run stays visible
// under its own label instead of collapsing into a priced status.
func NormalizeCostStatus(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case CostStatusEstimated, CostStatusPartial, CostStatusUnpriced, CostStatusUnmeasured:
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return CostStatusUnmeasured
	}
}

// NormalizeExitType returns v when it is a known worker exit type and
// error otherwise.
func NormalizeExitType(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "normal", "error", "cancelled", "soft_stop":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "error"
	}
}

// StageKindForRun derives the stage kind of a run that carries no explicit
// stage kind from the columns it already stores: a refinement job is the
// spec-refine stage, a review reaction is the review stage, a fix
// reaction is the repair stage, and every other run implements.
func StageKindForRun(jobKind, reactionKind string, reviewKinds, fixKinds []string) string {
	if jobKind == "refinement" {
		return StageKindSpecRefine
	}
	if slices.Contains(reviewKinds, reactionKind) {
		return StageKindReview
	}
	if slices.Contains(fixKinds, reactionKind) {
		return StageKindRepair
	}
	if reactionKind == "" {
		return StageKindImplement
	}
	return StageKindOther
}

func isSlug(v string) bool {
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return len(v) > 0
}
