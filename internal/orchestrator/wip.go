package orchestrator

import (
	"log/slog"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
)

const (
	wipKindInFlight = "in_flight"
	wipKindOpenPRs  = "open_prs"
	wipScopeGlobal  = "global"
	wipScopeRule    = "rule"
)

// WIPPolicy is the work-in-progress policy copied from dispatch. A nil limit
// is unlimited. A zero limit admits no new issue of that kind. The policy is
// runtime-only: a reload replaces it on the next poll tick.
type WIPPolicy struct {
	MaxInFlightIssues *int
	MaxOpenPRs        *int
	Rules             []WIPRuleLimit
}

// WIPRuleLimit is one named rule's work-in-progress limits. A nil limit is
// unlimited.
type WIPRuleLimit struct {
	Name              string
	MaxInFlightIssues *int
	MaxOpenPRs        *int
}

// WIPLevel is one limit and how much of it is in use. Limit is nil when the
// workflow sets none.
type WIPLevel struct {
	Used  int  `json:"used"`
	Limit *int `json:"limit"`
}

// WIPRuleAccount is one named rule's in-flight and open-pull-request usage.
type WIPRuleAccount struct {
	RuleName string   `json:"rule_name"`
	InFlight WIPLevel `json:"in_flight"`
	OpenPRs  WIPLevel `json:"open_prs"`
}

// WIPAccount is the work-in-progress usage the state route serves. Rules is
// never nil: it lists every named rule in configuration order, and an unnamed
// rule's work is counted only in the workflow-wide levels.
type WIPAccount struct {
	InFlight WIPLevel         `json:"in_flight"`
	OpenPRs  WIPLevel         `json:"open_prs"`
	Rules    []WIPRuleAccount `json:"rules"`
}

// wipBlock is one work-in-progress limit that holds new issues. Kind is
// in_flight or open_prs. Rule is empty for the workflow-wide limit.
type wipBlock struct {
	Kind  string
	Rule  string
	Used  int
	Limit int
}

func (b wipBlock) metricScope() string {
	if b.Rule == "" {
		return wipScopeGlobal
	}
	return wipScopeRule
}

func (b wipBlock) setting() string {
	if b.Kind == wipKindOpenPRs {
		return "dispatch.max_open_prs"
	}
	return "dispatch.max_in_flight_issues"
}

func (b wipBlock) slot() *SlotHold {
	scope := SlotScopeInFlight
	if b.Kind == wipKindOpenPRs {
		scope = SlotScopeOpenPRs
	}
	return &SlotHold{Scope: scope, Rule: b.Rule, Used: b.Used, Limit: b.Limit}
}

func copyLimit(n *int) *int {
	if n == nil {
		return nil
	}
	v := *n
	return &v
}

func wipPolicyFrom(dispatch config.DispatchConfig) WIPPolicy {
	policy := WIPPolicy{
		MaxInFlightIssues: copyLimit(dispatch.MaxInFlightIssues),
		MaxOpenPRs:        copyLimit(dispatch.MaxOpenPRs),
		Rules:             []WIPRuleLimit{},
	}
	for _, rule := range dispatch.Rules {
		if rule.Name == "" {
			continue
		}
		policy.Rules = append(policy.Rules, WIPRuleLimit{
			Name:              rule.Name,
			MaxInFlightIssues: copyLimit(rule.MaxInFlightIssues),
			MaxOpenPRs:        copyLimit(rule.MaxOpenPRs),
		})
	}
	return policy
}

func (p WIPPolicy) ruleLimit(name string) (WIPRuleLimit, bool) {
	for _, rule := range p.Rules {
		if rule.Name == name {
			return rule, true
		}
	}
	return WIPRuleLimit{}, false
}

// inFlightCount is the sum of running sessions, retrying issues, and pending
// reactions. An empty rule counts every entry. A named rule counts the entries
// that carry that rule name. An issue that is both running and watching a pull
// request counts in both maps.
func inFlightCount(state *State, rule string) int {
	if state == nil {
		return 0
	}
	n := 0
	for _, entry := range state.Running {
		if entry != nil && ruleMatches(rule, entry.RuleName) {
			n++
		}
	}
	for _, entry := range state.RetryAttempts {
		if entry != nil && ruleMatches(rule, entry.RuleName) {
			n++
		}
	}
	for _, entry := range state.PendingReactions {
		if entry != nil && ruleMatches(rule, entry.RuleName) {
			n++
		}
	}
	return n
}

func ruleMatches(rule, name string) bool {
	return rule == "" || name == rule
}

type pullRequestKey struct {
	owner, repo string
	number      int
}

// openPullRequests returns each pull request Sortie is tracking, with the
// rule names of the entries that name it. A running session, a retry, and a
// pending reaction contribute the pull request they record. The same owner,
// repository, and number count once. A number that is not positive counts
// as none, and a pull request Sortie is not tracking counts as none.
func openPullRequests(state *State) map[pullRequestKey]map[string]struct{} {
	out := map[pullRequestKey]map[string]struct{}{}
	if state == nil {
		return out
	}
	add := func(owner, repo string, number int, rule string) {
		if number <= 0 {
			return
		}
		key := pullRequestKey{owner: owner, repo: repo, number: number}
		rules := out[key]
		if rules == nil {
			rules = map[string]struct{}{}
			out[key] = rules
		}
		rules[rule] = struct{}{}
	}
	for _, entry := range state.Running {
		if entry == nil {
			continue
		}
		add(entry.Continuation.Owner, entry.Continuation.Repo, entry.Continuation.PRNumber, entry.RuleName)
	}
	for _, entry := range state.RetryAttempts {
		if entry == nil {
			continue
		}
		add(entry.Continuation.Owner, entry.Continuation.Repo, entry.Continuation.PRNumber, entry.RuleName)
	}
	for _, entry := range state.PendingReactions {
		if entry == nil {
			continue
		}
		pr := pullRequestOf(entry)
		add(pr.Owner, pr.Repo, pr.Number, entry.RuleName)
	}
	return out
}

func openPRCount(state *State, rule string) int {
	prs := openPullRequests(state)
	if rule == "" {
		return len(prs)
	}
	n := 0
	for _, rules := range prs {
		if _, ok := rules[rule]; ok {
			n++
		}
	}
	return n
}

// wipBlocks reports the work-in-progress limit that holds a new issue, if
// one does. An empty rule reads the workflow-wide limits. A named rule reads
// that rule's limits and no other. An in-flight limit is preferred when both
// are full. A nil limit never holds.
func wipBlocks(state *State, policy WIPPolicy, rule string) (wipBlock, bool) {
	inFlight, openPRs := policy.MaxInFlightIssues, policy.MaxOpenPRs
	ruleName := ""
	if rule != "" {
		named, ok := policy.ruleLimit(rule)
		if !ok {
			return wipBlock{}, false
		}
		inFlight, openPRs = named.MaxInFlightIssues, named.MaxOpenPRs
		ruleName = rule
	}
	if inFlight != nil {
		used := inFlightCount(state, rule)
		if used >= *inFlight {
			return wipBlock{Kind: wipKindInFlight, Rule: ruleName, Used: used, Limit: *inFlight}, true
		}
	}
	if openPRs != nil {
		used := openPRCount(state, rule)
		if used >= *openPRs {
			return wipBlock{Kind: wipKindOpenPRs, Rule: ruleName, Used: used, Limit: *openPRs}, true
		}
	}
	return wipBlock{}, false
}

// WIPAccountOf reads the policy and the in-memory work. Rules is never nil.
func WIPAccountOf(state *State) WIPAccount {
	var policy WIPPolicy
	if state != nil {
		policy = state.WIP
	}
	account := WIPAccount{
		InFlight: WIPLevel{Used: inFlightCount(state, ""), Limit: copyLimit(policy.MaxInFlightIssues)},
		OpenPRs:  WIPLevel{Used: openPRCount(state, ""), Limit: copyLimit(policy.MaxOpenPRs)},
		Rules:    make([]WIPRuleAccount, 0, len(policy.Rules)),
	}
	for _, rule := range policy.Rules {
		account.Rules = append(account.Rules, WIPRuleAccount{
			RuleName: rule.Name,
			InFlight: WIPLevel{Used: inFlightCount(state, rule.Name), Limit: copyLimit(rule.MaxInFlightIssues)},
			OpenPRs:  WIPLevel{Used: openPRCount(state, rule.Name), Limit: copyLimit(rule.MaxOpenPRs)},
		})
	}
	return account
}

// recordWIP logs one deferral and counts each eligible candidate the limit
// held. Ineligible candidates are not a deferral.
func (o *Orchestrator) recordWIP(block wipBlock, issues []domain.Issue, activeSet, terminalSet map[string]struct{}) {
	deferred := 0
	for _, issue := range issues {
		if !passesEligibilityGates(issue, o.state, activeSet, terminalSet) {
			continue
		}
		deferred++
		o.metrics.IncWIPDeferrals(block.Kind, block.metricScope())
	}
	if deferred == 0 {
		return
	}
	o.logger.Info("dispatch deferred by work-in-progress limit",
		slog.String("setting", block.setting()),
		slog.String("scope", block.metricScope()),
		slog.String("rule_name", block.Rule),
		slog.Int("used", block.Used),
		slog.Int("limit", block.Limit),
		slog.Int("deferred", deferred),
	)
}
