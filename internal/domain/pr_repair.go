package domain

import (
	"context"
	"time"
)

// PRQueueEventKind names one merge-queue or auto-merge timeline event of a
// pull request, as the PR repair pass reads it.
type PRQueueEventKind string

const (
	// PRQueueEventAdded is an added-to-merge-queue event.
	PRQueueEventAdded PRQueueEventKind = "added_to_merge_queue"
	// PRQueueEventRemoved is a removed-from-merge-queue event.
	PRQueueEventRemoved PRQueueEventKind = "removed_from_merge_queue"
	// PRQueueEventAutoMergeEnabled is an auto-merge-enabled event.
	PRQueueEventAutoMergeEnabled PRQueueEventKind = "auto_merge_enabled"
	// PRQueueEventAutoMergeDisabled is an auto-merge-disabled event.
	PRQueueEventAutoMergeDisabled PRQueueEventKind = "auto_merge_disabled"
)

// PRCheck is one check run or commit status on a commit.
type PRCheck struct {
	Name string
	// Conclusion is the provider's upper-case conclusion for a check run
	// (SUCCESS, FAILURE, TIMED_OUT, ...) or the state of a commit status
	// (SUCCESS, FAILURE, ERROR, PENDING). Empty while a check run is not
	// complete.
	Conclusion string
	// Status is the check run status (QUEUED, IN_PROGRESS, COMPLETED).
	// Empty for a commit status.
	Status    string
	StartedAt time.Time
	// Required reports whether the base branch rules require the check
	// for this pull request.
	Required bool
}

// PRQueueEvent is one merge-queue or auto-merge event on a pull request.
type PRQueueEvent struct {
	Kind   PRQueueEventKind
	At     time.Time
	Actor  string
	Reason string
	// MergeGroupSHA is the merge-group commit a removal tested. Empty
	// for the other kinds.
	MergeGroupSHA string
	// MergeGroupChecks are the checks on MergeGroupSHA. Empty for the
	// other kinds.
	MergeGroupChecks []PRCheck
}

// PRRepairCandidate is one open pull request as the PR repair pass reads
// it, in a single provider read.
type PRRepairCandidate struct {
	Number  int
	URL     string
	HeadRef string
	HeadSHA string
	// HeadCommittedAt is the commit date of the head commit. Zero when
	// the provider did not report it.
	HeadCommittedAt time.Time
	BaseRef         string
	Draft           bool
	// Mergeable is MERGEABLE, CONFLICTING or UNKNOWN.
	Mergeable string
	// MergeStateStatus is the provider's merge state (CLEAN, DIRTY, ...).
	MergeStateStatus string
	InMergeQueue     bool
	AutoMergeArmed   bool
	Labels           []string
	UpdatedAt        time.Time
	// QueueEvents are the latest merge-queue and auto-merge events,
	// oldest first.
	QueueEvents []PRQueueEvent
	// HeadChecks are the checks on HeadSHA.
	HeadChecks []PRCheck
}

// PRFile is one file a pull request changes.
type PRFile struct {
	Path string
	// PreviousPath is the old path of a renamed file. Empty otherwise.
	PreviousPath string
	// Status is the provider's file status: added, removed, modified,
	// renamed, copied, changed or unchanged.
	Status string
}

// PRRepairSource is the optional SCM capability the PR repair pass needs.
// Adapters that do not implement it leave the pass off.
type PRRepairSource interface {
	// ListPRRepairCandidates returns every open pull request in
	// owner/repo whose head branch starts with headPrefix.
	ListPRRepairCandidates(ctx context.Context, owner, repo, headPrefix string) ([]PRRepairCandidate, error)
	// ListPullRequestFiles returns every file the pull request changes.
	ListPullRequestFiles(ctx context.Context, owner, repo string, number int) ([]PRFile, error)
}
