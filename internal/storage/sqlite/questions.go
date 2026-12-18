package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

const questionColumns = `id, issue_id, run_id, session_id, question, choices, context, status, answer, answered_by, created_at, answered_at, expires_at, park_requested`

// QuestionsTablePresent reports whether the questions table exists. The
// tool server does not migrate; it only writes the table the coordinator
// has already created.
func (s *Store) QuestionsTablePresent(ctx context.Context) (bool, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'questions'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read questions table: %w", err)
	}
	return true, nil
}

// CreateQuestion inserts q as pending. The id, issue id, question text, and
// both timestamps are required.
func (s *Store) CreateQuestion(ctx context.Context, q storage.Question) (storage.Question, error) {
	q.Question = strings.TrimSpace(q.Question)
	q.Context = strings.TrimSpace(q.Context)
	q.RunID = strings.TrimSpace(q.RunID)
	q.SessionID = strings.TrimSpace(q.SessionID)
	if q.ID == "" || strings.TrimSpace(q.IssueID) == "" || q.Question == "" {
		return storage.Question{}, fmt.Errorf("create question: id, issue id, and question text are required")
	}
	if q.CreatedAt.IsZero() || q.ExpiresAt.IsZero() {
		return storage.Question{}, fmt.Errorf("create question: created_at and expires_at are required")
	}
	choices, err := marshalChoices(q.Choices)
	if err != nil {
		return storage.Question{}, err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO questions (
			id, issue_id, run_id, session_id, question, choices, context, status,
			answer, answered_by, created_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?)`,
		q.ID, strings.TrimSpace(q.IssueID), q.RunID, q.SessionID, q.Question, choices, q.Context,
		storage.QuestionPending, storage.FormatQuestionTime(q.CreatedAt), storage.FormatQuestionTime(q.ExpiresAt),
	)
	if err != nil {
		return storage.Question{}, fmt.Errorf("insert question: %w", err)
	}
	return s.GetQuestion(ctx, q.ID)
}

// GetQuestion returns the question with id.
func (s *Store) GetQuestion(ctx context.Context, id string) (storage.Question, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+questionColumns+` FROM questions WHERE id = ?`, id)
	q, err := scanQuestion(row)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.Question{}, storage.ErrQuestionNotFound
	}
	if err != nil {
		return storage.Question{}, fmt.Errorf("read question: %w", err)
	}
	return q, nil
}

// AnswerQuestion records the answer when the question is still pending.
// An empty answer is rejected and the row is left unchanged.
func (s *Store) AnswerQuestion(ctx context.Context, id, answer, answeredBy string, at time.Time) (storage.Question, error) {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return storage.Question{}, storage.ErrEmptyAnswer
	}
	return s.transitionQuestion(ctx, id, storage.QuestionAnswered, answer, strings.TrimSpace(answeredBy), at, false)
}

// ExpireQuestion marks a pending question expired and requests a park.
func (s *Store) ExpireQuestion(ctx context.Context, id string, at time.Time) (storage.Question, error) {
	return s.transitionQuestion(ctx, id, storage.QuestionExpired, "", "", at, true)
}

// CancelQuestion marks a pending question cancelled. It does not request a park.
func (s *Store) CancelQuestion(ctx context.Context, id string, at time.Time) (storage.Question, error) {
	return s.transitionQuestion(ctx, id, storage.QuestionCancelled, "", "", at, false)
}

// ExpireDueQuestions marks every pending question whose expiry is at or
// before now as expired. The result is only the rows this call changed.
func (s *Store) ExpireDueQuestions(ctx context.Context, now time.Time) ([]storage.Question, error) {
	rows, err := s.db.QueryContext(ctx, `
		UPDATE questions
		SET status = ?, answered_at = ?, park_requested = 1
		WHERE status = ? AND expires_at <= ?
		RETURNING `+questionColumns,
		storage.QuestionExpired, storage.FormatQuestionTime(now), storage.QuestionPending, storage.FormatQuestionTime(now),
	)
	if err != nil {
		return nil, fmt.Errorf("expire due questions: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is non-actionable
	return collectQuestions(rows)
}

// ListQuestionsNeedingPark returns expired questions the park path has not
// handled yet.
func (s *Store) ListQuestionsNeedingPark(ctx context.Context) ([]storage.Question, error) {
	return s.queryQuestions(ctx, `
		SELECT `+questionColumns+`
		FROM questions
		WHERE status = ? AND park_requested = 1
		ORDER BY expires_at, id`, storage.QuestionExpired)
}

// MarkQuestionsParked clears the park request on ids.
func (s *Store) MarkQuestionsParked(ctx context.Context, ids []string) error {
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE questions SET park_requested = 0 WHERE id = ?`, id); err != nil {
			return fmt.Errorf("clear question park request: %w", err)
		}
	}
	return nil
}

// ListQuestions returns questions matching filter, oldest first. An empty
// status or issue does not constrain that field. Issue matches the issue id.
func (s *Store) ListQuestions(ctx context.Context, filter storage.QuestionListFilter) ([]storage.Question, error) {
	query := `SELECT ` + questionColumns + ` FROM questions`
	var clauses []string
	var args []any
	if status := strings.TrimSpace(filter.Status); status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if issue := strings.TrimSpace(filter.Issue); issue != "" {
		clauses = append(clauses, "issue_id = ?")
		args = append(args, issue)
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at, id"
	return s.queryQuestions(ctx, query, args...)
}

// ListQuestionsForStall returns the questions that can pause or resume
// stall detection for issueIDs.
func (s *Store) ListQuestionsForStall(ctx context.Context, issueIDs []string, since time.Time) ([]storage.Question, error) {
	if len(issueIDs) == 0 {
		return nil, nil
	}
	placeholders := "?" + strings.Repeat(",?", len(issueIDs)-1)
	args := make([]any, 0, len(issueIDs)+3)
	for _, id := range issueIDs {
		args = append(args, id)
	}
	args = append(args, storage.QuestionPending, storage.QuestionExpired, storage.FormatQuestionTime(since))
	return s.queryQuestions(ctx, `
		SELECT `+questionColumns+`
		FROM questions
		WHERE issue_id IN (`+placeholders+`)
		  AND (
		    status = ? OR status = ? OR (answered_at IS NOT NULL AND answered_at >= ?)
		  )
		ORDER BY created_at, id`, args...)
}

// SettleDanglingQuestions expires pending questions whose wait has ended
// and cancels every other pending question whose session is not still
// waiting. liveSessions nil or empty cancels every remaining pending row.
func (s *Store) SettleDanglingQuestions(ctx context.Context, now time.Time, liveSessions map[string]struct{}) (storage.QuestionSettlement, error) {
	expired, err := s.ExpireDueQuestions(ctx, now)
	if err != nil {
		return storage.QuestionSettlement{}, err
	}
	pending, err := s.queryQuestions(ctx, `
		SELECT `+questionColumns+`
		FROM questions
		WHERE status = ?
		ORDER BY created_at, id`, storage.QuestionPending)
	if err != nil {
		return storage.QuestionSettlement{}, err
	}
	var cancelled []storage.Question
	for _, q := range pending {
		if sessionStillWaiting(liveSessions, q.SessionID) {
			continue
		}
		next, err := s.CancelQuestion(ctx, q.ID, now)
		if errors.Is(err, storage.ErrQuestionNotPending) {
			continue
		}
		if err != nil {
			return storage.QuestionSettlement{}, err
		}
		cancelled = append(cancelled, next)
	}
	return storage.QuestionSettlement{Expired: expired, Cancelled: cancelled}, nil
}

func sessionStillWaiting(live map[string]struct{}, sessionID string) bool {
	if len(live) == 0 || sessionID == "" {
		return false
	}
	_, ok := live[sessionID]
	return ok
}

func (s *Store) transitionQuestion(ctx context.Context, id, status, answer, answeredBy string, at time.Time, requestPark bool) (storage.Question, error) {
	park := 0
	if requestPark {
		park = 1
	}
	row := s.db.QueryRowContext(ctx, `
		UPDATE questions
		SET status = ?, answer = ?, answered_by = ?, answered_at = ?, park_requested = CASE WHEN ? = 1 THEN 1 ELSE park_requested END
		WHERE id = ? AND status = ?
		RETURNING `+questionColumns,
		status, answer, answeredBy, storage.FormatQuestionTime(at), park, id, storage.QuestionPending,
	)
	q, err := scanQuestion(row)
	if errors.Is(err, sql.ErrNoRows) {
		return s.questionNotPending(ctx, id)
	}
	if err != nil {
		return storage.Question{}, fmt.Errorf("update question: %w", err)
	}
	return q, nil
}

func (s *Store) questionNotPending(ctx context.Context, id string) (storage.Question, error) {
	q, err := s.GetQuestion(ctx, id)
	if err != nil {
		return storage.Question{}, err
	}
	return q, storage.ErrQuestionNotPending
}

func (s *Store) queryQuestions(ctx context.Context, query string, args ...any) ([]storage.Question, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query questions: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is non-actionable
	out, err := collectQuestions(rows)
	if err != nil {
		return nil, fmt.Errorf("query questions: %w", err)
	}
	return out, nil
}

type questionScanner interface {
	Scan(dest ...any) error
}

func collectQuestions(rows *sql.Rows) ([]storage.Question, error) {
	var out []storage.Question
	for rows.Next() {
		q, err := scanQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanQuestion(row questionScanner) (storage.Question, error) {
	var q storage.Question
	var choices, createdAt, expiresAt string
	var answeredAt sql.NullString
	var park int
	err := row.Scan(
		&q.ID, &q.IssueID, &q.RunID, &q.SessionID, &q.Question, &choices, &q.Context,
		&q.Status, &q.Answer, &q.AnsweredBy, &createdAt, &answeredAt, &expiresAt, &park,
	)
	if err != nil {
		return storage.Question{}, err
	}
	q.Choices, err = unmarshalChoices(choices)
	if err != nil {
		return storage.Question{}, err
	}
	q.CreatedAt, err = storage.ParseQuestionTime(createdAt)
	if err != nil {
		return storage.Question{}, fmt.Errorf("parse created_at: %w", err)
	}
	q.ExpiresAt, err = storage.ParseQuestionTime(expiresAt)
	if err != nil {
		return storage.Question{}, fmt.Errorf("parse expires_at: %w", err)
	}
	if answeredAt.Valid && answeredAt.String != "" {
		q.AnsweredAt, err = storage.ParseQuestionTime(answeredAt.String)
		if err != nil {
			return storage.Question{}, fmt.Errorf("parse answered_at: %w", err)
		}
	}
	q.ParkRequested = park == 1
	return q, nil
}

func marshalChoices(choices []string) (string, error) {
	if choices == nil {
		choices = []string{}
	}
	raw, err := json.Marshal(choices)
	if err != nil {
		return "", fmt.Errorf("encode choices: %w", err)
	}
	return string(raw), nil
}

func unmarshalChoices(raw string) ([]string, error) {
	if raw == "" {
		return []string{}, nil
	}
	var choices []string
	if err := json.Unmarshal([]byte(raw), &choices); err != nil {
		return nil, fmt.Errorf("decode choices: %w", err)
	}
	if choices == nil {
		return []string{}, nil
	}
	return choices, nil
}
