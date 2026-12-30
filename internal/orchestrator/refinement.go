package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	"github.com/sortie-ai/sortie/internal/registry"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/workspace"
)

// jobKindRefinement is the run_history job_kind and the log field of a
// refinement session. Every other run leaves the kind empty.
const jobKindRefinement = "refinement"

// refinementTemplateID is the template key of the built-in refinement
// prompt. It is not a workflow template.
const refinementTemplateID = "sortie-refinement"

// specEvalTemplateID is the template key of the built-in spec_eval
// prompt. It is not a workflow template.
const specEvalTemplateID = "sortie-spec-eval"

// isRefinementJobKind reports whether a run job kind marks any
// readiness pipeline session, legacy refinement included.
func isRefinementJobKind(kind string) bool {
	return storage.IsRefinementJobKind(kind)
}

// stageJobKind returns the run_history job_kind of one stage run.
func stageJobKind(stage config.ReadinessStageConfig) string {
	if stage.Kind == config.StageKindSpecEval {
		return storage.SpecEvalJobKind
	}
	return storage.SpecRefineJobKind
}

// ReadinessStageResult is one completed readiness stage, handed to
// [Orchestrator.OnStageResult] and the "readiness stage finished"
// structured log. StageKind is "spec_eval" or "spec_refine" and
// StageName is the stage's configured name, so stage telemetry can
// attribute tokens and cost per stage without touching pipeline
// control flow.
type ReadinessStageResult struct {
	IssueID          string
	Identifier       string
	StageName        string
	StageKind        string
	AgentKind        string
	Model            string
	Provider         string
	Effort           string
	Verdict          string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostUSD          *float64
	CostStatus       string
	Duration         time.Duration
	ExitKind         WorkerExitKind
	Err              error
}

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

// targetBranchPlan is one dispatch's frozen target-branch resolution.
// Planning resolves it once from the configuration snapshot in force
// at dispatch; execution reads the frozen copy, so a hot reload
// between planning and the worker starting cannot change the branch
// (or consume the refinement pass) mid-dispatch.
type targetBranchPlan struct {
	Branch     string
	Declared   bool
	Configured string
	// Enforced reports whether the issue-body setting was on at
	// dispatch. Only then is the branch resolved from the body,
	// recorded in the workspace, and enforced against the record.
	Enforced bool
	// Err is the declaration error when the body declares an invalid
	// or ambiguous branch. Planning holds on it; a worker that still
	// runs (a dispatch that bypassed planning) reports a typed hold.
	Err error
}

type targetBranchPlanKey struct{}

func withTargetBranchPlan(ctx context.Context, plan targetBranchPlan) context.Context {
	return context.WithValue(ctx, targetBranchPlanKey{}, plan)
}

func targetBranchPlanFrom(ctx context.Context) (targetBranchPlan, bool) {
	plan, ok := ctx.Value(targetBranchPlanKey{}).(targetBranchPlan)
	return plan, ok
}

// resolveTargetBranchPlan resolves the target branch from one gate
// configuration snapshot.
// logTargetBranchHold logs a held target-branch declaration once per
// issue and error kind until the declaration changes.
func (o *Orchestrator) logTargetBranchHold(log *slog.Logger, issue domain.Issue, kind string) {
	sum := sha256.Sum256([]byte(issue.Description))
	fingerprint := hex.EncodeToString(sum[:])[:16] + "|" + kind
	if o.targetBranchHoldLogged[issue.ID] == fingerprint {
		return
	}
	if o.targetBranchHoldLogged == nil {
		o.targetBranchHoldLogged = make(map[string]string)
	}
	o.targetBranchHoldLogged[issue.ID] = fingerprint
	log.Warn("target branch declaration invalid, holding issue",
		slog.String("kind", jobKindRefinement),
		slog.String("error_kind", kind),
	)
}

// clearTargetBranchHold forgets the logged hold fingerprint for an
// issue whose declaration resolves again.
func (o *Orchestrator) clearTargetBranchHold(issueID string) {
	delete(o.targetBranchHoldLogged, issueID)
}

// refineCheckoutHeld reports the hold deadline for an issue whose
// declared-branch refinement checkout failed recently.
func (o *Orchestrator) refineCheckoutHeld(issueID string) (time.Time, bool) {
	until, ok := o.refineCheckoutHoldUntil[issueID]
	if !ok || !time.Now().Before(until) {
		return time.Time{}, false
	}
	return until, true
}

// restoreRefinementSnapshot puts the refinement record back to the
// snapshot planning read before this dispatch marked a stage started,
// so a dispatch that never started a session consumes no pass. It
// returns the restored record, or a bare record for the issue when no
// record predated the dispatch.
func (o *Orchestrator) restoreRefinementSnapshot(ctx context.Context, entry *RunningEntry) storage.RefinementRecord {
	log := logging.WithIssue(o.logger, entry.Issue.ID, entry.Issue.Identifier)
	if entry.RefinementSnapshotFound && entry.RefinementSnapshot != nil {
		if err := o.store.PutRefinement(ctx, *entry.RefinementSnapshot); err != nil {
			log.Warn("refinement record restore failed after checkout failure", slog.String("kind", jobKindRefinement), slog.Any("error", err))
		}
		return *entry.RefinementSnapshot
	}
	if err := o.store.DeleteRefinement(ctx, entry.Issue.ID); err != nil {
		log.Warn("refinement record restore failed after checkout failure", slog.String("kind", jobKindRefinement), slog.Any("error", err))
	}
	return storage.RefinementRecord{IssueID: entry.Issue.ID}
}

// abortRefinementCheckout restores the pre-dispatch refinement record
// after a dispatch cancelled during its checkout hook or backoff. No
// pass is consumed, nothing is parked, and the next poll dispatches
// the stage again.
func (o *Orchestrator) abortRefinementCheckout(ctx context.Context, entry *RunningEntry) {
	o.restoreRefinementSnapshot(context.WithoutCancel(ctx), entry)
}

// parkRefinementCheckoutFailure restores the pre-dispatch refinement
// record and parks the issue with the infrastructure reason
// checkout_failed after the checkout's bounded retries ran out before
// any session started. No stage is recorded complete, so removing
// the park label retries the same stage; earlier completed stages
// ride the restored record. The detail carries no hook output: the
// outcome and attempt count only, with the hook's own output left in
// the logs.
func (o *Orchestrator) parkRefinementCheckoutFailure(ctx context.Context, entry *RunningEntry, outcome string, attempts int) {
	log := logging.WithIssue(o.logger, entry.Issue.ID, entry.Issue.Identifier)
	rec := o.restoreRefinementSnapshot(context.WithoutCancel(ctx), entry)
	detail := []string{
		fmt.Sprintf("Refinement checkout failed (outcome: %s, attempts: %d); no refinement session ran.", outcome, attempts),
		"Fix the after_create hook, or disable this stage's checkout, then remove the park label to retry the same refinement stage.",
	}
	o.parkRefinement(ctx, entry.Issue, rec, "checkout_failed", detail, log)
}

// holdRefinementCheckout restores the pre-dispatch refinement record
// after a declared-branch checkout failure and holds the issue with a
// bounded backoff, so the scratch clone does not rerun on every poll.
func (o *Orchestrator) holdRefinementCheckout(ctx context.Context, entry *RunningEntry) {
	log := logging.WithIssue(o.logger, entry.Issue.ID, entry.Issue.Identifier)
	o.restoreRefinementSnapshot(context.WithoutCancel(ctx), entry)
	if o.refineCheckoutHoldUntil == nil {
		o.refineCheckoutHoldUntil = make(map[string]time.Time)
		o.refineCheckoutHoldCount = make(map[string]int)
		o.refineCheckoutHoldFP = make(map[string]string)
	}
	o.refineCheckoutHoldCount[entry.Issue.ID]++
	delay := computeBackoffDelay(o.refineCheckoutHoldCount[entry.Issue.ID], o.workflowManager.Config().Agent.MaxRetryBackoffMS)
	o.refineCheckoutHoldUntil[entry.Issue.ID] = time.Now().Add(time.Duration(delay) * time.Millisecond)
	o.refineCheckoutHoldFP[entry.Issue.ID] = declarationFingerprint(entry.Issue.Description, entry.TargetBranch)
	log.Warn("refinement checkout failed for the declared target branch, holding issue", slog.String("kind", jobKindRefinement))
}

// declarationFingerprint identifies one issue body's declaration for
// backoff invalidation: editing or removing the declaration changes
// it, so the next poll tries the new declaration instead of waiting
// out the old one's backoff.
func declarationFingerprint(description, branch string) string {
	sum := sha256.Sum256([]byte(description))
	return hex.EncodeToString(sum[:])[:16] + "|" + branch
}

// clearRefineCheckoutHold drops the checkout backoff for an issue.
// It runs only after a successful checkout, when the declaration
// changes, or when the issue leaves the candidate set; planning a
// dispatch never clears it, so repeated failures keep growing it.
func (o *Orchestrator) clearRefineCheckoutHold(issueID string) {
	delete(o.refineCheckoutHoldUntil, issueID)
	delete(o.refineCheckoutHoldCount, issueID)
	delete(o.refineCheckoutHoldFP, issueID)
}

// pruneRefineCheckoutHolds drops backoff state for issues outside
// the current candidate set, so the hold maps stay bounded by the
// issues Sortie is actively considering.
func (o *Orchestrator) pruneRefineCheckoutHolds(candidates []domain.Issue) {
	if len(o.refineCheckoutHoldUntil) == 0 {
		return
	}
	active := make(map[string]struct{}, len(candidates))
	for _, issue := range candidates {
		active[issue.ID] = struct{}{}
	}
	for issueID := range o.refineCheckoutHoldUntil {
		if _, ok := active[issueID]; !ok {
			o.clearRefineCheckoutHold(issueID)
		}
	}
}

func resolveTargetBranchPlan(gate config.ReadinessGate, issue domain.Issue) targetBranchPlan {
	configured := strings.TrimSpace(gate.BaseBranch)
	if configured == "" {
		configured = config.DefaultBaseBranch
	}
	plan := targetBranchPlan{Configured: configured, Enforced: gate.TargetBranchFromIssueBody}
	if !plan.Enforced {
		plan.Branch = configured
		return plan
	}
	resolution, err := domain.ResolveTargetBranch(issue, configured, true)
	if err != nil {
		plan.Err = err
		return plan
	}
	plan.Branch = resolution.Branch
	plan.Declared = resolution.Declared
	return plan
}

// refinePlan is the gate's decision for one issue that is about to dispatch.
type refinePlan struct {
	Action refineAction
	// Issue is the issue as the plan resolved it, blocker list
	// included when a dispatch-time read ran. Empty for plans that
	// did not resolve one.
	Issue domain.Issue
	// BlockerReadErr is the dispatch-time blocker read failure, when
	// one stopped this dispatch before it started.
	BlockerReadErr error
	AgentKind      string
	TemplateID     string
	Adapter        domain.AgentAdapter
	Settings       AttemptSettings
	Override       *dispatchOverride
	// Provider and BillingMode are the stage's configured telemetry
	// labels, frozen onto the entry at dispatch.
	Provider    string
	BillingMode string
	// Stage is the pipeline stage this plan dispatches.
	Stage config.ReadinessStageConfig
	// TargetBranchPlan is the dispatch's frozen target-branch
	// resolution; the dispatch site carries it to the worker in the
	// dispatch context and onto the running entry.
	TargetBranchPlan targetBranchPlan
	// RefinementSnapshot is the refinement record as read before this
	// plan marked a stage started. A declared-branch checkout failure
	// restores it so the pass is not consumed; nil with
	// RefinementSnapshotFound false means no record predated the
	// dispatch.
	RefinementSnapshot      *storage.RefinementRecord
	RefinementSnapshotFound bool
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
	// TurnTimeoutMS, when positive, bounds this dispatch's turns
	// instead of agent.turn_timeout_ms.
	TurnTimeoutMS int
	// Readiness supplies the readiness template variable of a stage
	// prompt; nil leaves the empty default.
	Readiness *prompt.ReadinessContext
	// Checkout, when set, overrides the gate's refine_checkout for
	// this stage's scratch checkout.
	Checkout *bool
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
	// StageName and StageKind identify the pipeline stage that ran;
	// StageKind is the stage kind ("spec_eval" or "spec_refine"),
	// empty only for a legacy refinement dispatch.
	StageName string
	StageKind string
	// AgentKind, Model, and Effort are the stage's configured agent.
	AgentKind string
	Model     string
	Effort    string
	// TargetBranch is the target branch resolved at planning time
	// for this dispatch; empty on paths that did not resolve one.
	TargetBranch string
	// Provider is the resolved stage telemetry provider label.
	Provider string
	// CostUSD and CostStatus are the run's recorded cost, when priced.
	CostUSD    *float64
	CostStatus string
	// Token totals and wall-clock duration of the stage session.
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Duration         time.Duration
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
func (o *Orchestrator) planRefinement(ctx context.Context, issue domain.Issue, resolution DispatchResolution, cfg config.ServiceConfig, log *slog.Logger) (plan refinePlan) {
	if log == nil {
		log = logging.WithIssue(o.logger, issue.ID, issue.Identifier)
	}
	// Resolve the target branch once, from this configuration
	// snapshot. The result rides the returned plan to the dispatch
	// site and into the worker, so execution never re-resolves from a
	// reloaded configuration.
	tbPlan := resolveTargetBranchPlan(cfg.Readiness.Gate, issue)
	var snapshot *storage.RefinementRecord
	snapshotFound := false
	defer func() {
		plan.TargetBranchPlan = tbPlan
		if snapshot != nil {
			plan.RefinementSnapshot = snapshot
			plan.RefinementSnapshotFound = snapshotFound
		}
	}()
	// A malformed target-branch declaration fails closed before any
	// hook or session and consumes no refinement pass, whether or not
	// the gate applies to this lane.
	if tbPlan.Err != nil {
		o.logTargetBranchHold(log, issue, domain.TargetBranchErrorKind(tbPlan.Err))
		return refinePlan{Action: refineHold}
	}
	o.clearTargetBranchHold(issue.ID)
	if !gateApplies(cfg, resolution) {
		return refinePlan{Action: refineNone}
	}
	gate := cfg.Readiness.Gate
	rec, found, err := o.store.GetRefinement(ctx, issue.ID)
	if err != nil {
		log.Warn("refinement record read failed, holding issue", slog.Any("error", err))
		return refinePlan{Action: refineHold}
	}
	label := parkLabelOf(gate)
	// A parked record whose label was never confirmed applied is not
	// a person removing the label. Hold the issue and retry the label
	// alone: no checkout reruns and no second park comment posts,
	// however many polls the tracker refuses the label for. Once the
	// label is present (applied by the retry, or applied despite an
	// earlier error), the marker is rewritten away and the ordinary
	// label-present hold applies from the next poll on.
	if found {
		if base, pending := storage.LabelPendingStatus(rec.Status); pending && refinementParked(base) {
			o.retryPendingParkLabel(ctx, issue, rec, base, label, log)
			return refinePlan{Action: refineHold}
		}
	}
	// A checkout_failed park consumes no pass: removing the park
	// label retries the same stage instead of releasing the gate.
	// Normalize the record back to its pre-dispatch shape first:
	// deleted when no stage ever completed, in_progress with its
	// completed stages and spec otherwise, so planning below sees
	// an ordinary unstarted stage. The snapshot taken after this
	// normalization is the state a later checkout abort restores.
	if found && rec.Status == storage.RefinementCheckoutFailed && !hasLabel(issue.Labels, label) {
		if len(rec.CompletedStages) == 0 && strings.TrimSpace(rec.Spec) == "" {
			if err := o.store.DeleteRefinement(ctx, issue.ID); err != nil {
				log.Warn("checkout-failed refinement record delete failed, holding issue", slog.Any("error", err))
				return refinePlan{Action: refineHold}
			}
			rec = storage.RefinementRecord{IssueID: issue.ID}
			found = false
		} else {
			rec.Status = storage.RefinementInProgress
			rec.Detail = ""
			if err := o.store.PutRefinement(ctx, rec); err != nil {
				log.Warn("checkout-failed refinement record reset failed, holding issue", slog.Any("error", err))
				return refinePlan{Action: refineHold}
			}
		}
	}
	{
		snap := rec
		snapshot = &snap
		snapshotFound = found
	}
	if found && rec.Status == storage.RefinementStarted {
		log.Warn("refinement pass did not finish, parking issue", slog.String("kind", jobKindRefinement))
		o.parkRefinement(ctx, issue, rec, "failed", []string{"The refinement pass did not finish and will not be run again."}, log)
		return refinePlan{Action: refineStop}
	}
	if found && rec.Status == storage.RefinementReleased {
		return refinePlan{Action: refineNone}
	}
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

	// An edited or removed declaration invalidates a checkout
	// backoff taken for the previous declaration, so the new one is
	// tried on this poll.
	if fp, held := o.refineCheckoutHoldFP[issue.ID]; held && fp != declarationFingerprint(issue.Description, tbPlan.Branch) {
		o.clearRefineCheckoutHold(issue.ID)
	}
	// A declared-branch checkout failure holds the issue with a
	// bounded backoff (set when the failed attempt exited) so the
	// scratch clone does not rerun on every poll. The hold precedes
	// scoring, so neither a refinement nor a lane session starts.
	if until, held := o.refineCheckoutHeld(issue.ID); held {
		log.Info("refinement held by checkout backoff",
			slog.String("kind", jobKindRefinement),
			slog.Time("hold_until", until),
		)
		return refinePlan{Action: refineHold}
	}

	scored := issueWithSpec(issue, rec.Spec, tbPlan.Branch)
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
	// A finished single legacy pass keeps its old meaning: a triggering
	// re-score parks, anything else dispatches the lane with the spec.
	if found && rec.Status == storage.RefinementRefined && len(rec.CompletedStages) == 0 {
		if triggers {
			o.parkRefinement(ctx, issue, rec, parkReason(rec), parkDetail(rec, report), log)
			return refinePlan{Action: refineStop}
		}
		return refinePlan{Action: refineLane, Override: specOverride(rec.Spec)}
	}
	stage, hasNext := nextEligibleStage(gate.EffectiveStages(), rec.CompletedStages, report, issue.Labels)
	if !hasNext {
		if found && (rec.Status == storage.RefinementInProgress || rec.Status == storage.RefinementRefined) {
			// The pipeline ran to completion between dispatches.
			if triggers {
				o.parkRefinement(ctx, issue, rec, "not_ready", parkDetail(rec, report), log)
				return refinePlan{Action: refineStop}
			}
			return refinePlan{Action: refineLane, Override: specOverride(rec.Spec)}
		}
		if found {
			if triggers {
				o.parkRefinement(ctx, issue, rec, parkReason(rec), parkDetail(rec, report), log)
				return refinePlan{Action: refineStop}
			}
			return refinePlan{Action: refineLane, Override: specOverride(rec.Spec)}
		}
		if triggers {
			o.parkRefinement(ctx, issue, rec, "not_ready", parkDetail(rec, report), log)
			return refinePlan{Action: refineStop}
		}
		return refinePlan{Action: refineLane}
	}
	return o.planStageDispatch(ctx, issue, rec, stage, report, cfg, log)
}

// planStageDispatch prepares one readiness stage session.
func (o *Orchestrator) planStageDispatch(ctx context.Context, issue domain.Issue, rec storage.RefinementRecord, stage config.ReadinessStageConfig, report readiness.Report, cfg config.ServiceConfig, log *slog.Logger) refinePlan {
	kind := strings.TrimSpace(stage.Agent.Kind)
	adapter, adapterErr := o.agentAdapterByKind(kind)
	if adapterErr != nil {
		log.Error("refinement agent unavailable",
			slog.String("kind", stageJobKind(stage)),
			slog.String("stage_name", stage.Name),
			slog.String("stage_kind", stage.Kind),
			slog.String("agent_kind", kind),
			slog.Any("error", adapterErr),
		)
		o.parkRefinement(ctx, issue, rec, "failed", []string{"The refinement agent is not available."}, log)
		return refinePlan{Action: refineStop}
	}
	settings := o.resolveAttemptSettings(cfg, DispatchResolution{AgentKind: kind})
	if len(settings.Refusals) > 0 {
		log.Error("refinement agent settings refused",
			slog.String("kind", stageJobKind(stage)),
			slog.String("stage_name", stage.Name),
			slog.String("stage_kind", stage.Kind),
			slog.String("agent_kind", kind),
			slog.String("diagnostic", settings.Refusals[0].Message),
		)
		o.parkRefinement(ctx, issue, rec, "failed", []string{"The refinement agent settings were refused."}, log)
		return refinePlan{Action: refineStop}
	}
	settings = overlayStageSettings(settings, stage)
	tmpl := stageTemplate(stage)
	templateID := refinementTemplateID
	if stage.Kind == config.StageKindSpecEval {
		templateID = specEvalTemplateID
	}
	readinessCtx := buildReadinessContext(report, rec, stage, resolvedTargetBranchOrConfigured(cfg, issue))
	resolvedIssue, readErr := o.resolveIssueBlockersForDispatch(ctx, issue, tmpl)
	if readErr != nil {
		return refinePlan{Action: refineHold, Issue: resolvedIssue, BlockerReadErr: readErr}
	}
	issue = resolvedIssue
	rec.IssueID = issue.ID
	rec.Status = storage.RefinementStarted
	rec.CurrentStage = stage.Name
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := o.store.PutRefinement(ctx, rec); err != nil {
		log.Warn("refinement record write failed, holding issue", slog.Any("error", err))
		return refinePlan{Action: refineHold}
	}
	if o.metrics != nil {
		o.metrics.IncRefinement("started")
	}
	provider, billingMode := stage.Agent.Provider, stage.Agent.BillingMode
	if provider == "" || billingMode == "" {
		inheritedProvider, inheritedBillingMode := inheritConfiguredTelemetry(kind, cfg.Agent.Kind, cfg.Agent.Provider, cfg.Agent.BillingMode)
		if kind == "" {
			inheritedProvider, inheritedBillingMode = cfg.Agent.Provider, cfg.Agent.BillingMode
		}
		if provider == "" {
			provider = inheritedProvider
		}
		if billingMode == "" {
			billingMode = inheritedBillingMode
		}
	}
	log.Info("readiness stage started",
		slog.String("kind", stageJobKind(stage)),
		slog.String("stage_name", stage.Name),
		slog.String("stage_kind", stage.Kind),
		slog.String("agent_kind", kind),
		slog.String("model", settings.Settings.Model),
		slog.String("effort", settings.Settings.Effort),
		slog.String("provider", provider),
		slog.String("billing_mode", billingMode),
	)
	return refinePlan{
		Action:      refineSession,
		Issue:       issue,
		AgentKind:   kind,
		Provider:    provider,
		BillingMode: billingMode,
		TemplateID:  templateID,
		Adapter:     adapter,
		Settings:    settings,
		Stage:       stage,
		Override: &dispatchOverride{
			HasPosture:         true,
			Posture:            PostureReview,
			EphemeralWorkspace: true,
			// The stage's MaxTurns is the agent CLI's internal tool-step
			// limit, passed through overlayStageSettings (pt["max_turns"]).
			// Sortie's outer worker loop must run exactly one turn: a read-only
			// stage session cannot write .sortie/status, so a higher limit
			// would send continuation turns after the answer was already given.
			MaxTurns:      1,
			Template:      tmpl,
			TemplateID:    templateID,
			Spec:          "",
			TurnTimeoutMS: stage.TurnTimeoutMS,
			Readiness:     &readinessCtx,
			Checkout:      stage.Checkout,
		},
	}
}

// nextEligibleStage finds the first enabled stage after the last
// completed one whose when conditions match. Completed stages are
// never revisited, so the pipeline stays ordered.
func nextEligibleStage(stages []config.ReadinessStageConfig, completed []storage.CompletedStage, report readiness.Report, labels []string) (config.ReadinessStageConfig, bool) {
	done := make(map[string]storage.CompletedStage, len(completed))
	start := 0
	for _, c := range completed {
		done[c.Name] = c
	}
	if len(completed) > 0 {
		lastName := completed[len(completed)-1].Name
		for i, stage := range stages {
			if stage.Name == lastName {
				start = i + 1
				break
			}
		}
	}
	for i := start; i < len(stages); i++ {
		stage := stages[i]
		if !stage.Enabled {
			continue
		}
		if _, ok := done[stage.Name]; ok {
			continue
		}
		if stageWhenMatches(stage.When, report, labels, completed, done) {
			return stage, true
		}
	}
	return config.ReadinessStageConfig{}, false
}

func stageWhenMatches(when config.StageConditions, report readiness.Report, labels []string, completed []storage.CompletedStage, done map[string]storage.CompletedStage) bool {
	if len(when.LabelsAny) > 0 && !anyLabelMatches(labels, when.LabelsAny) {
		return false
	}
	if len(when.LabelsNone) > 0 && anyLabelMatches(labels, when.LabelsNone) {
		return false
	}
	if len(when.RiskTiers) > 0 && !riskTierMatches(labels, when.RiskTiers) {
		return false
	}
	if when.ScoreBelow != nil && !(report.Score < *when.ScoreBelow) {
		return false
	}
	if len(when.DeterministicVerdicts) > 0 && !containsFold(when.DeterministicVerdicts, string(report.Verdict)) {
		return false
	}
	if len(when.FailedCriteriaAny) > 0 && !failedCriteriaMatches(when.FailedCriteriaAny, report) {
		return false
	}
	if when.PriorStage != "" {
		prior, ok := done[when.PriorStage]
		if !ok {
			return false
		}
		if len(when.PriorVerdicts) > 0 && !containsFold(when.PriorVerdicts, prior.Verdict) {
			return false
		}
		return true
	}
	if len(when.PriorVerdicts) > 0 {
		if len(completed) == 0 {
			return false
		}
		if !containsFold(when.PriorVerdicts, completed[len(completed)-1].Verdict) {
			return false
		}
	}
	return true
}

func anyLabelMatches(labels, wanted []string) bool {
	for _, label := range labels {
		for _, want := range wanted {
			if strings.EqualFold(strings.TrimSpace(label), strings.TrimSpace(want)) {
				return true
			}
		}
	}
	return false
}

func riskTierMatches(labels, tiers []string) bool {
	for _, label := range labels {
		normalized := strings.ToLower(strings.TrimSpace(label))
		for _, tier := range tiers {
			t := strings.ToLower(strings.TrimSpace(tier))
			if normalized == t || normalized == "risk:"+t {
				return true
			}
		}
	}
	return false
}

func failedCriteriaMatches(ids []string, report readiness.Report) bool {
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "design_unsettled" {
			if report.DesignUnsettled {
				return true
			}
			continue
		}
		for _, c := range report.Criteria {
			if strings.EqualFold(c.ID, id) && c.Grade != readiness.GradePass {
				return true
			}
		}
	}
	return false
}

func containsFold(list []string, value string) bool {
	for _, item := range list {
		if strings.EqualFold(item, value) {
			return true
		}
	}
	return false
}

// buildReadinessContext assembles the template context one stage runs
// with: the deterministic report, prior stage verdicts and gaps, and
// the latest refined spec body.
func buildReadinessContext(report readiness.Report, rec storage.RefinementRecord, stage config.ReadinessStageConfig, branch string) prompt.ReadinessContext {
	criteria := make([]prompt.ReadinessCriterion, 0, len(report.Criteria))
	for _, c := range report.Criteria {
		criteria = append(criteria, prompt.ReadinessCriterion{
			ID: c.ID, Name: c.Name, Grade: string(c.Grade), Reason: c.Reason, Gap: c.Gap,
		})
	}
	prior := make([]prompt.ReadinessPriorStage, 0, len(rec.CompletedStages))
	for _, c := range rec.CompletedStages {
		gaps := make([]prompt.ReadinessGap, 0, len(c.Gaps))
		for _, g := range c.Gaps {
			gaps = append(gaps, prompt.ReadinessGap{
				Stage: c.Name, Category: g.Category, Severity: g.Severity,
				Description: g.Description, Files: g.Files, Symbols: g.Symbols,
			})
		}
		prior = append(prior, prompt.ReadinessPriorStage{
			Name: c.Name, Kind: c.Kind, Verdict: c.Verdict, Summary: c.Summary, Gaps: gaps,
		})
	}
	return prompt.ReadinessContext{
		Score:           report.Score,
		Verdict:         string(report.Verdict),
		DesignUnsettled: report.DesignUnsettled,
		Criteria:        criteria,
		PriorStages:     prior,
		CurrentSpec:     refinedSpecBody(rec.Spec, branch),
		StageName:       stage.Name,
		StageKind:       stage.Kind,
	}
}

// refinedSpecBody extracts the sanitized spec body from a stored
// refined-spec comment, or returns the sanitized text itself.
func refinedSpecBody(stored string, branch string) string {
	cleaned, _ := readiness.SanitizeSpecForBranch(stored, branch)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	if _, rest, ok := strings.Cut(cleaned, readiness.RefinedHeading); ok {
		if _, after, ok := strings.Cut(rest, "\n"); ok {
			rest = after
		}
		return strings.TrimSpace(rest)
	}
	if _, rest, ok := strings.Cut(cleaned, readiness.RefinedMarker); ok {
		return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), "**"))
	}
	return cleaned
}

func findStage(stages []config.ReadinessStageConfig, name string) (config.ReadinessStageConfig, bool) {
	for _, stage := range stages {
		if stage.Name == name {
			return stage, true
		}
	}
	return config.ReadinessStageConfig{}, false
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
			if isRefinementJobKind(row.JobKind) || row.Status == "ci_failed" || row.Status == "usage_limited" || row.Status == "provider_transient" {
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
// A checkout_failed park is included for completeness; planning
// normalizes it away before this check when the label is absent.
func refinementParked(status string) bool {
	base, _ := storage.LabelPendingStatus(status)
	switch base {
	case storage.RefinementParked, storage.RefinementOpenQuestion, storage.RefinementFailed, storage.RefinementCheckoutFailed:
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

func issueWithSpec(issue domain.Issue, spec string, branch string) domain.Issue {
	spec, _ = readiness.SanitizeSpecForBranch(spec, branch)
	spec = strings.TrimSpace(spec)
	comments := issue.Comments
	found := false
	cloned := false
	for i, c := range comments {
		if !strings.Contains(c.Body, readiness.RefinedMarker) {
			continue
		}
		found = true
		cleaned, n := readiness.SanitizeSpecForBranch(c.Body, branch)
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
	base, _ := storage.LabelPendingStatus(rec.Status)
	switch base {
	case storage.RefinementOpenQuestion:
		return "open_question"
	case storage.RefinementCheckoutFailed:
		return "checkout_failed"
	case storage.RefinementFailed:
		return "failed"
	default:
		return "not_ready"
	}
}

func parkDetail(rec storage.RefinementRecord, report readiness.Report) []string {
	base, _ := storage.LabelPendingStatus(rec.Status)
	if rec.Detail != "" && (base == storage.RefinementOpenQuestion || base == storage.RefinementFailed || base == storage.RefinementCheckoutFailed) {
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
	// The record writes below must land even when the caller's context
	// was cancelled, or a cancelled dispatch could leave the record
	// in started. Tracker calls derive their own timeout from it.
	ctx = context.WithoutCancel(ctx)
	cfg := o.workflowManager.Config()
	label := parkLabelOf(cfg.Readiness.Gate)
	switch reason {
	case "open_question":
		rec.Status = storage.RefinementOpenQuestion
	case "checkout_failed":
		rec.Status = storage.RefinementCheckoutFailed
	case "failed":
		rec.Status = storage.RefinementFailed
	default:
		rec.Status = storage.RefinementParked
	}
	rec.IssueID = issue.ID
	rec.Detail = strings.Join(detail, "\n")
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	// Until the label call below succeeds, the record carries the
	// label-pending marker: planning must not read the missing label
	// as a person removing it. That misread would rerun the parked
	// work and post another park comment on every poll. Planning
	// retries the label alone while the marker stands. With no
	// tracker there is no label to apply, so the plain status stands.
	if o.trackerAdapter != nil {
		rec.Status = storage.WithLabelPending(rec.Status)
	}
	if err := o.store.PutRefinement(ctx, rec); err != nil {
		log.Warn("refinement park record failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
	}
	body := readiness.RenderParkComment(label, reason, detail)
	if o.trackerAdapter != nil {
		cctx, cancel := context.WithTimeout(ctx, readinessCommentTimeout)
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
		} else {
			// The label is applied: confirm the plain parked status.
			// A failed confirm heals next poll, when planning sees
			// the label present and rewrites the marker away.
			base, _ := storage.LabelPendingStatus(rec.Status)
			rec.Status = base
			rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			if err := o.store.PutRefinement(ctx, rec); err != nil {
				log.Warn("refinement park label confirmation failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
			}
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
	case "checkout_failed":
		// The notification vocabulary has no checkout-specific
		// reason; the tracker comment and detail name the checkout.
		return domain.RefinementParkReasonFailed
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

// retryPendingParkLabel makes one poll-paced attempt to apply the
// park label for a parked record still carrying the label-pending
// marker, and rewrites the marker away once the label is known
// applied: either read back on the issue, or accepted by the tracker
// on this attempt. A label call that errors but actually applied is
// harmless: the next poll reads it back and confirms. Failures leave
// the marker standing, so the next poll retries the label again.
func (o *Orchestrator) retryPendingParkLabel(ctx context.Context, issue domain.Issue, rec storage.RefinementRecord, base, label string, log *slog.Logger) {
	confirm := func() {
		rec.Status = base
		rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := o.store.PutRefinement(context.WithoutCancel(ctx), rec); err != nil {
			log.Warn("refinement park label confirmation failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
		}
	}
	if hasLabel(issue.Labels, label) {
		confirm()
		return
	}
	if o.trackerAdapter == nil {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readinessCommentTimeout)
	defer cancel()
	if err := o.trackerAdapter.AddLabel(cctx, issue.ID, label); err != nil {
		log.Warn("refinement park label retry failed", slog.String("kind", jobKindRefinement), slog.String("label", label), slog.Any("error", err))
		return
	}
	confirm()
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
	case "open_question", "failed", "checkout_failed":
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
	verdict := o.finishRefinementStage(ctx, done, log)
	o.emitStageResult(log, done, verdict)
}

// finishRefinementStage records one stage's structured result, advances
// the pipeline to its next matching stage, or parks/finalizes. It
// returns the stage verdict for telemetry.
func (o *Orchestrator) finishRefinementStage(ctx context.Context, done refinementExit, log *slog.Logger) string {
	rec, _, err := o.store.GetRefinement(ctx, done.Issue.ID)
	if err != nil {
		log.Warn("refinement record read failed after the session", slog.Any("error", err))
		rec = storage.RefinementRecord{IssueID: done.Issue.ID}
	}
	stageName := done.StageName
	if stageName == "" {
		stageName = "refine"
	}
	stageKind := done.StageKind
	if stageKind == "" {
		stageKind = config.StageKindSpecRefine
	}
	cfg := o.workflowManager.Config()
	stageCfg, hasStageCfg := findStage(cfg.Readiness.Gate.EffectiveStages(), stageName)
	failedExit := done.ExitKind != WorkerExitNormal || strings.TrimSpace(done.Output) == ""

	if stageKind == config.StageKindSpecEval {
		return o.finishSpecEvalStage(ctx, done, rec, stageCfg, hasStageCfg, failedExit, cfg, log)
	}

	if failedExit {
		detail := "The refinement pass failed and will not be run again."
		if done.Err != nil {
			detail = done.Err.Error()
		}
		rec.CompletedStages = append(rec.CompletedStages, storage.CompletedStage{
			Name: stageName, Kind: stageKind, Verdict: "failed", Summary: detail,
		})
		o.parkRefinement(ctx, done.Issue, rec, "failed", []string{detail}, log)
		return "failed"
	}
	parsed := readiness.ParseRefinement(done.Output)
	switch parsed.Outcome {
	case readiness.OutcomeQuestion:
		rec.CompletedStages = append(rec.CompletedStages, storage.CompletedStage{
			Name: stageName, Kind: stageKind, Verdict: "open_question",
			Summary: strings.Join(parsed.Questions, " "),
		})
		o.parkRefinement(ctx, done.Issue, rec, "open_question", parsed.Questions, log)
		return "open_question"
	case readiness.OutcomeSpec:
		branch := done.TargetBranch
		if branch == "" {
			branch = resolvedTargetBranchOrConfigured(cfg, done.Issue)
		}
		spec := readiness.RenderSpecComment(o.sanitizeRefinementOutput(parsed.Spec, branch, log))
		rec.IssueID = done.Issue.ID
		rec.Spec = spec
		rec.Detail = ""
		rec.CompletedStages = append(rec.CompletedStages, storage.CompletedStage{
			Name: stageName, Kind: stageKind, Verdict: "refined",
		})
		o.advanceRefinement(ctx, done.Issue, rec, log)
		return "refined"
	default:
		rec.CompletedStages = append(rec.CompletedStages, storage.CompletedStage{
			Name: stageName, Kind: stageKind, Verdict: "failed",
			Summary: "The refinement pass did not return a spec or an open question.",
		})
		o.parkRefinement(ctx, done.Issue, rec, "failed", []string{"The refinement pass did not return a spec or an open question."}, log)
		return "failed"
	}
}

// finishSpecEvalStage records a spec_eval verdict. A parse or session
// failure follows the stage's on_error policy and never reads as a pass.
func (o *Orchestrator) finishSpecEvalStage(ctx context.Context, done refinementExit, rec storage.RefinementRecord, stageCfg config.ReadinessStageConfig, hasStageCfg bool, failedExit bool, cfg config.ServiceConfig, log *slog.Logger) string {
	stageName := done.StageName
	if stageName == "" {
		stageName = "refine"
	}
	var result readiness.EvalResult
	var parseErr error
	if failedExit {
		parseErr = done.Err
		if parseErr == nil {
			parseErr = readiness.ErrEvalParse
		}
	} else {
		result, parseErr = readiness.ParseEval(done.Output)
	}
	if parseErr != nil {
		detail := "The spec evaluation failed and will not be run again."
		if done.Err != nil {
			detail = done.Err.Error()
		} else if !failedExit {
			detail = parseErr.Error()
		}
		if hasStageCfg && stageCfg.OnError == config.StageOnErrorRefine && o.hasEligibleDownstreamRefine(ctx, done.Issue, rec, stageName, cfg, log) {
			rec.CompletedStages = append(rec.CompletedStages, storage.CompletedStage{
				Name:    stageName,
				Kind:    config.StageKindSpecEval,
				Verdict: readiness.EvalVerdictRefine,
				Summary: "spec evaluation failed: " + detail,
				Gaps: []storage.StageGap{{
					Category: "other", Severity: "major",
					Description: "The spec evaluation could not be read: " + detail,
				}},
			})
			o.advanceRefinement(ctx, done.Issue, rec, log)
			return readiness.EvalVerdictRefine
		}
		rec.CompletedStages = append(rec.CompletedStages, storage.CompletedStage{
			Name: stageName, Kind: config.StageKindSpecEval, Verdict: "failed", Summary: detail,
		})
		o.parkRefinement(ctx, done.Issue, rec, "failed", []string{detail}, log)
		return "failed"
	}
	completed := storage.CompletedStage{
		Name: stageName, Kind: config.StageKindSpecEval,
		Verdict: result.Verdict, Summary: result.Summary,
	}
	for _, gap := range result.Gaps {
		completed.Gaps = append(completed.Gaps, storage.StageGap{
			Category: gap.Category, Severity: gap.Severity,
			Description: gap.Description, Files: gap.Files, Symbols: gap.Symbols,
		})
	}
	rec.CompletedStages = append(rec.CompletedStages, completed)
	if result.Verdict == readiness.EvalVerdictPark {
		detail := evalParkDetail(result)
		o.parkRefinement(ctx, done.Issue, rec, "not_ready", detail, log)
		return "park"
	}
	o.advanceRefinement(ctx, done.Issue, rec, log)
	return result.Verdict
}

func evalParkDetail(result readiness.EvalResult) []string {
	var detail []string
	for _, gap := range result.Gaps {
		if gap.Description != "" {
			detail = append(detail, gap.Description)
		}
	}
	if len(detail) == 0 && result.Summary != "" {
		detail = append(detail, result.Summary)
	}
	if len(detail) == 0 {
		detail = append(detail, "The spec evaluation parked this issue.")
	}
	return detail
}

// hasEligibleDownstreamRefine reports whether a spec_refine stage after
// stageName matches once the failed evaluation counts as a refine
// verdict. It scores the issue with the synthetic failure recorded.
func (o *Orchestrator) hasEligibleDownstreamRefine(ctx context.Context, issue domain.Issue, rec storage.RefinementRecord, stageName string, cfg config.ServiceConfig, log *slog.Logger) bool {
	stages := cfg.Readiness.Gate.EffectiveStages()
	index := -1
	for i, stage := range stages {
		if stage.Name == stageName {
			index = i
			break
		}
	}
	if index < 0 {
		return false
	}
	report, ok := noteIssueReadiness(ctx, readinessNote{
		Issue:   issueWithSpec(issue, rec.Spec, resolvedTargetBranchOrConfigured(cfg, issue)),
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
		return false
	}
	probe := append(slices.Clone(rec.CompletedStages), storage.CompletedStage{
		Name: stageName, Kind: config.StageKindSpecEval, Verdict: readiness.EvalVerdictRefine,
	})
	done := make(map[string]storage.CompletedStage, len(probe))
	for _, completed := range probe {
		done[completed.Name] = completed
	}
	for _, stage := range stages[index+1:] {
		if !stage.Enabled || stage.Kind != config.StageKindSpecRefine {
			continue
		}
		if stageWhenMatches(stage.When, report, issue.Labels, probe, done) {
			return true
		}
	}
	return false
}

// advanceRefinement re-scores the issue with any refined spec, then
// either pauses between stages or finalizes the pipeline: post the
// final spec once, park when the gate still triggers, else mark the
// issue refined for the next lane dispatch.
func (o *Orchestrator) advanceRefinement(ctx context.Context, issue domain.Issue, rec storage.RefinementRecord, log *slog.Logger) {
	cfg := o.workflowManager.Config()
	report, ok := noteIssueReadiness(ctx, readinessNote{
		Issue:   issueWithSpec(issue, rec.Spec, resolvedTargetBranchOrConfigured(cfg, issue)),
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
		if strings.TrimSpace(rec.Spec) != "" && !specAlreadyPosted(rec) {
			o.postSpec(ctx, issue.ID, rec.Spec, log)
			markSpecPosted(&rec)
		}
		rec.IssueID = issue.ID
		rec.Status = storage.RefinementInProgress
		rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := o.store.PutRefinement(ctx, rec); err != nil {
			log.Warn("refinement progress record failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
		}
		return
	}
	if next, hasNext := nextEligibleStage(cfg.Readiness.Gate.EffectiveStages(), rec.CompletedStages, report, issue.Labels); hasNext {
		rec.IssueID = issue.ID
		rec.Status = storage.RefinementInProgress
		rec.CurrentStage = next.Name
		rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := o.store.PutRefinement(ctx, rec); err != nil {
			log.Warn("refinement progress record failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
			return
		}
		log.Info("readiness stage completed, next stage pending",
			slog.String("kind", jobKindRefinement),
			slog.String("stage_name", rec.CompletedStages[len(rec.CompletedStages)-1].Name),
			slog.String("next_stage", next.Name),
		)
		return
	}
	o.finalizeRefinement(ctx, issue, rec, report, log)
}

func (o *Orchestrator) finalizeRefinement(ctx context.Context, issue domain.Issue, rec storage.RefinementRecord, report readiness.Report, log *slog.Logger) {
	cfg := o.workflowManager.Config()
	rec.IssueID = issue.ID
	rec.CurrentStage = ""
	if strings.TrimSpace(rec.Spec) != "" && !specAlreadyPosted(rec) {
		o.postSpec(ctx, issue.ID, rec.Spec, log)
		markSpecPosted(&rec)
	}
	if cfg.Readiness.Gate.Triggers(string(report.Verdict)) {
		o.parkRefinement(ctx, issue, rec, "not_ready", parkDetail(rec, report), log)
		return
	}
	rec.Status = storage.RefinementRefined
	rec.Detail = ""
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := o.store.PutRefinement(ctx, rec); err != nil {
		log.Warn("refined spec record failed", slog.String("kind", jobKindRefinement), slog.Any("error", err))
	}
	if o.metrics != nil {
		o.metrics.IncRefinement("refined")
	}
	log.Info("refined spec posted", slog.String("kind", jobKindRefinement), slog.String("verdict", string(report.Verdict)))
}

func specAlreadyPosted(rec storage.RefinementRecord) bool {
	for _, stage := range rec.CompletedStages {
		if stage.SpecPosted {
			return true
		}
	}
	return false
}

func markSpecPosted(rec *storage.RefinementRecord) {
	for i := range rec.CompletedStages {
		if rec.CompletedStages[i].Verdict == "refined" {
			rec.CompletedStages[i].SpecPosted = true
		}
	}
}

// emitStageResult logs one structured stage completion and hands the
// typed result to the telemetry seam.
func (o *Orchestrator) emitStageResult(log *slog.Logger, done refinementExit, verdict string) {
	stageName := done.StageName
	if stageName == "" {
		stageName = "refine"
	}
	stageKind := done.StageKind
	if stageKind == "" {
		stageKind = config.StageKindSpecRefine
	}
	model := done.Model
	result := ReadinessStageResult{
		IssueID:          done.Issue.ID,
		Identifier:       done.Issue.Identifier,
		StageName:        stageName,
		StageKind:        stageKind,
		AgentKind:        done.AgentKind,
		Model:            model,
		Provider:         done.Provider,
		Effort:           done.Effort,
		CostUSD:          done.CostUSD,
		CostStatus:       done.CostStatus,
		Verdict:          verdict,
		InputTokens:      done.InputTokens,
		OutputTokens:     done.OutputTokens,
		CacheReadTokens:  done.CacheReadTokens,
		CacheWriteTokens: done.CacheWriteTokens,
		Duration:         done.Duration,
		ExitKind:         done.ExitKind,
		Err:              done.Err,
	}
	log.Info("readiness stage finished",
		slog.String("stage_name", stageName),
		slog.String("stage_kind", stageKind),
		slog.String("agent_kind", done.AgentKind),
		slog.String("model", model),
		slog.String("effort", done.Effort),
		slog.String("verdict", verdict),
		slog.Int64("duration_ms", done.Duration.Milliseconds()),
		slog.Int64("input_tokens", done.InputTokens),
		slog.Int64("output_tokens", done.OutputTokens),
		slog.Int64("cache_read_tokens", done.CacheReadTokens),
		slog.Int64("cache_write_tokens", done.CacheWriteTokens),
		slog.String("exit_kind", string(done.ExitKind)),
	)
	if o.OnStageResult != nil {
		o.OnStageResult(result)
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

// refineCheckoutMaxTries bounds the in-worker retries of a failed
// refinement scratch checkout before the session is refused. A
// declared target branch keeps the single-try hold the branch
// machinery already had; the caller passes tries=1 there.
const refineCheckoutMaxTries = 3

var errRefineCheckoutEmpty = errors.New("refinement checkout hook succeeded but left the scratch directory empty")

// refineCheckoutOutcome populates the refinement scratch directory with a
// read-only working copy of the repository and returns what happened:
// ready, empty, failed, timeout, disabled, no_after_create_hook, or
// remote_host_unsupported, plus the last failure cause when the outcome
// is not ready/disabled/no_after_create_hook/remote_host_unsupported.
// A hook error, a hook timeout, and a successful hook that leaves the
// directory empty are checkout failures: they are retried up to tries
// times with the existing exponential backoff (capped at
// maxBackoffMS), clearing the directory between tries through
// PopulateRefineScratch's own clearing, and never return ready. A
// parent-context cancellation stops the loop at once and returns the
// last outcome with its cause; the caller tells cancellation apart
// from a hook's own timeout by the context. Disabled, missing-hook,
// and remote outcomes keep their historical meaning: the session
// runs against the empty directory.
func refineCheckoutOutcome(ctx context.Context, cfg config.ServiceConfig, issue domain.Issue, attempt int, sshHost, ruleName, path string, logger *slog.Logger, checkoutOverride *bool, targetBranch string, tries int, maxBackoffMS int) (string, error) {
	checkout := cfg.Readiness.Gate.RefineCheckout
	if checkoutOverride != nil {
		checkout = *checkoutOverride
	}
	switch {
	case !checkout:
		return "disabled", nil
	case strings.TrimSpace(cfg.Hooks.AfterCreate) == "":
		return "no_after_create_hook", nil
	case strings.TrimSpace(sshHost) != "":
		return "remote_host_unsupported", nil
	}
	if tries < 1 {
		tries = 1
	}
	outcome := "failed"
	var lastErr error
	for try := 1; try <= tries; try++ {
		if err := ctx.Err(); err != nil {
			return outcome, lastErr
		}
		err := workspace.PopulateRefineScratch(ctx, workspace.RefineCheckoutParams{
			Path:         path,
			IssueID:      issue.ID,
			Identifier:   issue.Identifier,
			Attempt:      attempt,
			RuleName:     ruleName,
			TargetBranch: targetBranch,
			Script:       cfg.Hooks.AfterCreate,
			TimeoutMS:    cfg.Hooks.TimeoutMS,
			Logger:       logger,
		})
		switch {
		case err == nil && workspace.HasCheckout(path):
			return "ready", nil
		case err == nil:
			outcome = "empty"
			lastErr = errRefineCheckoutEmpty
			logger.Warn("refinement checkout left the scratch directory empty",
				slog.String("kind", jobKindRefinement), slog.Int("try", try), slog.Int("tries", tries))
		default:
			outcome = "failed"
			if errors.Is(err, context.DeadlineExceeded) {
				outcome = "timeout"
			}
			lastErr = err
			logger.Warn("refinement checkout hook failed",
				slog.String("kind", jobKindRefinement), slog.Int("try", try), slog.Int("tries", tries), slog.Any("error", err))
		}
		if try == tries || ctx.Err() != nil {
			break
		}
		delay := computeBackoffDelay(try, maxBackoffMS)
		timer := time.NewTimer(time.Duration(delay) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return outcome, lastErr
		case <-timer.C:
		}
	}
	return outcome, lastErr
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

func appendRefinedSpec(promptText, spec, branch string) string {
	spec, _ = readiness.SanitizeSpecForBranch(spec, branch)
	if strings.TrimSpace(spec) == "" || strings.Contains(promptText, readiness.RefinedMarker) {
		return promptText
	}
	return promptText + "\n\n" + spec
}

// sanitizeRefinementOutput removes branch-history instructions before the
// spec is posted, stored, or re-scored. A clean spec is returned unchanged
// and logs nothing.
func (o *Orchestrator) sanitizeRefinementOutput(spec, branch string, log *slog.Logger) string {
	cleaned, n := readiness.SanitizeSpecForBranch(spec, branch)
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
{{ if .readiness.failed_criteria }}
Deterministic readiness found these gaps (score {{ .readiness.score }}, {{ .readiness.verdict }}). Fix each one in the spec:
{{ range .readiness.failed_criteria }}- {{ .name }} ({{ .grade }}): {{ .gap }}
{{ end }}{{ end }}{{ if .readiness.prior_gaps }}Earlier readiness stages reported these gaps. Address each one:
{{ range .readiness.prior_gaps }}- {{ .stage }} / {{ .category }} ({{ .severity }}): {{ .description }}
{{ end }}{{ end }}{{ if .readiness.current_spec }}An earlier stage drafted this spec. Keep what is sound and fix what is not:
{{ .readiness.current_spec }}
{{ end }}
Your working directory holds a read-only checkout of the repository, cut from {{ .base_branch }}. You can search and read it with the read-only tools this session provides. You cannot edit files, run commands, or reach the network, so do not try. If the working directory turns out to be empty or lacks the files you need, the checkout failed: say so, and do not describe code you have not read. You have a limited number of turns, so search first, read only the files that matter, and write your answer before you run out.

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

// overlayStageSettings applies one stage's agent configuration over
// the resolved attempt settings: the same restrictions as the legacy
// refinement overlay, plus the stage's effort and token cap.
func overlayStageSettings(base AttemptSettings, stage config.ReadinessStageConfig) AttemptSettings {
	settings := overlayRefineSettings(base, config.RefineAgentConfig{
		Kind:       stage.Agent.Kind,
		Model:      stage.Agent.Model,
		Args:       stage.Agent.Args,
		MaxTurns:   stage.MaxTurns,
		MaxCostUSD: stage.MaxCostUSD,
	})
	pt := maps.Clone(settings.Settings.Passthrough)
	if pt == nil {
		pt = map[string]any{}
	}
	if stage.Agent.Effort != "" {
		pt[registry.EffortKey] = stage.Agent.Effort
		settings.Settings.Effort = stage.Agent.Effort
	}
	if stage.MaxTokens > 0 {
		pt["max_tokens"] = stage.MaxTokens
	}
	settings.Settings.Passthrough = pt
	return settings
}

// specEvalPromptBody is the built-in prompt of a spec_eval stage. It
// asks for one strict JSON block and nothing else.
const specEvalPromptBody = `You evaluate whether a tracker issue is ready for a builder to implement without guessing. You do not write code, open pull requests, or push. You check the issue against the read-only repository checkout in your working directory.

Issue: {{ .issue.title }}

{{ .issue.description }}

Deterministic readiness score: {{ .readiness.score }} ({{ .readiness.verdict }})
{{ range .readiness.failed_criteria }}- failed criterion {{ .id }}: {{ .gap }}
{{ end }}
{{ if .readiness.prior_gaps }}Prior stage gaps:
{{ range .readiness.prior_gaps }}- {{ .category }} ({{ .severity }}): {{ .description }}
{{ end }}{{ end }}
Your working directory holds a read-only checkout of the repository, cut from {{ .base_branch }}. You can search and read it with the read-only tools this session provides. You cannot edit files, run commands, or reach the network, so do not try. If the working directory turns out to be empty or lacks the files you need, the checkout failed: say so in the summary and do not describe code you have not read. You have a limited number of turns, so search first, read only the files that matter, and write your answer before you run out.

Verify that every path, function, and type the issue names exists. Check that the acceptance criteria are verifiable, the named files match the work, the test plan names a runnable check, and the scope is one change. Decide whether the design is settled: an open-ended investigation or an undecided fix approach is a gap, not a pass.

Answer with exactly one JSON object and nothing else, in this shape:

{
  "verdict": "pass | refine | park",
  "summary": "Concise rationale grounded in the repository",
  "gaps": [
    {
      "category": "acceptance | files | test_plan | scope | design | security | invariants | other",
      "severity": "blocking | major | minor",
      "description": "Concrete gap found against the codebase",
      "files": ["internal/example/file.go"],
      "symbols": ["ExampleFunc"]
    }
  ]
}

Use "pass" only when a builder could implement from the issue and the checkout without guessing. Use "refine" when a spec pass could fix the gaps. Use "park" when a human must decide something first. A "refine" or "park" verdict must list its gaps or explain itself in the summary.`

// configuredBaseBranch is the static fallback target branch.
func configuredBaseBranch(cfg config.ServiceConfig) string {
	branch := strings.TrimSpace(cfg.Readiness.Gate.BaseBranch)
	if branch == "" {
		return config.DefaultBaseBranch
	}
	return branch
}

// effectiveTargetBranch resolves the target branch for one dispatch:
// the issue's declared branch when the operator opted in, else the
// configured base branch.
func effectiveTargetBranch(cfg config.ServiceConfig, issue domain.Issue) (string, error) {
	return domain.EffectiveTargetBranch(issue, configuredBaseBranch(cfg), cfg.Readiness.Gate.TargetBranchFromIssueBody)
}

// resolvedTargetBranchOrConfigured is effectiveTargetBranch with the
// configured branch substituted when resolution fails. It serves only
// cosmetic callers (the sanitizer note) that run after dispatch
// validation has already refused an invalid declaration.
func resolvedTargetBranchOrConfigured(cfg config.ServiceConfig, issue domain.Issue) string {
	branch, err := effectiveTargetBranch(cfg, issue)
	if err != nil {
		return configuredBaseBranch(cfg)
	}
	return branch
}

// stageTemplate returns the compiled prompt for one stage: its
// configured prompt, or the built-in body for its kind.
func stageTemplate(stage config.ReadinessStageConfig) *prompt.Template {
	body := stage.Prompt
	source := "readiness stage"
	if strings.TrimSpace(body) == "" {
		if stage.Kind == config.StageKindSpecEval {
			body = specEvalPromptBody
			source = "sortie-spec-eval"
		} else {
			body = refinementPromptBody
			source = "refinement"
		}
	}
	tmpl, err := prompt.Parse(body, source, 0)
	if err != nil {
		panic("readiness stage prompt: " + err.Error())
	}
	return tmpl
}
