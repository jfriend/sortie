package storage

import "slices"

// Session types a per-type session cap can name. A run whose type is the
// empty string counts only toward the shared agent.max_sessions ceiling.
const (
	SessionTypeImplementation = "implementation"
	SessionTypeReview         = "review"
	SessionTypeFix            = "fix"

	// RefinementJobKind is the run_history job_kind of a refinement session.
	// Those rows keep the shared ceiling and take no per-type cap.
	RefinementJobKind = "refinement"

	// SpecEvalJobKind and SpecRefineJobKind are the run_history job_kind
	// values of multi-stage readiness pipeline runs. Like the legacy
	// refinement kind they keep the shared ceiling and take no per-type cap.
	SpecEvalJobKind   = "spec_eval"
	SpecRefineJobKind = "spec_refine"
)

// IsRefinementJobKind reports whether a run_history job_kind marks a
// readiness pipeline session: a spec_eval or spec_refine stage, or the
// legacy single refinement pass.
func IsRefinementJobKind(jobKind string) bool {
	switch jobKind {
	case RefinementJobKind, SpecEvalJobKind, SpecRefineJobKind:
		return true
	default:
		return false
	}
}

// RefinementJobKinds lists every job_kind [IsRefinementJobKind] accepts.
func RefinementJobKinds() []string {
	return []string{RefinementJobKind, SpecEvalJobKind, SpecRefineJobKind}
}

// SessionTypes returns the capped session types in a stable order.
func SessionTypes() []string {
	return []string{SessionTypeImplementation, SessionTypeReview, SessionTypeFix}
}

// ReviewReactionKinds are the reaction_kind values that count as review
// sessions, including each continuation those reactions dispatch.
func ReviewReactionKinds() []string {
	return []string{"review", "bot-review", "label-review"}
}

// FixReactionKinds are the reaction_kind values that count as fix sessions.
func FixReactionKinds() []string {
	return []string{"ci", "merge-conflict", "pr-repair", "label-fix"}
}

// SessionType classifies one run_history row from the columns it already
// stores. An empty result counts toward the shared session ceiling only:
// a refinement session, an auto-merge or merge-completion row, and any
// reaction kind that does not start a review or fix session.
//
// A self-review phase does not write its own row. It stays inside the
// session that started it, so that session keeps its own type.
func SessionType(reactionKind, jobKind string) string {
	if IsRefinementJobKind(jobKind) {
		return ""
	}
	if reactionKind == "" && jobKind == "" {
		return SessionTypeImplementation
	}
	if slices.Contains(ReviewReactionKinds(), reactionKind) {
		return SessionTypeReview
	}
	if slices.Contains(FixReactionKinds(), reactionKind) {
		return SessionTypeFix
	}
	return ""
}

// SessionBudgetFilter selects the rows [RunHistoryStore.QueryBudgetExhaustedIssues]
// counts. The zero value counts every session row against the shared ceiling,
// including active session grants. A non-empty Type counts only that session
// type against Cap and does not add grants. Cap of 0 with a non-empty Type
// is unlimited, so the query reports nobody.
//
// RuleName, when non-nil, counts only rows whose rule_name equals the
// pointed-to name, including the empty name. Nil counts every rule. Grants
// still apply only when Type is empty.
type SessionBudgetFilter struct {
	Type     string
	Cap      int
	RuleName *string
}
