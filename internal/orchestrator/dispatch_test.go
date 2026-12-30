package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/waittest"
)

func issueWithPriority(id string, p *int, createdAt string) domain.Issue {
	return domain.Issue{
		ID:         id,
		Identifier: id,
		Title:      "title-" + id,
		State:      "To Do",
		Priority:   p,
		CreatedAt:  createdAt,
	}
}

func identifiers(issues []domain.Issue) []string {
	ids := make([]string, len(issues))
	for i, issue := range issues {
		ids[i] = issue.Identifier
	}
	return ids
}

func equalStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSortForDispatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  []domain.Issue
		wantID []string // expected identifiers in sorted order
	}{
		{
			name:   "empty input returns nil",
			input:  nil,
			wantID: nil,
		},
		{
			name:   "single issue",
			input:  []domain.Issue{issueWithPriority("A-1", new(1), "2025-01-01T00:00:00Z")},
			wantID: []string{"A-1"},
		},
		{
			name: "priority ordering ascending",
			input: []domain.Issue{
				issueWithPriority("P3", new(3), "2025-01-01T00:00:00Z"),
				issueWithPriority("P1", new(1), "2025-01-01T00:00:00Z"),
				issueWithPriority("P2", new(2), "2025-01-01T00:00:00Z"),
			},
			wantID: []string{"P1", "P2", "P3"},
		},
		{
			name: "nil priority sorts last",
			input: []domain.Issue{
				issueWithPriority("P2", new(2), "2025-01-01T00:00:00Z"),
				issueWithPriority("NIL", nil, "2025-01-01T00:00:00Z"),
				issueWithPriority("P1", new(1), "2025-01-01T00:00:00Z"),
			},
			wantID: []string{"P1", "P2", "NIL"},
		},
		{
			name: "all nil priorities fall through to created_at",
			input: []domain.Issue{
				issueWithPriority("C", nil, "2025-03-01T00:00:00Z"),
				issueWithPriority("A", nil, "2025-01-01T00:00:00Z"),
				issueWithPriority("B", nil, "2025-02-01T00:00:00Z"),
			},
			wantID: []string{"A", "B", "C"},
		},
		{
			name: "same priority created_at tiebreaker oldest first",
			input: []domain.Issue{
				issueWithPriority("NEW", new(2), "2025-12-01T00:00:00Z"),
				issueWithPriority("OLD", new(2), "2025-01-01T00:00:00Z"),
				issueWithPriority("MID", new(2), "2025-06-01T00:00:00Z"),
			},
			wantID: []string{"OLD", "MID", "NEW"},
		},
		{
			name: "empty created_at sorts last",
			input: []domain.Issue{
				issueWithPriority("EMPTY", new(1), ""),
				issueWithPriority("HAS", new(1), "2025-01-01T00:00:00Z"),
			},
			wantID: []string{"HAS", "EMPTY"},
		},
		{
			name: "both empty created_at falls through to identifier",
			input: []domain.Issue{
				issueWithPriority("B-1", new(1), ""),
				issueWithPriority("A-1", new(1), ""),
			},
			wantID: []string{"A-1", "B-1"},
		},
		{
			name: "identifier tiebreaker lexicographic",
			input: []domain.Issue{
				issueWithPriority("C-1", new(1), "2025-01-01T00:00:00Z"),
				issueWithPriority("A-1", new(1), "2025-01-01T00:00:00Z"),
				issueWithPriority("B-1", new(1), "2025-01-01T00:00:00Z"),
			},
			wantID: []string{"A-1", "B-1", "C-1"},
		},
		{
			name: "full three-key composite",
			input: []domain.Issue{
				issueWithPriority("Z-1", new(2), "2025-01-01T00:00:00Z"),
				issueWithPriority("A-1", nil, "2025-01-01T00:00:00Z"),
				issueWithPriority("B-1", new(1), "2025-06-01T00:00:00Z"),
				issueWithPriority("C-1", new(1), "2025-01-01T00:00:00Z"),
				issueWithPriority("D-1", nil, ""),
			},
			// P1 created oldest: C-1, then B-1; P2: Z-1; nil+dated: A-1; nil+empty: D-1
			wantID: []string{"C-1", "B-1", "Z-1", "A-1", "D-1"},
		},
		{
			name: "input slice not modified",
			input: []domain.Issue{
				issueWithPriority("B", new(2), "2025-01-01T00:00:00Z"),
				issueWithPriority("A", new(1), "2025-01-01T00:00:00Z"),
			},
			wantID: []string{"A", "B"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Capture original order for mutation check.
			var origIDs []string
			for _, issue := range tt.input {
				origIDs = append(origIDs, issue.Identifier)
			}

			got := SortForDispatch(tt.input)
			gotIDs := identifiers(got)

			if tt.wantID == nil {
				if got != nil {
					t.Fatalf("SortForDispatch() = %v, want nil", gotIDs)
				}
				return
			}
			if !equalStringSlice(gotIDs, tt.wantID) {
				t.Errorf("SortForDispatch() identifiers = %v, want %v", gotIDs, tt.wantID)
			}

			// Verify input was not modified.
			afterIDs := identifiers(tt.input)
			if !equalStringSlice(afterIDs, origIDs) {
				t.Errorf("input modified: was %v, now %v", origIDs, afterIDs)
			}
		})
	}
}

func TestShouldDispatch(t *testing.T) {
	t.Parallel()

	active := []string{"To Do", "In Progress"}
	terminal := []string{"Done", "Closed"}

	baseIssue := domain.Issue{
		ID:         "1",
		Identifier: "TEST-1",
		Title:      "Test issue",
		State:      "To Do",
	}

	tests := []struct {
		name           string
		issue          domain.Issue
		activeStates   []string
		terminalStates []string
		setupState     func(*State)
		want           bool
	}{
		{
			name:           "missing ID",
			issue:          domain.Issue{ID: "", Identifier: "X-1", Title: "T", State: "To Do"},
			activeStates:   active,
			terminalStates: terminal,
			want:           false,
		},
		{
			name:           "missing identifier",
			issue:          domain.Issue{ID: "1", Identifier: "", Title: "T", State: "To Do"},
			activeStates:   active,
			terminalStates: terminal,
			want:           false,
		},
		{
			name:           "missing title",
			issue:          domain.Issue{ID: "1", Identifier: "X-1", Title: "", State: "To Do"},
			activeStates:   active,
			terminalStates: terminal,
			want:           false,
		},
		{
			name:           "missing state",
			issue:          domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: ""},
			activeStates:   active,
			terminalStates: terminal,
			want:           false,
		},
		{
			name:           "state not in active states",
			issue:          domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: "Backlog"},
			activeStates:   active,
			terminalStates: terminal,
			want:           false,
		},
		{
			name:           "state in terminal set even if also in active set",
			issue:          domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: "Done"},
			activeStates:   []string{"Done"},
			terminalStates: []string{"Done"},
			want:           false,
		},
		{
			name:           "case-insensitive state matching",
			issue:          domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: "to do"},
			activeStates:   []string{"To Do"},
			terminalStates: []string{"Done"},
			want:           true,
		},
		{
			name:           "already running",
			issue:          baseIssue,
			activeStates:   active,
			terminalStates: terminal,
			setupState: func(s *State) {
				s.Running["1"] = &RunningEntry{Issue: baseIssue}
			},
			want: false,
		},
		{
			name:           "already claimed but not running",
			issue:          baseIssue,
			activeStates:   active,
			terminalStates: terminal,
			setupState: func(s *State) {
				s.Claimed["1"] = struct{}{}
			},
			want: false,
		},
		{
			name: "blocker with empty state blocks dispatch",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do",
				BlockedBy: []domain.BlockerRef{{ID: "2", State: ""}},
			},
			activeStates:   active,
			terminalStates: terminal,
			want:           false,
		},
		{
			name: "blocker with active non-terminal state blocks dispatch",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do",
				BlockedBy: []domain.BlockerRef{{ID: "2", State: "In Progress"}},
			},
			activeStates:   active,
			terminalStates: terminal,
			want:           false,
		},
		{
			name: "blocker with terminal state allows dispatch",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do",
				BlockedBy: []domain.BlockerRef{{ID: "2", State: "Done"}},
			},
			activeStates:   active,
			terminalStates: terminal,
			want:           true,
		},
		{
			name: "multiple blockers one non-terminal blocks dispatch",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do",
				BlockedBy: []domain.BlockerRef{
					{ID: "2", State: "Done"},
					{ID: "3", State: "In Progress"},
				},
			},
			activeStates:   active,
			terminalStates: terminal,
			want:           false,
		},
		{
			name: "no blockers allows dispatch",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do",
				BlockedBy: []domain.BlockerRef{},
			},
			activeStates:   active,
			terminalStates: terminal,
			want:           true,
		},
		{
			name:           "fully eligible issue",
			issue:          baseIssue,
			activeStates:   active,
			terminalStates: terminal,
			want:           true,
		},
		{
			name:           "multiple active states second state eligible",
			issue:          domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: "In Progress"},
			activeStates:   []string{"To Do", "In Progress"},
			terminalStates: []string{"Done"},
			want:           true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := NewState(1000, 10, 0, nil, AgentTotals{})
			if tt.setupState != nil {
				tt.setupState(s)
			}

			got := ShouldDispatch(tt.issue, s, tt.activeStates, tt.terminalStates)
			if got != tt.want {
				t.Errorf("ShouldDispatch(%q) = %t, want %t", tt.issue.Identifier, got, tt.want)
			}
		})
	}
}

// TestShouldDispatchParkedIssue verifies that both ShouldDispatch and
// ShouldDispatchWithSets return false for a parked issue that satisfies
// every other gate, with state.BudgetExhausted empty, matching a
// deployment where both agent.max_sessions and agent.max_tokens are zero,
// so the park gate alone, not a budget gate, accounts for the refusal.
func TestShouldDispatchParkedIssue(t *testing.T) {
	t.Parallel()

	issue := domain.Issue{ID: "PARK-GATE", Identifier: "PARK-GATE", Title: "T", State: "To Do"}
	active := []string{"To Do"}
	terminal := []string{"Done"}

	newParkedState := func() *State {
		s := NewState(1000, 10, 0, nil, AgentTotals{})
		s.Parked[issue.ID] = &ParkedEntry{Identifier: issue.Identifier, Reason: parkReasonAgentBlocked}
		return s
	}

	t.Run("ShouldDispatch", func(t *testing.T) {
		t.Parallel()

		s := newParkedState()
		if len(s.BudgetExhausted) != 0 {
			t.Fatalf("BudgetExhausted = %v, want empty", s.BudgetExhausted)
		}
		if got := ShouldDispatch(issue, s, active, terminal); got {
			t.Errorf("ShouldDispatch(%q) = %t, want false for a parked issue", issue.Identifier, got)
		}
	})

	t.Run("ShouldDispatchWithSets", func(t *testing.T) {
		t.Parallel()

		s := newParkedState()
		activeSet := stateSet(active)
		terminalSet := stateSet(terminal)
		if len(s.BudgetExhausted) != 0 {
			t.Fatalf("BudgetExhausted = %v, want empty", s.BudgetExhausted)
		}
		if got := ShouldDispatchWithSets(issue, s, activeSet, terminalSet); got {
			t.Errorf("ShouldDispatchWithSets(%q) = %t, want false for a parked issue", issue.Identifier, got)
		}
	})
}

// TestShouldDispatch_ReopenAfterTerminalRelease verifies that releasing an
// issue's claim through [releaseIssueRuntimeState] makes it dispatchable
// again once the tracker reports it back in an active state, and that the
// same evaluation returns false beforehand while the claim is still held.
func TestShouldDispatch_ReopenAfterTerminalRelease(t *testing.T) {
	t.Parallel()

	active := []string{"To Do"}
	terminal := []string{"Done"}
	issue := domain.Issue{ID: "REOPEN-1", Identifier: "REOPEN-1", Title: "T", State: "To Do"}

	state := NewState(1000, 10, 0, nil, AgentTotals{})
	state.Claimed[issue.ID] = struct{}{}

	if ShouldDispatch(issue, state, active, terminal) {
		t.Fatal("ShouldDispatch = true while the claim is still held before release; want false")
	}

	store := &mockReconcileStore{}
	releaseIssueRuntimeState(context.Background(), state, store, issue.ID, discardLogger())

	if len(state.Running) != 0 || len(state.RetryAttempts) != 0 || len(state.BudgetExhausted) != 0 {
		t.Fatalf("state not empty after release: running=%d retry=%d budget=%d",
			len(state.Running), len(state.RetryAttempts), len(state.BudgetExhausted))
	}

	if !ShouldDispatch(issue, state, active, terminal) {
		t.Error("ShouldDispatch = false after terminal release and reopen into an active state; want true")
	}
}

func TestIsBlockedByNonTerminal(t *testing.T) {
	t.Parallel()

	terminal := []string{"Done", "Closed"}

	tests := []struct {
		name           string
		issue          domain.Issue
		terminalStates []string
		want           bool
	}{
		{
			name:           "no blockers",
			issue:          domain.Issue{ID: "1", BlockedBy: nil},
			terminalStates: terminal,
			want:           false,
		},
		{
			name:           "empty blockers slice",
			issue:          domain.Issue{ID: "1", BlockedBy: []domain.BlockerRef{}},
			terminalStates: terminal,
			want:           false,
		},
		{
			name: "all blockers terminal",
			issue: domain.Issue{
				ID: "1",
				BlockedBy: []domain.BlockerRef{
					{ID: "2", State: "Done"},
					{ID: "3", State: "Closed"},
				},
			},
			terminalStates: terminal,
			want:           false,
		},
		{
			name: "one blocker non-terminal",
			issue: domain.Issue{
				ID: "1",
				BlockedBy: []domain.BlockerRef{
					{ID: "2", State: "Done"},
					{ID: "3", State: "In Progress"},
				},
			},
			terminalStates: terminal,
			want:           true,
		},
		{
			name: "blocker with empty state treated as non-terminal",
			issue: domain.Issue{
				ID: "1",
				BlockedBy: []domain.BlockerRef{
					{ID: "2", State: ""},
				},
			},
			terminalStates: terminal,
			want:           true,
		},
		{
			name: "case-insensitive terminal matching",
			issue: domain.Issue{
				ID: "1",
				BlockedBy: []domain.BlockerRef{
					{ID: "2", State: "done"},
				},
			},
			terminalStates: []string{"Done"},
			want:           false,
		},
		{
			name: "empty terminal states list blocks all",
			issue: domain.Issue{
				ID: "1",
				BlockedBy: []domain.BlockerRef{
					{ID: "2", State: "Done"},
				},
			},
			terminalStates: nil,
			want:           true,
		},
		{
			name: "unresolved blockers block dispatch even with no listed blockers",
			issue: domain.Issue{
				ID:                 "1",
				BlockedBy:          []domain.BlockerRef{},
				BlockersUnresolved: true,
			},
			terminalStates: terminal,
			want:           true,
		},
		{
			name: "resolved empty blocker list does not block dispatch",
			issue: domain.Issue{
				ID:                 "1",
				BlockedBy:          []domain.BlockerRef{},
				BlockersUnresolved: false,
			},
			terminalStates: terminal,
			want:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := IsBlockedByNonTerminal(tt.issue, tt.terminalStates)
			if got != tt.want {
				t.Errorf("IsBlockedByNonTerminal(issue %q) = %t, want %t", tt.issue.ID, got, tt.want)
			}
		})
	}
}

func TestStateSet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  []string
		check  string
		wantIn bool
	}{
		{
			name:   "case folding to lowercase",
			input:  []string{"To Do", "IN PROGRESS"},
			check:  "to do",
			wantIn: true,
		},
		{
			name:   "empty input produces empty set",
			input:  []string{},
			check:  "anything",
			wantIn: false,
		},
		{
			name:   "nil input produces empty set",
			input:  nil,
			check:  "anything",
			wantIn: false,
		},
		{
			name:   "exact match required after lowering",
			input:  []string{"Done"},
			check:  "don",
			wantIn: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			set := stateSet(tt.input)
			_, got := set[tt.check]
			if got != tt.wantIn {
				t.Errorf("stateSet(%v)[%q] = %t, want %t", tt.input, tt.check, got, tt.wantIn)
			}
		})
	}
}

func testIssue(id string) domain.Issue {
	return domain.Issue{
		ID:         id,
		Identifier: id,
		Title:      "title-" + id,
		State:      "To Do",
	}
}

func newTestState() *State {
	return NewState(1000, 10, 0, nil, AgentTotals{})
}

func TestNextAttempt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		current *int
		want    int
	}{
		{name: "nil returns 1", current: nil, want: 1},
		{name: "pointer to 0 returns 1", current: new(0), want: 1},
		{name: "pointer to 1 returns 2", current: new(1), want: 2},
		{name: "pointer to 5 returns 6", current: new(5), want: 6},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := NextAttempt(tt.current)
			if got != tt.want {
				t.Errorf("NextAttempt(%v) = %d, want %d", tt.current, got, tt.want)
			}
		})
	}
}

func TestCancelRetry(t *testing.T) {
	t.Parallel()

	t.Run("no-op when entry does not exist", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		CancelRetry(s, "nonexistent")

		if len(s.RetryAttempts) != 0 {
			t.Errorf("RetryAttempts length = %d, want 0", len(s.RetryAttempts))
		}
	})

	t.Run("stops timer and removes entry", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		timer := time.AfterFunc(time.Hour, func() {})
		s.RetryAttempts["ISS-1"] = &RetryEntry{
			IssueID:     "ISS-1",
			Identifier:  "ISS-1",
			Attempt:     1,
			DueAtMS:     time.Now().UnixMilli() + 3600000,
			Error:       "some error",
			TimerHandle: timer,
		}

		CancelRetry(s, "ISS-1")

		if _, exists := s.RetryAttempts["ISS-1"]; exists {
			t.Error("CancelRetry(ISS-1) did not remove entry from RetryAttempts")
		}
		// Timer.Stop returns false if already stopped; confirm it was stopped.
		if timer.Stop() {
			t.Error("CancelRetry(ISS-1) did not stop the timer")
		}
	})

	t.Run("nil timer handle does not panic", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		s.RetryAttempts["ISS-2"] = &RetryEntry{
			IssueID:     "ISS-2",
			Identifier:  "ISS-2",
			Attempt:     1,
			DueAtMS:     time.Now().UnixMilli(),
			TimerHandle: nil,
		}

		CancelRetry(s, "ISS-2")

		if _, exists := s.RetryAttempts["ISS-2"]; exists {
			t.Error("CancelRetry(ISS-2) did not remove entry with nil TimerHandle")
		}
	})

	t.Run("does not modify claimed set", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		s.Claimed["ISS-3"] = struct{}{}
		s.RetryAttempts["ISS-3"] = &RetryEntry{
			IssueID:     "ISS-3",
			TimerHandle: nil,
		}

		CancelRetry(s, "ISS-3")

		if _, claimed := s.Claimed["ISS-3"]; !claimed {
			t.Error("CancelRetry(ISS-3) removed entry from Claimed, want preserved")
		}
	})
}

func TestScheduleRetry(t *testing.T) {
	t.Parallel()

	t.Run("fresh schedule creates correct entry", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		before := time.Now().UnixMilli()

		ScheduleRetry(s, ScheduleRetryParams{
			IssueID:    "ISS-1",
			Identifier: "ISS-1",
			Attempt:    2,
			DelayMS:    5000,
			Error:      "some error",
		}, func(_ string) {})

		after := time.Now().UnixMilli()

		entry, exists := s.RetryAttempts["ISS-1"]
		if !exists {
			t.Fatal("ScheduleRetry() did not create RetryAttempts entry")
		}
		if entry.IssueID != "ISS-1" {
			t.Errorf("RetryEntry.IssueID = %q, want %q", entry.IssueID, "ISS-1")
		}
		if entry.Identifier != "ISS-1" {
			t.Errorf("RetryEntry.Identifier = %q, want %q", entry.Identifier, "ISS-1")
		}
		if entry.Attempt != 2 {
			t.Errorf("RetryEntry.Attempt = %d, want %d", entry.Attempt, 2)
		}
		if entry.Error != "some error" {
			t.Errorf("RetryEntry.Error = %q, want %q", entry.Error, "some error")
		}
		if entry.TimerHandle == nil {
			t.Error("RetryEntry.TimerHandle = nil, want non-nil")
		}
		// DueAtMS should be between before+5000 and after+5000.
		wantMin := before + 5000
		wantMax := after + 5000
		if entry.DueAtMS < wantMin || entry.DueAtMS > wantMax {
			t.Errorf("RetryEntry.DueAtMS = %d, want between %d and %d", entry.DueAtMS, wantMin, wantMax)
		}
		// Clean up timer.
		entry.TimerHandle.Stop()
	})

	t.Run("replaces existing retry and stops old timer", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		oldTimer := time.AfterFunc(time.Hour, func() {})
		s.RetryAttempts["ISS-1"] = &RetryEntry{
			IssueID:      "ISS-1",
			Attempt:      1,
			ReactionKind: ReactionKindCI,
			TimerHandle:  oldTimer,
		}

		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		ScheduleRetry(s, ScheduleRetryParams{
			IssueID:      "ISS-1",
			Identifier:   "ISS-1",
			Attempt:      2,
			DelayMS:      1000,
			Error:        "retry again",
			ReactionKind: ReactionKindReview,
			Logger:       log,
		}, func(_ string) {})

		entry := s.RetryAttempts["ISS-1"]
		if entry.Attempt != 2 {
			t.Errorf("RetryEntry.Attempt = %d, want %d", entry.Attempt, 2)
		}
		if oldTimer.Stop() {
			t.Error("old timer was not stopped by ScheduleRetry")
		}

		output := buf.String()
		if !strings.Contains(output, "level=WARN") {
			t.Errorf("log output = %q, want a Warn-level record", output)
		}
		if !strings.Contains(output, "retry slot displaced") {
			t.Errorf("log output = %q, want message %q", output, "retry slot displaced")
		}
		if !strings.Contains(output, "challenger_kind=review") {
			t.Errorf("log output = %q, want challenger_kind=review", output)
		}
		if !strings.Contains(output, "incumbent_kind=ci") {
			t.Errorf("log output = %q, want incumbent_kind=ci", output)
		}
		if !strings.Contains(output, "incumbent_attempt=1") {
			t.Errorf("log output = %q, want incumbent_attempt=1", output)
		}

		// Clean up new timer.
		entry.TimerHandle.Stop()
	})

	for _, tt := range []struct {
		name    string
		issueID string
		delayMS int64
	}{
		{name: "timer fires callback with correct issueID", issueID: "ISS-FIRE", delayMS: 1},
		{name: "zero delay fires nearly immediately", issueID: "ISS-ZERO", delayMS: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestState()
			fired := make(chan string, 1)

			ScheduleRetry(s, ScheduleRetryParams{
				IssueID:    tt.issueID,
				Identifier: tt.issueID,
				Attempt:    1,
				DelayMS:    tt.delayMS,
			}, func(issueID string) {
				fired <- issueID
			})

			if got := waittest.Receive(t, fired, "retry timer fire"); got != tt.issueID {
				t.Errorf("onFire callback received issueID = %q, want %q", got, tt.issueID)
			}
		})
	}
}

func TestRetrySlotIncumbent(t *testing.T) {
	t.Parallel()

	t.Run("nil on free slot", func(t *testing.T) {
		t.Parallel()

		s := newTestState()

		got := retrySlotIncumbent(s, "ISS-FREE")

		if got != nil {
			t.Errorf("retrySlotIncumbent(free slot) = %v, want nil", got)
		}
	})

	t.Run("returns the stored entry on an occupied slot", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		entry := &RetryEntry{IssueID: "ISS-1", Attempt: 3, ReactionKind: ReactionKindCI}
		s.RetryAttempts["ISS-1"] = entry

		got := retrySlotIncumbent(s, "ISS-1")

		if got != entry {
			t.Errorf("retrySlotIncumbent(occupied slot) = %v, want %v (the stored entry)", got, entry)
		}
	})
}

func TestLogRetrySlotDeferral(t *testing.T) {
	t.Parallel()

	t.Run("emits one Debug record with the expected attributes", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		incumbent := &RetryEntry{ReactionKind: ReactionKindCI, Attempt: 4, DueAtMS: 123456}

		logRetrySlotDeferral(log, "review", incumbent)

		output := buf.String()
		if !strings.Contains(output, "level=DEBUG") {
			t.Errorf("log output = %q, want a Debug-level record", output)
		}
		if !strings.Contains(output, "retry slot occupied, deferring") {
			t.Errorf("log output = %q, want message %q", output, "retry slot occupied, deferring")
		}
		if !strings.Contains(output, "challenger_kind=review") {
			t.Errorf("log output = %q, want challenger_kind=review", output)
		}
		if !strings.Contains(output, "incumbent_kind=ci") {
			t.Errorf("log output = %q, want incumbent_kind=ci", output)
		}
		if !strings.Contains(output, "incumbent_attempt=4") {
			t.Errorf("log output = %q, want incumbent_attempt=4", output)
		}
		if !strings.Contains(output, "incumbent_due_at_ms=123456") {
			t.Errorf("log output = %q, want incumbent_due_at_ms=123456", output)
		}
	})

	t.Run("nil logger falls back to slog.Default without panicking", func(t *testing.T) {
		t.Parallel()

		incumbent := &RetryEntry{ReactionKind: ReactionKindCI, Attempt: 1}

		logRetrySlotDeferral(nil, "review", incumbent)
	})

	t.Run("empty incumbent reaction kind reports the literal continuation", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		incumbent := &RetryEntry{ReactionKind: "", Attempt: 1}

		logRetrySlotDeferral(log, "ci", incumbent)

		output := buf.String()
		if !strings.Contains(output, "incumbent_kind=continuation") {
			t.Errorf("log output = %q, want incumbent_kind=continuation", output)
		}
	})
}

func TestDispatchIssue(t *testing.T) {
	t.Parallel()

	t.Run("first dispatch claims issue and creates running entry", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		issue := testIssue("ISS-1")
		workerDone := make(chan struct{})

		DispatchIssue(context.Background(), s, issue, nil, "", func(_ context.Context, _ domain.Issue, _ *int) {
			close(workerDone)
		})

		waittest.Receive(t, workerDone, "worker goroutine execution")

		if _, claimed := s.Claimed[issue.ID]; !claimed {
			t.Error("DispatchIssue() did not add issue to Claimed set")
		}

		// Running entry must exist.
		entry, exists := s.Running[issue.ID]
		if !exists {
			t.Fatal("DispatchIssue() did not create Running entry")
		}

		if got := len(s.Running); got != 1 {
			t.Errorf("len(Running) = %d, want 1", got)
		}

		if entry.Identifier != issue.Identifier {
			t.Errorf("RunningEntry.Identifier = %q, want %q", entry.Identifier, issue.Identifier)
		}
		if entry.Issue.ID != issue.ID {
			t.Errorf("RunningEntry.Issue.ID = %q, want %q", entry.Issue.ID, issue.ID)
		}
		if entry.SessionID != "" {
			t.Errorf("RunningEntry.SessionID = %q, want empty", entry.SessionID)
		}
		if entry.ThreadID != "" {
			t.Errorf("RunningEntry.ThreadID = %q, want empty", entry.ThreadID)
		}
		if entry.TurnID != "" {
			t.Errorf("RunningEntry.TurnID = %q, want empty", entry.TurnID)
		}
		if entry.AgentPID != "" {
			t.Errorf("RunningEntry.AgentPID = %q, want empty", entry.AgentPID)
		}
		if entry.LastAgentEvent != "" {
			t.Errorf("RunningEntry.LastAgentEvent = %q, want empty", entry.LastAgentEvent)
		}
		if !entry.LastAgentTimestamp.IsZero() {
			t.Errorf("RunningEntry.LastAgentTimestamp = %v, want zero", entry.LastAgentTimestamp)
		}
		if entry.LastAgentMessage != "" {
			t.Errorf("RunningEntry.LastAgentMessage = %q, want empty", entry.LastAgentMessage)
		}
		if entry.AgentInputTokens != 0 {
			t.Errorf("RunningEntry.AgentInputTokens = %d, want 0", entry.AgentInputTokens)
		}
		if entry.AgentOutputTokens != 0 {
			t.Errorf("RunningEntry.AgentOutputTokens = %d, want 0", entry.AgentOutputTokens)
		}
		if entry.AgentTotalTokens != 0 {
			t.Errorf("RunningEntry.AgentTotalTokens = %d, want 0", entry.AgentTotalTokens)
		}
		if entry.LastReportedInputTokens != 0 {
			t.Errorf("RunningEntry.LastReportedInputTokens = %d, want 0", entry.LastReportedInputTokens)
		}
		if entry.LastReportedOutputTokens != 0 {
			t.Errorf("RunningEntry.LastReportedOutputTokens = %d, want 0", entry.LastReportedOutputTokens)
		}
		if entry.LastReportedTotalTokens != 0 {
			t.Errorf("RunningEntry.LastReportedTotalTokens = %d, want 0", entry.LastReportedTotalTokens)
		}
		if entry.TurnCount != 0 {
			t.Errorf("RunningEntry.TurnCount = %d, want 0", entry.TurnCount)
		}

		// RetryAttempt nil for first dispatch.
		if entry.RetryAttempt != nil {
			t.Errorf("RunningEntry.RetryAttempt = %v, want nil", entry.RetryAttempt)
		}
	})

	t.Run("WorkerDone is open at dispatch and closes once the worker context is cancelled", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		workerStarted := make(chan struct{})
		workerDone := make(chan struct{})

		DispatchIssue(context.Background(), s, testIssue("ISS-WD"), nil, "", func(ctx context.Context, _ domain.Issue, _ *int) {
			close(workerStarted)
			<-ctx.Done()
			close(workerDone)
		})
		<-workerStarted

		entry := s.Running["ISS-WD"]
		if entry.WorkerDone == nil {
			t.Fatal("RunningEntry.WorkerDone = nil, want non-nil")
		}
		select {
		case <-entry.WorkerDone:
			t.Fatal("RunningEntry.WorkerDone already closed before cancellation")
		default:
		}

		entry.CancelFunc()
		<-workerDone

		waittest.Receive(t, entry.WorkerDone, "RunningEntry.WorkerDone closing after cancellation")
	})

	t.Run("StartedAt is recent UTC", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		before := time.Now().UTC()
		workerDone := make(chan struct{})

		DispatchIssue(context.Background(), s, testIssue("ISS-T"), nil, "", func(_ context.Context, _ domain.Issue, _ *int) {
			close(workerDone)
		})
		<-workerDone

		after := time.Now().UTC()
		entry := s.Running["ISS-T"]

		if entry.StartedAt.Before(before) || entry.StartedAt.After(after) {
			t.Errorf("RunningEntry.StartedAt = %v, want between %v and %v", entry.StartedAt, before, after)
		}
	})

	t.Run("retry dispatch sets RetryAttempt", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		workerDone := make(chan struct{})

		DispatchIssue(context.Background(), s, testIssue("ISS-R"), new(3), "", func(_ context.Context, _ domain.Issue, _ *int) {
			close(workerDone)
		})
		<-workerDone

		entry := s.Running["ISS-R"]
		if entry.RetryAttempt == nil {
			t.Fatal("RunningEntry.RetryAttempt = nil, want non-nil")
		}
		if *entry.RetryAttempt != 3 {
			t.Errorf("RunningEntry.RetryAttempt = %d, want 3", *entry.RetryAttempt)
		}
	})

	t.Run("CancelFunc is non-nil", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		workerDone := make(chan struct{})

		DispatchIssue(context.Background(), s, testIssue("ISS-C"), nil, "", func(_ context.Context, _ domain.Issue, _ *int) {
			close(workerDone)
		})
		<-workerDone

		entry := s.Running["ISS-C"]
		if entry.CancelFunc == nil {
			t.Error("RunningEntry.CancelFunc = nil, want non-nil")
		}
	})

	t.Run("worker receives valid context issue and attempt", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		issue := testIssue("ISS-W")

		type workerArgs struct {
			ctx     context.Context
			issue   domain.Issue
			attempt *int
		}
		ch := make(chan workerArgs, 1)

		DispatchIssue(context.Background(), s, issue, new(2), "", func(ctx context.Context, iss domain.Issue, att *int) {
			ch <- workerArgs{ctx: ctx, issue: iss, attempt: att}
		})

		args := waittest.Receive(t, ch, "worker goroutine execution")
		if args.ctx == nil {
			t.Error("worker received nil context")
		}
		if args.issue.ID != issue.ID {
			t.Errorf("worker received issue.ID = %q, want %q", args.issue.ID, issue.ID)
		}
		if args.attempt == nil || *args.attempt != 2 {
			t.Errorf("worker received attempt = %v, want pointer to 2", args.attempt)
		}
	})

	t.Run("worker context is cancellable via stored CancelFunc", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		ch := make(chan context.Context, 1)

		DispatchIssue(context.Background(), s, testIssue("ISS-CTX"), nil, "", func(ctx context.Context, _ domain.Issue, _ *int) {
			ch <- ctx
		})

		workerCtx := waittest.Receive(t, ch, "worker execution")

		// Cancel via the stored CancelFunc.
		entry := s.Running["ISS-CTX"]
		entry.CancelFunc()

		waittest.Receive(t, workerCtx.Done(), "worker context cancellation by CancelFunc")
	})

	t.Run("existing retry entry is cleared on dispatch", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		timer := time.AfterFunc(time.Hour, func() {})
		s.RetryAttempts["ISS-X"] = &RetryEntry{
			IssueID:     "ISS-X",
			Identifier:  "ISS-X",
			Attempt:     1,
			TimerHandle: timer,
		}
		s.Claimed["ISS-X"] = struct{}{}
		workerDone := make(chan struct{})

		DispatchIssue(context.Background(), s, testIssue("ISS-X"), new(2), "", func(_ context.Context, _ domain.Issue, _ *int) {
			close(workerDone)
		})
		<-workerDone

		if _, exists := s.RetryAttempts["ISS-X"]; exists {
			t.Error("DispatchIssue() did not clear existing retry entry")
		}
		// Timer should have been stopped.
		if timer.Stop() {
			t.Error("DispatchIssue() did not stop existing retry timer")
		}
	})

	t.Run("nil workerFn panics", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("DispatchIssue(nil workerFn) did not panic")
			}
			msg, ok := r.(string)
			if !ok {
				t.Fatalf("panic value type = %T, want string", r)
			}
			if msg != "DispatchIssue: nil WorkerFunc" {
				t.Errorf("panic message = %q, want %q", msg, "DispatchIssue: nil WorkerFunc")
			}
		}()

		DispatchIssue(context.Background(), s, testIssue("ISS-P"), nil, "", nil)
	})
}

func TestDispatchIssue_TokenCeilingContexts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		trigger     func(entry *RunningEntry)
		wantCause   error
		wantRunDone bool
	}{
		{
			name:      "CeilingCancelFunc cancels the worker context with the ceiling cause and leaves the run context live",
			trigger:   func(entry *RunningEntry) { entry.CeilingCancelFunc() },
			wantCause: errCeilingStop,
		},
		{
			name:        "CancelFunc cancels both the run and worker contexts with context.Canceled",
			trigger:     func(entry *RunningEntry) { entry.CancelFunc() },
			wantCause:   context.Canceled,
			wantRunDone: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestState()
			ch := make(chan context.Context, 1)
			DispatchIssue(context.Background(), s, testIssue("ISS-TC"), nil, "", func(ctx context.Context, _ domain.Issue, _ *int) {
				ch <- ctx
			})

			workerCtx := waittest.Receive(t, ch, "worker execution")

			entry := s.Running["ISS-TC"]
			if entry.CeilingCancelFunc == nil {
				t.Fatal("RunningEntry.CeilingCancelFunc = nil, want non-nil")
			}
			tt.trigger(entry)

			waittest.Receive(t, workerCtx.Done(), "worker context cancellation")
			if cause := context.Cause(workerCtx); !errors.Is(cause, tt.wantCause) {
				t.Errorf("context.Cause(workerCtx) = %v, want %v", cause, tt.wantCause)
			}

			if runDone := runContextFrom(workerCtx).Err() != nil; runDone != tt.wantRunDone {
				t.Errorf("run context done = %v, want %v", runDone, tt.wantRunDone)
			}
		})
	}
}

// TestDispatchIssue_DispatchID covers dispatch-ID minting and context
// propagation: two dispatches mint non-empty, distinct dispatch IDs, and
// each worker's context carries the dispatch ID [DispatchIssue] stored on
// its own [RunningEntry].
func TestDispatchIssue_DispatchID(t *testing.T) {
	t.Parallel()

	t.Run("two distinct issues mint distinct non-empty dispatch IDs", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		ch := make(chan string, 2)
		worker := func(ctx context.Context, _ domain.Issue, _ *int) {
			ch <- dispatchIDFromContext(ctx)
		}

		DispatchIssue(context.Background(), s, testIssue("ISS-DID-A"), nil, "", worker)
		idA := s.Running["ISS-DID-A"].DispatchID

		DispatchIssue(context.Background(), s, testIssue("ISS-DID-B"), nil, "", worker)
		idB := s.Running["ISS-DID-B"].DispatchID

		if idA == "" || idB == "" {
			t.Fatalf("RunningEntry.DispatchID = (%q, %q), want both non-empty", idA, idB)
		}
		if idA == idB {
			t.Fatalf("RunningEntry.DispatchID = %q for both issues, want distinct values", idA)
		}

		want := map[string]bool{idA: true, idB: true}
		for range 2 {
			got := waittest.Receive(t, ch, "worker goroutine execution")
			if !want[got] {
				t.Errorf("dispatchIDFromContext(workerCtx) = %q, want one of %q or %q", got, idA, idB)
			}
			delete(want, got)
		}
		if len(want) != 0 {
			t.Errorf("worker contexts did not carry both dispatch IDs; missing %v", want)
		}
	})

	t.Run("re-dispatching the same issue mints a new dispatch ID", func(t *testing.T) {
		t.Parallel()

		s := newTestState()
		ch := make(chan string, 1)
		worker := func(ctx context.Context, _ domain.Issue, _ *int) {
			ch <- dispatchIDFromContext(ctx)
		}

		DispatchIssue(context.Background(), s, testIssue("ISS-DID-REDISPATCH"), nil, "", worker)
		first := s.Running["ISS-DID-REDISPATCH"].DispatchID
		got := waittest.Receive(t, ch, "first worker goroutine execution")
		if got != first {
			t.Fatalf("first dispatch: dispatchIDFromContext(ctx) = %q, want %q", got, first)
		}

		DispatchIssue(context.Background(), s, testIssue("ISS-DID-REDISPATCH"), nil, "", worker)
		second := s.Running["ISS-DID-REDISPATCH"].DispatchID
		got = waittest.Receive(t, ch, "second worker goroutine execution")
		if got != second {
			t.Fatalf("second dispatch: dispatchIDFromContext(ctx) = %q, want %q", got, second)
		}

		if first == "" || second == "" {
			t.Fatalf("RunningEntry.DispatchID = (%q, %q), want both non-empty", first, second)
		}
		if first == second {
			t.Fatalf("RunningEntry.DispatchID = %q for both dispatches, want distinct values", first)
		}
	})
}

// fakeBlockerResolver is a test double for BlockerResolver. Both
// functions default to a no-op when nil: NeedsRead reports false and
// Resolve returns the issue unchanged. Every Resolve call is recorded
// in callOrder, in the order EvaluateCandidate makes them.
type fakeBlockerResolver struct {
	needsReadFn func(domain.Issue) bool
	resolveFn   func(context.Context, domain.Issue) (domain.Issue, error)
	countFn     func(domain.Issue) (int, bool, bool)
	callOrder   []string
}

func (f *fakeBlockerResolver) OpenBlockerCount(issue domain.Issue) (int, bool, bool) {
	if f.countFn != nil {
		return f.countFn(issue)
	}
	if issue.OpenBlockerCount != nil {
		return *issue.OpenBlockerCount, true, true
	}
	if issue.TotalBlockerCount != nil {
		return 0, false, true
	}
	return 0, false, false
}

func (f *fakeBlockerResolver) NeedsRead(issue domain.Issue) bool {
	if f.needsReadFn == nil {
		return false
	}
	return f.needsReadFn(issue)
}

func (f *fakeBlockerResolver) Resolve(ctx context.Context, issue domain.Issue) (domain.Issue, error) {
	f.callOrder = append(f.callOrder, issue.ID)
	if f.resolveFn == nil {
		return issue, nil
	}
	return f.resolveFn(ctx, issue)
}

func TestEvaluateCandidate(t *testing.T) {
	t.Parallel()

	active := []string{"To Do"}
	terminal := []string{"Done"}
	activeSet := stateSet(active)
	terminalSet := stateSet(terminal)

	readErr := &domain.TrackerError{Kind: domain.ErrTrackerTransport, Message: "boom"}

	tests := []struct {
		name            string
		issue           domain.Issue
		resolver        *fakeBlockerResolver
		wantDispatch    bool
		wantReason      SkipReason
		wantErr         error
		wantResolverLen int
	}{
		{
			name:            "ineligible candidate makes zero resolver calls",
			issue:           domain.Issue{ID: "", Identifier: "X-1", Title: "T", State: "To Do"},
			resolver:        &fakeBlockerResolver{needsReadFn: func(domain.Issue) bool { return true }},
			wantDispatch:    false,
			wantReason:      SkipIneligible,
			wantResolverLen: 0,
		},
		{
			name:         "eligible with no blockers dispatches",
			issue:        domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: "To Do"},
			wantDispatch: true,
			wantReason:   SkipNone,
		},
		{
			name: "eligible with only a terminal blocker dispatches",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do",
				BlockedBy: []domain.BlockerRef{{ID: "b", State: "Done"}},
			},
			wantDispatch: true,
			wantReason:   SkipNone,
		},
		{
			name: "eligible with a non-terminal blocker holds as blocked_by",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do",
				BlockedBy: []domain.BlockerRef{{ID: "b", State: "To Do"}},
			},
			wantDispatch: false,
			wantReason:   SkipBlockedBy,
		},
		{
			name: "resolver read failure holds as blockers_unresolved and carries the error",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do", BlockersUnresolved: true,
			},
			resolver: &fakeBlockerResolver{
				needsReadFn: func(domain.Issue) bool { return true },
				resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
					issue.BlockersUnresolved = true
					return issue, readErr
				},
			},
			wantDispatch:    false,
			wantReason:      SkipBlockersUnresolved,
			wantErr:         readErr,
			wantResolverLen: 1,
		},
		{
			name: "producer-declared incomplete list with no read attempted",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do", BlockersUnresolved: true,
			},
			resolver:        &fakeBlockerResolver{needsReadFn: func(domain.Issue) bool { return false }},
			wantDispatch:    false,
			wantReason:      SkipBlockersIncomplete,
			wantResolverLen: 0,
		},
		{
			name: "a resolver error holds the candidate even when it leaves the flag false",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do", BlockersUnresolved: true,
			},
			resolver: &fakeBlockerResolver{
				needsReadFn: func(domain.Issue) bool { return true },
				resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
					issue.BlockersUnresolved = false
					return issue, readErr
				},
			},
			wantDispatch:    false,
			wantReason:      SkipBlockersUnresolved,
			wantErr:         readErr,
			wantResolverLen: 1,
		},
		{
			name: "nil resolver reproduces today's ShouldDispatchWithSets behavior when blocked",
			issue: domain.Issue{
				ID: "1", Identifier: "X-1", Title: "T", State: "To Do",
				BlockedBy: []domain.BlockerRef{{ID: "b", State: "To Do"}},
			},
			resolver:     nil,
			wantDispatch: false,
			wantReason:   SkipBlockedBy,
		},
		{
			name:         "nil resolver reproduces today's ShouldDispatchWithSets behavior when eligible",
			issue:        domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: "To Do"},
			resolver:     nil,
			wantDispatch: true,
			wantReason:   SkipNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := NewState(1000, 10, 0, nil, AgentTotals{})
			pass := &TickResolution{}

			var resolver BlockerResolver
			if tt.resolver != nil {
				resolver = tt.resolver
			}

			got := EvaluateCandidate(context.Background(), tt.issue, s, activeSet, terminalSet, resolver, pass)

			if got.Dispatch != tt.wantDispatch {
				t.Errorf("EvaluateCandidate(%q).Dispatch = %t, want %t", tt.issue.Identifier, got.Dispatch, tt.wantDispatch)
			}
			if got.Reason != tt.wantReason {
				t.Errorf("EvaluateCandidate(%q).Reason = %q, want %q", tt.issue.Identifier, got.Reason, tt.wantReason)
			}
			if tt.wantErr != nil {
				if !errors.Is(got.Err, tt.wantErr) {
					t.Errorf("EvaluateCandidate(%q).Err = %v, want %v", tt.issue.Identifier, got.Err, tt.wantErr)
				}
			} else if got.Err != nil {
				t.Errorf("EvaluateCandidate(%q).Err = %v, want nil", tt.issue.Identifier, got.Err)
			}
			if tt.resolver != nil && len(tt.resolver.callOrder) != tt.wantResolverLen {
				t.Errorf("resolver calls = %d, want %d", len(tt.resolver.callOrder), tt.wantResolverLen)
			}
		})
	}
}

// TestEvaluateCandidate_ParityWithShouldDispatchWithSets pins that for
// an issue whose blockers are already resolved, EvaluateCandidate's
// dispatch decision agrees with the independent ShouldDispatchWithSets
// oracle. Both predicates are exercised over the same table so a
// divergence in either fails the test.
func TestEvaluateCandidate_ParityWithShouldDispatchWithSets(t *testing.T) {
	t.Parallel()

	active := []string{"To Do"}
	terminal := []string{"Done"}
	activeSet := stateSet(active)
	terminalSet := stateSet(terminal)

	issues := []domain.Issue{
		{ID: "1", Identifier: "X-1", Title: "T", State: "To Do"},
		{ID: "2", Identifier: "X-2", Title: "T", State: "Backlog"},
		{
			ID: "3", Identifier: "X-3", Title: "T", State: "To Do",
			BlockedBy: []domain.BlockerRef{{ID: "b", State: "To Do"}},
		},
		{
			ID: "4", Identifier: "X-4", Title: "T", State: "To Do",
			BlockedBy: []domain.BlockerRef{{ID: "b", State: "Done"}},
		},
		{ID: "", Identifier: "X-5", Title: "T", State: "To Do"},
	}

	for _, issue := range issues {
		t.Run(issue.Identifier, func(t *testing.T) {
			t.Parallel()

			s := NewState(1000, 10, 0, nil, AgentTotals{})
			pass := &TickResolution{}

			decision := EvaluateCandidate(context.Background(), issue, s, activeSet, terminalSet, nil, pass)
			want := ShouldDispatchWithSets(issue, s, activeSet, terminalSet)

			if decision.Dispatch != want {
				t.Errorf("EvaluateCandidate(%q).Dispatch = %t, ShouldDispatchWithSets(%q) = %t, want equal",
					issue.Identifier, decision.Dispatch, issue.Identifier, want)
			}
		})
	}
}

func TestIsRateLimitStop(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "429 is a stop", err: &domain.TrackerError{Kind: domain.ErrTrackerAPI, Status: 429}, want: true},
		{name: "429 with any kind is a stop", err: &domain.TrackerError{Kind: domain.ErrTrackerTransport, Status: 429}, want: true},
		{name: "403 API is a stop", err: &domain.TrackerError{Kind: domain.ErrTrackerAPI, Status: 403}, want: true},
		{name: "403 auth is not a stop", err: &domain.TrackerError{Kind: domain.ErrTrackerAuth, Status: 403}},
		{name: "404 is not a stop", err: &domain.TrackerError{Kind: domain.ErrTrackerNotFound, Status: 404}},
		{name: "500 is not a stop", err: &domain.TrackerError{Kind: domain.ErrTrackerAPI, Status: 500}},
		{name: "transport is not a stop", err: &domain.TrackerError{Kind: domain.ErrTrackerTransport}},
		{name: "no reader is not a stop", err: domain.ErrNoBlockerReader},
		{name: "cancelled context is not a stop", err: context.Canceled},
		{name: "nil is not a stop", err: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isRateLimitStop(tt.err); got != tt.want {
				t.Errorf("isRateLimitStop(%v) = %t, want %t", tt.err, got, tt.want)
			}
		})
	}
}

func needyIssues(count int, prefix string) []domain.Issue {
	issues := make([]domain.Issue, count)
	for i := range issues {
		id := fmt.Sprintf("%s-%d", prefix, i+1)
		issues[i] = domain.Issue{ID: id, Identifier: id, Title: "T", State: "To Do", BlockersUnresolved: true}
	}
	return issues
}

func budgetWindowIssues() []domain.Issue { return needyIssues(6, "N") }

func countResolver(resolveFn func(context.Context, domain.Issue) (domain.Issue, error)) *fakeBlockerResolver {
	return &fakeBlockerResolver{
		needsReadFn: func(issue domain.Issue) bool { return issue.BlockersUnresolved },
		resolveFn:   resolveFn,
		countFn: func(issue domain.Issue) (int, bool, bool) {
			if issue.OpenBlockerCount != nil {
				return *issue.OpenBlockerCount, true, true
			}
			return 0, false, true
		},
	}
}

func TestEvaluateCandidate_CountDecisions(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})
	authErr := &domain.TrackerError{Kind: domain.ErrTrackerAuth, Status: 403}
	rateErr := &domain.TrackerError{Kind: domain.ErrTrackerAPI, Status: 429}
	notFoundErr := &domain.TrackerError{Kind: domain.ErrTrackerNotFound, Status: 404}

	base := func() domain.Issue {
		return domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: "To Do", BlockersUnresolved: true}
	}

	t.Run("known zero open count dispatches with no read even when total is positive", func(t *testing.T) {
		t.Parallel()
		issue := base()
		issue.OpenBlockerCount = new(0)
		issue.TotalBlockerCount = new(2)
		resolver := countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) { return issue, nil })
		got := EvaluateCandidate(context.Background(), issue, NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, &TickResolution{})
		if !got.Dispatch {
			t.Fatalf("decision = %+v, want dispatch", got)
		}
		if len(resolver.callOrder) != 0 {
			t.Errorf("resolver calls = %d, want 0", len(resolver.callOrder))
		}
	})

	t.Run("known positive open count holds blocked_by carrying the count", func(t *testing.T) {
		t.Parallel()
		issue := base()
		issue.OpenBlockerCount = new(3)
		issue.TotalBlockerCount = new(5)
		resolver := countResolver(nil)
		got := EvaluateCandidate(context.Background(), issue, NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, &TickResolution{})
		if got.Dispatch || got.Reason != SkipBlockedBy {
			t.Fatalf("decision = %+v, want blocked_by hold", got)
		}
		if got.BlockerCount == nil || *got.BlockerCount != 3 {
			t.Errorf("BlockerCount = %v, want 3", got.BlockerCount)
		}
		if got.TotalBlockerCount == nil || *got.TotalBlockerCount != 5 {
			t.Errorf("TotalBlockerCount = %v, want 5", got.TotalBlockerCount)
		}
		if len(resolver.callOrder) != 0 {
			t.Errorf("resolver calls = %d, want 0", len(resolver.callOrder))
		}
	})

	t.Run("known zero total with unknown open count dispatches with no read", func(t *testing.T) {
		t.Parallel()
		issue := base()
		issue.TotalBlockerCount = new(0)
		resolver := countResolver(nil)
		got := EvaluateCandidate(context.Background(), issue, NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, &TickResolution{})
		if !got.Dispatch {
			t.Fatalf("decision = %+v, want dispatch", got)
		}
		if len(resolver.callOrder) != 0 {
			t.Errorf("resolver calls = %d, want 0", len(resolver.callOrder))
		}
	})

	t.Run("unknown count fallback resolves empty and dispatches", func(t *testing.T) {
		t.Parallel()
		resolver := countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = false
			issue.BlockedBy = []domain.BlockerRef{}
			return issue, nil
		})
		got := EvaluateCandidate(context.Background(), base(), NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, &TickResolution{})
		if !got.Dispatch {
			t.Fatalf("decision = %+v, want dispatch", got)
		}
		if len(resolver.callOrder) != 1 {
			t.Errorf("resolver calls = %d, want 1 fallback read", len(resolver.callOrder))
		}
	})

	t.Run("unknown count fallback resolves an open blocker and holds by list", func(t *testing.T) {
		t.Parallel()
		resolver := countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = false
			issue.BlockedBy = []domain.BlockerRef{{ID: "b", State: "To Do"}}
			return issue, nil
		})
		got := EvaluateCandidate(context.Background(), base(), NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, &TickResolution{})
		if got.Dispatch || got.Reason != SkipBlockedBy || got.BlockerCount != nil {
			t.Fatalf("decision = %+v, want list-decided blocked_by with no count", got)
		}
	})

	t.Run("unknown count fallback 404 holds incomplete", func(t *testing.T) {
		t.Parallel()
		resolver := countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = true
			return issue, notFoundErr
		})
		got := EvaluateCandidate(context.Background(), base(), NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, &TickResolution{})
		if got.Reason != SkipBlockersIncomplete || !errors.Is(got.Err, notFoundErr) {
			t.Fatalf("decision = %+v, want blockers_incomplete carrying the error", got)
		}
	})

	t.Run("unknown count fallback authorization 403 holds incomplete and does not stop", func(t *testing.T) {
		t.Parallel()
		resolver := countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = true
			return issue, authErr
		})
		pass := &TickResolution{}
		got := EvaluateCandidate(context.Background(), base(), NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, pass)
		if got.Reason != SkipBlockersIncomplete {
			t.Fatalf("decision = %+v, want blockers_incomplete", got)
		}
		if pass.stopped {
			t.Error("pass.stopped = true after an authorization 403, want false")
		}
	})

	t.Run("unknown count fallback rate limit holds unresolved and stops the pass", func(t *testing.T) {
		t.Parallel()
		resolver := countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = true
			return issue, rateErr
		})
		pass := &TickResolution{}
		got := EvaluateCandidate(context.Background(), base(), NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, pass)
		if got.Reason != SkipBlockersUnresolved {
			t.Fatalf("decision = %+v, want blockers_unresolved", got)
		}
		if !pass.stopped {
			t.Error("pass.stopped = false after a rate-limit fallback failure, want true")
		}
	})
}

func TestEvaluateCandidate_NonRateLimitFailureAtPositionNHoldsOnlyItsCandidate(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})
	authErr := &domain.TrackerError{Kind: domain.ErrTrackerAuth, Status: 403}

	const total = 36
	issues := needyIssues(total, "R")
	failID := issues[29].ID

	resolver := &fakeBlockerResolver{
		needsReadFn: func(issue domain.Issue) bool { return issue.BlockersUnresolved },
		resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			if issue.ID == failID {
				issue.BlockersUnresolved = true
				return issue, authErr
			}
			issue.BlockersUnresolved = false
			issue.BlockedBy = []domain.BlockerRef{}
			return issue, nil
		},
	}

	pass := &TickResolution{}
	dispatched := 0
	var failReason SkipReason
	for _, issue := range issues {
		decision := EvaluateCandidate(context.Background(), issue, NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, pass)
		if issue.ID == failID {
			failReason = decision.Reason
		}
		if decision.Dispatch {
			dispatched++
		}
	}
	if failReason != SkipBlockersUnresolved {
		t.Errorf("failing candidate reason = %q, want %q", failReason, SkipBlockersUnresolved)
	}
	if dispatched != total-1 {
		t.Errorf("dispatched = %d, want %d (every candidate but the failing one)", dispatched, total-1)
	}
	if len(resolver.callOrder) != total {
		t.Errorf("resolver calls = %d, want %d (every needy candidate read in one pass)", len(resolver.callOrder), total)
	}
	if pass.stopped {
		t.Error("pass.stopped = true after a non-rate-limit 403, want false")
	}
}

func TestEvaluateCandidate_RateLimitStopAndFairResume(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})
	rateErr := &domain.TrackerError{Kind: domain.ErrTrackerAPI, Status: 429}

	issues := needyIssues(5, "S")
	resolver := &fakeBlockerResolver{
		needsReadFn: func(issue domain.Issue) bool { return issue.BlockersUnresolved },
		resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			if issue.ID == "S-2" {
				issue.BlockersUnresolved = true
				return issue, rateErr
			}
			issue.BlockersUnresolved = false
			issue.BlockedBy = []domain.BlockerRef{}
			return issue, nil
		},
	}
	s := NewState(1000, 10, 0, nil, AgentTotals{})

	pass := &TickResolution{}
	reasons := map[string]SkipReason{}
	for _, issue := range issues {
		decision := EvaluateCandidate(context.Background(), issue, s, activeSet, terminalSet, resolver, pass)
		reasons[issue.ID] = decision.Reason
		if decision.Dispatch {
			reasons[issue.ID] = SkipNone
		}
	}
	if reasons["S-1"] != SkipNone || reasons["S-2"] != SkipBlockersUnresolved {
		t.Errorf("reasons S-1=%q S-2=%q, want dispatch and blockers_unresolved", reasons["S-1"], reasons["S-2"])
	}
	for _, id := range []string{"S-3", "S-4", "S-5"} {
		if reasons[id] != SkipBlockersNotRead {
			t.Errorf("reason %s = %q, want blockers_not_read", id, reasons[id])
		}
	}
	if got := nextBlockerResumeID(pass); got != "S-3" {
		t.Errorf("next resume = %q, want S-3", got)
	}
	if len(resolver.callOrder) != 2 {
		t.Errorf("resolver calls = %v, want [S-1 S-2]", resolver.callOrder)
	}

	// The next pass resumes at the third candidate; earlier ones are not read.
	resolverOk := &fakeBlockerResolver{
		needsReadFn: func(issue domain.Issue) bool { return issue.BlockersUnresolved },
		resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = false
			issue.BlockedBy = []domain.BlockerRef{}
			return issue, nil
		},
	}
	// The dispatch loop records the pass's needy set when a resume ID
	// is set, so the pass can tell a resume candidate that is present
	// from one that is absent.
	needy := make(map[string]struct{}, len(issues))
	for _, issue := range issues {
		needy[issue.ID] = struct{}{}
	}
	pass2 := &TickResolution{resumeID: "S-3", needyIDs: needy}
	for _, issue := range issues {
		EvaluateCandidate(context.Background(), issue, s, activeSet, terminalSet, resolverOk, pass2)
	}
	if !equalStringSlice(resolverOk.callOrder, []string{"S-3", "S-4", "S-5"}) {
		t.Errorf("pass 2 reads = %v, want [S-3 S-4 S-5]", resolverOk.callOrder)
	}
	if got := nextBlockerResumeID(pass2); got != "" {
		t.Errorf("resume after a clean pass = %q, want empty", got)
	}
}

func TestEvaluateCandidate_RateLimitStopOnLastNeedyClearsResume(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})
	rateErr := &domain.TrackerError{Kind: domain.ErrTrackerAPI, Status: 403}

	issues := needyIssues(2, "L")
	resolver := &fakeBlockerResolver{
		needsReadFn: func(issue domain.Issue) bool { return issue.BlockersUnresolved },
		resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			if issue.ID == "L-2" {
				issue.BlockersUnresolved = true
				return issue, rateErr
			}
			issue.BlockersUnresolved = false
			return issue, nil
		},
	}
	pass := &TickResolution{}
	for _, issue := range issues {
		EvaluateCandidate(context.Background(), issue, NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, pass)
	}
	if !pass.stopped {
		t.Fatal("pass.stopped = false, want true")
	}
	if got := nextBlockerResumeID(pass); got != "" {
		t.Errorf("next resume = %q, want empty when the stopped candidate was last", got)
	}
}

func TestEvaluateCandidate_ResumeAbsentFromNeedySetIsIgnored(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})
	issues := needyIssues(3, "A")
	resolver := &fakeBlockerResolver{
		needsReadFn: func(issue domain.Issue) bool { return issue.BlockersUnresolved },
		resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = false
			return issue, nil
		},
	}
	pass := &TickResolution{resumeID: "gone", needyIDs: map[string]struct{}{"A-1": {}, "A-2": {}, "A-3": {}}}
	for _, issue := range issues {
		if decision := EvaluateCandidate(context.Background(), issue, NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, pass); !decision.Dispatch {
			t.Errorf("candidate %s not dispatched: %+v", issue.ID, decision)
		}
	}
	if len(resolver.callOrder) != 3 {
		t.Errorf("resolver calls = %v, want all three read", resolver.callOrder)
	}
}

func TestEvaluateCandidate_ResumeIgnoredWhenNeedySetUnknown(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})
	issues := needyIssues(3, "B")
	resolver := &fakeBlockerResolver{
		needsReadFn: func(issue domain.Issue) bool { return issue.BlockersUnresolved },
		resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = false
			return issue, nil
		},
	}
	// No needy set recorded: a resume ID that matches no candidate in
	// this pass is ignored instead of skipping every read.
	pass := &TickResolution{resumeID: "gone"}
	for _, issue := range issues {
		if decision := EvaluateCandidate(context.Background(), issue, NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, pass); !decision.Dispatch {
			t.Errorf("candidate %s not dispatched: %+v", issue.ID, decision)
		}
	}
	if len(resolver.callOrder) != 3 {
		t.Errorf("resolver calls = %v, want all three read", resolver.callOrder)
	}
}

func TestEvaluateCandidate_CapacityBreakDoesNotChangeNextPassReads(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})
	issues := needyIssues(6, "C")
	resolver := &fakeBlockerResolver{
		needsReadFn: func(issue domain.Issue) bool { return issue.BlockersUnresolved },
		resolveFn: func(_ context.Context, issue domain.Issue) (domain.Issue, error) {
			issue.BlockersUnresolved = false
			return issue, nil
		},
	}
	s := NewState(1000, 10, 0, nil, AgentTotals{})

	// A capacity break walks only part of the list.
	pass := &TickResolution{}
	for _, issue := range issues[:2] {
		EvaluateCandidate(context.Background(), issue, s, activeSet, terminalSet, resolver, pass)
	}
	if got := nextBlockerResumeID(pass); got != "" {
		t.Fatalf("resume after a capacity-break pass = %q, want empty", got)
	}

	before := len(resolver.callOrder)
	pass2 := &TickResolution{resumeID: nextBlockerResumeID(pass)}
	for _, issue := range issues {
		EvaluateCandidate(context.Background(), issue, s, activeSet, terminalSet, resolver, pass2)
	}
	if got := resolver.callOrder[before:]; !equalStringSlice(got, []string{"C-1", "C-2", "C-3", "C-4", "C-5", "C-6"}) {
		t.Errorf("next-pass reads = %v, want every candidate read", got)
	}
}

func TestEvaluateCandidate_AllThirtyCandidatesEvaluatedInOnePass(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})

	issues := make([]domain.Issue, 32)
	for i := range issues {
		id := fmt.Sprintf("G-%d", i+1)
		issue := domain.Issue{ID: id, Identifier: id, Title: "T", State: "To Do", BlockersUnresolved: true}
		if i%2 == 0 {
			issue.OpenBlockerCount = new(0)
			issue.TotalBlockerCount = new(1)
		} else {
			issue.OpenBlockerCount = new(2)
			issue.TotalBlockerCount = new(2)
		}
		issues[i] = issue
	}

	resolver := countResolver(func(_ context.Context, issue domain.Issue) (domain.Issue, error) { return issue, nil })
	pass := &TickResolution{}
	dispatched, held := 0, 0
	for _, issue := range issues {
		decision := EvaluateCandidate(context.Background(), issue, NewState(1000, 10, 0, nil, AgentTotals{}), activeSet, terminalSet, resolver, pass)
		if decision.Dispatch {
			dispatched++
		} else if decision.Reason == SkipBlockedBy && decision.BlockerCount != nil {
			held++
		}
	}
	if dispatched != 16 || held != 16 {
		t.Errorf("dispatched=%d held=%d, want 16 and 16", dispatched, held)
	}
	if len(resolver.callOrder) != 0 {
		t.Errorf("resolver calls = %d, want 0 for known counts", len(resolver.callOrder))
	}
}

func TestShouldDispatch_CountRuleParity(t *testing.T) {
	t.Parallel()

	activeSet := stateSet([]string{"To Do"})
	terminalSet := stateSet([]string{"Done"})

	cases := []struct {
		name  string
		issue domain.Issue
		want  bool
	}{
		{name: "open zero with positive total dispatches", issue: domain.Issue{ID: "1", Identifier: "X-1", Title: "T", State: "To Do", BlockersUnresolved: true, OpenBlockerCount: new(0), TotalBlockerCount: new(2)}, want: true},
		{name: "open positive holds", issue: domain.Issue{ID: "2", Identifier: "X-2", Title: "T", State: "To Do", BlockersUnresolved: true, OpenBlockerCount: new(1), TotalBlockerCount: new(1)}, want: false},
		{name: "zero total with unknown open dispatches", issue: domain.Issue{ID: "3", Identifier: "X-3", Title: "T", State: "To Do", BlockersUnresolved: true, TotalBlockerCount: new(0)}, want: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := NewState(1000, 10, 0, nil, AgentTotals{})
			if got := ShouldDispatchWithSets(tt.issue, s, activeSet, terminalSet); got != tt.want {
				t.Errorf("ShouldDispatchWithSets = %t, want %t", got, tt.want)
			}
			if got := ShouldDispatch(tt.issue, s, []string{"To Do"}, []string{"Done"}); got != tt.want {
				t.Errorf("ShouldDispatch = %t, want %t", got, tt.want)
			}
			decision := EvaluateCandidate(context.Background(), tt.issue, s, activeSet, terminalSet, countResolver(nil), &TickResolution{})
			if decision.Dispatch != tt.want {
				t.Errorf("EvaluateCandidate(count-based).Dispatch = %t, want %t", decision.Dispatch, tt.want)
			}
		})
	}
}
