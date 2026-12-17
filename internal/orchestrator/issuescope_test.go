package orchestrator

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
)

func TestNewIssueScope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "empty", in: nil, want: nil},
		{name: "one", in: []string{"PROJ-1"}, want: []string{"PROJ-1"}},
		{name: "duplicates keep the first spelling", in: []string{"PROJ-1", "PROJ-2", "PROJ-1"}, want: []string{"PROJ-1", "PROJ-2"}},
		{name: "blank entries are dropped", in: []string{"", "PROJ-1", ""}, want: []string{"PROJ-1"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := NewIssueScope(tt.in).Identifiers()
			if !slices.Equal(got, tt.want) {
				t.Errorf("NewIssueScope(%v).Identifiers() = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestIssueScope_FilterAndRetain(t *testing.T) {
	t.Parallel()

	scope := NewIssueScope([]string{"PROJ-1"})
	issues := []domain.Issue{
		{ID: "1", Identifier: "PROJ-1"},
		{ID: "2", Identifier: "PROJ-2"},
	}
	filtered := scope.FilterIssues(issues)
	if len(filtered) != 1 || filtered[0].Identifier != "PROJ-1" {
		t.Errorf("FilterIssues() = %+v, want [PROJ-1]", filtered)
	}
	if got := (*IssueScope)(nil).FilterIssues(issues); len(got) != 2 {
		t.Errorf("nil scope FilterIssues() len = %d, want 2", len(got))
	}

	retries := []storage.PendingRetry{
		{Entry: storage.RetryEntry{IssueID: "1", Identifier: "PROJ-1"}},
		{Entry: storage.RetryEntry{IssueID: "2", Identifier: "PROJ-2"}},
	}
	keptRetries := scope.FilterPendingRetries(retries)
	if len(keptRetries) != 1 || keptRetries[0].Entry.Identifier != "PROJ-1" {
		t.Errorf("FilterPendingRetries() = %+v, want [PROJ-1]", keptRetries)
	}

	state := NewState(1000, 1, 0, nil, AgentTotals{})
	state.RetryAttempts["2"] = &RetryEntry{IssueID: "2", Identifier: "PROJ-2", TimerHandle: time.AfterFunc(time.Hour, func() {})}
	state.RetryAttempts["1"] = &RetryEntry{IssueID: "1", Identifier: "PROJ-1"}
	state.PendingReactions[ReactionKey("2", ReactionKindReview)] = &PendingReaction{IssueID: "2", Identifier: "PROJ-2", Kind: ReactionKindReview}
	state.Parked["2"] = &ParkedEntry{Identifier: "PROJ-2"}
	state.StageHops["2"] = &StageHopEntry{Identifier: "PROJ-2"}
	scope.Retain(state)

	if _, ok := state.RetryAttempts["1"]; !ok {
		t.Error("RetryAttempts[PROJ-1] missing, want kept")
	}
	if _, ok := state.RetryAttempts["2"]; ok {
		t.Error("RetryAttempts[PROJ-2] present, want removed from the runtime map")
	}
	if len(state.PendingReactions) != 0 || len(state.Parked) != 0 || len(state.StageHops) != 0 {
		t.Errorf("after Retain, reactions parks hops = %d %d %d, want 0 0 0", len(state.PendingReactions), len(state.Parked), len(state.StageHops))
	}
}

func TestIssueScope_RejectParked(t *testing.T) {
	t.Parallel()

	state := NewState(1000, 1, 0, nil, AgentTotals{})
	state.Parked["1"] = &ParkedEntry{Identifier: "PROJ-1"}
	state.Parked["2"] = &ParkedEntry{Identifier: "PROJ-2"}

	err := NewIssueScope([]string{"PROJ-1", "PROJ-2"}).RejectParked(state)
	var scopeErr *IssueScopeError
	if !errors.As(err, &scopeErr) {
		t.Fatalf("RejectParked() error = %v, want *IssueScopeError", err)
	}
	if len(scopeErr.Problems) != 2 || scopeErr.Problems[0].Identifier != "PROJ-1" || scopeErr.Problems[0].Kind != IssueScopeIneligible {
		t.Errorf("RejectParked() problems = %+v, want PROJ-1 and PROJ-2 ineligible", scopeErr.Problems)
	}
	if NewIssueScope([]string{"PROJ-9"}).RejectParked(state) != nil {
		t.Error("RejectParked() for an unparked name = error, want nil")
	}
}

func TestCheckIssueScope(t *testing.T) {
	t.Parallel()

	active := []string{"To Do", "In Progress"}
	terminal := []string{"Done"}
	handoff := "In Review"
	fetchErr := errors.New("states unavailable")

	tests := []struct {
		name       string
		scope      []string
		states     map[string]string
		candidates []domain.Issue
		statesErr  error
		wantKind   string
		wantErr    error
	}{
		{
			name:       "active issue the query returns",
			scope:      []string{"PROJ-1"},
			states:     map[string]string{"PROJ-1": "To Do"},
			candidates: []domain.Issue{{ID: "1", Identifier: "PROJ-1", State: "To Do"}},
		},
		{
			name:   "handoff issue is eligible without being a candidate",
			scope:  []string{"PROJ-1"},
			states: map[string]string{"PROJ-1": "In Review"},
		},
		{
			name:     "unknown identifier",
			scope:    []string{"PROJ-9"},
			states:   map[string]string{},
			wantKind: IssueScopeUnknown,
		},
		{
			name:     "terminal state",
			scope:    []string{"PROJ-1"},
			states:   map[string]string{"PROJ-1": "Done"},
			wantKind: IssueScopeIneligible,
		},
		{
			name:     "state outside the workflow",
			scope:    []string{"PROJ-1"},
			states:   map[string]string{"PROJ-1": "Blocked"},
			wantKind: IssueScopeIneligible,
		},
		{
			name:     "empty state",
			scope:    []string{"PROJ-1"},
			states:   map[string]string{"PROJ-1": ""},
			wantKind: IssueScopeIneligible,
		},
		{
			name:       "active issue the query omits",
			scope:      []string{"PROJ-1"},
			states:     map[string]string{"PROJ-1": "To Do"},
			candidates: nil,
			wantKind:   IssueScopeIneligible,
		},
		{
			name:      "tracker read fails",
			scope:     []string{"PROJ-1"},
			statesErr: fetchErr,
			wantErr:   fetchErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tracker := &scopeTracker{states: tt.states, candidates: tt.candidates, statesErr: tt.statesErr}
			err := CheckIssueScope(context.Background(), tracker, NewIssueScope(tt.scope), active, terminal, handoff)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("CheckIssueScope() error = %v, want wrapping %v", err, tt.wantErr)
				}
				return
			}
			if tt.wantKind == "" {
				if err != nil {
					t.Fatalf("CheckIssueScope() error = %v, want nil", err)
				}
				if tt.name == "handoff issue is eligible without being a candidate" && tracker.candidateReads != 0 {
					t.Errorf("candidate reads = %d, want 0 for a handoff issue", tracker.candidateReads)
				}
				return
			}
			var scopeErr *IssueScopeError
			if !errors.As(err, &scopeErr) || len(scopeErr.Problems) != 1 || scopeErr.Problems[0].Kind != tt.wantKind {
				t.Fatalf("CheckIssueScope() error = %v, want one %s problem", err, tt.wantKind)
			}
		})
	}

	t.Run("nil scope", func(t *testing.T) {
		t.Parallel()
		if err := CheckIssueScope(context.Background(), &scopeTracker{}, nil, active, terminal, handoff); err != nil {
			t.Errorf("CheckIssueScope(nil) = %v, want nil", err)
		}
	})
}

func TestRecoverPendingReactions_ScopeSkipsOtherIssues(t *testing.T) {
	t.Parallel()

	wsRoot := t.TempDir()
	for _, key := range []string{"PROJ-1", "PROJ-2"} {
		writeRecoverySCM(t, wsRoot, key, domain.SCMMetadata{
			Branch:   "feature/fix",
			SHA:      "abc123",
			PushedAt: freshSCMTime(1),
			PRNumber: 42,
			Owner:    "owner",
			Repo:     "repo",
		})
	}
	tracker := &recoveryTrackerStub{states: map[string]string{"ISS-1": "In Review", "ISS-2": "In Review"}}
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	runs := []storage.RunHistory{
		freshRun("ISS-1", "PROJ-1", "owner/repo#42", 2),
		freshRun("ISS-2", "PROJ-2", "owner/repo#43", 2),
	}
	params := defaultRecoveryParams(wsRoot, tracker)
	params.Identifiers = []string{"PROJ-1"}

	result, err := RecoverPendingReactions(context.Background(), state, runs, params)
	if err != nil {
		t.Fatalf("RecoverPendingReactions: %v", err)
	}
	if result.ReviewRecovered != 1 || result.Skipped < 1 {
		t.Errorf("ReviewRecovered, Skipped = %d, %d, want 1 and at least 1", result.ReviewRecovered, result.Skipped)
	}
	if _, ok := state.PendingReactions[ReactionKey("ISS-1", ReactionKindReview)]; !ok {
		t.Error("PendingReactions[ISS-1] missing, want the named issue recovered")
	}
	if _, ok := state.PendingReactions[ReactionKey("ISS-2", ReactionKindReview)]; ok {
		t.Error("PendingReactions[ISS-2] present, want the other issue ignored")
	}
	if slices.Contains(tracker.fetchedIDs, "ISS-2") {
		t.Errorf("FetchIssueStatesByIDs ids = %v, want ISS-2 omitted", tracker.fetchedIDs)
	}
}

type scopeTracker struct {
	states         map[string]string
	candidates     []domain.Issue
	statesErr      error
	candidateReads int
}

func (s *scopeTracker) FetchCandidateIssues(context.Context) ([]domain.Issue, error) {
	s.candidateReads++
	return s.candidates, nil
}
func (s *scopeTracker) FetchIssueByID(context.Context, string) (domain.Issue, error) {
	return domain.Issue{}, nil
}
func (s *scopeTracker) FetchIssuesByStates(context.Context, []string) ([]domain.Issue, error) {
	return nil, nil
}
func (s *scopeTracker) FetchIssueStatesByIDs(context.Context, []string) (map[string]string, error) {
	return nil, nil
}
func (s *scopeTracker) FetchIssueStatesAndLabelsByIDs(context.Context, []string) (map[string]domain.IssueStateAndLabels, error) {
	return nil, nil
}
func (s *scopeTracker) FetchIssueStatesByIdentifiers(context.Context, []string) (map[string]string, error) {
	if s.statesErr != nil {
		return nil, s.statesErr
	}
	return s.states, nil
}
func (s *scopeTracker) FetchIssueComments(context.Context, string) ([]domain.Comment, error) {
	return nil, nil
}
func (s *scopeTracker) TransitionIssue(context.Context, string, string) error { return nil }
func (s *scopeTracker) CommentIssue(context.Context, string, string) (string, error) {
	return "", nil
}
func (s *scopeTracker) AddLabel(context.Context, string, string) error    { return nil }
func (s *scopeTracker) RemoveLabel(context.Context, string, string) error { return nil }
func (s *scopeTracker) SetTrackerStates(func() domain.TrackerStates)      {}
