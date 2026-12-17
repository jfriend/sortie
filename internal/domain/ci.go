package domain

import (
	"context"
	"fmt"
	"time"
)

// CIStatus represents the aggregate CI pipeline status for a git ref.
type CIStatus string

const (
	// CIStatusPending indicates a check's latest run is still running,
	// no checks have been reported yet, or a check's latest run
	// concluded cancelled while no check's latest run is failing.
	CIStatusPending CIStatus = "pending"

	// CIStatusPassing indicates every check's latest run completed
	// without a failing conclusion and none concluded cancelled.
	CIStatusPassing CIStatus = "passing"

	// CIStatusFailing indicates at least one check's latest run
	// completed with a failure or timed-out conclusion.
	CIStatusFailing CIStatus = "failing"
)

// CheckConclusion represents the normalized conclusion of a single CI
// check run. Adapters map their platform-native conclusions to these
// values. Unknown or unmappable conclusions map to
// [CheckConclusionPending].
type CheckConclusion string

const (
	// CheckConclusionSuccess indicates the check run succeeded.
	CheckConclusionSuccess CheckConclusion = "success"

	// CheckConclusionFailure indicates the check run failed.
	CheckConclusionFailure CheckConclusion = "failure"

	// CheckConclusionCancelled indicates the check run was cancelled.
	CheckConclusionCancelled CheckConclusion = "cancelled"

	// CheckConclusionTimedOut indicates the check run timed out.
	CheckConclusionTimedOut CheckConclusion = "timed_out"

	// CheckConclusionNeutral indicates the check run completed with a
	// neutral outcome.
	CheckConclusionNeutral CheckConclusion = "neutral"

	// CheckConclusionSkipped indicates the check run was skipped.
	CheckConclusionSkipped CheckConclusion = "skipped"

	// CheckConclusionPending indicates the check run has not yet
	// concluded. Also used as the default for unknown platform
	// conclusions.
	CheckConclusionPending CheckConclusion = "pending"
)

// CheckRunStatus represents the execution status of a single CI check
// run.
type CheckRunStatus string

const (
	// CheckRunStatusQueued indicates the check run is waiting to
	// execute.
	CheckRunStatusQueued CheckRunStatus = "queued"

	// CheckRunStatusInProgress indicates the check run is currently
	// executing.
	CheckRunStatusInProgress CheckRunStatus = "in_progress"

	// CheckRunStatusCompleted indicates the check run has finished
	// executing.
	CheckRunStatusCompleted CheckRunStatus = "completed"
)

// CheckRun represents a single CI check run within a pipeline.
type CheckRun struct {
	// Name is the check run name as defined by the CI platform
	// (e.g. "test", "lint", "build").
	Name string

	// Status is the execution status of the check run. Adapters
	// normalize to one of the three [CheckRunStatus] values.
	Status CheckRunStatus

	// Conclusion is the normalized outcome. Meaningful only when
	// Status is [CheckRunStatusCompleted]. Zero value when the check
	// has not completed.
	Conclusion CheckConclusion

	// DetailsURL is the web URL to the check run's detail page on
	// the CI platform. Empty string when unavailable.
	DetailsURL string

	// App is the reporter or workflow identity that, with Name,
	// distinguishes one check from another. A GitHub check run sets
	// it to the app slug. Empty when the platform identifies a check
	// by name alone. Zero value for a run that predates check identity.
	App string

	// ID is the platform's run identifier. Zero when the platform did
	// not report one. The greater id is the later run when completion
	// and start times tie or are absent.
	ID int64

	// StartedAt is when the run started. Zero when unknown.
	StartedAt time.Time

	// CompletedAt is when the run completed. Zero when the run has not
	// completed or the platform did not report the time.
	CompletedAt time.Time
}

// CIResult is the normalized CI pipeline status for a git ref,
// returned by [CIStatusProvider.FetchCIStatus].
type CIResult struct {
	// Status is the aggregate pipeline status computed from individual
	// check runs.
	Status CIStatus

	// CheckRuns is every check run the provider read, including an older
	// run of a check that a later run replaced. Non-nil empty slice when
	// the ref has no check runs (distinct from nil, which means check
	// runs were not fetched). This is the raw read. The CI-fix prompt
	// and the verdict do not publish it as-is: [ToTemplateMap] and
	// [LatestCheckRuns] keep only the latest run of each check.
	CheckRuns []CheckRun

	// LogExcerpt is the output of the failing step of the first failing
	// check the verdict counted, or the end of that run's log when the
	// step cannot be located. A log-derived excerpt opens with a note
	// line that says which. Empty string when all checks pass, the provider does not
	// support log fetching, MaxLogLines is zero in config, or the log
	// could not be retrieved. The orchestrator omits the log section
	// from the continuation prompt when this field is empty.
	//
	// CI logs may contain secrets accidentally printed by build
	// scripts. Adapters must truncate to a configurable line count
	// and should strip ANSI escape sequences. Consumers must not
	// persist log excerpts to the database or expose them via
	// unauthenticated API endpoints.
	LogExcerpt string

	// FailingCount is the number of check runs with a failure
	// conclusion. Precomputed by the adapter for template convenience.
	FailingCount int

	// Ref is the git ref (branch name or SHA) that was queried.
	// Echoed back for observability and template rendering.
	Ref string
}

// ToTemplateMap converts the CIResult to a map[string]any with
// snake_case keys suitable for prompt template rendering as the
// "ci_failure" variable. check_runs is [LatestCheckRuns] of
// [CIResult.CheckRuns], so a superseded run is not shown to the agent.
func (r *CIResult) ToTemplateMap() map[string]any {
	runs := LatestCheckRuns(r.CheckRuns)
	if runs == nil {
		runs = []CheckRun{}
	}
	checkRunMaps := make([]map[string]any, len(runs))
	for i, cr := range runs {
		checkRunMaps[i] = map[string]any{
			"name":        cr.Name,
			"status":      string(cr.Status),
			"conclusion":  string(cr.Conclusion),
			"details_url": cr.DetailsURL,
		}
	}

	return map[string]any{
		"status":        string(r.Status),
		"check_runs":    checkRunMaps,
		"log_excerpt":   r.LogExcerpt,
		"failing_count": r.FailingCount,
		"ref":           r.Ref,
	}
}

// LatestCheckRuns returns the latest run of each distinct check, in the
// order those runs appear in runs. The CI verdict, [CIResult.ToTemplateMap],
// and the escalation list all use this set. A check is identified by its
// name together with its app. A run with an empty name has no identity and
// is always kept, so a set that does not name its runs keeps every run.
//
// The latest run is the one with the later completion time or, when a run
// has not completed, its start time. A recorded time is later than no
// time. The greater run id breaks a tie and orders two runs that have no
// time. A zero id is not later than another zero id, so the earlier run
// in runs stays.
func LatestCheckRuns(runs []CheckRun) []CheckRun {
	if len(runs) < 2 {
		return runs
	}
	indexes := latestCheckRunIndexes(runs)
	if len(indexes) == len(runs) {
		return runs
	}
	out := make([]CheckRun, len(indexes))
	for i, idx := range indexes {
		out[i] = runs[idx]
	}
	return out
}

// latestCheckRunIndexes returns the indexes of the runs [LatestCheckRuns]
// keeps, in the order those runs appear.
func latestCheckRunIndexes(runs []CheckRun) []int {
	type key struct {
		name string
		app  string
	}
	best := make(map[key]int)
	winner := make([]bool, len(runs))
	for i, run := range runs {
		if run.Name == "" {
			winner[i] = true
			continue
		}
		k := key{name: run.Name, app: run.App}
		prev, seen := best[k]
		if !seen || laterCheckRun(run, runs[prev]) {
			if seen {
				winner[prev] = false
			}
			best[k] = i
			winner[i] = true
		}
	}
	indexes := make([]int, 0, len(runs))
	for i := range runs {
		if winner[i] {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

// laterCheckRun reports whether next is a strictly later run of the same
// check than prev.
func laterCheckRun(next, prev CheckRun) bool {
	nextAt, nextOK := checkRunRecency(next)
	prevAt, prevOK := checkRunRecency(prev)
	switch {
	case nextOK && prevOK:
		if nextAt.After(prevAt) {
			return true
		}
		if nextAt.Before(prevAt) {
			return false
		}
	case nextOK:
		return true
	case prevOK:
		return false
	}
	return next.ID > prev.ID
}

// checkRunRecency is the time that orders a run against another run of
// the same check: its completion time, or its start time when it has not
// completed.
func checkRunRecency(run CheckRun) (time.Time, bool) {
	if !run.CompletedAt.IsZero() {
		return run.CompletedAt, true
	}
	if !run.StartedAt.IsZero() {
		return run.StartedAt, true
	}
	return time.Time{}, false
}

// CIStatusProvider defines the contract that all CI/CD platform
// integrations must satisfy. Each adapter normalizes its native API
// responses into domain [CIResult] values.
//
// Implementations must be safe for concurrent use by the
// orchestrator's reconcile loop. The orchestrator may call
// FetchCIStatus for multiple workspaces concurrently.
type CIStatusProvider interface {
	// FetchCIStatus returns the aggregate CI pipeline status for the
	// given git ref (branch name or commit SHA) in the repository named by
	// owner and repo. The repository comes from the pull request's SCM
	// metadata, never from adapter configuration, because issues may be
	// tracked in one repository while pull requests open in another.
	//
	// The ref parameter is a git ref string. Adapters that require a
	// full commit SHA must resolve branch names to SHAs internally.
	//
	// Returns a zero-value [CIResult] and a non-nil [*CIError] on
	// failure. All error categories are non-fatal from the
	// orchestrator's perspective.
	FetchCIStatus(ctx context.Context, owner, repo, ref string) (CIResult, error)
}

// CIErrorKind enumerates the normalized error categories that CI
// status provider adapters map their native errors to. The
// orchestrator uses these categories for logging and observability;
// all CI errors are non-fatal.
type CIErrorKind string

const (
	// ErrCITransport indicates a network or transport failure
	// (connection error, DNS failure, TLS handshake failure).
	ErrCITransport CIErrorKind = "ci_transport_error"

	// ErrCIAuth indicates an authentication or authorization failure
	// (expired token, insufficient scopes).
	ErrCIAuth CIErrorKind = "ci_auth_error"

	// ErrCIAPI indicates a non-success HTTP status or API-level error
	// (rate limiting, server error, unexpected status code).
	ErrCIAPI CIErrorKind = "ci_api_error"

	// ErrCINotFound indicates the requested ref or repository does
	// not exist on the CI platform (HTTP 404).
	ErrCINotFound CIErrorKind = "ci_not_found"

	// ErrCIPayload indicates a malformed or unexpected response
	// structure from the CI platform.
	ErrCIPayload CIErrorKind = "ci_payload_error"
)

// CIError is a structured error returned by [CIStatusProvider]
// implementations. The Kind field enables structured logging and
// observability without inspecting error messages.
type CIError struct {
	// Kind is the normalized error category.
	Kind CIErrorKind

	// Message is an operator-friendly description of the failure.
	Message string

	// Err is the underlying error, if any.
	Err error
}

// Error returns a human-readable diagnostic including the error
// category and message.
func (e *CIError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("ci: %s: %s: %v", e.Kind, e.Message, e.Err)
	}
	return fmt.Sprintf("ci: %s: %s", e.Kind, e.Message)
}

// Unwrap returns the underlying error for use with [errors.Is] and
// [errors.As].
func (e *CIError) Unwrap() error {
	return e.Err
}
