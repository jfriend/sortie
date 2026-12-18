package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/sentence"
)

func TestStateWIP(t *testing.T) {
	t.Parallel()

	limit := 2
	state := orchestrator.NewState(5000, 4, 0, nil, orchestrator.AgentTotals{})
	state.WIP = orchestrator.WIPPolicy{
		MaxInFlightIssues: &limit,
		Rules: []orchestrator.WIPRuleLimit{
			{Name: "bugs", MaxOpenPRs: &limit},
			{Name: "docs"},
		},
	}
	state.Running["run"] = &orchestrator.RunningEntry{
		Issue: domain.Issue{ID: "run"}, RuleName: "bugs",
		Continuation: orchestrator.ContinuationTarget{PRNumber: 7, Owner: "acme", Repo: "widgets"},
	}
	state.PendingReactions["pend:ci"] = &orchestrator.PendingReaction{
		IssueID: "pend", Kind: orchestrator.ReactionKindCI, RuleName: "bugs",
		KindData: &orchestrator.CIReactionData{PRNumber: 7, Owner: "acme", Repo: "widgets"},
	}
	state.RetryAttempts["retry"] = &orchestrator.RetryEntry{IssueID: "retry", RuleName: "docs"}

	snap := orchestrator.RuntimeSnapshot(state, time.Date(2026, 3, 24, 12, 0, 0, 0, time.UTC))
	body, err := json.Marshal(toStateResponse(snap, sentence.Context{}, nil))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded struct {
		WIP struct {
			InFlight struct {
				Used  int  `json:"used"`
				Limit *int `json:"limit"`
			} `json:"in_flight"`
			OpenPRs struct {
				Used  int  `json:"used"`
				Limit *int `json:"limit"`
			} `json:"open_prs"`
			Rules []struct {
				RuleName string `json:"rule_name"`
				InFlight struct {
					Used  int  `json:"used"`
					Limit *int `json:"limit"`
				} `json:"in_flight"`
				OpenPRs struct {
					Used  int  `json:"used"`
					Limit *int `json:"limit"`
				} `json:"open_prs"`
			} `json:"rules"`
		} `json:"wip"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("Unmarshal %s: %v", body, err)
	}
	if decoded.WIP.InFlight.Used != 3 || decoded.WIP.InFlight.Limit == nil || *decoded.WIP.InFlight.Limit != 2 {
		t.Errorf("in_flight = %+v, want used 3 limit 2", decoded.WIP.InFlight)
	}
	if decoded.WIP.OpenPRs.Used != 1 || decoded.WIP.OpenPRs.Limit != nil {
		t.Errorf("open_prs = %+v, want used 1 and a null limit", decoded.WIP.OpenPRs)
	}
	if len(decoded.WIP.Rules) != 2 || decoded.WIP.Rules[0].RuleName != "bugs" || decoded.WIP.Rules[1].RuleName != "docs" {
		t.Fatalf("rules = %+v, want bugs then docs", decoded.WIP.Rules)
	}
	bugs := decoded.WIP.Rules[0]
	if bugs.InFlight.Used != 2 || bugs.InFlight.Limit != nil || bugs.OpenPRs.Used != 1 || bugs.OpenPRs.Limit == nil || *bugs.OpenPRs.Limit != 2 {
		t.Errorf("bugs = %+v, want 2 in flight with no limit and 1 open pull request of 2", bugs)
	}
	if decoded.WIP.Rules[1].InFlight.Used != 1 || decoded.WIP.Rules[1].OpenPRs.Used != 0 {
		t.Errorf("docs = %+v, want 1 in flight and no open pull request", decoded.WIP.Rules[1])
	}
}
