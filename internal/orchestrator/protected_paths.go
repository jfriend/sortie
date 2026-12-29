package orchestrator

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/workspace"
)

// evaluateProtectedPaths runs the post-run check for a worker that has a
// workspace. A run with no workspace path has nothing to compare and is not
// a violation. An inspection error blocks, because a diff that cannot be
// read is not evidence that the protected paths are untouched.
func evaluateProtectedPaths(ctx context.Context, result WorkerResult) (bool, string) {
	if result.WorkspacePath == "" {
		return false, ""
	}
	checkCtx, cancel := context.WithTimeout(ctx, handoffEvidenceTimeout)
	defer cancel()

	since := ""
	if result.HandoffEvidenceBaseline != nil {
		since = result.HandoffEvidenceBaseline.Commit
	}
	report, err := workspace.CheckProtectedPaths(checkCtx, result.WorkspacePath, workspace.ProtectedPathRequest{
		Patterns:        result.ProtectedPaths.ProtectedPaths,
		AlsoSince:       since,
		IncludeWorktree: true,
		TargetBranch:    result.TargetBranch,
	})
	if err != nil {
		return true, fmt.Sprintf("protected path check failed: %s", err.Error())
	}
	if len(report.Paths) == 0 {
		return false, ""
	}
	return true, report.Reason
}

func parkForProtectedPath(ctx context.Context, state *State, workerResult WorkerResult, entry *RunningEntry, followed parkedRun, observed string, params HandleWorkerExitParams, metrics domain.Metrics, log *slog.Logger) {
	if observed == "" && entry != nil {
		observed = entry.Issue.State
	}
	display := ""
	var identity IssueIdentity
	if entry != nil {
		display = entry.Issue.DisplayID
		identity = issueIdentityOf(entry.Issue)
	}
	parkIssue(state, parkIssueParams{
		IssueID:        workerResult.IssueID,
		Identifier:     workerResult.Identifier,
		DisplayID:      display,
		IssueIdentity:  identity,
		Run:            followed,
		ObservedState:  observed,
		Reason:         parkReasonProtectedPath,
		Label:          workerResult.ProtectedPaths.EffectiveLabel(),
		Store:          params.Store,
		TrackerAdapter: params.TrackerAdapter,
		Metrics:        metrics,
		Logger:         log,
		Ctx:            ctx,
	})
}
