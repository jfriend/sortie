// Package budget implements [domain.AgentTool] for the cost_budget tool,
// reporting cumulative per-issue token spend and the remaining budget so
// agents can self-regulate before the ceiling stops the run.
package budget

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/pricing"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/tool/toolresult"
)

var _ domain.AgentTool = (*BudgetTool)(nil)

var inputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {},
  "additionalProperties": false
}`)

// BudgetQueryFunc returns per-issue token accounting in uncached tokens, the
// figure the token ceiling compares. The running-session figure is taken from
// session_metadata only when its stored dispatch ID matches
// runningDispatchID; otherwise it is 0. Implementations make no
// external calls.
type BudgetQueryFunc func(ctx context.Context, issueID string, runningDispatchID string) (BudgetUsage, error)

// BudgetUsage is the per-issue token accounting returned by a
// [BudgetQueryFunc].
type BudgetUsage struct {
	CompletedUncachedTokens int64
	CompletedSessions       int
	RunningUncachedTokens   int64 // session_metadata total less cache reads when dispatch_id matches; else 0.

	UnmeasuredSessions int

	// UnaccountedTurns is the summed count of turns that spent tokens no
	// figure was proven to cover, across the completed sessions and the
	// matched running session, so a non-zero value makes the sum of
	// CompletedUncachedTokens and RunningUncachedTokens a lower bound even
	// when every session was measured.
	UnaccountedTurns int

	// RunningMeasured is true when a session_metadata row matched the
	// running dispatch ID, the same condition that gates
	// RunningUncachedTokens.
	RunningMeasured bool

	// UsedUSD is the issue's estimated cost in USD, folded by
	// [pricing.IssueCost] over the completed runs and the matched running
	// session. UsedUSDComplete is true when every part of the spend was
	// priced, so false makes UsedUSD a lower bound.
	UsedUSD         float64
	UsedUSDComplete bool

	// GrantedSessions is the issue's active session grants. Zero leaves
	// budget_sessions at the configured base. The money ceiling is never
	// raised by a grant.
	GrantedSessions int

	// SessionsByType counts completed agent sessions of each session type.
	// The tool reports them only when per-type caps are configured.
	SessionsByType map[string]int
}

// BudgetTool implements [domain.AgentTool] for the cost_budget tool.
// Construct via [New]; safe for concurrent use after construction.
type BudgetTool struct {
	query             BudgetQueryFunc
	issueID           string
	runningDispatchID string
	budgetTokens      int
	budgetSessions    int
	warningTokens     int
	budgetUSD         float64
	sessionCaps       map[string]int
}

// sessionTypeBudget is one entry of sessions_by_type. Budget 0 means that
// type is unlimited, the same reading as budget_sessions.
type sessionTypeBudget struct {
	Used   int `json:"used"`
	Budget int `json:"budget"`
}

// costBudgetResponse is the JSON result of the cost_budget tool. The field
// names and null semantics are part of the tool's public contract.
type costBudgetResponse struct {
	UsedTokens         int64  `json:"used_tokens"`
	BudgetTokens       int64  `json:"budget_tokens"`
	RemainingTokens    *int64 `json:"remaining_tokens"` // null when budget is unlimited.
	UsedSessions       int    `json:"used_sessions"`
	BudgetSessions     int    `json:"budget_sessions"`
	BaseSessions       *int   `json:"base_sessions,omitempty"`
	GrantedSessions    *int   `json:"granted_sessions,omitempty"`
	UnmeasuredSessions int    `json:"unmeasured_sessions"`
	UsedTokensComplete bool   `json:"used_tokens_complete"`

	// WarningTokens and WarningReached are present only while a warning
	// threshold is in force, so a deployment that leaves it unset gets
	// byte-identical results to before the threshold existed.
	WarningTokens  *int64 `json:"warning_tokens,omitempty"`
	WarningReached *bool  `json:"warning_reached,omitempty"`

	// The money fields are present only while a money ceiling is in force,
	// for the same byte-identical reason.
	UsedUSD         *float64 `json:"used_usd,omitempty"`
	BudgetUSD       *float64 `json:"budget_usd,omitempty"`
	RemainingUSD    *float64 `json:"remaining_usd,omitempty"`
	UsedUSDComplete *bool    `json:"used_usd_complete,omitempty"`

	// SessionsByType is present only while agent.max_sessions_by_type is
	// set, so a deployment that leaves the key absent stays byte-identical.
	SessionsByType map[string]sessionTypeBudget `json:"sessions_by_type,omitempty"`
}

// New returns a [BudgetTool] for the given issue and running dispatch.
// budgetTokens and budgetSessions are the configured ceilings, where 0
// means unlimited. warningTokens is the configured warning threshold,
// where 0 omits the warning fields from the result and the description.
// budgetUSD is the configured money ceiling, where 0 omits the money
// fields from the result and the description. An empty runningDispatchID contributes no running-session spend and
// makes used_tokens_complete false. New panics if query is nil or
// issueID is empty.
func New(query BudgetQueryFunc, issueID string, runningDispatchID string, budgetTokens int, budgetSessions int, warningTokens int, budgetUSD float64) *BudgetTool {
	if query == nil {
		panic("budget.New: query must not be nil")
	}
	if issueID == "" {
		panic("budget.New: issueID must not be empty")
	}
	return &BudgetTool{
		query:             query,
		issueID:           issueID,
		runningDispatchID: runningDispatchID,
		budgetTokens:      budgetTokens,
		budgetSessions:    budgetSessions,
		warningTokens:     warningTokens,
		budgetUSD:         budgetUSD,
	}
}

// SetSessionCaps records agent.max_sessions_by_type. Nil or a missing call
// leaves sessions_by_type out of the result. The map is copied.
func (t *BudgetTool) SetSessionCaps(caps map[string]int) {
	if caps == nil {
		t.sessionCaps = nil
		return
	}
	copied := make(map[string]int, len(caps))
	maps.Copy(copied, caps)
	t.sessionCaps = copied
}

func (t *BudgetTool) Name() string { return "cost_budget" }

func (t *BudgetTool) Description() string {
	desc := "Returns cumulative token spend for the current issue and the remaining token " +
		"budget. Use this to decide whether to skip an expensive step, return partial work, " +
		"or hand off before the token ceiling stops this run in flight or blocks a further " +
		"session. A false used_tokens_complete means some sessions could not be measured, a " +
		"turn spent an amount that was never fully reported, or the running session's spend " +
		"is not included yet, so used_tokens is a lower bound. Prompt-cache reads are not " +
		"counted in used_tokens or remaining_tokens, so used_tokens is lower than a token " +
		"total your runtime may report; do not compare the two."
	if t.warningTokens > 0 {
		desc += " A warning threshold is set below the token ceiling: warning_tokens is " +
			"that threshold, and warning_reached is true once used_tokens has reached it. When " +
			"warning_reached is true, wrap up or hand off the work in progress before the " +
			"ceiling stops this run."
	}
	if t.sessionCaps != nil {
		desc += " Per-type session caps are set: sessions_by_type reports used and budget " +
			"for implementation, review, and fix. A budget of 0 means that type is unlimited. " +
			"A type at its budget is not dispatched; the other types and the shared session " +
			"budget are separate ceilings."
	}
	if t.budgetUSD > 0 {
		desc += " A money ceiling is set: used_usd is this issue's estimated cost in USD, " +
			"budget_usd is the ceiling, and remaining_usd is what is left before the ceiling " +
			"stops this run or blocks a further session. A false used_usd_complete means some " +
			"spend could not be priced or was not fully reported, so used_usd is a lower bound. " +
			"The figure is Sortie's estimate from its price rates, not your provider's bill, " +
			"and can differ from a cost your runtime reports; do not compare the two."
	}
	return desc
}

// InputSchema returns the JSON Schema for cost_budget input; the tool
// accepts no parameters. The returned slice is a defensive copy.
func (t *BudgetTool) InputSchema() json.RawMessage {
	out := make(json.RawMessage, len(inputSchema))
	copy(out, inputSchema)
	return out
}

// Execute computes the budget result for the current issue. Query
// failures return a JSON error response with a nil Go error; only marshal
// failures produce a non-nil Go error.
func (t *BudgetTool) Execute(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	usage, err := t.query(ctx, t.issueID, t.runningDispatchID)
	if err != nil {
		return toolresult.Failure("query_failed", err.Error())
	}

	usedTokens := usage.CompletedUncachedTokens + usage.RunningUncachedTokens

	var remaining *int64
	if t.budgetTokens > 0 {
		remaining = new(max(int64(t.budgetTokens)-usedTokens, 0))
	}

	usedTokensComplete := usage.UnmeasuredSessions == 0 && usage.UnaccountedTurns == 0 &&
		t.runningDispatchID != "" && usage.RunningMeasured

	sessionBudget := storage.EffectiveSessions(t.budgetSessions, usage.GrantedSessions)
	response := costBudgetResponse{
		UsedTokens:         usedTokens,
		BudgetTokens:       int64(t.budgetTokens),
		RemainingTokens:    remaining,
		UsedSessions:       usage.CompletedSessions,
		BudgetSessions:     sessionBudget,
		UnmeasuredSessions: usage.UnmeasuredSessions,
		UsedTokensComplete: usedTokensComplete,
	}
	if t.sessionCaps != nil {
		response.SessionsByType = map[string]sessionTypeBudget{}
		for _, sessionType := range storage.SessionTypes() {
			budget, ok := t.sessionCaps[sessionType]
			if !ok {
				budget = t.budgetSessions
			}
			response.SessionsByType[sessionType] = sessionTypeBudget{
				Used:   usage.SessionsByType[sessionType],
				Budget: budget,
			}
		}
	}
	if usage.GrantedSessions > 0 && t.budgetSessions > 0 {
		base, granted := t.budgetSessions, usage.GrantedSessions
		response.BaseSessions = &base
		response.GrantedSessions = &granted
	}
	if t.warningTokens > 0 {
		warningTokens := int64(t.warningTokens)
		warningReached := usedTokens >= warningTokens
		response.WarningTokens = &warningTokens
		response.WarningReached = &warningReached
	}
	if t.budgetUSD > 0 {
		budgetUSD := t.budgetUSD
		remainingUSD := 0.0
		if !pricing.CeilingReached(usage.UsedUSD, budgetUSD) {
			remainingUSD = budgetUSD - usage.UsedUSD
		}
		response.UsedUSD = &usage.UsedUSD
		response.BudgetUSD = &budgetUSD
		response.RemainingUSD = &remainingUSD
		response.UsedUSDComplete = &usage.UsedUSDComplete
	}

	return toolresult.Success(response)
}
