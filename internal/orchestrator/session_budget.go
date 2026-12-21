package orchestrator

import (
	"log/slog"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/storage"
)

// sessionBudgetConfig is the agent session settings a ceiling check reads.
func sessionBudgetConfig(maxSessions int, byType, byLabel map[string]int) config.AgentConfig {
	return config.AgentConfig{
		MaxSessions:        maxSessions,
		MaxSessionsByType:  byType,
		MaxSessionsByLabel: byLabel,
	}
}

// labelsOfIssue returns the labels state last read for issueID. A nil
// result means the labels were never read.
func labelsOfIssue(state *State, issueID string) []string {
	if state == nil {
		return nil
	}
	if entry, ok := state.Running[issueID]; ok && entry != nil {
		return entry.Issue.Labels
	}
	if entry, ok := state.RetryAttempts[issueID]; ok && entry != nil {
		return entry.IssueIdentity.Labels
	}
	if entry, ok := state.BudgetExhausted[issueID]; ok && entry != nil {
		return entry.IssueIdentity.Labels
	}
	if entry, ok := state.Parked[issueID]; ok && entry != nil {
		return entry.IssueIdentity.Labels
	}
	return nil
}

// filterSessionBudgetCounts keeps candidates whose count meets that
// issue's resolved shared ceiling. When no label map is configured the
// query already applied one ceiling, so the counts pass through.
func filterSessionBudgetCounts(agent config.AgentConfig, labelsByID map[string][]string, counts map[string]int, grants map[string]storage.IssueGrantView) map[string]int {
	if len(agent.MaxSessionsByLabel) == 0 {
		return counts
	}
	out := make(map[string]int, len(counts))
	for id, count := range counts {
		base := agent.SessionBudget(labelsByID[id])
		if base <= 0 {
			continue
		}
		granted := 0
		if view, ok := grants[id]; ok {
			granted = view.Sessions
		}
		if count >= storage.EffectiveSessions(base, granted) {
			out[id] = count
		}
	}
	return out
}

// sessionQueryCap is the ceiling the shared-budget batch query uses.
// With a label map the query uses the lowest finite ceiling, and the
// caller keeps only issues that meet their own resolved ceiling.
func sessionQueryCap(agent config.AgentConfig) int {
	if len(agent.MaxSessionsByLabel) == 0 {
		return agent.MaxSessions
	}
	return agent.SessionQueryFloor()
}

// sessionTypeBlocked reports whether the issue's cap for sessionType is
// already spent. An empty sessionType, and a type the state is not holding,
// are not blocked. A hold here does not block any other type, and it is
// separate from BudgetExhausted, which stops every dispatch.
func sessionTypeBlocked(state *State, issueID, sessionType string) bool {
	if state == nil || sessionType == "" {
		return false
	}
	_, blocked := state.SessionTypeBlocked[issueID][sessionType]
	return blocked
}

func noteSessionTypeBlocked(state *State, issueID, sessionType string) {
	if state.SessionTypeBlocked == nil {
		state.SessionTypeBlocked = make(map[string]map[string]struct{})
	}
	if state.SessionTypeBlocked[issueID] == nil {
		state.SessionTypeBlocked[issueID] = make(map[string]struct{})
	}
	state.SessionTypeBlocked[issueID][sessionType] = struct{}{}
}

// sessionTypeOfDispatch is the cap that applies to a dispatch with this
// reaction kind. A refinement session is not a capped type: the caller
// passes storage.RefinementJobKind when the dispatch is a refinement.
func sessionTypeOfDispatch(reactionKind, jobKind string) string {
	return storage.SessionType(reactionKind, jobKind)
}

// logSessionTypeHold records one warning that a dispatch of sessionType
// is blocked by its own cap. It does not mark the issue budget-exhausted.
// log should already carry the issue.
func logSessionTypeHold(log *slog.Logger, sessionType string, count, cap int) {
	if log == nil {
		log = slog.Default()
	}
	log.Warn("session type budget exhausted, blocking this dispatch",
		slog.String("session_type", sessionType),
		slog.Int("count", count),
		slog.Int("cap", cap),
		slog.String("ceiling_setting", "agent.max_sessions_by_type."+sessionType),
	)
}
