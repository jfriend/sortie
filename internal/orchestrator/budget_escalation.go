package orchestrator

import (
	"context"
	"crypto/rand"
	"log/slog"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/logging"
	"github.com/sortie-ai/sortie/internal/notify/route"
	"github.com/sortie-ai/sortie/internal/storage"
)

// sessionSpend is one rule's session count against the cap that fired.
// SessionType is empty when the shared session ceiling fired.
type sessionSpend struct {
	sessionType string
	count       int
	cap         int
}

// ruleBudgetSnapshot is the per-rule session exhaustion of one tick.
// ok is false when a query failed; the tick then keeps issue-wide counts.
// shared and typed hold only issues at or over the cap, keyed by rule name.
type ruleBudgetSnapshot struct {
	ok     bool
	shared map[string]map[string]int
	typed  map[string]map[string]map[string]int
}

func (b ruleBudgetSnapshot) spend(cfg config.ServiceConfig, rule, issue string, granted, base int) (sessionSpend, bool) {
	if base > 0 {
		if n, ok := b.shared[rule][issue]; ok {
			return sessionSpend{count: n, cap: storage.EffectiveSessions(base, granted)}, true
		}
	}
	for _, sessionType := range storage.SessionTypes() {
		cap, limited := cfg.Agent.SessionTypeCap(sessionType)
		if !limited {
			continue
		}
		if n, ok := b.typed[rule][sessionType][issue]; ok {
			return sessionSpend{sessionType: sessionType, count: n, cap: cap}, true
		}
	}
	return sessionSpend{}, false
}

func (b ruleBudgetSnapshot) sharedExhausted(rule, issue string) (int, bool) {
	n, ok := b.shared[rule][issue]
	return n, ok
}

func (b ruleBudgetSnapshot) typeExhausted(rule, sessionType, issue string) bool {
	_, ok := b.typed[rule][sessionType][issue]
	return ok
}

// loadRuleBudgets reads per-rule session exhaustion for every rule in an
// escalation chain. A workflow with no such chain does not query. A query
// error returns ok false so the tick does not move an issue on a partial read.
func (o *Orchestrator) loadRuleBudgets(ctx context.Context, cfg config.ServiceConfig, issues []domain.Issue) ruleBudgetSnapshot {
	if !cfg.Dispatch.HasEscalation() {
		return ruleBudgetSnapshot{ok: true}
	}
	candidateIDs := make([]string, len(issues))
	labelsByID := make(map[string][]string, len(issues))
	for i, issue := range issues {
		candidateIDs[i] = issue.ID
		labelsByID[issue.ID] = issue.Labels
	}
	snap := ruleBudgetSnapshot{
		ok:     true,
		shared: map[string]map[string]int{},
		typed:  map[string]map[string]map[string]int{},
	}
	for _, rule := range cfg.Dispatch.Rules {
		if !cfg.Dispatch.InEscalationChain(rule.Name) {
			continue
		}
		name := rule.Name
		if cfg.Agent.SessionBudgetActive() {
			counts, err := o.store.QueryBudgetExhaustedIssues(ctx, candidateIDs, sessionQueryCap(cfg.Agent), storage.SessionBudgetFilter{RuleName: &name})
			if err != nil {
				o.logger.Warn("per-rule session budget query failed, keeping issue-wide counts",
					slog.String("rule_name", name),
					slog.Any("error", err),
				)
				return ruleBudgetSnapshot{}
			}
			snap.shared[name] = filterSessionBudgetCounts(cfg.Agent, labelsByID, counts, o.state.IssueGrants)
		}
		for _, sessionType := range storage.SessionTypes() {
			cap, limited := cfg.Agent.SessionTypeCap(sessionType)
			if !limited {
				continue
			}
			counts, err := o.store.QueryBudgetExhaustedIssues(ctx, candidateIDs, 0, storage.SessionBudgetFilter{
				Type: sessionType, Cap: cap, RuleName: &name,
			})
			if err != nil {
				o.logger.Warn("per-rule session budget query failed, keeping issue-wide counts",
					slog.String("rule_name", name),
					slog.String("session_type", sessionType),
					slog.Any("error", err),
				)
				return ruleBudgetSnapshot{}
			}
			if snap.typed[name] == nil {
				snap.typed[name] = map[string]map[string]int{}
			}
			snap.typed[name][sessionType] = counts
		}
	}
	return snap
}

// escalationDeps are the collaborators one budget escalation walk needs.
type escalationDeps struct {
	state    *State
	store    ruleTransitionStore
	tracker  domain.TrackerAdapter
	router   *route.Router
	dispatch config.DispatchConfig
	now      time.Time
	log      *slog.Logger
}

// escalateOnBudget walks the issue from its current rule while that rule's
// own session budget is exhausted and the rule names another rule. query
// reports the cap that fired for one rule. The walk stops when the current
// rule is under its caps, names no target, or the hop ceiling refuses the
// move. landed describes the rule the walk stopped on. moved is true when
// at least one hop was recorded.
func escalateOnBudget(ctx context.Context, deps escalationDeps, issue domain.Issue, query func(ruleName string) (sessionSpend, bool, error)) (landed sessionSpend, exhausted, moved bool, err error) {
	ruleName := currentDispatchRule(deps.state, issue, deps.dispatch, "")
	seen := map[string]struct{}{}
	for {
		if ruleName == "" || !deps.dispatch.InEscalationChain(ruleName) {
			return sessionSpend{}, false, moved, nil
		}
		if _, again := seen[ruleName]; again {
			return landed, exhausted, moved, nil
		}
		seen[ruleName] = struct{}{}
		rule, ok := deps.dispatch.RuleByName(ruleName)
		if !ok {
			return sessionSpend{}, false, moved, nil
		}
		landed, exhausted, err = query(ruleName)
		if err != nil || !exhausted || rule.EscalateTo == "" {
			return landed, exhausted, moved, err
		}
		target, ok := deps.dispatch.RuleByName(rule.EscalateTo)
		if !ok {
			return landed, exhausted, moved, nil
		}
		chainID := ""
		var dispatchedAt time.Time
		if hop := deps.state.StageHops[issue.ID]; hop != nil {
			chainID = hop.ChainID
			dispatchedAt = hop.DispatchedAt
		}
		if chainID == "" {
			chainID = rand.Text()
		}
		issueLog := logging.WithIssue(deps.log, issue.ID, issue.Identifier)
		result := commitRuleTransition(ctx, deps.state, deps.store, deps.tracker, deps.dispatch, ruleTransition{
			Issue:            issue,
			Source:           rule,
			Target:           target,
			Outcome:          stageOutcomeExhausted,
			SourceDispatchID: rand.Text(),
			ChainID:          chainID,
			DispatchedAt:     dispatchedAt,
			DispatchLabels:   issue.Labels,
			Now:              deps.now,
		}, issueLog)
		chainPath := strings.Join(deps.dispatch.EscalationPath(rule.Name), stageChainSeparator)
		if !result.made {
			attrs := []slog.Attr{
				slog.String("reason", result.reason),
				slog.String("source_rule", rule.Name),
				slog.String("target_rule", target.Name),
				slog.String("session_type", landed.sessionType),
				slog.Int("count", landed.count),
				slog.Int("cap", landed.cap),
				slog.Int("hop_count", result.hopCount),
				slog.Int("hop_ceiling", result.ceiling),
				slog.String("chain_path", chainPath),
			}
			if result.addErr != nil {
				attrs = append(attrs, slog.Any("error", result.addErr))
			}
			issueLog.LogAttrs(ctx, slog.LevelWarn, "rule escalation not made", attrs...)
			return landed, exhausted, moved, nil
		}
		issueLog.LogAttrs(ctx, slog.LevelInfo, "rule escalated on session budget",
			slog.String("source_rule", rule.Name),
			slog.String("target_rule", target.Name),
			slog.String("session_type", landed.sessionType),
			slog.Int("count", landed.count),
			slog.Int("cap", landed.cap),
			slog.Int("hop_count", result.hopCount),
			slog.Int("hop_ceiling", result.ceiling),
			slog.String("chain_path", chainPath),
		)
		publishBudgetEscalated(ctx, deps, issue, domain.BudgetEscalatedFacts{
			SourceRule:  rule.Name,
			TargetRule:  target.Name,
			SessionType: landed.sessionType,
			Count:       landed.count,
			Cap:         landed.cap,
		}, issueLog)
		moved = true
		ruleName = target.Name
	}
}

func publishBudgetEscalated(ctx context.Context, deps escalationDeps, issue domain.Issue, facts domain.BudgetEscalatedFacts, log *slog.Logger) {
	if deps.router == nil || deps.state == nil {
		return
	}
	note := orchestratorNotification(domain.EventBudgetEscalated, "", domain.NotificationEnvelope{
		IssueID:    issue.ID,
		Identifier: issue.Identifier,
		DisplayID:  issue.DisplayID,
	}, facts)
	deliverDetached(ctx, &deps.state.TrackerOpsWg, deps.router.Route(note), log, nil)
}

func currentDispatchRule(state *State, issue domain.Issue, dispatch config.DispatchConfig, agentKind string) string {
	return ResolveRule(issue, dispatch, hopRouteOf(state, issue.ID), agentKind, "").RuleName
}

// queryRuleSessionSpend reports whether the sessions recorded under ruleName
// have reached the shared ceiling or, when sessionType is set, that type's cap.
func queryRuleSessionSpend(ctx context.Context, store storage.RunHistoryStore, issueID, ruleName, sessionType string, cap, maxSessions, granted int) (sessionSpend, bool, error) {
	name := ruleName
	filter := storage.SessionBudgetFilter{RuleName: &name}
	limit := storage.EffectiveSessions(maxSessions, granted)
	if sessionType != "" {
		filter.Type = sessionType
		filter.Cap = cap
		limit = cap
	} else if maxSessions <= 0 {
		return sessionSpend{}, false, nil
	}
	counts, err := store.QueryBudgetExhaustedIssues(ctx, []string{issueID}, maxSessions, filter)
	if err != nil {
		return sessionSpend{}, false, err
	}
	n, ok := counts[issueID]
	if !ok {
		return sessionSpend{sessionType: sessionType}, false, nil
	}
	return sessionSpend{sessionType: sessionType, count: n, cap: limit}, true, nil
}

// noteEscalatedRule points the retry being fired at the rule its hop just
// named, so this fire dispatches that rule. A later fire keeps a frozen
// selection whose kind is still reachable, and would otherwise repeat the
// rule whose budget was just exhausted.
func noteEscalatedRule(popped *RetryEntry, state *State, dispatch config.DispatchConfig) {
	hop := state.StageHops[popped.IssueID]
	if hop == nil || hop.TargetRule == "" {
		return
	}
	popped.RuleName = hop.TargetRule
	rule, ok := dispatch.RuleByName(hop.TargetRule)
	if !ok {
		return
	}
	if rule.Selection.AgentKind != "" {
		popped.AgentKind = rule.Selection.AgentKind
	}
	if rule.Selection.TemplateID != "" {
		popped.TemplateID = rule.Selection.TemplateID
	}
}

func issueFromRetry(issueID string, popped *RetryEntry) domain.Issue {
	return domain.Issue{
		ID:         issueID,
		Identifier: popped.Identifier,
		DisplayID:  popped.DisplayID,
		Title:      popped.IssueIdentity.Title,
		URL:        popped.IssueIdentity.URL,
		IssueType:  popped.IssueIdentity.IssueType,
		Labels:     popped.IssueIdentity.Labels,
		State:      popped.IssueIdentity.State,
	}
}
