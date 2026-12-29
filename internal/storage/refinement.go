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
	// RefinementInProgress means a multi-stage pipeline finished one
	// stage and is between stages. It is distinct from "started" so the
	// transition between stages is not mistaken for a crashed pass.
	RefinementInProgress = "in_progress"
	// RefinementCheckoutFailed means the refinement scratch checkout
	// failed its bounded retries before any session ran. No stage is
	// recorded complete and no pass is consumed: removing the park
	// label retries the same stage instead of releasing the gate.
	RefinementCheckoutFailed = "checkout_failed"
)

// StageGap is one structured gap a completed readiness stage reported.
type StageGap struct {
	Category    string   `json:"category"`
	Severity    string   `json:"severity"`
	Description string   `json:"description"`
	Files       []string `json:"files,omitempty"`
	Symbols     []string `json:"symbols,omitempty"`
}

// CompletedStage is one finished stage of a multi-stage readiness
// pipeline, persisted so the next stage and a later dispatch can read
// its verdict and gaps.
type CompletedStage struct {
	Name    string     `json:"name"`
	Kind    string     `json:"kind"`
	Verdict string     `json:"verdict"`
	Summary string     `json:"summary,omitempty"`
	Gaps    []StageGap `json:"gaps,omitempty"`
	// SpecPosted records that this stage's refined spec comment has
	// already been posted, so finalization posts it exactly once.
	SpecPosted bool `json:"spec_posted,omitempty"`
}

// RefinementRecord is the one refinement pass for an issue.
type RefinementRecord struct {
	IssueID   string
	Status    string
	Detail    string
	Spec      string
	UpdatedAt string
	// CurrentStage names the stage in flight or next to run; empty
	// outside a multi-stage pipeline.
	CurrentStage string
	// CompletedStages lists the finished stages in execution order.
	CompletedStages []CompletedStage
}

// RefinementStore persists the one refinement pass per issue.
//
// GetRefinement returns ok false when the issue has no row.
// PutRefinement inserts or replaces the row.
// DeleteRefinement removes the row; deleting a missing row is not an
// error.
type RefinementStore interface {
	GetRefinement(ctx context.Context, issueID string) (RefinementRecord, bool, error)
	PutRefinement(ctx context.Context, rec RefinementRecord) error
	DeleteRefinement(ctx context.Context, issueID string) error
}
