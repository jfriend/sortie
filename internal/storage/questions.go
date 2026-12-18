package storage

import (
	"context"
	"errors"
	"time"
)

// QuestionTimeLayout is the timestamp text stored for a question. It is
// fixed width and UTC, so a SQL text comparison orders and bounds the
// instants correctly.
const QuestionTimeLayout = "2006-01-02T15:04:05.000000000Z"

// Question status values stored in the questions table.
const (
	QuestionPending   = "pending"
	QuestionAnswered  = "answered"
	QuestionExpired   = "expired"
	QuestionCancelled = "cancelled"
)

var (
	// ErrQuestionNotFound is returned when no question has the requested id.
	ErrQuestionNotFound = errors.New("question not found")

	// ErrQuestionNotPending is returned when a transition required a pending
	// question and the row was already answered, expired, or cancelled.
	// The returned question is the row as it stands.
	ErrQuestionNotPending = errors.New("question is not pending")

	// ErrEmptyAnswer is returned when an answer is empty or only whitespace.
	ErrEmptyAnswer = errors.New("answer must not be empty")
)

// Question is one operator question asked during an agent session.
type Question struct {
	ID            string
	IssueID       string
	RunID         string
	SessionID     string
	Question      string
	Choices       []string
	Context       string
	Status        string
	Answer        string
	AnsweredBy    string
	CreatedAt     time.Time
	AnsweredAt    time.Time
	ExpiresAt     time.Time
	ParkRequested bool
}

// QuestionListFilter selects questions for a list. An empty Status or
// Issue does not constrain that field. Issue matches the issue id.
type QuestionListFilter struct {
	Status string
	Issue  string
}

// QuestionSettlement is the set of pending questions a restart resolved
// because their waiting call is gone.
type QuestionSettlement struct {
	Expired   []Question
	Cancelled []Question
}

// QuestionDirectory is the read and transition surface the coordinator
// uses while it reconciles running work. The waiting tool writes through
// [QuestionStore].
type QuestionDirectory interface {
	// ExpireDueQuestions marks pending questions whose expiry is at or
	// before now as expired. It returns only the rows this call changed.
	ExpireDueQuestions(ctx context.Context, now time.Time) ([]Question, error)

	// ListQuestionsNeedingPark returns expired questions that have not yet
	// been handed to the park path.
	ListQuestionsNeedingPark(ctx context.Context) ([]Question, error)

	// MarkQuestionsParked records that the park path has handled ids, so a
	// later pass does not park the same timeout again.
	MarkQuestionsParked(ctx context.Context, ids []string) error

	// ListQuestionsForStall returns questions for issueIDs that can change
	// stall detection: every pending or expired question, and any question
	// that resolved at or after since.
	ListQuestionsForStall(ctx context.Context, issueIDs []string, since time.Time) ([]Question, error)

	// ListQuestions returns questions matching filter, oldest first.
	ListQuestions(ctx context.Context, filter QuestionListFilter) ([]Question, error)
}

// QuestionStore persists operator questions and resolves a pending row
// exactly once.
type QuestionStore interface {
	QuestionDirectory

	CreateQuestion(ctx context.Context, q Question) (Question, error)
	GetQuestion(ctx context.Context, id string) (Question, error)
	AnswerQuestion(ctx context.Context, id, answer, answeredBy string, at time.Time) (Question, error)
	ExpireQuestion(ctx context.Context, id string, at time.Time) (Question, error)
	CancelQuestion(ctx context.Context, id string, at time.Time) (Question, error)

	// SettleDanglingQuestions expires pending questions whose wait has
	// already ended and cancels every other pending question whose session
	// is not in liveSessions. A nil or empty liveSessions means no session
	// is still waiting, which is the case after a restart.
	SettleDanglingQuestions(ctx context.Context, now time.Time, liveSessions map[string]struct{}) (QuestionSettlement, error)
}

// FormatQuestionTime renders t in [QuestionTimeLayout].
func FormatQuestionTime(t time.Time) string {
	return t.UTC().Format(QuestionTimeLayout)
}

// ParseQuestionTime parses a value written by [FormatQuestionTime].
func ParseQuestionTime(value string) (time.Time, error) {
	return time.Parse(QuestionTimeLayout, value)
}
