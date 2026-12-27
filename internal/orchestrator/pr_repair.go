package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
)

// ReactionKindPRRepair is the reaction kind of an automatic repair round
// for a handed-off pull request that stalled. The YAML key is
// reactions.pr_repair.
const ReactionKindPRRepair = "pr-repair"

// PRRepairConfigKey is the reactions key that configures the pass.
const PRRepairConfigKey = "pr_repair"

// PR repair triggers, in priority order.
const (
	PRRepairTriggerConflict = "merge_conflict"
	PRRepairTriggerDequeue  = "merge_queue_dequeue"
	PRRepairTriggerCheck    = "required_check_failure"
)

const (
	prRepairDefaultPollIntervalMS = 60000
	prRepairMinPollIntervalMS     = 30000
	prRepairDefaultMaxRounds      = 2
	prRepairDefaultBranchPrefix   = "sortie/"
	prRepairDefaultEscalation     = "needs-input"
)

// prRepairDefaultSkipLabels hold an issue or pull request out of repair.
// An entry ending in "*" matches every label it prefixes.
var prRepairDefaultSkipLabels = []string{"hold", "hold:*", "blocked", "needs-input", "needs-human"}

// prRepairDefaultDequeueActors are the actors whose merge-queue removal or
// auto-merge disarm counts as a stall. A person's dequeue is a decision,
// not a stall, so it never triggers a round.
var prRepairDefaultDequeueActors = []string{"github-merge-queue", "github"}

// prRepairFailingConclusions are the check conclusions that fail a check.
var prRepairFailingConclusions = map[string]bool{
	"FAILURE": true, "ERROR": true, "TIMED_OUT": true, "CANCELLED": true,
	"ACTION_REQUIRED": true, "STARTUP_FAILURE": true,
}

// PRRepairConfig is the parsed reactions.pr_repair block.
type PRRepairConfig struct {
	Owner string
	Repo  string
	// PollIntervalMS spaces the pass's provider reads. Default 60000.
	PollIntervalMS int
	// MaxRounds is the number of automatic rounds per pull request; the
	// next trigger escalates. Default 2.
	MaxRounds int
	// WatchWindowMS ignores pull requests not updated within the window.
	// Zero, the default, watches every pull request whatever its age.
	WatchWindowMS int
	BranchPrefix  string
	SkipLabels    []string
	// OwnerGatedPaths are paths a round never touches: a pull request
	// changing one is skipped. A trailing "/" matches a directory, glob
	// characters match with path.Match, anything else matches exactly.
	OwnerGatedPaths []string
	// AllowOwnIssueAddedPatterns are owner-gated paths a pull request may
	// add for its own issue. {{issue_number}} stands for the issue's
	// identifier. Only an added file matches.
	AllowOwnIssueAddedPatterns []string
	// MigrationDirs name the migration directories the prompt asks the
	// agent to renumber into on a clash.
	MigrationDirs []string
	// RequiredChecks are extra check names treated as required on top of
	// the ones the provider reports required.
	RequiredChecks []string
	DequeueActors  []string
	// Instructions is extra text for the built-in prompt.
	Instructions    string
	EscalationLabel string
}

// BuildPRRepairConfig parses reactions.pr_repair. project is the tracker's
// owner/repo, used when the block names no repository.
func BuildPRRepairConfig(rc config.ReactionConfig, project string) (PRRepairConfig, error) {
	cfg := PRRepairConfig{
		PollIntervalMS:  prRepairDefaultPollIntervalMS,
		MaxRounds:       prRepairDefaultMaxRounds,
		BranchPrefix:    prRepairDefaultBranchPrefix,
		SkipLabels:      slices.Clone(prRepairDefaultSkipLabels),
		DequeueActors:   slices.Clone(prRepairDefaultDequeueActors),
		EscalationLabel: rc.EscalationLabel,
	}
	if cfg.EscalationLabel == "" {
		cfg.EscalationLabel = prRepairDefaultEscalation
	}
	if rc.Escalation != "" && rc.Escalation != "label" {
		return PRRepairConfig{}, fmt.Errorf("pr_repair: escalation must be \"label\", got %q", rc.Escalation)
	}
	if rc.Triage.Enabled() {
		return PRRepairConfig{}, errors.New("pr_repair: triage is not supported")
	}

	repository := project
	if v, ok := rc.Extra["repository"]; ok {
		s, isString := v.(string)
		if !isString {
			return PRRepairConfig{}, errors.New("pr_repair: repository must be a string owner/repo")
		}
		repository = s
	}
	owner, repo, ok := strings.Cut(strings.TrimSpace(repository), "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return PRRepairConfig{}, fmt.Errorf("pr_repair: repository must be owner/repo, got %q", repository)
	}
	cfg.Owner, cfg.Repo = owner, repo

	ints := []struct {
		key string
		dst *int
		min int
	}{
		{"poll_interval_ms", &cfg.PollIntervalMS, prRepairMinPollIntervalMS},
		{"max_rounds", &cfg.MaxRounds, 0},
		{"watch_window_ms", &cfg.WatchWindowMS, 0},
	}
	for _, f := range ints {
		v, present := rc.Extra[f.key]
		if !present {
			continue
		}
		n, err := toInt(v)
		if err != nil {
			return PRRepairConfig{}, fmt.Errorf("pr_repair: invalid %s: %w", f.key, err)
		}
		if n < f.min {
			return PRRepairConfig{}, fmt.Errorf("pr_repair: %s must be >= %d, got %d", f.key, f.min, n)
		}
		*f.dst = n
	}

	lists := []struct {
		key string
		dst *[]string
	}{
		{"skip_labels", &cfg.SkipLabels},
		{"owner_gated_paths", &cfg.OwnerGatedPaths},
		{"allow_own_issue_added_patterns", &cfg.AllowOwnIssueAddedPatterns},
		{"migration_dirs", &cfg.MigrationDirs},
		{"required_checks", &cfg.RequiredChecks},
		{"dequeue_actors", &cfg.DequeueActors},
	}
	for _, f := range lists {
		v, present := rc.Extra[f.key]
		if !present {
			continue
		}
		list, err := prRepairStringList(v)
		if err != nil {
			return PRRepairConfig{}, fmt.Errorf("pr_repair: invalid %s: %w", f.key, err)
		}
		*f.dst = list
	}
	for _, p := range cfg.OwnerGatedPaths {
		if _, err := path.Match(p, ""); err != nil {
			return PRRepairConfig{}, fmt.Errorf("pr_repair: invalid owner_gated_paths entry %q: %w", p, err)
		}
	}
	if v, present := rc.Extra["branch_prefix"]; present {
		s, isString := v.(string)
		if !isString || strings.TrimSpace(s) == "" {
			return PRRepairConfig{}, errors.New("pr_repair: branch_prefix must be a non-empty string")
		}
		cfg.BranchPrefix = s
	}
	if v, present := rc.Extra["instructions"]; present {
		s, isString := v.(string)
		if !isString {
			return PRRepairConfig{}, errors.New("pr_repair: instructions must be a string")
		}
		cfg.Instructions = strings.TrimSpace(s)
	}
	return cfg, nil
}

func prRepairStringList(v any) ([]string, error) {
	switch list := v.(type) {
	case nil:
		return nil, nil
	case []string:
		return slices.Clone(list), nil
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("entries must be non-empty strings, got %v", item)
			}
			out = append(out, strings.TrimSpace(s))
		}
		return out, nil
	default:
		return nil, fmt.Errorf("must be a list of strings, got %T", v)
	}
}

// PRRepairStore is the persistence the pass needs.
type PRRepairStore interface {
	storage.PRRepairRoundStore
	storage.ReactionActivityStore
	CountRunHistoryByIssue(ctx context.Context, issueID string) (int, error)
	CountSessionsByType(ctx context.Context, issueID, sessionType string) (int, error)
	CountWorkerRunsCompletedSince(ctx context.Context, issueID string, since time.Time) (int, error)
	ActiveIssueGrants(ctx context.Context, issueID string) (storage.IssueGrantView, error)
}

// prRepairTracker is the tracker surface the pass needs.
type prRepairTracker interface {
	FetchIssueStatesAndLabelsByIDs(ctx context.Context, issueIDs []string) (map[string]domain.IssueStateAndLabels, error)
	AddLabel(ctx context.Context, issueID string, label string) error
	CommentIssue(ctx context.Context, issueID string, text string) (string, error)
}

// PRRepairRuntime is the configured PR repair pass. A nil runtime leaves
// the pass off.
type PRRepairRuntime struct {
	Config PRRepairConfig
	Source domain.PRRepairSource
	Store  PRRepairStore
	// Now overrides the clock in tests.
	Now func() time.Time

	nextPollAt time.Time
	lastSkip   map[int]string
}

// NewPRRepairRuntime returns the pass's runtime.
func NewPRRepairRuntime(cfg PRRepairConfig, source domain.PRRepairSource, store PRRepairStore) *PRRepairRuntime {
	return &PRRepairRuntime{Config: cfg, Source: source, Store: store}
}

func (rt *PRRepairRuntime) now() time.Time {
	if rt.Now != nil {
		return rt.Now().UTC()
	}
	return time.Now().UTC()
}

// PRRepairOutcome is what the pass did with one pull request.
type PRRepairOutcome struct {
	PRNumber   int
	IssueID    string
	Trigger    string
	Action     string // "none", "skipped", "dispatched", "escalated"
	SkipReason string
	Round      int
}

// prRepairDetection is the stall a pull request shows.
type prRepairDetection struct {
	trigger       string
	fingerprint   string
	reasons       []string
	failingChecks []domain.PRCheck
	dequeueReason string
}

// reconcilePRRepair runs the pass from the reconcile tick.
func reconcilePRRepair(state *State, params ReconcileParams, log *slog.Logger, ctx context.Context) {
	rt := params.PRRepair
	if rt == nil || params.TrackerAdapter == nil || params.OnRetryFire == nil {
		return
	}
	runPRRepairPass(ctx, state, rt, params.TrackerAdapter, params.HandoffState, params.OnRetryFire, log, params.tickBudget, func() time.Time { return freshNow(params) })
}

// runPRRepairPass reads the open pull requests on the configured branch
// prefix whose issues sit in the handoff state and, for each one that
// stalled, dispatches a repair round or escalates once the rounds are
// spent. Detection uses provider reads only, never a model.
func runPRRepairPass(ctx context.Context, state *State, rt *PRRepairRuntime, tracker prRepairTracker, handoffState string, onFire func(string), log *slog.Logger, budget *reactionTickBudget, completionNow func() time.Time) []PRRepairOutcome {
	if rt == nil || rt.Source == nil || rt.Store == nil || handoffState == "" {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	now := rt.now()
	if now.Before(rt.nextPollAt) {
		return nil
	}
	// Book the next poll from completion time, not pass start, so a
	// long pass cannot leave the next poll immediately due.
	pollInterval := time.Duration(rt.Config.PollIntervalMS) * time.Millisecond
	defer func() {
		completedAt := rt.now()
		if completionNow != nil {
			completedAt = completionNow()
		}
		rt.nextPollAt = completedAt.Add(pollInterval)
	}()
	if rt.lastSkip == nil {
		rt.lastSkip = map[int]string{}
	}
	log = log.With(slog.String("reaction_kind", ReactionKindPRRepair))
	cfg := rt.Config

	candidates, err := rt.Source.ListPRRepairCandidates(ctx, cfg.Owner, cfg.Repo, cfg.BranchPrefix)
	if err != nil {
		log.Warn("pr repair: listing pull requests failed", slog.Any("error", err))
		return nil
	}

	type entry struct {
		cand    domain.PRRepairCandidate
		issueID string
	}
	var entries []entry
	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		id := strings.TrimPrefix(c.HeadRef, cfg.BranchPrefix)
		if id == "" || id == c.HeadRef || strings.ContainsAny(id, "/ ") {
			continue
		}
		if cfg.WatchWindowMS > 0 && !c.UpdatedAt.IsZero() && now.Sub(c.UpdatedAt) > time.Duration(cfg.WatchWindowMS)*time.Millisecond {
			continue
		}
		entries = append(entries, entry{cand: c, issueID: id})
		ids = append(ids, id)
	}
	if len(entries) == 0 {
		return nil
	}
	issues, err := tracker.FetchIssueStatesAndLabelsByIDs(ctx, ids)
	if err != nil {
		log.Warn("pr repair: reading issue states failed", slog.Any("error", err))
		return nil
	}

	outcomes := make([]PRRepairOutcome, 0, len(entries))
	for _, e := range entries {
		issue, found := issues[e.issueID]
		if !found || !strings.EqualFold(issue.State, handoffState) {
			continue
		}
		if !budget.allowPass(ReactionKindPRRepair, strconv.Itoa(e.cand.Number)) {
			continue
		}
		out := rt.handle(ctx, state, tracker, e.cand, e.issueID, issue, onFire, now, log.With(slog.String("issue_id", e.issueID), slog.Int("pr_number", e.cand.Number)))
		outcomes = append(outcomes, out)
	}
	return outcomes
}

func (rt *PRRepairRuntime) skip(out PRRepairOutcome, reason string, log *slog.Logger) PRRepairOutcome {
	out.Action = "skipped"
	out.SkipReason = reason
	if rt.lastSkip[out.PRNumber] != reason {
		rt.lastSkip[out.PRNumber] = reason
		log.Info("pr repair: stalled pull request skipped", slog.String("trigger", out.Trigger), slog.String("reason", reason))
	}
	return out
}

func (rt *PRRepairRuntime) handle(ctx context.Context, state *State, tracker prRepairTracker, c domain.PRRepairCandidate, issueID string, issue domain.IssueStateAndLabels, onFire func(string), now time.Time, log *slog.Logger) PRRepairOutcome {
	cfg := rt.Config
	out := PRRepairOutcome{PRNumber: c.Number, IssueID: issueID, Action: "none"}

	det, ok := detectPRRepair(c, cfg)
	if !ok {
		delete(rt.lastSkip, c.Number)
		return out
	}
	out.Trigger = det.trigger

	if c.Draft {
		return rt.skip(out, "draft", log)
	}
	if label, held := prRepairSkipLabel(cfg.SkipLabels, issue.Labels, c.Labels); held {
		return rt.skip(out, "label "+label, log)
	}
	if reason := prRepairSessionBusy(state, issueID, det.trigger); reason != "" {
		return rt.skip(out, reason, log)
	}

	rec, _, err := rt.Store.GetPRRepairRecord(ctx, cfg.Owner, cfg.Repo, c.Number)
	if err != nil {
		log.Warn("pr repair: reading the repair record failed", slog.Any("error", err))
		out.Action = "skipped"
		out.SkipReason = "store error"
		return out
	}
	if rec.Escalated() {
		rt.finishEscalation(ctx, tracker, rec, log)
		out.Action = "skipped"
		out.SkipReason = "escalated"
		return out
	}

	if rec.Fingerprint == det.fingerprint && !rec.DispatchedAt.IsZero() {
		// The round for this stall was dispatched. It counts as spent and
		// the stall as unanswered only when a run finished since and the
		// head did not move: the agent pushed nothing.
		if rec.HeadSHA != c.HeadSHA {
			out.Action = "skipped"
			out.SkipReason = "already dispatched"
			return out
		}
		done, cErr := rt.Store.CountWorkerRunsCompletedSince(ctx, issueID, rec.DispatchedAt)
		if cErr != nil || done == 0 {
			out.Action = "skipped"
			out.SkipReason = "already dispatched"
			return out
		}
	}

	files, err := rt.Source.ListPullRequestFiles(ctx, cfg.Owner, cfg.Repo, c.Number)
	if err != nil {
		log.Warn("pr repair: listing pull request files failed", slog.Any("error", err))
		out.Action = "skipped"
		out.SkipReason = "files unavailable"
		return out
	}
	if gated, hit := prRepairOwnerGatedFile(files, cfg, issueID); hit {
		return rt.skip(out, "owner-gated path "+gated, log)
	}

	if rec.Rounds >= cfg.MaxRounds {
		return rt.escalate(ctx, tracker, c, issueID, rec, det, now, log, out)
	}

	if reason := rt.sessionBudgetSpent(ctx, state, issueID); reason != "" {
		return rt.skip(out, reason, log)
	}

	updated, err := rt.Store.RecordPRRepairRound(ctx, storage.PRRepairRecord{
		Owner: cfg.Owner, Repo: cfg.Repo, PRNumber: c.Number, IssueID: issueID, Identifier: issueID,
		LastTrigger: det.trigger, Fingerprint: det.fingerprint, HeadSHA: c.HeadSHA, DispatchedAt: now,
	})
	if err != nil {
		// No round is dispatched that is not on record, so a store fault
		// can never turn into an unbounded loop.
		log.Warn("pr repair: recording the round failed, not dispatching", slog.Any("error", err))
		out.Action = "skipped"
		out.SkipReason = "store error"
		return out
	}
	out.Round = updated.Rounds

	scheduleReactionContinuation(ctx, state, rt.Store, ScheduleRetryParams{
		IssueID:    issueID,
		Identifier: issueID,
		Attempt:    updated.Rounds,
		DelayMS:    continuationDelayMS,
		ContinuationContext: map[string]any{
			"pr_repair": buildPRRepairTemplateMap(c, det, cfg, updated.Rounds),
		},
		ReactionKind:  ReactionKindPRRepair,
		Continuation:  ContinuationTarget{PRNumber: c.Number, Owner: cfg.Owner, Repo: cfg.Repo, Attempt: updated.Rounds},
		Logger:        log,
		IssueIdentity: IssueIdentity{Labels: slices.Clone(issue.Labels), State: issue.State},
	}, onFire, now)
	delete(rt.lastSkip, c.Number)
	log.Info("pr repair: dispatched repair round",
		slog.String("trigger", det.trigger),
		slog.Int("round", updated.Rounds),
		slog.Int("max_rounds", cfg.MaxRounds),
		slog.String("head_sha", c.HeadSHA),
	)
	out.Action = "dispatched"
	return out
}

func (rt *PRRepairRuntime) escalate(ctx context.Context, tracker prRepairTracker, c domain.PRRepairCandidate, issueID string, rec storage.PRRepairRecord, det prRepairDetection, now time.Time, log *slog.Logger, out PRRepairOutcome) PRRepairOutcome {
	cfg := rt.Config
	reason := fmt.Sprintf("Sortie PR repair: PR #%d still has %s after %d automatic repair round(s) (%s); leaving it for a person to decide.",
		c.Number, prRepairTriggerPhrase(det.trigger), rec.Rounds, strings.Join(det.reasons, "; "))
	newly, err := rt.Store.MarkPRRepairEscalated(ctx, storage.PRRepairRecord{
		Owner: cfg.Owner, Repo: cfg.Repo, PRNumber: c.Number, IssueID: issueID, Identifier: issueID,
		EscalatedAt: now, EscalationReason: reason,
	})
	if err != nil {
		log.Warn("pr repair: recording the escalation failed, not escalating", slog.Any("error", err))
		out.Action = "skipped"
		out.SkipReason = "store error"
		return out
	}
	out.Action = "escalated"
	out.Round = rec.Rounds
	if !newly {
		return out
	}
	log.Warn("pr repair: rounds spent, escalating", slog.String("trigger", det.trigger), slog.Int("rounds", rec.Rounds), slog.String("label", cfg.EscalationLabel))
	rec.Owner, rec.Repo, rec.PRNumber, rec.IssueID = cfg.Owner, cfg.Repo, c.Number, issueID
	rec.EscalatedAt, rec.EscalationReason = now, reason
	rec.LabelApplied, rec.CommentPosted = false, false
	rt.finishEscalation(ctx, tracker, rec, log)
	return out
}

// finishEscalation applies the escalation label and comment the record
// does not show as applied yet. Each is applied once.
func (rt *PRRepairRuntime) finishEscalation(ctx context.Context, tracker prRepairTracker, rec storage.PRRepairRecord, log *slog.Logger) {
	label, comment := false, false
	if !rec.LabelApplied {
		if err := tracker.AddLabel(ctx, rec.IssueID, rt.Config.EscalationLabel); err != nil {
			log.Warn("pr repair: escalation label failed, retrying next pass", slog.Any("error", err))
		} else {
			label = true
		}
	}
	if !rec.CommentPosted && rec.EscalationReason != "" {
		if _, err := tracker.CommentIssue(ctx, rec.IssueID, rec.EscalationReason); err != nil {
			log.Warn("pr repair: escalation comment failed, retrying next pass", slog.Any("error", err))
		} else {
			comment = true
		}
	}
	if label || comment {
		if err := rt.Store.MarkPRRepairEscalationApplied(ctx, rec.Owner, rec.Repo, rec.PRNumber, label, comment); err != nil {
			log.Warn("pr repair: recording the escalation actions failed", slog.Any("error", err))
		}
	}
}

// sessionBudgetSpent reports why the issue has no session left, or "".
// Repair rounds count toward the issue's session budget; a round that
// could not run is not spent.
func (rt *PRRepairRuntime) sessionBudgetSpent(ctx context.Context, state *State, issueID string) string {
	if _, held := state.BudgetExhausted[issueID]; held {
		return "budget exhausted"
	}
	sessionBase := sessionBudgetConfig(state.MaxSessions, state.MaxSessionsByType, state.MaxSessionsByLabel).SessionBudget(labelsOfIssue(state, issueID))
	if sessionBase > 0 {
		count, err := rt.Store.CountRunHistoryByIssue(ctx, issueID)
		if err == nil {
			granted := 0
			if view, gErr := rt.Store.ActiveIssueGrants(ctx, issueID); gErr == nil {
				granted = view.Sessions
			}
			if limit := storage.EffectiveSessions(sessionBase, granted); count >= limit {
				return fmt.Sprintf("session budget spent (%d of %d)", count, limit)
			}
		}
	}
	return rt.fixTypeBudgetSpent(ctx, state, issueID)
}

// fixTypeBudgetSpent reports a spent fix cap. The shared ceiling above is
// independent: a fix cap can bind while sessions remain, and a grant does
// not raise the fix cap. A count that cannot be read fails open.
func (rt *PRRepairRuntime) fixTypeBudgetSpent(ctx context.Context, state *State, issueID string) string {
	if sessionTypeBlocked(state, issueID, storage.SessionTypeFix) {
		return "fix session budget spent"
	}
	cap, ok := sessionBudgetConfig(state.MaxSessions, state.MaxSessionsByType, state.MaxSessionsByLabel).SessionTypeCap(storage.SessionTypeFix)
	if !ok {
		return ""
	}
	count, err := rt.Store.CountSessionsByType(ctx, issueID, storage.SessionTypeFix)
	if err != nil {
		return ""
	}
	if count >= cap {
		return fmt.Sprintf("fix session budget spent (%d of %d)", count, cap)
	}
	return ""
}

// prRepairSessionBusy reports why the issue has work in hand, or "". A
// stall that a configured sibling reaction already watches is left to it.
func prRepairSessionBusy(state *State, issueID, trigger string) string {
	if _, running := state.Running[issueID]; running {
		return "session running"
	}
	if _, retrying := state.RetryAttempts[issueID]; retrying {
		return "session retrying"
	}
	if _, claimed := state.Claimed[issueID]; claimed {
		return "issue claimed"
	}
	if _, parked := state.Parked[issueID]; parked {
		return "issue parked"
	}
	switch trigger {
	case PRRepairTriggerCheck:
		if _, watched := state.PendingReactions[ReactionKey(issueID, ReactionKindCI)]; watched {
			return "ci_failure reaction watching"
		}
	case PRRepairTriggerConflict:
		if _, watched := state.PendingReactions[ReactionKey(issueID, ReactionKindMergeConflict)]; watched {
			return "merge_conflicts reaction watching"
		}
	}
	return ""
}

// detectPRRepair classifies the stall a pull request shows. Mergeability
// UNKNOWN is no stall: the provider has not computed it yet.
func detectPRRepair(c domain.PRRepairCandidate, cfg PRRepairConfig) (prRepairDetection, bool) {
	var det prRepairDetection

	conflict := c.Mergeable == "CONFLICTING" || (c.Mergeable != "UNKNOWN" && c.MergeStateStatus == "DIRTY")
	if conflict {
		det.trigger = PRRepairTriggerConflict
		det.fingerprint = "conflict:" + c.HeadSHA
		det.reasons = append(det.reasons, "merge conflicts with "+c.BaseRef)
	}

	if ev, dequeued := prRepairDequeueEvent(c, cfg.DequeueActors); dequeued {
		reason := ev.Reason
		if reason == "" {
			reason = "unknown reason"
		}
		what := "removed from the merge queue"
		if ev.Kind == domain.PRQueueEventAutoMergeDisabled {
			what = "auto-merge disabled"
		}
		det.reasons = append(det.reasons, fmt.Sprintf("%s at %s (%s)", what, ev.At.UTC().Format(time.RFC3339), strings.ToLower(reason)))
		det.dequeueReason = strings.ToLower(reason)
		det.failingChecks = append(det.failingChecks, prRepairFailing(ev.MergeGroupChecks, false, nil)...)
		if det.trigger == "" {
			det.trigger = PRRepairTriggerDequeue
			det.fingerprint = "dequeue:" + ev.At.UTC().Format(time.RFC3339Nano)
		}
	}

	if failing := prRepairFailing(c.HeadChecks, true, cfg.RequiredChecks); len(failing) > 0 {
		names := make([]string, 0, len(failing))
		for _, f := range failing {
			names = append(names, f.Name)
		}
		det.reasons = append(det.reasons, "required checks failing on the head: "+strings.Join(names, ", "))
		if det.trigger == "" {
			det.trigger = PRRepairTriggerCheck
			det.fingerprint = "check:" + c.HeadSHA
			det.failingChecks = failing
		}
	}
	return det, det.trigger != ""
}

// prRepairDequeueEvent returns the merge-queue removal or auto-merge
// disarm that left the pull request out of the queue. It needs an earlier
// arm or enqueue (the event itself proves one), a latest event that is
// the removal or disarm, an actor among actors, no current arm or queue
// entry, and an event newer than the head commit: a removal that tested
// an older head says nothing about the current one.
func prRepairDequeueEvent(c domain.PRRepairCandidate, actors []string) (domain.PRQueueEvent, bool) {
	if c.InMergeQueue || c.AutoMergeArmed || len(c.QueueEvents) == 0 {
		return domain.PRQueueEvent{}, false
	}
	last := c.QueueEvents[0]
	for _, ev := range c.QueueEvents[1:] {
		if !ev.At.Before(last.At) {
			last = ev
		}
	}
	if last.Kind != domain.PRQueueEventRemoved && last.Kind != domain.PRQueueEventAutoMergeDisabled {
		return domain.PRQueueEvent{}, false
	}
	if !prRepairActorAllowed(last.Actor, actors) {
		return domain.PRQueueEvent{}, false
	}
	if !c.HeadCommittedAt.IsZero() && !last.At.After(c.HeadCommittedAt) {
		return domain.PRQueueEvent{}, false
	}
	return last, true
}

func prRepairActorAllowed(actor string, actors []string) bool {
	norm := func(s string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "[bot]") }
	a := norm(actor)
	if a == "" {
		return true
	}
	for _, allowed := range actors {
		if norm(allowed) == a {
			return true
		}
	}
	return false
}

// prRepairFailing returns the failing checks among checks, judging only
// the latest run of each name. With onlyRequired it keeps the checks the
// provider marks required or extraRequired names; merge-group commits
// carry no required flags, so their read passes onlyRequired false.
func prRepairFailing(checks []domain.PRCheck, onlyRequired bool, extraRequired []string) []domain.PRCheck {
	latest := map[string]domain.PRCheck{}
	required := map[string]bool{}
	var order []string
	for _, ch := range checks {
		prev, seen := latest[ch.Name]
		if !seen {
			order = append(order, ch.Name)
		}
		if ch.Required {
			required[ch.Name] = true
		}
		if !seen || !ch.StartedAt.Before(prev.StartedAt) {
			latest[ch.Name] = ch
		}
	}
	var out []domain.PRCheck
	for _, name := range order {
		ch := latest[name]
		if !prRepairFailingConclusions[strings.ToUpper(ch.Conclusion)] {
			continue
		}
		isRequired := required[name] || slices.Contains(extraRequired, name)
		if onlyRequired && !isRequired {
			continue
		}
		ch.Required = isRequired
		out = append(out, ch)
	}
	return out
}

// prRepairSkipLabel returns the first label on the issue or pull request
// that a skip entry matches.
func prRepairSkipLabel(skip []string, labelSets ...[]string) (string, bool) {
	for _, labels := range labelSets {
		for _, l := range labels {
			ll := strings.ToLower(strings.TrimSpace(l))
			for _, s := range skip {
				sl := strings.ToLower(strings.TrimSpace(s))
				if prefix, isPrefix := strings.CutSuffix(sl, "*"); isPrefix {
					if strings.HasPrefix(ll, prefix) {
						return l, true
					}
				} else if ll == sl {
					return l, true
				}
			}
		}
	}
	return "", false
}

var prRepairIssuePlaceholder = regexp.MustCompile(`\{\{\s*issue_number\s*\}\}`)

// prRepairOwnerGatedFile returns the first owner-gated path the pull
// request touches. A file the pull request adds at one of its own issue's
// allowed paths is not gated; changing or deleting such a file is.
func prRepairOwnerGatedFile(files []domain.PRFile, cfg PRRepairConfig, issueID string) (string, bool) {
	allowed := make([]string, 0, len(cfg.AllowOwnIssueAddedPatterns))
	for _, p := range cfg.AllowOwnIssueAddedPatterns {
		allowed = append(allowed, prRepairIssuePlaceholder.ReplaceAllLiteralString(p, issueID))
	}
	for _, f := range files {
		if f.Status == "added" && slices.Contains(allowed, f.Path) {
			continue
		}
		for _, p := range []string{f.Path, f.PreviousPath} {
			if p == "" {
				continue
			}
			for _, g := range cfg.OwnerGatedPaths {
				if prRepairPathMatches(p, g) {
					return p, true
				}
			}
		}
	}
	return "", false
}

func prRepairPathMatches(p, pattern string) bool {
	switch {
	case strings.HasSuffix(pattern, "/"):
		return strings.HasPrefix(p, pattern)
	case strings.ContainsAny(pattern, "*?["):
		ok, _ := path.Match(pattern, p)
		return ok
	default:
		return p == pattern
	}
}

func prRepairTriggerPhrase(trigger string) string {
	switch trigger {
	case PRRepairTriggerConflict:
		return "merge conflicts"
	case PRRepairTriggerDequeue:
		return "a merge-queue failure"
	default:
		return "failing required checks"
	}
}

func buildPRRepairTemplateMap(c domain.PRRepairCandidate, det prRepairDetection, cfg PRRepairConfig, round int) map[string]any {
	checks := make([]any, 0, len(det.failingChecks))
	for _, ch := range det.failingChecks {
		checks = append(checks, map[string]any{"name": ch.Name, "conclusion": ch.Conclusion})
	}
	return map[string]any{
		"trigger":        det.trigger,
		"reasons":        strings.Join(det.reasons, "; "),
		"pr_number":      c.Number,
		"pr_url":         c.URL,
		"owner":          cfg.Owner,
		"repo":           cfg.Repo,
		"branch":         c.HeadRef,
		"base":           c.BaseRef,
		"head_sha":       c.HeadSHA,
		"round":          round,
		"max_rounds":     cfg.MaxRounds,
		"failing_checks": checks,
		"dequeue_reason": det.dequeueReason,
		"migration_dirs": strings.Join(cfg.MigrationDirs, ", "),
		"instructions":   cfg.Instructions,
	}
}
