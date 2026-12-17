package storage

import "context"

// Refinement statuses. One issue has at most one row.
const (
	RefinementStarted      = "started"
	RefinementRefined      = "refined"
	RefinementOpenQuestion = "open_question"
	RefinementFailed       = "failed"
	RefinementParked       = "parked"
	// RefinementReleased means a person removed the park label after the
	// one pass had parked the issue. The gate does not run again.
	RefinementReleased = "released"
)

// RefinementRecord is the one refinement pass for an issue.
type RefinementRecord struct {
	IssueID   string
	Status    string
	Detail    string
	Spec      string
	UpdatedAt string
}

// RefinementStore persists the one refinement pass per issue.
//
// GetRefinement returns ok false when the issue has no row.
// PutRefinement inserts or replaces the row.
type RefinementStore interface {
	GetRefinement(ctx context.Context, issueID string) (RefinementRecord, bool, error)
	PutRefinement(ctx context.Context, rec RefinementRecord) error
}
