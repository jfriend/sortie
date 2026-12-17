package orchestrator

import (
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
)

var reviewStageRules = config.DispatchConfig{
	Rules: []config.DispatchRule{
		{Name: "review-stage", Stage: "review:requested", Selection: config.DispatchSelection{AgentKind: "claude-code", TemplateID: "./prompts/review-stage.md"}},
		{Name: "tier-a", Match: config.DispatchMatch{Labels: []string{"agent:tier-a"}}, Selection: config.DispatchSelection{AgentKind: "claude-code"}},
		{Name: "tier-b", Match: config.DispatchMatch{Labels: []string{"agent:tier-b"}}, Selection: config.DispatchSelection{AgentKind: "agent-client-protocol"}},
	},
	Default: config.DispatchSelection{AgentKind: "agent-client-protocol"},
}

func TestReactionLaneSelection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		kind     string
		rule     string
		issue    domain.Issue
		want     DispatchResolution
		wantMove bool
	}{
		{name: "CI fix after the review stage goes to the tier-a lane", kind: ReactionKindCI, rule: "review-stage",
			issue: issueWithLabels("agent:tier-a", "risk:r2"), want: DispatchResolution{AgentKind: "claude-code", RuleName: "tier-a"}, wantMove: true},
		{name: "CI fix goes to the lane even while the stage label is still on", kind: ReactionKindCI, rule: "review-stage",
			issue: issueWithLabels("review:requested", "agent:tier-b"), want: DispatchResolution{AgentKind: "agent-client-protocol", RuleName: "tier-b"}, wantMove: true},
		{name: "review-comment follow-up after the review stage goes to the lane", kind: ReactionKindReview, rule: "review-stage",
			issue: issueWithLabels("agent:tier-a"), want: DispatchResolution{AgentKind: "claude-code", RuleName: "tier-a"}, wantMove: true},
		{name: "no lane label falls to the dispatch default", kind: ReactionKindCI, rule: "review-stage",
			issue: issueWithLabels("risk:r2"), want: DispatchResolution{AgentKind: "agent-client-protocol", RuleName: "default"}, wantMove: true},
		{name: "CI fix on a lane rule is left alone", kind: ReactionKindCI, rule: "tier-a",
			issue: issueWithLabels("agent:tier-a")},
		{name: "plain retry after the review stage is left alone", kind: "", rule: "review-stage",
			issue: issueWithLabels("agent:tier-a")},
		{name: "unknown rule is left alone", kind: ReactionKindCI, rule: "gone",
			issue: issueWithLabels("agent:tier-a")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, moved := reactionLaneSelection(reviewStageRules, tt.issue, tt.kind, tt.rule, "fallback-kind")
			if moved != tt.wantMove {
				t.Fatalf("moved = %v, want %v", moved, tt.wantMove)
			}
			if !moved {
				return
			}
			if got.AgentKind != tt.want.AgentKind || got.RuleName != tt.want.RuleName || got.TemplateID != "" {
				t.Errorf("selection = %+v, want kind %q rule %q and the body template", got, tt.want.AgentKind, tt.want.RuleName)
			}
		})
	}
}

func TestHandleRetryTimer_CIFixAfterReviewStageRunsOnLane(t *testing.T) {
	t.Parallel()

	const id = "ISS-LANE"
	state := frozenRetryState(id, RetryEntry{
		Attempt:             1,
		AgentKind:           "claude-code",
		TemplateID:          "./prompts/review-stage.md",
		RuleName:            "review-stage",
		SessionID:           "review-session",
		ReactionKind:        ReactionKindCI,
		ContinuationContext: map[string]any{"ci_failure": map[string]any{}},
	})
	issue := candidateIssue(id, id, "In Progress")
	issue.Labels = []string{"agent:tier-a", "risk:r2"}
	tracker := &mockRetryTracker{fetchedIssue: issue}
	var dispatched []dispatchedWorker
	params := capturingRetryParams(t, &mockRetryStore{}, tracker, &dispatched)
	params.Dispatch = reviewStageRules
	params.ResolveSelection = func(frozen DispatchResolution, _ domain.Issue) DispatchResolution { return frozen }
	params.AgentAdapterByKind = func(string) (domain.AgentAdapter, error) { return &mockAgentAdapter{}, nil }

	HandleRetryTimer(state, id, params)

	if len(dispatched) != 1 {
		t.Fatalf("dispatched = %+v, want one worker", dispatched)
	}
	if dispatched[0].agentKind != "claude-code" || dispatched[0].templateID != "" || dispatched[0].resumeSessionID != "" {
		t.Errorf("worker = %+v, want claude-code on the body template with no resumed review session", dispatched[0])
	}
	running := state.Running[id]
	if running == nil || running.RuleName != "tier-a" {
		t.Fatalf("running rule = %+v, want tier-a", running)
	}
}
