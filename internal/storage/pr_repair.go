package storage

import (
	"context"
	"time"
)

// PRRepairRecord is the persisted repair history of one pull request. The
// round count is per pull request and never resets on a new head.
type PRRepairRecord struct {
	Owner      string
	Repo       string
	PRNumber   int
	IssueID    string
	Identifier string
	// Rounds is the number of automatic repair rounds dispatched.
	Rounds int
	// LastTrigger is the trigger of the latest dispatched round.
	LastTrigger string
	// Fingerprint identifies the stall the latest round was dispatched for.
	Fingerprint string
	// HeadSHA is the pull request head when the latest round was dispatched.
	HeadSHA string
	// DispatchedAt is when the latest round was dispatched. Zero before
	// the first round.
	DispatchedAt time.Time
	// EscalatedAt is when the pull request was handed to a person. Zero
	// while not escalated.
	EscalatedAt      time.Time
	EscalationReason string
	LabelApplied     bool
	CommentPosted    bool
	UpdatedAt        time.Time
}

// Escalated reports whether the record holds an escalation.
func (r PRRepairRecord) Escalated() bool { return !r.EscalatedAt.IsZero() }

// PRRepairRoundStore persists the automatic PR repair rounds.
type PRRepairRoundStore interface {
	// GetPRRepairRecord returns the record of one pull request. found is
	// false when none exists.
	GetPRRepairRecord(ctx context.Context, owner, repo string, prNumber int) (rec PRRepairRecord, found bool, err error)
	// RecordPRRepairRound adds one round to the pull request's count,
	// creating the record when absent, and stores the round's trigger,
	// fingerprint, head and dispatch time. It returns the updated record.
	RecordPRRepairRound(ctx context.Context, rec PRRepairRecord) (PRRepairRecord, error)
	// MarkPRRepairEscalated records the escalation of a pull request,
	// creating the record when absent. newly is false when the record was
	// already escalated, in which case nothing changes.
	MarkPRRepairEscalated(ctx context.Context, rec PRRepairRecord) (newly bool, err error)
	// MarkPRRepairEscalationApplied records that the escalation label or
	// comment was applied. A false argument leaves its flag unchanged.
	MarkPRRepairEscalationApplied(ctx context.Context, owner, repo string, prNumber int, label, comment bool) error
}
