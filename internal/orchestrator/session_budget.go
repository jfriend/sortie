package orchestrator

import (
	"log/slog"

	"github.com/sortie-ai/sortie/internal/storage"
)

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
