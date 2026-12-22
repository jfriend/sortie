package orchestrator

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/logging"
	"github.com/sortie-ai/sortie/internal/prompt"
	"github.com/sortie-ai/sortie/internal/readiness"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/workspace"
)

// jobKindRefinement is the run_history job_kind and the log field of a
// refinement session. Every other run leaves the kind empty.
const jobKindRefinement = "refinement"

// refinementTemplateID is the template key of the built-in refinement
// prompt. It is not a workflow template.
const refinementTemplateID = "sortie-refinement"

const (
	refineNone refineAction = iota
	refineHold
	refineStop
	refineLane
	refineSession
)

// refineAction is what the gate asks the dispatch site to do.
// refineNone leaves the report-only path untouched.
type refineAction int

// refinePlan is the gate's decision for one issue that is about to dispatch.
type refinePlan struct {
	Action     refineAction
	AgentKind  string
	TemplateID string
	Adapter    domain.AgentAdapter
	Settings   AttemptSettings
	Override   *dispatchOverride

	// Provider and BillingMode are the refinement stage's configured
	// telemetry labels, frozen onto the entry at dispatch.
	Provider    string
	BillingMode string
}

// dispatchOverride is read by the worker from the dispatch context. The
// zero value changes nothing.
type dispatchOverride struct {
	HasPosture bool
	Posture    DispatchPosture
	// EphemeralWorkspace gives the session a scratch directory under
	// .refine that is removed when the session ends. It never creates
	// the per-issue coding workspace.
	EphemeralWorkspace bool
	MaxTurns           int
	Template           *prompt.Template
	TemplateID         string
	Spec               string
}

type dispatchOverrideKey struct{}

func withDispatchOverride(ctx context.Context, ov dispatchOverride) context.Context {
	return context.WithValue(ctx, dispatchOverrideKey{}, ov)
}

func dispatchOverrideFrom(ctx context.Context) (dispatchOverride, bool) {
	ov, ok := ctx.Value(dispatchOverrideKey{}).(dispatchOverride)
	return ov, ok
}

// refinementExit is a finished refinement session, delivered on the event
// loop after the run row is stored.
type refinementExit struct {
	Issue    domain.Issue
	Output   string
	ExitKind WorkerExitKind
	Err      error
}

func (p refinePlan) wrap(ctx context.Context) context.Context {
	if p.Override == nil {
		return ctx
	}
	return withDispatchOverride(ctx, *p.Override)
}

func gateApplies(cfg config.ServiceConfig, resolution DispatchResolution) bool {
	gate := cfg.Readiness.Gate
	if !gate.Enabled {
		return false
	}
	var labels []string
	if rule, ok := cfg.Dispatch.RuleByName(resolution.RuleName); ok {
		labels = rule.Match.Labels
	}
	return gate.AppliesTo(resolution.RuleName, labels)
}

// planRefinement decides the gate for one issue that has passed the lane's
// own dispatch checks. refineNone means the gate does not apply.
func (o *Orchestrator) planRefinement(ctx context.Context, issue domain.Issue, resolution DispatchResolution, cfg config.ServiceConfig, log *slog.Logger) refinePlan {
	if !gateApplies(cfg, resolution) {
		return refinePlan{Action: refineNone}
	}
	if log == nil {
		log = logging.WithIssue(o.logger, issue.ID, issue.Identifier)
	}
	gate := cfg.Readiness.Gate
	rec, found, err := o.store.GetRefinement(ctx, issue.ID)
	if err != nil {
		log.Warn("refinement record read failed, holding issue", slog.Any("error", err))
		return refinePlan{Action: refineHold}
	}
	if found && rec.Status == storage.RefinementStarted {
		log.Warn("refinement pass did not finish, parking issue", slog.String("kind", jobKindRefinement))
		o.parkRefinement(ctx, issue, rec, "failed", []string{"The refinement pass did not finish and will not be run again."}, log)
		return refinePlan{Action: refineStop}
	}
	if found && rec.Status == storage.RefinementReleased {
		return refinePlan{Action: refineNone}
	}
	label := parkLabelOf(gate)
	if found && refinementParked(rec.Status) && !hasLabel(issue.Labels, label) {
		o.releaseRefinement(ctx, issue, rec, log)
		return refinePlan{Action: refineNone}
	}
	if found && hasLabel(issue.Labels, label) {
		return refinePlan{Action: refineHold}
	}
	// An issue that already had a coding session is being resumed, for
	// example after an owner answered a needs-input question. Its work is in
	// flight, so the gate must neither re-score it nor park it. The saved
	// refined spec, if any, still rides on the dispatch.
	coded, err := o.hasCodingRun(ctx, issue.ID)
	if err != nil {
		log.Warn("refinement run history read failed, holding issue", slog.Any("error", err))
		return refinePlan{Action: refineHold}
	}
	if coded {
		log.Info("refinement gate skipped, the issue already has a coding run", slog.String("kind", jobKindRefinement))
		return refinePlan{Action: refineLane, Override: specOverride(rec.Spec)}
	}

	scored := issueWithSpec(issue, rec.Spec)
	report, ok := noteIssueReadiness(ctx, readinessNote{
		Issue:   scored,
		Config:  cfg.Readiness,
		Tracker: o.trackerAdapter,
		Logger:  log,
		Metrics: o.metrics,
		WG:      &o.state.TrackerOpsWg,
		Posted:  o.readinessPosted,
		Scorer:  o.readinessScorer,
		Force:   true,
		Gated:   true,
	})
	if !ok {
		log.Warn("refinement gate held the issue, the score did not complete", slog.String("kind", jobKindRefinement))
		return refinePlan{Action: refineHold}
	}
	triggers := gate.Triggers(string(report.Verdict))
	if found {
		if triggers {
			o.parkRefinement(ctx, issue, rec, parkReason(rec), parkDetail(rec, report), log)
			return refinePlan{Action: refineStop}
		}
		return refinePlan{Action: refineLane, Override: specOverride(rec.Spec)}
	}
	if !triggers {
		return refinePlan{Action: refineLane}
	}

	kind := strings.TrimSpace(gate.RefineAgent.Kind)
	adapter, adapterErr := o.agentAdapterByKind(kind)
	if adapterErr != nil {
		log.Error("refinement agent unavailable",
			slog.String("kind", jobKindRefinement),
			slog.String("agent_kind", kind),
			slog.Any("error", adapterErr),
		)
		o.parkRefinement(ctx, issue, rec, "failed", []string{"The refinement agent is not available."}, log)
		return refinePlan{Action: refineStop}
	}
	settings := o.resolveAttemptSettings(cfg, DispatchResolution{AgentKind: kind})
	if len(settings.Refusals) > 0 {
		log.Error("refinement agent settings refused",
			slog.String("kind", jobKindRefinement),
			slog.String("agent_kind", kind),
			slog.String("diagnostic", settings.Refusals[0].Message),
		)
		o.parkRefinement(ctx, issue, rec, "failed", []string{"The refinement agent settings were refused."}, log)
		return refinePlan{Action: refineStop}
	}
	settings = overlayRefineSettings(settings, gate.RefineAgent)
	tmpl := refinementTemplate(gate.RefineAgent.Prompt)
	now := time.Now().UTC().Format(time.RFC3339)
	if err := o.store.PutRefinement(ctx, storage.RefinementRecord{
		IssueID:   issue.ID,
		Status:    storage.RefinementStarted,
		UpdatedAt: now,
	}); err != nil {
		log.Warn("refinement record write failed, holding issue", slog.Any("error", err))
		return refinePlan{Action: refineHold}
	}
	if o.metrics != nil {
		o.metrics.IncRefinement("started")
	}
	posture := PostureReview
	provider, billingMode := gate.RefineAgent.Provider, gate.RefineAgent.BillingMode
	if kind == "" || kind == cfg.Agent.Kind {
		if provider == "" {
			provider = cfg.Agent.Provider
		}
		if billingMode == "" {
			billingMode = cfg.Agent.BillingMode
		}
	}
	return refinePlan{
		Action:      refineSession,
		AgentKind:   kind,
		Provider:    provider,
		BillingMode: billingMode,
		TemplateID:  refinementTemplateID,
		Adapter:     adapter,
		Settings:    settings,
		Override: &dispatchOverride{
			HasPosture:         true,
			Posture:            posture,
			EphemeralWorkspace: true,
			// gate.RefineAgent.MaxTurns is the agent CLI's internal tool-step
			// limit, passed through overlayRefineSettings (pt["max_turns"]).
			// Sortie's outer worker loop must run exactly one turn: a read-only
			// refinement session cannot write .sortie/status, so a higher limit
			// would send continuation turns after the answer was already given.
			MaxTurns:   1,
			Template:   tmpl,
			TemplateID: refinementTemplateID,
			Spec:       "",
		},
	}
}

// hasCodingRun reports whether the issue has at least one recorded agent
// session that was not a refinement pass. A ci_failed row records a CI
// verdict, a usage_limited row a run the provider refused before it
// produced output, and a provider_transient row a run that failed before
// its first turn; none of them is a coding session.
func (o *Orchestrator) hasCodingRun(ctx context.Context, issueID string) (bool, error) {
	const page = 25
	var before int64
	for {
		rows, err := o.store.QueryRunHistory(ctx, storage.RunHistoryFilter{IssueID: issueID, BeforeID: before, Limit: page})
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.JobKind == jobKindRefinement || row.Status == "ci_failed" || row.Status == "usage_limited" || row.Status == "provider_transient" {
				continue
			}
			return true, nil
		}
		if len(rows) < page {
			return false, nil
		}
		before = rows[len(rows)-1].ID
	}
}

func specOverride(spec string) *dispatchOverride {
	if strings.TrimSpace(spec) == "" {
		return nil
	}
	return &dispatchOverride{Spec: spec}
}

// refinementParked reports a pass that ended by parking the issue.
func refinementParked(status string) bool {
	switch status {
	case storage.RefinementParked, storage.RefinementOpenQuestion, storage.RefinementFailed:
		return true
	default:
		return false
	}
}

func parkLabelOf(gate config.ReadinessGate) string {
	if strings.TrimSpace(gate.ParkLabel) == "" {
		return config.DefaultParkLabel
	}
	return gate.ParkLabel
}

func hasLabel(labels []string, label string) bool {
	for _, got := range labels {
		if strings.EqualFold(strings.TrimSpace(got), label) {
			return true
		}
	}
	return false
}

func issueWithSpec(issue domain.Issue, spec string) domain.Issue {
	spec, _ = readiness.SanitizeSpec(spec)
	spec = strings.TrimSpace(spec)
	comments := issue.Comments
	found := false
	cloned := false
	for i, c := range comments {
		if !strings.Contains(c.Body, readiness.RefinedMarker) {
			continue
		}
		found = true
		cleaned, n := readiness.SanitizeSpec(c.Body)
		if n == 0 {
			continue
		}
		if !cloned {
			comments = slices.Clone(comments)
			cloned = true
		}
		comments[i].Body = cleaned
	}
	if !found && spec != "" {
		comments = append(slices.Clone(issue.Comments), domain.Comment{Body: spec})
		cloned = true
	}
	if cloned {
		issue.Comments = comments
	}
	return issue
}

func parkReason(rec storage.RefinementRecord) string {
	switch rec.Status {
	case storage.RefinementOpenQuestion:
		return "open_question"
	case storage.RefinementFailed:
		return "failed"
	default:
		return "not_ready"
	}
}

func parkDetail(rec storage.RefinementRecord, report readiness.Report) []string {
	if rec.Detail != "" && (rec.Status == storage.RefinementOpenQuestion || rec.Status == storage.RefinementFailed) {
		return splitDetail(rec.Detail)
	}
	var gaps []string
	for _, c := range report.Criteria {
		if c.Grade == readiness.GradePass || c.Gap == "" {
			continue
		}
		gaps = append(gaps, c.Gap)
	}
	if len(gaps) == 0 && rec.Detail != "" {
		return splitDetail(rec.Detail)
	}
	return gaps
}

func splitDetail(detail string) []string {
	var out []string
	for line := range strings.SplitSeq(detail, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (o *Orchestrator) parkRefinement(ctx context.Context, issue domain.Issue, rec storage.RefinementRecord, reason string, detail []string, log *slog.Logger) {
	if log == nil {
		log = logging.WithIssue(o.logger, issue.ID, issue.Identifier)
	}
	cfg := o.workflowManager.Config()
	label := parkLabelOf(cfg.Readiness.Gate)
	switch reason {
	case "open_question":
		rec.Status = storage.RefinementOpenQuestion
	case "failed":
		rec.Status = storage.RefinementFailed
	default:
		rec.Status = storage.RefinementParked
	}
	rec.IssueID = issue.ID
	rec.Detail = strings.Join(detail, "\n")
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := o.store.PutRefinement(ctx, rec); err != nil {
		log.Warn("refinement park record failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
	}
	body := readiness.RenderParkComment(label, reason, detail)
	if o.trackerAdapter != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readinessCommentTimeout)
		defer cancel()
		id, err := o.trackerAdapter.CommentIssue(cctx, issue.ID, body)
		if err != nil {
			log.Warn("refinement park comment failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
		} else if id != "" {
			if err := o.store.AddPostedComment(ctx, issue.ID, id); err != nil {
				log.Warn("refinement park comment record failed", slog.Any("error", err))
			}
		}
		if err := o.trackerAdapter.AddLabel(cctx, issue.ID, label); err != nil {
			log.Warn("refinement park label failed", slog.String("kind", jobKindRefinement), slog.String("label", label), slog.Any("error", err))
		}
	}
	if o.metrics != nil {
		o.metrics.IncRefinement(metricResult(reason))
	}
	log.Info("issue parked after refinement",
		slog.String("kind", jobKindRefinement),
		slog.String("reason", reason),
		slog.String("label", label),
	)
	o.publishRefinementPark(ctx, issue, parkNotifyReason(reason), label, detail, log)
}

func parkNotifyReason(reason string) string {
	switch reason {
	case domain.RefinementParkReasonOpenQuestion, domain.RefinementParkReasonFailed:
		return reason
	default:
		return domain.RefinementParkReasonNotReady
	}
}

func (o *Orchestrator) publishRefinementPark(ctx context.Context, issue domain.Issue, reason, label string, detail []string, log *slog.Logger) {
	if o.router == nil {
		return
	}
	delivery := o.router.Route(orchestratorNotification(domain.EventEscalationRefinementPark, "", domain.NotificationEnvelope{
		IssueID:    issue.ID,
		Identifier: issue.Identifier,
		DisplayID:  issue.DisplayID,
	}, domain.RefinementParkFacts{
		Reason:   reason,
		Label:    label,
		Detail:   slices.Clone(detail),
		IssueURL: issue.URL,
	}))
	deliverDetached(ctx, &o.state.TrackerOpsWg, delivery, log, nil)
}

// releaseRefinement records that a person removed the park label. The
// gate stops for this issue: later dispatches are the report-only
// readiness check and the lane agent, and no second pass starts.
func (o *Orchestrator) releaseRefinement(ctx context.Context, issue domain.Issue, rec storage.RefinementRecord, log *slog.Logger) {
	if log == nil {
		log = logging.WithIssue(o.logger, issue.ID, issue.Identifier)
	}
	rec.IssueID = issue.ID
	rec.Status = storage.RefinementReleased
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := o.store.PutRefinement(ctx, rec); err != nil {
		log.Warn("refinement release record failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
		return
	}
	if o.metrics != nil {
		o.metrics.IncRefinement("released")
	}
	log.Info("refinement park released",
		slog.String("kind", jobKindRefinement),
		slog.String("result", "released"),
	)
}

func metricResult(reason string) string {
	switch reason {
	case "open_question", "failed":
		return reason
	default:
		return "parked"
	}
}

// finishRefinement records the session's structured result. A failure, an
// open question, or a spec that is still not ready parks the issue. A spec
// that no longer triggers leaves the issue for the next lane dispatch.
func (o *Orchestrator) finishRefinement(ctx context.Context, done refinementExit) {
	log := logging.WithIssue(o.logger, done.Issue.ID, done.Issue.Identifier)
	defer func() {
		if rec := recover(); rec != nil {
			log.Error("refinement completion panicked", slog.Any("panic", rec))
		}
	}()
	rec, _, err := o.store.GetRefinement(ctx, done.Issue.ID)
	if err != nil {
		log.Warn("refinement record read failed after the session", slog.Any("error", err))
		rec = storage.RefinementRecord{IssueID: done.Issue.ID}
	}
	if done.ExitKind != WorkerExitNormal || strings.TrimSpace(done.Output) == "" {
		detail := "The refinement pass failed and will not be run again."
		if done.Err != nil {
			detail = done.Err.Error()
		}
		o.parkRefinement(ctx, done.Issue, rec, "failed", []string{detail}, log)
		return
	}
	parsed := readiness.ParseRefinement(done.Output)
	switch parsed.Outcome {
	case readiness.OutcomeQuestion:
		o.parkRefinement(ctx, done.Issue, rec, "open_question", parsed.Questions, log)
	case readiness.OutcomeSpec:
		spec := readiness.RenderSpecComment(o.sanitizeRefinementOutput(parsed.Spec, log))
		rec.IssueID = done.Issue.ID
		rec.Status = storage.RefinementRefined
		rec.Spec = spec
		rec.Detail = ""
		rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := o.store.PutRefinement(ctx, rec); err != nil {
			log.Warn("refined spec record failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
		}
		o.postSpec(ctx, done.Issue.ID, spec, log)
		cfg := o.workflowManager.Config()
		report, ok := noteIssueReadiness(ctx, readinessNote{
			Issue:   issueWithSpec(done.Issue, spec),
			Config:  cfg.Readiness,
			Tracker: o.trackerAdapter,
			Logger:  log,
			Metrics: o.metrics,
			WG:      &o.state.TrackerOpsWg,
			Posted:  o.readinessPosted,
			Scorer:  o.readinessScorer,
			Force:   true,
			Gated:   true,
		})
		if !ok {
			log.Warn("refined issue was not re-scored, leaving it for the next poll", slog.String("kind", jobKindRefinement))
			if o.metrics != nil {
				o.metrics.IncRefinement("refined")
			}
			return
		}
		if cfg.Readiness.Gate.Triggers(string(report.Verdict)) {
			o.parkRefinement(ctx, done.Issue, rec, "not_ready", parkDetail(rec, report), log)
			return
		}
		if o.metrics != nil {
			o.metrics.IncRefinement("refined")
		}
		log.Info("refined spec posted", slog.String("kind", jobKindRefinement), slog.String("verdict", string(report.Verdict)))
	default:
		o.parkRefinement(ctx, done.Issue, rec, "failed", []string{"The refinement pass did not return a spec or an open question."}, log)
	}
}

func (o *Orchestrator) postSpec(ctx context.Context, issueID, body string, log *slog.Logger) {
	if o.trackerAdapter == nil {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readinessCommentTimeout)
	defer cancel()
	if _, err := o.trackerAdapter.CommentIssue(cctx, issueID, body); err != nil {
		log.Warn("refined spec comment failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
	}
}

// refineClaudeToolPolicy is the tool policy forced on a claude-code
// refinement session, over whatever the lane configured. The lane usually
// runs with permission_mode bypassPermissions, where an allowed-tools list
// grants nothing and restricts nothing, so the policy relies on three things
// that do restrict:
//
//   - tools is the whole set of built-in tools the session has, an
//     allowlist: read, search, and list files. Nothing else exists for it.
//   - strict_mcp_config stops the CLI loading any MCP server from the
//     user's own settings, which tools does not cover; and
//   - disallowed_tools removes, by bare name, every tool that edits a file,
//     runs a command, starts a sub-agent, or reaches the network, so a tool
//     added to the allowlist by mistake still cannot be used.
//
// The network tools are out because a session that can read the checkout
// and fetch a URL can carry a file out in the request, and a refined spec
// has no need of either.
var refineClaudeToolPolicy = map[string]any{
	"tools":             "Read,Grep,Glob",
	"strict_mcp_config": true,
	"allowed_tools":     "Read Grep Glob",
	"disallowed_tools":  "Bash BashOutput KillShell Write Edit MultiEdit NotebookEdit TodoWrite Task Agent WebFetch WebSearch SlashCommand",
}

// refineCheckoutOutcome populates the refinement scratch directory with a
// read-only working copy of the repository and returns what happened:
// ready, empty, failed, disabled, no_after_create_hook, or
// remote_host_unsupported. Every outcome but ready leaves the session with
// an empty directory, and the prompt tells it what to do then, so a
// failed checkout never fails the one refinement pass.
func refineCheckoutOutcome(ctx context.Context, cfg config.ServiceConfig, issue domain.Issue, attempt int, sshHost, ruleName, path string, logger *slog.Logger) string {
	switch {
	case !cfg.Readiness.Gate.RefineCheckout:
		return "disabled"
	case strings.TrimSpace(cfg.Hooks.AfterCreate) == "":
		return "no_after_create_hook"
	case strings.TrimSpace(sshHost) != "":
		return "remote_host_unsupported"
	}
	err := workspace.PopulateRefineScratch(ctx, workspace.RefineCheckoutParams{
		Path:       path,
		IssueID:    issue.ID,
		Identifier: issue.Identifier,
		Attempt:    attempt,
		RuleName:   ruleName,
		Script:     cfg.Hooks.AfterCreate,
		TimeoutMS:  cfg.Hooks.TimeoutMS,
		Logger:     logger,
	})
	if err != nil {
		logger.Warn("refinement checkout failed, the session runs without one",
			slog.String("kind", jobKindRefinement), slog.Any("error", err))
		return "failed"
	}
	if !workspace.HasCheckout(path) {
		return "empty"
	}
	return "ready"
}

func overlayRefineSettings(base AttemptSettings, agent config.RefineAgentConfig) AttemptSettings {
	settings := base.Settings
	pt := maps.Clone(settings.Passthrough)
	if pt == nil {
		pt = map[string]any{}
	}
	if agent.Model != "" {
		pt["model"] = agent.Model
		settings.Model = agent.Model
	}
	if agent.MaxTurns > 0 {
		pt["max_turns"] = agent.MaxTurns
	}
	if agent.MaxCostUSD > 0 {
		pt["max_budget_usd"] = agent.MaxCostUSD
	}
	// A non-nil list replaces the kind's launch arguments whole. The
	// elements stay []any, which is the shape the settings check reads.
	// The model is not copied into the list: on agent-client-protocol the
	// model is the session option the runtime must confirm, and args are
	// only the launch. Writing the model into both would make the two
	// disagree and fail that confirmation.
	if agent.Args != nil {
		args := make([]any, len(agent.Args))
		for i, arg := range agent.Args {
			args[i] = arg
		}
		pt["args"] = args
	}
	switch agent.Kind {
	case "claude-code":
		maps.Copy(pt, refineClaudeToolPolicy)
		// The session has no Sortie tool server (the worker skips it), and an
		// operator MCP config would bring its own tools back.
		delete(pt, "mcp_config")
	case "agent-client-protocol":
		pt["permissions"] = "deny-all"
		delete(pt, "mcp_config")
	}
	settings.Passthrough = pt
	settings.RuleName = ""
	base.Settings = settings
	return base
}

func appendRefinedSpec(promptText, spec string) string {
	spec, _ = readiness.SanitizeSpec(spec)
	if strings.TrimSpace(spec) == "" || strings.Contains(promptText, readiness.RefinedMarker) {
		return promptText
	}
	return promptText + "\n\n" + spec
}

// sanitizeRefinementOutput removes branch-history instructions before the
// spec is posted, stored, or re-scored. A clean spec is returned unchanged
// and logs nothing.
func (o *Orchestrator) sanitizeRefinementOutput(spec string, log *slog.Logger) string {
	cleaned, n := readiness.SanitizeSpec(spec)
	if n == 0 {
		return cleaned
	}
	if log != nil {
		log.Info("refinement output sanitized",
			slog.String("kind", jobKindRefinement),
			slog.Int("count", n),
		)
	}
	if o.metrics != nil {
		o.metrics.IncRefinementSanitized(n)
	}
	return cleaned
}

const refinementPromptBody = `You turn a tracker issue into a spec a builder can implement without guessing. You do not write code, open pull requests, or push. The refined spec must not tell the builder how to manage branches or history. Do not tell it to rebase, force-push, reset, squash, or rewrite history. When the work needs the latest base, say to merge origin/{{ .base_branch }} into the branch.

Issue: {{ .issue.title }}

{{ .issue.description }}

Your working directory holds a read-only checkout of the repository, cut from the default branch. You can search and read it with the read-only tools this session provides. You cannot edit files, run commands, or reach the network, so do not try. If the working directory turns out to be empty or lacks the files you need, the checkout failed: say so, and do not describe code you have not read. You have a limited number of turns, so search first, read only the files that matter, and write your answer before you run out.

Use the checkout to ground the spec. Verify that every path, function, and type you name exists. Find the existing behaviour in the touched code that must stay intact. Find the production entry point that new tests must exercise.

First decide whether the design is settled. A well-formatted issue is not necessarily a settled one.

- If the issue is an open-ended investigation (investigate, diagnose, find the root cause, figure out why) or its fix approach is not decided yet, read the relevant code and specify the concrete, minimal design yourself: name the change, the files, and the functions it touches, so the builder implements it and does not invent architecture.
- If the root cause or the design choice cannot be settled from the issue and the code, because it is a genuine product or architecture choice, needs a diagnosis-first pass that has to run the code, needs a human decision, or needs a stronger implementer, write OPEN_QUESTION and say exactly what must be found out or chosen. Do not send an open-ended brief to the builder, and do not guess.

Write exactly one of these two shapes, and nothing else.

REFINED_SPEC
## Acceptance criteria
- one outcome that can be checked

## Files and areas
- the files or areas the work touches, as paths you verified exist

## Invariants to preserve
- existing behaviour in the touched code that must stay intact, such as lifecycle hooks, timeouts, cleanup and ownership of resources, and error paths; name the functions or types you found

## Production test entry point
- the public entry point the new tests must exercise, such as a manager, executor, or handler method that production code calls; do not test only internal helpers or test-only hooks

## Non-goals / keep it minimal
- what the builder must not refactor, add, or over-engineer, such as extra retries, wrappers, configuration, or unrelated abstractions

## Test plan
- only commands that run in a normal local check of this repository, such as its test runner, its static checks, or its own make targets, with the package or test name
- acceptance criteria and this test plan must never depend on a shared runner, a production host, or any environment the local check cannot reach
- if a check can only run on a shared runner or in production, list it under a separate heading, ## Post-merge checks (informational), and keep it out of the acceptance criteria and the test plan

OPEN_QUESTION
- one question, when the design or root cause cannot be settled from the issue and the code, or a genuine product or design choice is unresolved

Write the spec as settled instructions. It is scored again after you answer, and the words TBD, TODO, FIXME, unclear, and decide, or question marks, count as open questions. If the issue text and the code are enough to fill every section, write REFINED_SPEC. Otherwise write OPEN_QUESTION and do not guess.`

// refinementRenderOptions supplies base_branch to the refinement prompt.
// Other templates do not receive the key.
func refinementRenderOptions(cfg config.ServiceConfig, templateID string) []prompt.RenderOption {
	if templateID != refinementTemplateID {
		return nil
	}
	branch := strings.TrimSpace(cfg.Readiness.Gate.BaseBranch)
	if branch == "" {
		branch = config.DefaultBaseBranch
	}
	return []prompt.RenderOption{prompt.WithBaseBranch(branch)}
}

func refinementTemplate(body string) *prompt.Template {
	source := "refinement"
	if strings.TrimSpace(body) == "" {
		body = refinementPromptBody
	} else {
		source = "readiness.gate.refine_agent.prompt"
	}
	tmpl, err := prompt.Parse(body, source, 0)
	if err != nil {
		panic("refinement prompt: " + err.Error())
	}
	return tmpl
}
