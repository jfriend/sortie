package domain

import "time"

// MessageFacts is the content of an orchestrator event: the values its
// title and body report. Its implementations are the types in this file;
// agent.message carries none.
type MessageFacts interface{ messageFacts() }

// Budget hold reasons carried by [BudgetHeldFacts.Reason].
const (
	BudgetHoldReasonMoney   = "money_budget"
	BudgetHoldReasonToken   = "token_budget"
	BudgetHoldReasonSession = "session_budget"
)

// StageReasonCeiling is the [StageTransition.Reason] of a hop stopped at
// the hop ceiling.
const StageReasonCeiling = "ceiling"

// SessionStartedFacts is the content of session.started.
type SessionStartedFacts struct{}

// SessionCompletedFacts is the content of session.completed.
type SessionCompletedFacts struct {
	Elapsed        time.Duration
	Turns          int
	RetryScheduled bool
}

// SessionStoppedFacts is the content of session.stopped.
type SessionStoppedFacts struct {
	Elapsed time.Duration
	Turns   int

	// Reason is the soft-stop token.
	Reason string
}

// SessionFailedFacts is the content of session.failed.
type SessionFailedFacts struct {
	Elapsed        time.Duration
	RetryScheduled bool
	NextAttempt    int
}

// CIFailureFacts is the content of escalation.ci_failure with a check
// summary.
type CIFailureFacts struct {
	Ref          string
	Attempts     int
	FailingCount int

	// Checks lists every check run the verdict counted, in the order
	// those runs appear. An older run of the same check is omitted.
	Checks []CICheckFacts
}

// CICheckFacts is one check run of a [CIFailureFacts].
type CICheckFacts struct {
	Name       string
	Conclusion string
	DetailsURL string
	Failing    bool
}

// TriageEscalationFacts is the content of a triage escalation:
// escalation.ci_failure, escalation.review_comments,
// escalation.bot_review, or escalation.merge_conflicts.
type TriageEscalationFacts struct {
	// Ref is set on escalation.ci_failure.
	Ref string

	// PRNumber is set on every other triage event.
	PRNumber int
}

// ReviewEscalationFacts is the content of escalation.review_comments.
type ReviewEscalationFacts struct {
	PRNumber int
	Branch   string
	Turns    int
}

// BotReviewEscalationFacts is the content of escalation.bot_review.
type BotReviewEscalationFacts struct {
	PRNumber int
	Turns    int
}

// MergeConflictFacts is the content of escalation.merge_conflicts.
type MergeConflictFacts struct {
	PRNumber int
	Attempts int
}

// AutoMergeEscalationFacts is the content of escalation.auto_merge.
// Gate is empty when the escalation is a spent merge budget or a refused
// merge call. A diff gate sets Gate and, when the file list was read,
// DiffRead with the counts and any matching paths.
type AutoMergeEscalationFacts struct {
	PRNumber int
	Turns    int

	// Gate names the diff gates that blocked the merge, joined by
	// commas. Empty for a budget or refused escalation.
	Gate string

	// Paths are the changed paths that matched a path gate.
	Paths []string

	// HeadSHA is the pull request head the gate judged.
	HeadSHA string

	// ChangedLines is additions plus deletions across the file list.
	ChangedLines int

	// ChangedFiles is the number of changed files.
	ChangedFiles int

	// DiffRead reports whether ChangedLines and ChangedFiles come from
	// a file list. False when the list could not be read, and on a
	// budget or refused escalation.
	DiffRead bool
}

// AutoMergedFacts is the content of auto_merge.merged.
type AutoMergedFacts struct {
	Owner    string
	Repo     string
	PRNumber int
	Strategy MergeStrategy

	// SHA is empty when none was reported.
	SHA string
}

// MergeCompletionFacts is the content of escalation.merge_completion when
// the tracker transition did not complete.
type MergeCompletionFacts struct {
	Owner       string
	Repo        string
	PRNumber    int
	TargetState string
	Attempts    int
}

// MergeCompletionMissingSHAFacts is the content of
// escalation.merge_completion when the merge commit SHA never arrived.
type MergeCompletionMissingSHAFacts struct {
	Owner       string
	Repo        string
	PRNumber    int
	TargetState string
	Waited      time.Duration
}

// StageFacts is the content of stage.advanced and stage.not_advanced. The
// content is the envelope's Stage.
type StageFacts struct{}

// BudgetEscalatedFacts is the content of budget.escalated: the rule whose
// session budget was exhausted and the rule the issue moved to.
type BudgetEscalatedFacts struct {
	SourceRule  string
	TargetRule  string
	SessionType string
	Count       int
	Cap         int
}

// BudgetHeldFacts carries the budget-hold entry's reported fields under
// their entry names and types.
type BudgetHeldFacts struct {
	// Reason is a BudgetHoldReason value.
	Reason string

	// CeilingSetting is the setting that bounds Reason; empty when none
	// is known.
	CeilingSetting string

	UsedSessions   int
	BudgetSessions int
	UsedTokens     *int64
	BudgetTokens   int64

	// TokensComplete is false when a session's or a turn's token spend
	// is unknown.
	TokensComplete bool

	StoppedInFlight *int
	UsedUSD         *float64
	UsedUSDComplete *bool
	BudgetUSD       float64

	// GrantedSessions is the active session grants on top of the configured
	// base. The phrase names who approved them. Zero and empty leave the
	// notice worded as it is with no grant. A grant does not raise the
	// money ceiling.
	GrantedSessions    int
	SessionGrantPhrase string

	ExhaustedAt time.Time
}

// Refinement park reasons carried by [RefinementParkFacts.Reason].
const (
	RefinementParkReasonOpenQuestion = "open_question"
	RefinementParkReasonFailed       = "failed"
	RefinementParkReasonNotReady     = "not_ready"
)

// RefinementParkFacts is the content of escalation.refinement_park.
type RefinementParkFacts struct {
	// Reason is open_question, failed, or not_ready.
	Reason string

	// Label is the park label applied to the issue, such as needs-input.
	Label string

	// Detail holds the questions, the failure, or the remaining gaps.
	Detail []string

	// IssueURL is the tracker link when the issue reported one.
	IssueURL string
}

// QuestionFacts is the content of agent.question. The orchestrator fills
// it from the pending question row and the running issue, when that issue
// is in memory.
type QuestionFacts struct {
	ID         string
	IssueURL   string
	RunID      string
	Question   string
	Choices    []string
	Context    string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	AnswerPath string
}

// QuestionAnswerPath is the loopback route that records an answer for id.
func QuestionAnswerPath(id string) string {
	return "/api/v1/questions/" + id + "/answer"
}

func (SessionStartedFacts) messageFacts()            {}
func (SessionCompletedFacts) messageFacts()          {}
func (SessionStoppedFacts) messageFacts()            {}
func (SessionFailedFacts) messageFacts()             {}
func (CIFailureFacts) messageFacts()                 {}
func (TriageEscalationFacts) messageFacts()          {}
func (ReviewEscalationFacts) messageFacts()          {}
func (BotReviewEscalationFacts) messageFacts()       {}
func (MergeConflictFacts) messageFacts()             {}
func (AutoMergeEscalationFacts) messageFacts()       {}
func (AutoMergedFacts) messageFacts()                {}
func (MergeCompletionFacts) messageFacts()           {}
func (MergeCompletionMissingSHAFacts) messageFacts() {}
func (StageFacts) messageFacts()                     {}
func (BudgetEscalatedFacts) messageFacts()           {}
func (BudgetHeldFacts) messageFacts()                {}
func (QuestionFacts) messageFacts()                  {}
func (RefinementParkFacts) messageFacts()            {}
