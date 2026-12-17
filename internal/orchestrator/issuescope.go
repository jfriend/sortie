package orchestrator

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
)

const (
	// IssueScopeUnknown is the kind of a named identifier the tracker omits.
	IssueScopeUnknown = "unknown"

	// IssueScopeIneligible is the kind of a named issue the run cannot take.
	IssueScopeIneligible = "ineligible"
)

// IssueScope is the set of issue identifiers one process may dispatch,
// retry, or reconcile. A nil scope allows every issue.
type IssueScope struct {
	order []string
	set   map[string]struct{}
}

// NewIssueScope returns the scope of identifiers, with surrounding
// whitespace already removed by the caller. Duplicates collapse and the
// first spelling wins. An empty list returns nil, which allows every issue.
func NewIssueScope(identifiers []string) *IssueScope {
	if len(identifiers) == 0 {
		return nil
	}
	scope := &IssueScope{set: make(map[string]struct{}, len(identifiers))}
	for _, identifier := range identifiers {
		if identifier == "" {
			continue
		}
		if _, ok := scope.set[identifier]; ok {
			continue
		}
		scope.set[identifier] = struct{}{}
		scope.order = append(scope.order, identifier)
	}
	if len(scope.order) == 0 {
		return nil
	}
	return scope
}

// Empty reports whether scope allows every issue.
func (s *IssueScope) Empty() bool {
	return s == nil || len(s.set) == 0
}

// Identifiers returns the named identifiers in first-seen order.
func (s *IssueScope) Identifiers() []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s.order))
	copy(out, s.order)
	return out
}

// Allows reports whether identifier is inside the scope. A nil scope
// allows every identifier, including the empty one.
func (s *IssueScope) Allows(identifier string) bool {
	if s.Empty() {
		return true
	}
	_, ok := s.set[identifier]
	return ok
}

// FilterIssues returns the issues whose identifier the scope allows.
// A nil scope returns issues unchanged.
func (s *IssueScope) FilterIssues(issues []domain.Issue) []domain.Issue {
	if s.Empty() {
		return issues
	}
	kept := make([]domain.Issue, 0, len(issues))
	for _, issue := range issues {
		if s.Allows(issue.Identifier) {
			kept = append(kept, issue)
		}
	}
	return kept
}

// FilterPendingRetries returns the persisted retries the scope allows.
// Rows it drops stay in the database. A nil scope returns entries unchanged.
func (s *IssueScope) FilterPendingRetries(entries []storage.PendingRetry) []storage.PendingRetry {
	if s.Empty() {
		return entries
	}
	kept := make([]storage.PendingRetry, 0, len(entries))
	for _, entry := range entries {
		if s.Allows(entry.Entry.Identifier) {
			kept = append(kept, entry)
		}
	}
	return kept
}

// Retain removes runtime entries whose identifier the scope does not allow.
// Persisted rows are left in place. A nil scope changes nothing.
func (s *IssueScope) Retain(state *State) {
	if s.Empty() || state == nil {
		return
	}
	for id, entry := range state.RetryAttempts {
		if entry == nil || !s.Allows(entry.Identifier) {
			if entry != nil && entry.TimerHandle != nil {
				entry.TimerHandle.Stop()
			}
			delete(state.RetryAttempts, id)
		}
	}
	for id, entry := range state.PendingReactions {
		if entry == nil || !s.Allows(entry.Identifier) {
			delete(state.PendingReactions, id)
		}
	}
	for id, entry := range state.Parked {
		if entry == nil || !s.Allows(entry.Identifier) {
			delete(state.Parked, id)
		}
	}
	for id, entry := range state.StageHops {
		if entry == nil || !s.Allows(entry.Identifier) {
			delete(state.StageHops, id)
		}
	}
}

// RejectParked reports a parked issue the scope names. A nil scope reports none.
func (s *IssueScope) RejectParked(state *State) error {
	if s.Empty() || state == nil {
		return nil
	}
	names := make([]string, 0, len(state.Parked))
	for _, entry := range state.Parked {
		if entry != nil && s.Allows(entry.Identifier) {
			names = append(names, entry.Identifier)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	problems := make([]IssueScopeProblem, 0, len(names))
	for _, name := range names {
		problems = append(problems, IssueScopeProblem{
			Identifier: name,
			Kind:       IssueScopeIneligible,
			Detail:     "it is parked until a person releases it",
		})
	}
	return issueScopeError(problems)
}

// IssueScopeProblem is one named issue startup refused.
type IssueScopeProblem struct {
	Identifier string
	Kind       string
	Detail     string
}

// Error names the issue and why the run refused it.
func (p IssueScopeProblem) Error() string {
	return fmt.Sprintf("issue %s is %s: %s", p.Identifier, p.Kind, p.Detail)
}

// IssueScopeError is the set of named issues startup refused.
type IssueScopeError struct {
	Problems []IssueScopeProblem
}

// Error joins every problem in order.
func (e *IssueScopeError) Error() string {
	parts := make([]string, len(e.Problems))
	for i, problem := range e.Problems {
		parts[i] = problem.Error()
	}
	return strings.Join(parts, "; ")
}

func issueScopeError(problems []IssueScopeProblem) error {
	if len(problems) == 0 {
		return nil
	}
	return &IssueScopeError{Problems: problems}
}

// identifiersAllow reports whether identifier is one of identifiers.
// An empty list allows every identifier.
func identifiersAllow(identifiers []string, identifier string) bool {
	if len(identifiers) == 0 {
		return true
	}
	return slices.Contains(identifiers, identifier)
}

// CheckIssueScope reads each named issue and reports the ones the run
// cannot take. An identifier the tracker omits is unknown. A terminal
// state, an empty state, or any state that is neither active nor the
// handoff state is ineligible. An active issue the candidate fetch does
// not return is ineligible. An issue in the handoff state is eligible
// without being a candidate. A nil scope allows the run. A tracker error
// is returned wrapped.
func CheckIssueScope(ctx context.Context, tracker domain.TrackerAdapter, scope *IssueScope, active, terminal []string, handoff string) error {
	if scope.Empty() {
		return nil
	}
	if tracker == nil {
		return fmt.Errorf("check issue scope: no tracker adapter")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	states, err := tracker.FetchIssueStatesByIdentifiers(ctx, scope.Identifiers())
	if err != nil {
		return fmt.Errorf("check issue scope: %w", err)
	}

	activeSet := stateSet(active)
	terminalSet := stateSet(terminal)
	var problems []IssueScopeProblem
	var activeIDs []string
	for _, identifier := range scope.Identifiers() {
		state, ok := states[identifier]
		if !ok {
			problems = append(problems, IssueScopeProblem{
				Identifier: identifier,
				Kind:       IssueScopeUnknown,
				Detail:     "the tracker has no issue with this identifier",
			})
			continue
		}
		switch classifyScopeState(state, activeSet, terminalSet, handoff) {
		case scopeStateActive:
			activeIDs = append(activeIDs, identifier)
		case scopeStateHandoff:
		case scopeStateTerminal:
			problems = append(problems, IssueScopeProblem{
				Identifier: identifier,
				Kind:       IssueScopeIneligible,
				Detail:     fmt.Sprintf("state %q is terminal", state),
			})
		case scopeStateEmpty:
			problems = append(problems, IssueScopeProblem{
				Identifier: identifier,
				Kind:       IssueScopeIneligible,
				Detail:     "the tracker reported no state",
			})
		default:
			problems = append(problems, IssueScopeProblem{
				Identifier: identifier,
				Kind:       IssueScopeIneligible,
				Detail:     fmt.Sprintf("state %q is not an active state or the handoff state", state),
			})
		}
	}

	if len(activeIDs) == 0 {
		return issueScopeError(problems)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	candidates, err := tracker.FetchCandidateIssues(ctx)
	if err != nil {
		return fmt.Errorf("check issue scope: %w", err)
	}
	returned := make(map[string]struct{}, len(candidates))
	for _, issue := range candidates {
		returned[issue.Identifier] = struct{}{}
	}
	for _, identifier := range activeIDs {
		if _, ok := returned[identifier]; !ok {
			problems = append(problems, IssueScopeProblem{
				Identifier: identifier,
				Kind:       IssueScopeIneligible,
				Detail:     "the tracker query did not return it",
			})
		}
	}
	return issueScopeError(problems)
}

type scopeState int

const (
	scopeStateOther scopeState = iota
	scopeStateEmpty
	scopeStateTerminal
	scopeStateHandoff
	scopeStateActive
)

func classifyScopeState(state string, active, terminal map[string]struct{}, handoff string) scopeState {
	if strings.TrimSpace(state) == "" {
		return scopeStateEmpty
	}
	folded := strings.ToLower(state)
	if _, ok := terminal[folded]; ok {
		return scopeStateTerminal
	}
	if handoff != "" && strings.EqualFold(state, handoff) {
		return scopeStateHandoff
	}
	if _, ok := active[folded]; ok {
		return scopeStateActive
	}
	return scopeStateOther
}
