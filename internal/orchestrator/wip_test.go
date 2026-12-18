package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
)

func intPtr(n int) *int { return &n }

func TestWIPAccount_Counts(t *testing.T) {
	t.Parallel()

	state := NewState(5000, 4, 0, nil, AgentTotals{})
	state.WIP = WIPPolicy{
		MaxInFlightIssues: intPtr(5),
		Rules: []WIPRuleLimit{
			{Name: "bugs", MaxInFlightIssues: intPtr(2)},
			{Name: "docs", MaxOpenPRs: intPtr(1)},
		},
	}
	state.Running["run"] = &RunningEntry{
		Issue: domain.Issue{ID: "run"}, RuleName: "bugs",
		Continuation: ContinuationTarget{PRNumber: 7, Owner: "acme", Repo: "widgets"},
	}
	state.RetryAttempts["retry"] = &RetryEntry{
		IssueID: "retry", RuleName: "docs",
		Continuation: ContinuationTarget{PRNumber: 8, Owner: "acme", Repo: "widgets"},
	}
	state.PendingReactions["pend:ci"] = &PendingReaction{
		IssueID: "pend", Kind: ReactionKindCI, RuleName: "bugs",
		KindData: &CIReactionData{PRNumber: 7, Owner: "acme", Repo: "widgets"},
	}
	state.PendingReactions["pend:review"] = &PendingReaction{
		IssueID: "pend", Kind: ReactionKindReview, RuleName: "docs",
		KindData: &ReviewReactionData{PRNumber: 7, Owner: "acme", Repo: "widgets"},
	}
	state.PendingReactions["other:bot"] = &PendingReaction{
		IssueID: "other", Kind: ReactionKindBotReview, RuleName: "bugs",
		KindData: &BotReviewReactionData{PRNumber: 9, Owner: "acme", Repo: "other"},
	}

	account := WIPAccountOf(state)
	if account.InFlight.Used != 5 || account.InFlight.Limit == nil || *account.InFlight.Limit != 5 {
		t.Errorf("in flight = %+v, want used 5 limit 5", account.InFlight)
	}
	if account.OpenPRs.Used != 3 || account.OpenPRs.Limit != nil {
		t.Errorf("open pull requests = %+v, want used 3 and no limit", account.OpenPRs)
	}
	if len(account.Rules) != 2 {
		t.Fatalf("rules = %+v, want bugs then docs", account.Rules)
	}
	bugs, docs := account.Rules[0], account.Rules[1]
	if bugs.RuleName != "bugs" || bugs.InFlight.Used != 3 || bugs.OpenPRs.Used != 2 {
		t.Errorf("bugs = %+v, want 3 in flight and 2 pull requests", bugs)
	}
	if docs.RuleName != "docs" || docs.InFlight.Used != 2 || docs.OpenPRs.Used != 2 {
		t.Errorf("docs = %+v, want 2 in flight and 2 pull requests", docs)
	}
	if docs.OpenPRs.Limit == nil || *docs.OpenPRs.Limit != 1 || docs.InFlight.Limit != nil {
		t.Errorf("docs limits = %+v %+v, want no in-flight limit and open pull requests 1", docs.InFlight, docs.OpenPRs)
	}
}

func TestWIPBlocks(t *testing.T) {
	t.Parallel()

	state := NewState(5000, 4, 0, nil, AgentTotals{})
	state.Running["run"] = &RunningEntry{Issue: domain.Issue{ID: "run"}, RuleName: "bugs"}
	state.PendingReactions["pend:ci"] = &PendingReaction{
		IssueID: "pend", Kind: ReactionKindCI, RuleName: "bugs",
		KindData: &CIReactionData{PRNumber: 4, Owner: "acme", Repo: "widgets"},
	}
	policy := WIPPolicy{
		MaxInFlightIssues: intPtr(2),
		MaxOpenPRs:        intPtr(1),
		Rules: []WIPRuleLimit{
			{Name: "bugs", MaxInFlightIssues: intPtr(1), MaxOpenPRs: intPtr(1)},
			{Name: "docs"},
		},
	}

	block, blocked := wipBlocks(state, policy, "")
	if !blocked || block.Kind != wipKindInFlight || block.Rule != "" || block.Used != 2 || block.Limit != 2 {
		t.Errorf("wipBlocks(global) = %+v, %t, want an in-flight hold at 2 of 2", block, blocked)
	}
	block, blocked = wipBlocks(state, policy, "bugs")
	if !blocked || block.Kind != wipKindInFlight || block.Rule != "bugs" || block.Used != 2 || block.Limit != 1 {
		t.Errorf("wipBlocks(bugs) = %+v, %t, want the in-flight limit ahead of the pull request limit", block, blocked)
	}
	if _, blocked = wipBlocks(state, policy, "docs"); blocked {
		t.Error("wipBlocks(docs) = blocked, want the other rule free")
	}
	openOnly := policy
	openOnly.MaxInFlightIssues = nil
	openOnly.Rules = []WIPRuleLimit{{Name: "bugs", MaxOpenPRs: intPtr(1)}}
	block, blocked = wipBlocks(state, openOnly, "bugs")
	if !blocked || block.Kind != wipKindOpenPRs || block.Used != 1 || block.Limit != 1 {
		t.Errorf("wipBlocks(bugs open pull requests) = %+v, %t, want 1 of 1", block, blocked)
	}
	zero := WIPPolicy{MaxOpenPRs: intPtr(0)}
	block, blocked = wipBlocks(state, zero, "")
	if !blocked || block.Kind != wipKindOpenPRs || block.Used != 1 || block.Limit != 0 {
		t.Errorf("wipBlocks(zero) = %+v, %t, want the open pull request limit of 0", block, blocked)
	}
	if _, blocked = wipBlocks(state, WIPPolicy{}, ""); blocked {
		t.Error("wipBlocks(unlimited) = blocked, want free")
	}
}

func TestHandleTick_WIPLimit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("global in-flight limit holds the candidate", func(t *testing.T) {
		t.Parallel()
		spy := &spyMetrics{}
		h := wipHarness(t, func(cfg *config.ServiceConfig) {
			cfg.Dispatch.MaxInFlightIssues = intPtr(1)
		}, spy, candidate("id-1", "A-1"))
		h.state.PendingReactions["pend:ci"] = &PendingReaction{
			IssueID: "pend", Identifier: "P-1", Kind: ReactionKindCI, RuleName: "bugs",
			KindData: &CIReactionData{PRNumber: 9, Owner: "acme", Repo: "widgets"},
		}
		h.o.handleTick(ctx)

		held := requireHeld(t, h, "id-1", SkipWIPLimit)
		if held.Slot == nil || held.Slot.Scope != SlotScopeInFlight || held.Slot.Rule != "" || held.Slot.Used != 1 || held.Slot.Limit != 1 {
			t.Errorf("hold slot = %+v, want in flight 1 of 1", held.Slot)
		}
		if _, running := h.state.Running["id-1"]; running {
			t.Error("candidate was dispatched")
		}
		if len(spy.wipDeferrals) != 1 || spy.wipDeferrals[0] != (wipDeferralCall{wipKindInFlight, wipScopeGlobal}) {
			t.Errorf("deferrals = %+v, want one global in-flight deferral", spy.wipDeferrals)
		}
		if len(spy.candidateHolds) != 0 {
			t.Errorf("candidate holds = %v, want none", spy.candidateHolds)
		}
		log := h.logs.String()
		for _, want := range []string{
			"dispatch deferred by work-in-progress limit",
			`"setting":"dispatch.max_in_flight_issues"`,
			`"scope":"global"`,
			`"used":1`,
			`"limit":1`,
			`"deferred":1`,
		} {
			if !strings.Contains(log, want) {
				t.Errorf("log %s, want it to contain %s", log, want)
			}
		}
	})

	t.Run("per-rule limit holds one rule and dispatches another", func(t *testing.T) {
		t.Parallel()
		h := wipHarness(t, func(cfg *config.ServiceConfig) {
			cfg.Dispatch.Rules = []config.DispatchRule{
				{Name: "bugs", Match: config.DispatchMatch{Labels: []string{"bug"}}, MaxInFlightIssues: intPtr(1)},
				{Name: "docs", Match: config.DispatchMatch{Labels: []string{"docs"}}},
			}
		}, nil, candidate("bug-1", "B-1", "bug"), candidate("doc-1", "D-1", "docs"))
		h.state.PendingReactions["pend:ci"] = &PendingReaction{
			IssueID: "pend", Kind: ReactionKindCI, RuleName: "bugs",
			KindData: &CIReactionData{PRNumber: 1, Owner: "acme", Repo: "widgets"},
		}
		h.o.handleTick(ctx)
		h.waitForSessions(1)
		t.Cleanup(h.state.WorkerWg.Wait)

		held := requireHeld(t, h, "bug-1", SkipWIPLimit)
		if held.Slot == nil || held.Slot.Scope != SlotScopeInFlight || held.Slot.Rule != "bugs" || held.Slot.Used != 1 || held.Slot.Limit != 1 {
			t.Errorf("hold slot = %+v, want bugs in flight 1 of 1", held.Slot)
		}
		if _, ok := h.state.Running["doc-1"]; !ok {
			t.Error("docs candidate was not dispatched")
		}
		if _, ok := h.state.Running["bug-1"]; ok {
			t.Error("bugs candidate was dispatched")
		}
	})

	t.Run("under the limit dispatches", func(t *testing.T) {
		t.Parallel()
		h := wipHarness(t, func(cfg *config.ServiceConfig) {
			cfg.Dispatch.MaxInFlightIssues = intPtr(2)
			cfg.Dispatch.MaxOpenPRs = intPtr(2)
		}, nil, candidate("id-1", "A-1"))
		h.state.PendingReactions["pend:ci"] = &PendingReaction{
			IssueID: "pend", Kind: ReactionKindCI,
			KindData: &CIReactionData{PRNumber: 3, Owner: "acme", Repo: "widgets"},
		}
		h.o.handleTick(ctx)
		h.waitForSessions(1)
		t.Cleanup(h.state.WorkerWg.Wait)
		if _, ok := h.state.Running["id-1"]; !ok {
			t.Fatal("candidate was not dispatched")
		}
		if h.state.Held["id-1"] != nil {
			t.Errorf("Held[id-1] = %+v, want none", h.state.Held["id-1"])
		}
	})

	t.Run("open pull request limit is per rule", func(t *testing.T) {
		t.Parallel()
		h := wipHarness(t, func(cfg *config.ServiceConfig) {
			cfg.Dispatch.Rules = []config.DispatchRule{
				{Name: "bugs", Match: config.DispatchMatch{Labels: []string{"bug"}}, MaxOpenPRs: intPtr(1)},
				{Name: "docs", Match: config.DispatchMatch{Labels: []string{"docs"}}},
			}
		}, nil, candidate("bug-1", "B-1", "bug"), candidate("doc-1", "D-1", "docs"))
		h.state.PendingReactions["pend:review"] = &PendingReaction{
			IssueID: "pend", Kind: ReactionKindReview, RuleName: "bugs",
			KindData: &ReviewReactionData{PRNumber: 11, Owner: "acme", Repo: "widgets"},
		}
		h.o.handleTick(ctx)
		h.waitForSessions(1)
		t.Cleanup(h.state.WorkerWg.Wait)

		held := requireHeld(t, h, "bug-1", SkipWIPLimit)
		if held.Slot == nil || held.Slot.Scope != SlotScopeOpenPRs || held.Slot.Rule != "bugs" || held.Slot.Used != 1 || held.Slot.Limit != 1 {
			t.Errorf("hold slot = %+v, want bugs open pull requests 1 of 1", held.Slot)
		}
		if _, ok := h.state.Running["doc-1"]; !ok {
			t.Error("docs candidate was not dispatched")
		}
	})
}

func TestHandleRetryTimer_WIPLimitDoesNotBlock(t *testing.T) {
	t.Parallel()

	for _, reaction := range []string{"", ReactionKindCI} {
		t.Run("reaction="+reaction, func(t *testing.T) {
			t.Parallel()
			const id = "ISS-WIP"
			state := NewState(5000, 4, 0, nil, AgentTotals{})
			state.WIP = WIPPolicy{
				MaxInFlightIssues: intPtr(1),
				MaxOpenPRs:        intPtr(1),
				Rules:             []WIPRuleLimit{{Name: "bugs", MaxInFlightIssues: intPtr(1), MaxOpenPRs: intPtr(1)}},
			}
			state.Running["other"] = &RunningEntry{
				Issue: domain.Issue{ID: "other"}, RuleName: "bugs",
				Continuation: ContinuationTarget{PRNumber: 4, Owner: "acme", Repo: "widgets"},
			}
			state.PendingReactions["pend:ci"] = &PendingReaction{
				IssueID: "pend", Kind: ReactionKindCI, RuleName: "bugs",
				KindData: &CIReactionData{PRNumber: 4, Owner: "acme", Repo: "widgets"},
			}
			state.Claimed[id] = struct{}{}
			state.RetryAttempts[id] = &RetryEntry{
				IssueID: id, Identifier: id, Attempt: 1, RuleName: "bugs", ReactionKind: reaction,
				Continuation: ContinuationTarget{PRNumber: 4, Owner: "acme", Repo: "widgets"},
			}
			store := &mockRetryStore{}
			tracker := &mockRetryTracker{fetchedIssue: candidateIssue(id, id, "In Progress")}
			HandleRetryTimer(state, id, defaultRetryParams(t, store, tracker))
			t.Cleanup(state.WorkerWg.Wait)
			if _, ok := state.Running[id]; !ok {
				t.Fatal("retry was not dispatched")
			}
		})
	}
}

func wipHarness(t *testing.T, tune func(*config.ServiceConfig), metrics domain.Metrics, candidates ...domain.Issue) *runHarness {
	t.Helper()
	cfg := runConfig(t, map[string]any{"agent": map[string]any{"kind": "kind-a", "command": "a-cmd"}})
	cfg.Agent.MaxConcurrentAgents = 4
	if tune != nil {
		tune(&cfg)
	}
	h := newRunHarness(t, cfg, "kind-a")
	h.metrics = metrics
	h.tracker.candidates = candidates
	h.build()
	return h
}
