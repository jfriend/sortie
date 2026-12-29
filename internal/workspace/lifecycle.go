package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sortie-ai/sortie/internal/agent/procutil"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/workspacekit"
)

// afterCreateMarker is the file under .sortie that records a successful
// after_create for this workspace. An existing directory without it has
// not completed population unless it is already a usable work tree.
const afterCreateMarker = "after_create"

// targetBranchMarker is the file under .sortie that records the target
// branch a workspace was prepared for.
const targetBranchMarker = "target-branch"

// logHookLeftovers logs the INFO record naming a hook that exited on
// its own and left a process of its tree behind, when the reap's
// termination reached one.
func logHookLeftovers(ctx context.Context, logger *slog.Logger, hook, workspacePath string, terminatedLeftovers bool) {
	if !terminatedLeftovers {
		return
	}
	logger.InfoContext(ctx, procutil.LeftoversTerminatedMessage, //nolint:sloglint // procutil.LeftoversTerminatedMessage is a fixed string constant
		slog.String("hook", hook), slog.String("workspace", workspacePath))
}

// HookEnv returns the standard SORTIE_* environment variables for
// hook execution. The attempt value is formatted as a decimal string;
// a zero or negative attempt is rendered as "0". When sshHost is
// non-empty, SORTIE_SSH_HOST is included in the returned map. When
// ruleName, the second optional argument after sshHost, is non-empty,
// SORTIE_RULE_NAME is included as well. When a third optional argument
// is present, SORTIE_TARGET_BRANCH is set to it (even when empty), so
// an inherited parent value never overrides the resolved target.
func HookEnv(issueID, identifier, workspacePath string, attempt int, sshHostAndRuleName ...string) map[string]string {
	if attempt < 0 {
		attempt = 0
	}
	env := map[string]string{
		"SORTIE_ISSUE_ID":         issueID,
		"SORTIE_ISSUE_IDENTIFIER": identifier,
		"SORTIE_WORKSPACE":        workspacePath,
		"SORTIE_ATTEMPT":          strconv.Itoa(attempt),
	}
	if len(sshHostAndRuleName) > 0 && sshHostAndRuleName[0] != "" {
		env["SORTIE_SSH_HOST"] = sshHostAndRuleName[0]
	}
	if len(sshHostAndRuleName) > 1 && sshHostAndRuleName[1] != "" {
		env["SORTIE_RULE_NAME"] = sshHostAndRuleName[1]
	}
	if len(sshHostAndRuleName) > 2 {
		env["SORTIE_TARGET_BRANCH"] = sshHostAndRuleName[2]
	}
	return env
}

// PrepareParams holds the inputs for workspace preparation before an
// agent run. Construct from orchestrator state at dispatch time.
type PrepareParams struct {
	// Root is the workspace root directory (from config).
	Root string

	// Identifier is the issue identifier used to derive the workspace key.
	Identifier string

	// IssueID is the tracker-assigned issue ID (for hook env vars).
	IssueID string

	// Attempt is the retry attempt number (0 or positive).
	Attempt int

	// AfterCreate is the after_create hook script. Empty means no hook.
	AfterCreate string

	// BeforeRun is the before_run hook script. Empty means no hook.
	BeforeRun string

	// HookTimeoutMS is the timeout for each hook invocation.
	HookTimeoutMS int

	// Logger is the structured logger for hook lifecycle events.
	// If nil, [slog.Default] is used.
	Logger *slog.Logger

	// SSHHost is the SSH destination host for the worker. When non-empty,
	// hooks receive SORTIE_SSH_HOST in their environment.
	SSHHost string

	// RuleName is the dispatch rule the run was dispatched under. When
	// non-empty, hooks receive SORTIE_RULE_NAME in their environment.
	RuleName string

	// TargetBranch is the dispatch's resolved target branch, always
	// exported to hooks as SORTIE_TARGET_BRANCH, whether or not
	// enforcement is on. Empty leaves the variable empty.
	TargetBranch string

	// EnforceTargetBranch gates the workspace target record: only
	// when true is the record written (when absent) and an existing
	// mismatching record refused. When false, preparation behaves
	// exactly as it did before target recording existed, apart from
	// the exported hook value.
	EnforceTargetBranch bool

	// ConfiguredBaseBranch is the configured fallback target. An
	// existing workspace with no target record is accepted only when
	// TargetBranch equals it.
	ConfiguredBaseBranch string

	// PreRunFunc is an optional callback invoked after directory creation
	// (and the after_create hook, if applicable) but before the before_run
	// hook. Receives the absolute workspace path. Nil means no-op.
	PreRunFunc func(workspacePath string)
}

// PrepareResult holds the outcome of successful workspace preparation.
type PrepareResult struct {
	// Key is the sanitized workspace directory name.
	Key string

	// Path is the absolute workspace path.
	Path string

	// CreatedNow is true when the workspace directory was newly created.
	CreatedNow bool
}

// Prepare ensures a workspace directory exists for the given issue
// and runs the applicable lifecycle hooks (after_create when the
// directory is new or population never finished, then before_run).
// Returns a [PrepareResult] on success.
//
// An existing directory runs after_create when no completion marker
// is present and the directory is not already a usable work tree: no
// `.git`, and no entry other than `.sortie`. That directory is emptied
// first so the hook sees the same empty tree a new workspace does. A
// work tree that predates the marker is reused, and the marker is
// written for the next run.
//
// Failure semantics:
//   - after_create failure is fatal: the workspace directory is
//     removed (transactional rollback) so the next retry starts with
//     a clean slate.
//   - before_run failure is fatal: returns error. The workspace
//     directory is preserved (it may contain prior agent work).
//
// The context controls cancellation for hook execution. If the context
// is already cancelled when Prepare is called, it returns immediately
// without touching the filesystem.
func Prepare(ctx context.Context, params PrepareParams) (PrepareResult, error) {
	if err := ctx.Err(); err != nil {
		return PrepareResult{}, err
	}

	logger := params.Logger
	if logger == nil {
		logger = slog.Default()
	}

	wsResult, err := Ensure(params.Root, params.Identifier)
	if err != nil {
		return PrepareResult{}, err
	}

	env := HookEnv(params.IssueID, params.Identifier, wsResult.Path, params.Attempt, params.SSHHost, params.RuleName, params.TargetBranch)

	if params.EnforceTargetBranch {
		if err := checkTargetBranchRecord(wsResult, params.TargetBranch, params.ConfiguredBaseBranch); err != nil {
			return PrepareResult{}, err
		}
	}

	runAfterCreate := params.AfterCreate != "" && shouldRunAfterCreate(wsResult)
	if runAfterCreate && !wsResult.CreatedNow {
		logger.InfoContext(ctx, "workspace population incomplete, running after_create",
			slog.String("workspace", wsResult.Path))
		if clearErr := clearIncompleteWorkspace(wsResult.Path); clearErr != nil {
			return PrepareResult{}, clearErr
		}
	}

	if runAfterCreate {
		logger.InfoContext(ctx, "running hook", slog.String("hook", "after_create"), slog.String("workspace", wsResult.Path))
		res, hookErr := RunHook(ctx, HookParams{
			Script:    params.AfterCreate,
			Dir:       wsResult.Path,
			Env:       env,
			TimeoutMS: params.HookTimeoutMS,
		})
		if hookErr != nil {
			var he *HookError
			errors.As(hookErr, &he)
			attrs := []slog.Attr{slog.String("hook", "after_create"), slog.String("workspace", wsResult.Path), slog.Any("error", hookErr)}
			if he != nil && he.Output != "" {
				attrs = append(attrs, slog.String("hook_output", he.Output))
			}
			logger.LogAttrs(ctx, slog.LevelWarn, "after_create hook failed, rolling back workspace", attrs...)
			if he != nil {
				logHookLeftovers(ctx, logger, "after_create", wsResult.Path, he.TerminatedLeftovers)
			}
			if rmErr := removeWorkspaceTree(wsResult.Path); rmErr != nil {
				logger.ErrorContext(ctx, "workspace rollback failed after after_create hook error",
					slog.String("workspace", wsResult.Path), slog.Any("rollback_error", rmErr))
			}
			return PrepareResult{}, hookErr
		}
		logHookLeftovers(ctx, logger, "after_create", wsResult.Path, res.TerminatedLeftovers)
		// A successful hook that produced no output emits no record here;
		// the preceding "running hook" info record already marks that the
		// hook ran.
		if res.Output != "" {
			logger.DebugContext(ctx, "hook completed", slog.String("hook", "after_create"), slog.String("workspace", wsResult.Path), slog.String("hook_output", res.Output))
		}
		if markErr := markAfterCreate(wsResult.Path); markErr != nil {
			logger.WarnContext(ctx, "after_create marker write failed",
				slog.String("workspace", wsResult.Path), slog.Any("error", markErr))
		}
	} else if params.AfterCreate != "" && !afterCreateMarked(wsResult.Path) {
		// A checkout that predates the marker is already populated.
		// Record that so a later run does not inspect it again.
		if markErr := markAfterCreate(wsResult.Path); markErr != nil {
			logger.WarnContext(ctx, "after_create marker write failed",
				slog.String("workspace", wsResult.Path), slog.Any("error", markErr))
		}
	}

	if params.EnforceTargetBranch && params.TargetBranch != "" && !targetBranchRecordExists(wsResult.Path) &&
		(params.AfterCreate != "" || params.BeforeRun != "" || populationValid(wsResult.Path)) {
		if recErr := writeTargetBranchRecord(wsResult.Path, params.TargetBranch); recErr != nil {
			// Without the record, a later attempt cannot tell which
			// branch this workspace was cut from, so preparation stops
			// here rather than running before_run against a checkout
			// whose target is unrecorded.
			return PrepareResult{}, fmt.Errorf("record the workspace target branch: %w; fix the workspace directory or remove it and retry", recErr)
		}
	}

	if params.PreRunFunc != nil {
		params.PreRunFunc(wsResult.Path)
	}

	if params.BeforeRun != "" {
		logger.InfoContext(ctx, "running hook", slog.String("hook", "before_run"), slog.String("workspace", wsResult.Path))
		res, hookErr := RunHook(ctx, HookParams{
			Script:    params.BeforeRun,
			Dir:       wsResult.Path,
			Env:       env,
			TimeoutMS: params.HookTimeoutMS,
		})
		if hookErr != nil {
			var he *HookError
			errors.As(hookErr, &he)
			attrs := []slog.Attr{slog.String("hook", "before_run"), slog.String("workspace", wsResult.Path), slog.Any("error", hookErr)}
			if he != nil && he.Output != "" {
				attrs = append(attrs, slog.String("hook_output", he.Output))
			}
			logger.LogAttrs(ctx, slog.LevelWarn, "before_run hook failed", attrs...)
			if he != nil {
				logHookLeftovers(ctx, logger, "before_run", wsResult.Path, he.TerminatedLeftovers)
			}
			return PrepareResult{}, hookErr
		}
		logHookLeftovers(ctx, logger, "before_run", wsResult.Path, res.TerminatedLeftovers)
		if res.Output != "" {
			logger.DebugContext(ctx, "hook completed", slog.String("hook", "before_run"), slog.String("workspace", wsResult.Path), slog.String("hook_output", res.Output))
		}
	}

	return PrepareResult(wsResult), nil
}

// shouldRunAfterCreate reports whether after_create still has to
// populate path. A directory created during this call always does. An
// existing directory does when population never finished.
func shouldRunAfterCreate(ws EnsureResult) bool {
	if ws.CreatedNow {
		return true
	}
	if afterCreateMarked(ws.Path) {
		return false
	}
	return !populationValid(ws.Path)
}

// afterCreateMarked reports whether the completion marker is a regular
// file. A link or any other entry does not count.
func afterCreateMarked(path string) bool {
	fi, err := os.Lstat(filepath.Join(path, workspacekit.SortieDir, afterCreateMarker))
	if err != nil {
		return false
	}
	return fi.Mode().IsRegular()
}

// populationValid reports whether path already holds a checkout or
// other completed population: a Git metadata entry, or any directory
// entry other than .sortie. An empty directory, and one that holds
// only .sortie, has not been populated.
func populationValid(path string) bool {
	if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
		return true
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Name() != workspacekit.SortieDir {
			return true
		}
	}
	return false
}

// clearIncompleteWorkspace removes every entry in path so after_create
// runs in an empty directory. The directory itself stays.
func clearIncompleteWorkspace(path string) error {
	// A read-only directory cannot be emptied or read for listing
	// reliably; make the directory itself owner-writable first. This
	// is a no-op for a directory that already permits it.
	ensureDirOwnerWritable(path)
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("read incomplete workspace: %w", err)
	}
	for _, entry := range entries {
		if err := removeWorkspaceTree(filepath.Join(path, entry.Name())); err != nil {
			return fmt.Errorf("clear incomplete workspace: %w", err)
		}
	}
	return nil
}

// markAfterCreate records that after_create has finished for path.
func markAfterCreate(path string) error {
	dir, err := workspacekit.OpenSortieDir(path, true)
	if err != nil {
		return err
	}
	defer dir.Close() //nolint:errcheck // the directory handle is not needed once the marker is written
	return workspacekit.ReplaceFile(dir, afterCreateMarker, nil)
}

// TargetBranchRecord returns the target branch recorded for the
// workspace at path, or "" when no record exists or it cannot be read.
func TargetBranchRecord(path string) string {
	data, err := workspacekit.ReadSortieFile(path, targetBranchMarker, 4096)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// validatedTargetBranchRecord returns the recorded target branch for
// path when it is a well-formed branch name, and "" otherwise. The
// record lives inside the workspace, where the agent can write it, so
// it is validated before it is exported anywhere (for example to a
// cleanup hook's environment).
func validatedTargetBranchRecord(path string) string {
	recorded := TargetBranchRecord(path)
	if recorded == "" || domain.ValidateTargetBranch(recorded, "") != nil {
		return ""
	}
	return recorded
}

func targetBranchRecordExists(path string) bool {
	fi, err := os.Lstat(filepath.Join(path, workspacekit.SortieDir, targetBranchMarker))
	if err != nil {
		return false
	}
	return fi.Mode().IsRegular()
}

func writeTargetBranchRecord(path, branch string) error {
	dir, err := workspacekit.OpenSortieDir(path, true)
	if err != nil {
		return err
	}
	defer dir.Close() //nolint:errcheck // the directory handle is not needed once the marker is written
	if err := workspacekit.ReplaceFile(dir, ".gitignore", []byte("*\n")); err != nil {
		return err
	}
	return workspacekit.ReplaceFile(dir, targetBranchMarker, []byte(branch))
}

// checkTargetBranchRecord enforces the recorded target before any hook
// runs. A directory created by this call has nothing recorded and is
// accepted. An existing workspace whose record names a different
// branch is refused untouched. An existing workspace with no record is
// accepted only when the effective target equals the configured base
// branch. An empty target disables the check (legacy callers).
func checkTargetBranchRecord(wsResult EnsureResult, target, configuredBase string) error {
	if target == "" || wsResult.CreatedNow {
		return nil
	}
	if !targetBranchRecordExists(wsResult.Path) {
		if target == configuredBase || !populationValid(wsResult.Path) {
			return nil
		}
		return fmt.Errorf("workspace has no recorded target branch and the effective target differs from the configured base branch; refusing to reuse it; recover by removing the workspace directory so it is prepared again for the effective target, or restore the declaration that matches its checkout")
	}
	if recorded := TargetBranchRecord(wsResult.Path); recorded != target {
		return fmt.Errorf("workspace target branch mismatch: recorded %q, effective %q; refusing to reuse it; recover by restoring the declaration to %q, or by removing the workspace directory so it is prepared again for the effective target", recorded, target, recorded)
	}
	return nil
}

// FinishParams holds the inputs for post-agent-run hook execution.
type FinishParams struct {
	// Path is the absolute workspace directory path.
	Path string

	// Identifier is the issue identifier (for hook env vars).
	Identifier string

	// IssueID is the tracker-assigned issue ID (for hook env vars).
	IssueID string

	// Attempt is the retry attempt number.
	Attempt int

	// AfterRun is the after_run hook script. Empty means no hook.
	AfterRun string

	// HookTimeoutMS is the timeout for the hook invocation.
	HookTimeoutMS int

	// Logger is the structured logger. If nil, [slog.Default] is used.
	Logger *slog.Logger

	// SSHHost is the SSH destination host. When non-empty, hooks receive
	// SORTIE_SSH_HOST in their environment.
	SSHHost string

	// RuleName is the dispatch rule the run was dispatched under. When
	// non-empty, hooks receive SORTIE_RULE_NAME in their environment.
	RuleName string

	// SelfReviewStatus is the self-review outcome for hook env.
	// "disabled", "passed", "cap_reached", or "error". Empty treated as "disabled".
	SelfReviewStatus string

	// SelfReviewSummaryPath is the absolute path to .sortie/review_summary.md.
	// Empty when self-review did not run or the summary was not written.
	SelfReviewSummaryPath string

	// RunOutcome is how the attempt ended, exported to the hook as
	// SORTIE_RUN_OUTCOME: "succeeded", "stopped", "failed", or "cancelled".
	RunOutcome string

	// TargetBranch is the dispatch's resolved target branch, exported
	// to the hook as SORTIE_TARGET_BRANCH.
	TargetBranch string
}

// Finish runs the after_run hook if configured. Failure is logged and
// ignored; this function never returns an error.
//
// The parent context is detached via [context.WithoutCancel] so that
// teardown hooks run even when the worker context has been cancelled
// (stall timeout, SIGTERM, reconciliation). Hook execution time is
// still bounded by HookTimeoutMS.
func Finish(ctx context.Context, params FinishParams) {
	if params.AfterRun == "" {
		return
	}

	logger := params.Logger
	if logger == nil {
		logger = slog.Default()
	}

	detachedCtx := context.WithoutCancel(ctx)
	env := HookEnv(params.IssueID, params.Identifier, params.Path, params.Attempt, params.SSHHost, params.RuleName, params.TargetBranch)

	reviewStatus := params.SelfReviewStatus
	if reviewStatus == "" {
		reviewStatus = "disabled"
	}
	env["SORTIE_SELF_REVIEW_STATUS"] = reviewStatus
	env["SORTIE_RUN_OUTCOME"] = params.RunOutcome
	if params.SelfReviewSummaryPath != "" {
		env["SORTIE_SELF_REVIEW_SUMMARY_PATH"] = params.SelfReviewSummaryPath
	}

	logger.InfoContext(ctx, "running hook", slog.String("hook", "after_run"), slog.String("workspace", params.Path))
	res, hookErr := RunHook(detachedCtx, HookParams{
		Script:    params.AfterRun,
		Dir:       params.Path,
		Env:       env,
		TimeoutMS: params.HookTimeoutMS,
	})
	if hookErr != nil {
		var he *HookError
		errors.As(hookErr, &he)
		attrs := []slog.Attr{slog.String("hook", "after_run"), slog.String("workspace", params.Path), slog.Any("error", hookErr)}
		if he != nil && he.Output != "" {
			attrs = append(attrs, slog.String("hook_output", he.Output))
		}
		logger.LogAttrs(ctx, slog.LevelWarn, "after_run hook failed", attrs...)
		if he != nil {
			logHookLeftovers(ctx, logger, "after_run", params.Path, he.TerminatedLeftovers)
		}
	} else {
		logHookLeftovers(ctx, logger, "after_run", params.Path, res.TerminatedLeftovers)
		if res.Output != "" {
			logger.DebugContext(ctx, "hook completed", slog.String("hook", "after_run"), slog.String("workspace", params.Path), slog.String("hook_output", res.Output))
		}
	}
}

// CleanupParams holds the inputs for workspace directory removal.
type CleanupParams struct {
	// Root is the workspace root directory.
	Root string

	// Identifier is the issue identifier.
	Identifier string

	// IssueID is the tracker-assigned issue ID (for hook env vars).
	IssueID string

	// Attempt is the retry attempt number (for hook env vars).
	Attempt int

	// BeforeRemove is the before_remove hook script. Empty means no hook.
	BeforeRemove string

	// HookTimeoutMS is the timeout for the hook invocation.
	HookTimeoutMS int

	// Logger is the structured logger. If nil, [slog.Default] is used.
	Logger *slog.Logger

	// SSHHost is the SSH destination host. When non-empty, hooks receive
	// SORTIE_SSH_HOST in their environment.
	SSHHost string

	// RuleName is the dispatch rule the run was dispatched under. When
	// non-empty, hooks receive SORTIE_RULE_NAME in their environment.
	RuleName string

	// TargetBranch is the resolved target branch, exported to the hook
	// as SORTIE_TARGET_BRANCH. Empty falls back to the workspace's
	// recorded target branch.
	TargetBranch string
}

// Cleanup removes a workspace directory for the given issue, running
// the before_remove hook first if configured. The before_remove hook
// failure is logged and ignored; removal still proceeds.
//
// The parent context is detached via [context.WithoutCancel] so that
// the before_remove hook runs even when the caller's context has been
// cancelled. Hook execution time is still bounded by HookTimeoutMS.
//
// Returns nil if the workspace directory does not exist (idempotent).
// Returns an error if path computation fails or directory removal fails.
func Cleanup(ctx context.Context, params CleanupParams) error {
	pathResult, err := ComputePath(params.Root, params.Identifier)
	if err != nil {
		return err
	}

	_, statErr := os.Stat(pathResult.Path)
	if os.IsNotExist(statErr) {
		return nil
	}

	logger := params.Logger
	if logger == nil {
		logger = slog.Default()
	}

	detachedCtx := context.WithoutCancel(ctx)
	target := params.TargetBranch
	if target == "" {
		target = validatedTargetBranchRecord(pathResult.Path)
	}
	env := HookEnv(params.IssueID, params.Identifier, pathResult.Path, params.Attempt, params.SSHHost, params.RuleName, target)

	if params.BeforeRemove != "" {
		logger.InfoContext(ctx, "running hook", slog.String("hook", "before_remove"), slog.String("workspace", pathResult.Path))
		res, hookErr := RunHook(detachedCtx, HookParams{
			Script:    params.BeforeRemove,
			Dir:       pathResult.Path,
			Env:       env,
			TimeoutMS: params.HookTimeoutMS,
		})
		if hookErr != nil {
			var he *HookError
			errors.As(hookErr, &he)
			attrs := []slog.Attr{slog.String("hook", "before_remove"), slog.String("workspace", pathResult.Path), slog.Any("error", hookErr)}
			if he != nil && he.Output != "" {
				attrs = append(attrs, slog.String("hook_output", he.Output))
			}
			logger.LogAttrs(ctx, slog.LevelWarn, "before_remove hook failed", attrs...)
			if he != nil {
				logHookLeftovers(ctx, logger, "before_remove", pathResult.Path, he.TerminatedLeftovers)
			}
		} else {
			logHookLeftovers(ctx, logger, "before_remove", pathResult.Path, res.TerminatedLeftovers)
			if res.Output != "" {
				logger.DebugContext(ctx, "hook completed", slog.String("hook", "before_remove"), slog.String("workspace", pathResult.Path), slog.String("hook_output", res.Output))
			}
		}
	}

	return removeWorkspaceTree(pathResult.Path)
}

// CleanupByPathParams holds the inputs for workspace directory removal
// when the absolute path is already known. Unlike [CleanupParams], this
// does not require a workspace root or identifier-to-path derivation.
type CleanupByPathParams struct {
	// Path is the absolute workspace directory path to remove.
	Path string

	// Identifier is the issue identifier (for hook env vars and logging).
	Identifier string

	// IssueID is the tracker-assigned issue ID (for hook env vars).
	IssueID string

	// Attempt is the retry attempt number (for hook env vars).
	Attempt int

	// BeforeRemove is the before_remove hook script. Empty means no hook.
	BeforeRemove string

	// HookTimeoutMS is the timeout for the hook invocation.
	HookTimeoutMS int

	// Logger is the structured logger. If nil, [slog.Default] is used.
	Logger *slog.Logger

	// SSHHost is the SSH destination host. When non-empty, hooks receive
	// SORTIE_SSH_HOST in their environment.
	SSHHost string

	// RuleName is the dispatch rule the run was dispatched under. When
	// non-empty, hooks receive SORTIE_RULE_NAME in their environment.
	RuleName string

	// TargetBranch is the resolved target branch, exported to the hook
	// as SORTIE_TARGET_BRANCH. Empty falls back to the workspace's
	// recorded target branch.
	TargetBranch string
}

// CleanupByPath removes a workspace directory at the given absolute path,
// running the before_remove hook first if configured. Unlike [Cleanup],
// this function uses the provided path directly instead of reconstructing
// it from workspace root and identifier via [ComputePath].
//
// The caller is responsible for ensuring the path is a valid, contained
// workspace path. This function is intended for cases where the workspace
// path was captured at creation time and the workspace root may have
// changed since then (dynamic config reload).
//
// The parent context is detached via [context.WithoutCancel] so that
// the before_remove hook runs even when the caller's context has been
// cancelled. Hook execution time is still bounded by HookTimeoutMS.
//
// Returns nil if the path does not exist (idempotent).
// Returns an error if the path is empty, not absolute, not in canonical
// form, resolves to the filesystem root, or if directory removal fails.
func CleanupByPath(ctx context.Context, params CleanupByPathParams) error {
	if params.Path == "" {
		return errors.New("workspace path must not be empty")
	}
	if !filepath.IsAbs(params.Path) {
		return errors.New("workspace path must be absolute")
	}
	cleaned := filepath.Clean(params.Path)
	if cleaned != params.Path {
		return fmt.Errorf("workspace path must be in canonical form: got %q, cleaned to %q", params.Path, cleaned)
	}
	if cleaned == "/" {
		return errors.New("refusing to remove filesystem root")
	}

	_, statErr := os.Stat(params.Path)
	if os.IsNotExist(statErr) {
		return nil
	}

	logger := params.Logger
	if logger == nil {
		logger = slog.Default()
	}

	detachedCtx := context.WithoutCancel(ctx)
	target := params.TargetBranch
	if target == "" {
		target = validatedTargetBranchRecord(params.Path)
	}
	env := HookEnv(params.IssueID, params.Identifier, params.Path, params.Attempt, params.SSHHost, params.RuleName, target)

	if params.BeforeRemove != "" {
		logger.InfoContext(ctx, "running hook", slog.String("hook", "before_remove"), slog.String("workspace", params.Path))
		res, hookErr := RunHook(detachedCtx, HookParams{
			Script:    params.BeforeRemove,
			Dir:       params.Path,
			Env:       env,
			TimeoutMS: params.HookTimeoutMS,
		})
		if hookErr != nil {
			var he *HookError
			errors.As(hookErr, &he)
			attrs := []slog.Attr{slog.String("hook", "before_remove"), slog.String("workspace", params.Path), slog.Any("error", hookErr)}
			if he != nil && he.Output != "" {
				attrs = append(attrs, slog.String("hook_output", he.Output))
			}
			logger.LogAttrs(ctx, slog.LevelWarn, "before_remove hook failed", attrs...)
			if he != nil {
				logHookLeftovers(ctx, logger, "before_remove", params.Path, he.TerminatedLeftovers)
			}
		} else {
			logHookLeftovers(ctx, logger, "before_remove", params.Path, res.TerminatedLeftovers)
			if res.Output != "" {
				logger.DebugContext(ctx, "hook completed", slog.String("hook", "before_remove"), slog.String("workspace", params.Path), slog.String("hook_output", res.Output))
			}
		}
	}

	return removeWorkspaceTree(params.Path)
}

// CleanupTerminalParams holds the inputs for batch workspace removal
// of terminal-state issues. Construct from orchestrator state during
// startup cleanup or reconciliation.
type CleanupTerminalParams struct {
	// Root is the workspace root directory (from config).
	Root string

	// Identifiers is the list of issue identifiers whose workspaces
	// should be removed. Each identifier is sanitized to a workspace
	// key before lookup.
	Identifiers []string

	// IssueIDsByIdentifier maps issue identifiers to their
	// tracker-assigned IDs. Used for hook environment variables.
	// Identifiers missing from this map use the identifier as the
	// issue ID fallback.
	IssueIDsByIdentifier map[string]string

	// BeforeRemove is the before_remove hook script. Empty means no hook.
	BeforeRemove string

	// HookTimeoutMS is the timeout for each before_remove hook invocation.
	HookTimeoutMS int

	// Logger is the structured logger for cleanup lifecycle events.
	// If nil, [slog.Default] is used.
	Logger *slog.Logger
}

// CleanupTerminalResult holds the outcome of a batch workspace
// cleanup. Inspect Removed for successful removals and Errors for
// per-identifier failures.
type CleanupTerminalResult struct {
	// Removed lists the identifiers whose workspaces were
	// successfully removed or did not exist on disk.
	Removed []string

	// Errors maps identifiers to the error encountered during their
	// cleanup. Identifiers that succeeded or had no workspace on disk
	// are not present in this map.
	Errors map[string]error
}

// CleanupTerminal removes workspace directories for terminal-state
// issues. For each identifier in params.Identifiers, it delegates to
// [Cleanup] which sanitizes the identifier, checks existence, runs the
// before_remove hook (best-effort), and removes the directory.
//
// Cleanup is best-effort per identifier: a failure removing one
// workspace does not prevent cleanup of others. Individual errors are
// collected in [CleanupTerminalResult.Errors].
func CleanupTerminal(ctx context.Context, params CleanupTerminalParams) CleanupTerminalResult {
	cleanup := CleanupTerminalResult{
		Removed: make([]string, 0, len(params.Identifiers)),
		Errors:  make(map[string]error),
	}

	logger := params.Logger
	if logger == nil {
		logger = slog.Default()
	}

	for _, identifier := range params.Identifiers {
		issueID := identifier
		if params.IssueIDsByIdentifier != nil {
			if mapped, ok := params.IssueIDsByIdentifier[identifier]; ok {
				issueID = mapped
			}
		}

		err := Cleanup(ctx, CleanupParams{
			Root:          params.Root,
			Identifier:    identifier,
			IssueID:       issueID,
			BeforeRemove:  params.BeforeRemove,
			HookTimeoutMS: params.HookTimeoutMS,
			Logger:        logger,
		})
		if err != nil {
			logger.WarnContext(ctx, "workspace cleanup failed",
				slog.String("identifier", identifier), slog.Any("error", err))
			cleanup.Errors[identifier] = err
		} else {
			logger.InfoContext(ctx, "workspace cleaned",
				slog.String("identifier", identifier))
			cleanup.Removed = append(cleanup.Removed, identifier)
		}
	}

	return cleanup
}
