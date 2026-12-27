package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/pathglob"
)

const (
	autoMergeGateBlockPaths       = "block_paths"
	autoMergeGateMaxLines         = "max_changed_lines"
	autoMergeGateMaxFiles         = "max_changed_files"
	autoMergeGateRequireApproval  = "require_approval_for_paths"
	autoMergeGateFilesUnavailable = "changed_files_unavailable"
)

// PRChangedFilesReader is an optional capability satisfied by SCM
// adapters that can list the files a pull request changes. The
// auto-merge path type-asserts the configured SCMAdapter against this
// interface. Adapters that do not implement it fail closed when a
// diff-aware gate is configured: auto-merge does not run, and the
// issue is handed to a person.
type PRChangedFilesReader interface {
	// ListChangedFiles returns the files the pull request changes, with
	// per-file additions, deletions, and change type. Returns an empty
	// non-nil slice when the pull request changes nothing. Returns a
	// [*domain.SCMError] on failure.
	ListChangedFiles(ctx context.Context, prNumber int, owner, repo string) ([]domain.PRChangedFile, error)
}

// autoMergeDiffHold is a diff gate that blocks an automatic merge.
type autoMergeDiffHold struct {
	Gates        []string
	Paths        []string
	ChangedLines int
	ChangedFiles int
	// Listed is false when the file list could not be read. Counts are
	// then unset.
	Listed bool

	// Reason explains a fail-closed hold. Empty when a configured gate
	// tripped on a file list that was read.
	Reason string
}

func (h autoMergeDiffHold) gateLabel() string {
	return strings.Join(h.Gates, ",")
}

func (h autoMergeDiffHold) subject(headSHA string) string {
	return headSHA + "\n" + h.gateLabel()
}

// diffGatesConfigured reports whether any diff-aware auto-merge gate is on.
func (c AutoMergeReactionConfig) diffGatesConfigured() bool {
	return len(c.RequireApprovalForPaths) > 0 || len(c.BlockPaths) > 0 || c.MaxChangedLines > 0 || c.MaxChangedFiles > 0
}

// applyAutoMergeDiffConfig copies the diff-gate keys out of extra.
// Absent keys leave the gate off. A negative limit or an invalid glob
// fails with the field path.
func applyAutoMergeDiffConfig(cfg *AutoMergeReactionConfig, extra map[string]any) error {
	approval, err := diffGlobList(extra, "require_approval_for_paths")
	if err != nil {
		return err
	}
	blocked, err := diffGlobList(extra, "block_paths")
	if err != nil {
		return err
	}
	lines, err := diffNonNegative(extra, "max_changed_lines")
	if err != nil {
		return err
	}
	files, err := diffNonNegative(extra, "max_changed_files")
	if err != nil {
		return err
	}
	cfg.RequireApprovalForPaths = approval
	cfg.BlockPaths = blocked
	cfg.MaxChangedLines = lines
	cfg.MaxChangedFiles = files
	return nil
}

func diffGlobList(extra map[string]any, key string) ([]string, error) {
	field := "reactions.auto_merge." + key
	v, ok := extra[key]
	if !ok || v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: expected a list of strings, got %T", field, v)
	}
	patterns := make([]string, 0, len(list))
	for i, elem := range list {
		s, sok := elem.(string)
		if !sok {
			return nil, fmt.Errorf("%s[%d]: expected a string, got %T", field, i, elem)
		}
		if err := pathglob.Validate(s); err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", field, i, err)
		}
		patterns = append(patterns, s)
	}
	return patterns, nil
}

func diffNonNegative(extra map[string]any, key string) (int, error) {
	field := "reactions.auto_merge." + key
	v, ok := extra[key]
	if !ok || v == nil {
		return 0, nil
	}
	n, err := toInt(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	if n < 0 {
		return 0, fmt.Errorf("%s: must be >= 0, got %d", field, n)
	}
	return n, nil
}

// judgeAutoMergeDiffGates reports the gates files trip. A false result
// means the pull request may merge. require_approval_for_paths trips
// only when decision is not an approval.
func judgeAutoMergeDiffGates(cfg AutoMergeReactionConfig, files []domain.PRChangedFile, decision domain.ReviewDecision) (autoMergeDiffHold, bool) {
	hold := autoMergeDiffHold{
		ChangedFiles: len(files),
		Listed:       true,
	}
	for _, file := range files {
		hold.ChangedLines = addDiffLines(hold.ChangedLines, file.Additions, file.Deletions)
	}

	if paths := matchingDiffPaths(cfg.BlockPaths, files); len(paths) > 0 {
		hold.Gates = append(hold.Gates, autoMergeGateBlockPaths)
		hold.Paths = append(hold.Paths, paths...)
	}
	if cfg.MaxChangedLines > 0 && hold.ChangedLines > cfg.MaxChangedLines {
		hold.Gates = append(hold.Gates, autoMergeGateMaxLines)
	}
	if cfg.MaxChangedFiles > 0 && hold.ChangedFiles > cfg.MaxChangedFiles {
		hold.Gates = append(hold.Gates, autoMergeGateMaxFiles)
	}
	if paths := matchingDiffPaths(cfg.RequireApprovalForPaths, files); len(paths) > 0 && decision != domain.ReviewDecisionApproved {
		hold.Gates = append(hold.Gates, autoMergeGateRequireApproval)
		hold.Paths = appendUniquePaths(hold.Paths, paths)
	}
	if len(hold.Gates) == 0 {
		return autoMergeDiffHold{}, false
	}
	return hold, true
}

func addDiffLines(total, additions, deletions int) int {
	if additions < 0 {
		additions = 0
	}
	if deletions < 0 {
		deletions = 0
	}
	if additions > math.MaxInt-total {
		return math.MaxInt
	}
	total += additions
	if deletions > math.MaxInt-total {
		return math.MaxInt
	}
	return total + deletions
}

func matchingDiffPaths(patterns []string, files []domain.PRChangedFile) []string {
	if len(patterns) == 0 {
		return nil
	}
	var matched []string
	seen := map[string]struct{}{}
	for _, file := range files {
		for _, repoPath := range []string{file.Path, file.PreviousPath} {
			if repoPath == "" {
				continue
			}
			if _, ok := seen[repoPath]; ok {
				continue
			}
			if !pathMatchesAny(patterns, repoPath) {
				continue
			}
			seen[repoPath] = struct{}{}
			matched = append(matched, repoPath)
		}
	}
	return matched
}

func appendUniquePaths(dst, src []string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, path := range dst {
		seen[path] = struct{}{}
	}
	for _, path := range src {
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		dst = append(dst, path)
	}
	return dst
}

func pathMatchesAny(patterns []string, repoPath string) bool {
	for _, pattern := range patterns {
		if pathglob.Match(pattern, repoPath) {
			return true
		}
	}
	return false
}

// readAutoMergeDiffHold lists changed files and judges the configured
// gates. When the adapter cannot list files, the hold fails closed.
// A false result means no gate is configured or none tripped.
func readAutoMergeDiffHold(ctx context.Context, params ReconcileParams, data *AutoMergeReactionData, decision domain.ReviewDecision) (autoMergeDiffHold, bool) {
	cfg := params.AutoMergeConfig
	if !cfg.diffGatesConfigured() {
		return autoMergeDiffHold{}, false
	}
	reader, ok := params.SCMAdapter.(PRChangedFilesReader)
	if !ok {
		return autoMergeDiffHold{
			Gates:  []string{autoMergeGateFilesUnavailable},
			Reason: "adapter does not list changed files",
		}, true
	}
	files, err := reader.ListChangedFiles(ctx, data.PRNumber, data.Owner, data.Repo)
	if err != nil {
		return autoMergeDiffHold{
			Gates:  []string{autoMergeGateFilesUnavailable},
			Reason: err.Error(),
		}, true
	}
	return judgeAutoMergeDiffGates(cfg, files, decision)
}

// blockAutoMergeForDiff hands the issue to a person and re-enqueues the
// entry. A later pass whose gates no longer trip ends the hold and may
// merge. The configured escalation action applies once per subject, and
// again when the head or the tripped gates change.
func blockAutoMergeForDiff(
	state *State,
	params ReconcileParams,
	pending *PendingReaction,
	data *AutoMergeReactionData,
	hold autoMergeDiffHold,
	headSHA string,
	now time.Time,
	pollInterval time.Duration,
	log *slog.Logger,
	ctx context.Context,
	metrics domain.Metrics,
) {
	log.Warn("auto_merge blocked by diff gate",
		slog.Int("pr_number", data.PRNumber),
		slog.String("head_sha", headSHA),
		slog.String("gate", hold.gateLabel()),
		slog.String("reason", hold.Reason),
		slog.Any("paths", hold.Paths),
		slog.Int("changed_lines", hold.ChangedLines),
		slog.Int("changed_files", hold.ChangedFiles),
	)

	subject := hold.subject(headSHA)
	if pending.escalationStands() && pending.EscalationTrigger == EscalationTriggerDiffGate && pending.EscalationSubject != subject {
		endEscalation(ctx, params.Store, pending, log)
	}
	if beginEscalation(ctx, state, params.Store, pending, EscalationTriggerDiffGate, subject, now, log) {
		applyAutoMergeDiffEscalation(state, params, pending, data, hold, headSHA, log, ctx, metrics)
	}
	if err := params.Store.DeleteReactionFingerprint(ctx, pending.IssueID, ReactionKindAutoMerge); err != nil {
		log.Warn("auto_merge fingerprint delete failed during escalation",
			slog.Any("error", err),
		)
	}
	pending.PendingRetryAt = freshNow(params).Add(pollInterval)
	requeueReaction(state, ReactionKey(pending.IssueID, ReactionKindAutoMerge), pending, waitPollInterval)
}

func applyAutoMergeDiffEscalation(
	state *State,
	params ReconcileParams,
	pending *PendingReaction,
	data *AutoMergeReactionData,
	hold autoMergeDiffHold,
	headSHA string,
	log *slog.Logger,
	ctx context.Context,
	metrics domain.Metrics,
) {
	facts := domain.AutoMergeEscalationFacts{
		PRNumber:     data.PRNumber,
		Turns:        state.ReactionAttempts[ReactionKey(pending.IssueID, ReactionKindAutoMerge)],
		Gate:         hold.gateLabel(),
		Paths:        hold.Paths,
		HeadSHA:      headSHA,
		ChangedLines: hold.ChangedLines,
		ChangedFiles: hold.ChangedFiles,
		DiffRead:     hold.Listed,
	}
	delivery := params.Router.Route(reactionNotification(domain.EventEscalationAutoMerge, pending, facts))

	if params.AutoMergeConfig.Escalation == "label" {
		label := params.AutoMergeConfig.EscalationLabel
		if label == "" {
			label = "needs-human"
		}
		if params.TrackerAdapter != nil {
			issueID := pending.IssueID
			tracker := params.TrackerAdapter
			escalLog := log
			state.TrackerOpsWg.Go(func() {
				dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				if err := tracker.AddLabel(dctx, issueID, label); err != nil {
					escalLog.Warn("auto_merge escalation label failed",
						slog.Any("error", err),
					)
				}
			})
		}
	}
	publishEscalation(ctx, &state.TrackerOpsWg, delivery, log, nil, func(err error) {
		log.Warn("auto_merge escalation comment failed", slog.Any("error", err))
	})
	metrics.IncAutoMergeReactions("escalated")
}
