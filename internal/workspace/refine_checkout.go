package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// refineHookTimeoutMS is the checkout hook limit when the workflow's
// hooks.timeout_ms is not positive.
const refineHookTimeoutMS = 60000

// RefineCheckoutParams holds the inputs for [PopulateRefineScratch].
type RefineCheckoutParams struct {
	// Path is the empty scratch directory made by [CreateRefineScratch].
	Path string

	// IssueID and Identifier fill the SORTIE_* hook environment.
	IssueID    string
	Identifier string

	// Attempt is the attempt number for SORTIE_ATTEMPT.
	Attempt int

	// RuleName is the dispatch rule the refinement session runs under.
	// When non-empty, the hook receives SORTIE_RULE_NAME.
	RuleName string

	// TargetBranch is the dispatch's resolved target branch, exported
	// to the hook as SORTIE_TARGET_BRANCH.
	TargetBranch string

	// Script is the checkout script, the workflow's after_create hook.
	// Empty means there is nothing to run.
	Script string

	// TimeoutMS is the hook limit. A non-positive value selects 60000.
	TimeoutMS int

	Logger *slog.Logger
}

// PopulateRefineScratch gives a refinement scratch directory a read-only
// working copy of the repository by running the workflow's after_create
// hook in it. That hook is what populates a new per-issue workspace, so a
// scratch directory populated by it holds the same tree, cut fresh from the
// remote, and is thrown away with the directory. Nothing is written to the
// per-issue workspace, and no before_run hook runs, so the issue's own
// branch checkout is never touched.
//
// The hook sees the usual SORTIE_* variables, with SORTIE_WORKSPACE set to
// the scratch directory, plus SORTIE_REFINE=1 so a script can tell a
// refinement checkout from a coding workspace.
//
// A failed or timed-out hook empties the directory again, so the session
// never sees a half-made clone, and returns the error. The caller decides
// whether the session runs without a checkout. A missing script returns nil
// and runs nothing.
func PopulateRefineScratch(ctx context.Context, p RefineCheckoutParams) error {
	if p.Script == "" {
		return nil
	}
	logger := p.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timeout := p.TimeoutMS
	if timeout <= 0 {
		timeout = refineHookTimeoutMS
	}
	env := HookEnv(p.IssueID, p.Identifier, p.Path, p.Attempt, "", p.RuleName, p.TargetBranch)
	env["SORTIE_REFINE"] = "1"

	logger.InfoContext(ctx, "running hook", slog.String("hook", "after_create"), slog.String("purpose", "refinement_checkout"), slog.String("workspace", p.Path))
	res, err := RunHook(ctx, HookParams{Script: p.Script, Dir: p.Path, Env: env, TimeoutMS: timeout})
	if err != nil {
		if he, ok := errors.AsType[*HookError](err); ok {
			logHookLeftovers(ctx, logger, "after_create", p.Path, he.TerminatedLeftovers)
		}
		if clearErr := clearIncompleteWorkspace(p.Path); clearErr != nil {
			return fmt.Errorf("%w (and clearing the scratch directory failed: %v)", err, clearErr)
		}
		return err
	}
	logHookLeftovers(ctx, logger, "after_create", p.Path, res.TerminatedLeftovers)
	if res.Output != "" {
		logger.DebugContext(ctx, "hook completed", slog.String("hook", "after_create"), slog.String("workspace", p.Path), slog.String("hook_output", res.Output))
	}
	return nil
}

// HasCheckout reports whether dir holds any entry, which is to say whether
// the checkout hook put anything there. It is read before the session starts,
// while the directory holds only what the hook wrote.
func HasCheckout(dir string) bool {
	entries, err := os.ReadDir(filepath.Clean(dir))
	return err == nil && len(entries) > 0
}
