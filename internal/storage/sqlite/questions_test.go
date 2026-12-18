package sqlite

import (
	"errors"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

func TestQuestionsMigrationAndCRUD(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)

	var version int
	if err := s.db.QueryRowContext(t.Context(), `SELECT version FROM schema_migrations WHERE version = 9006`).Scan(&version); err != nil {
		t.Fatalf("schema_migrations 9006: %v", err)
	}
	present, err := s.QuestionsTablePresent(t.Context())
	if err != nil || !present {
		t.Fatalf("QuestionsTablePresent = %v, %v", present, err)
	}

	var busy int
	if err := s.db.QueryRowContext(t.Context(), `PRAGMA busy_timeout`).Scan(&busy); err != nil {
		t.Fatalf("busy_timeout: %v", err)
	}
	if busy != 2000 {
		t.Fatalf("busy_timeout = %d, want 2000", busy)
	}

	createdAt := time.Date(2026, 6, 1, 10, 0, 0, 123, time.UTC)
	expiresAt := createdAt.Add(30 * time.Minute)
	got, err := s.CreateQuestion(t.Context(), storage.Question{
		ID:        "q-1",
		IssueID:   "issue-1",
		RunID:     "run-1",
		SessionID: "sess-1",
		Question:  " Ship it? ",
		Choices:   []string{"yes", "no"},
		Context:   " the diff is ready ",
		CreatedAt: createdAt,
		ExpiresAt: expiresAt,
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	if got.Status != storage.QuestionPending || got.Question != "Ship it?" || got.Context != "the diff is ready" {
		t.Fatalf("created = %+v", got)
	}
	if len(got.Choices) != 2 || got.Choices[0] != "yes" || got.Choices[1] != "no" {
		t.Fatalf("choices = %#v", got.Choices)
	}
	if !got.CreatedAt.Equal(createdAt) || !got.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("times created=%s expires=%s", got.CreatedAt, got.ExpiresAt)
	}
	if got.ParkRequested {
		t.Fatal("ParkRequested = true, want false")
	}

	answeredAt := createdAt.Add(time.Second)
	answered, err := s.AnswerQuestion(t.Context(), "q-1", " yes ", " ada ", answeredAt)
	if err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	if answered.Status != storage.QuestionAnswered || answered.Answer != "yes" || answered.AnsweredBy != "ada" || !answered.AnsweredAt.Equal(answeredAt) {
		t.Fatalf("answered = %+v", answered)
	}

	again, err := s.AnswerQuestion(t.Context(), "q-1", "no", "bob", answeredAt.Add(time.Second))
	if !errors.Is(err, storage.ErrQuestionNotPending) {
		t.Fatalf("second AnswerQuestion error = %v, want ErrQuestionNotPending", err)
	}
	if again.Answer != "yes" || again.AnsweredBy != "ada" {
		t.Fatalf("second answer changed the row: %+v", again)
	}
	if _, err := s.ExpireQuestion(t.Context(), "q-1", answeredAt); !errors.Is(err, storage.ErrQuestionNotPending) {
		t.Fatalf("ExpireQuestion after answer = %v, want ErrQuestionNotPending", err)
	}
	if _, err := s.AnswerQuestion(t.Context(), "missing", "yes", "ada", answeredAt); !errors.Is(err, storage.ErrQuestionNotFound) {
		t.Fatalf("missing answer error = %v, want ErrQuestionNotFound", err)
	}
	if _, err := s.AnswerQuestion(t.Context(), "q-1", "  ", "ada", answeredAt); !errors.Is(err, storage.ErrEmptyAnswer) {
		t.Fatalf("empty answer error = %v, want ErrEmptyAnswer", err)
	}
}

func TestQuestionsExpireCancelAndSettle(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	mustCreate := func(q storage.Question) {
		t.Helper()
		if _, err := s.CreateQuestion(t.Context(), q); err != nil {
			t.Fatalf("CreateQuestion %s: %v", q.ID, err)
		}
	}
	mustCreate(storage.Question{
		ID: "due", IssueID: "issue-due", SessionID: "live", Question: "still there?",
		CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(-time.Second),
	})
	mustCreate(storage.Question{
		ID: "waiting", IssueID: "issue-wait", SessionID: "live", Question: "which name?",
		CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	})
	mustCreate(storage.Question{
		ID: "orphan", IssueID: "issue-orphan", SessionID: "gone", Question: "continue?",
		CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	})

	due, err := s.ExpireDueQuestions(t.Context(), now)
	if err != nil {
		t.Fatalf("ExpireDueQuestions: %v", err)
	}
	if len(due) != 1 || due[0].ID != "due" || due[0].Status != storage.QuestionExpired || !due[0].ParkRequested {
		t.Fatalf("due = %+v", due)
	}
	again, err := s.ExpireDueQuestions(t.Context(), now)
	if err != nil {
		t.Fatalf("second ExpireDueQuestions: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second due = %+v, want none", again)
	}

	// Put the due row back to pending so settlement can expire it itself.
	if _, err := s.db.ExecContext(t.Context(), `UPDATE questions SET status = ?, answered_at = NULL, park_requested = 0 WHERE id = ?`, storage.QuestionPending, "due"); err != nil {
		t.Fatalf("reset due: %v", err)
	}
	settled, err := s.SettleDanglingQuestions(t.Context(), now, map[string]struct{}{"live": {}})
	if err != nil {
		t.Fatalf("SettleDanglingQuestions: %v", err)
	}
	if len(settled.Expired) != 1 || settled.Expired[0].ID != "due" {
		t.Fatalf("expired = %+v", settled.Expired)
	}
	if len(settled.Cancelled) != 1 || settled.Cancelled[0].ID != "orphan" {
		t.Fatalf("cancelled = %+v", settled.Cancelled)
	}
	waiting, err := s.GetQuestion(t.Context(), "waiting")
	if err != nil {
		t.Fatalf("GetQuestion waiting: %v", err)
	}
	if waiting.Status != storage.QuestionPending {
		t.Fatalf("live session status = %s, want pending", waiting.Status)
	}

	needing, err := s.ListQuestionsNeedingPark(t.Context())
	if err != nil {
		t.Fatalf("ListQuestionsNeedingPark: %v", err)
	}
	if len(needing) != 1 || needing[0].ID != "due" {
		t.Fatalf("needing = %+v", needing)
	}
	if err := s.MarkQuestionsParked(t.Context(), []string{needing[0].ID}); err != nil {
		t.Fatalf("MarkQuestionsParked: %v", err)
	}
	needing, err = s.ListQuestionsNeedingPark(t.Context())
	if err != nil {
		t.Fatalf("ListQuestionsNeedingPark after mark: %v", err)
	}
	if len(needing) != 0 {
		t.Fatalf("needing after mark = %+v", needing)
	}

	restart, err := s.SettleDanglingQuestions(t.Context(), now, nil)
	if err != nil {
		t.Fatalf("restart settle: %v", err)
	}
	if len(restart.Cancelled) != 1 || restart.Cancelled[0].ID != "waiting" {
		t.Fatalf("restart cancelled = %+v, want the live session's question", restart.Cancelled)
	}
}

func TestQuestionsListForStall(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	insert := func(id, issue, status string, answered time.Time) {
		t.Helper()
		q, err := s.CreateQuestion(t.Context(), storage.Question{
			ID: id, IssueID: issue, SessionID: "sess", Question: id,
			CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		if status == storage.QuestionPending {
			return
		}
		if _, err := s.AnswerQuestion(t.Context(), q.ID, "yes", "ada", answered); err != nil {
			t.Fatalf("answer %s: %v", id, err)
		}
	}
	insert("pending", "issue-a", storage.QuestionPending, time.Time{})
	insert("recent", "issue-a", storage.QuestionAnswered, now.Add(-10*time.Second))
	insert("old", "issue-b", storage.QuestionAnswered, now.Add(-2*time.Hour))

	rows, err := s.ListQuestionsForStall(t.Context(), []string{"issue-a", "issue-b"}, now.Add(-time.Minute))
	if err != nil {
		t.Fatalf("ListQuestionsForStall: %v", err)
	}
	ids := map[string]bool{}
	for _, row := range rows {
		ids[row.ID] = true
	}
	if !ids["pending"] || !ids["recent"] || ids["old"] {
		t.Fatalf("ids = %#v", ids)
	}
	empty, err := s.ListQuestionsForStall(t.Context(), nil, now)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty issue list = %+v, %v", empty, err)
	}
}

func TestListQuestionsFilters(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, q := range []storage.Question{
		{ID: "b", IssueID: "issue-2", Question: "second", CreatedAt: now.Add(time.Second), ExpiresAt: now.Add(time.Hour)},
		{ID: "a", IssueID: "issue-1", Question: "first", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
	} {
		if _, err := s.CreateQuestion(t.Context(), q); err != nil {
			t.Fatalf("CreateQuestion %s: %v", q.ID, err)
		}
	}
	if _, err := s.AnswerQuestion(t.Context(), "a", "yes", "ada", now.Add(2*time.Second)); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	all, err := s.ListQuestions(t.Context(), storage.QuestionListFilter{})
	if err != nil {
		t.Fatalf("ListQuestions: %v", err)
	}
	if len(all) != 2 || all[0].ID != "a" || all[1].ID != "b" {
		t.Fatalf("all = %+v, want a then b", all)
	}
	pending, err := s.ListQuestions(t.Context(), storage.QuestionListFilter{Status: storage.QuestionPending, Issue: "issue-2"})
	if err != nil {
		t.Fatalf("filtered ListQuestions: %v", err)
	}
	if len(pending) != 1 || pending[0].ID != "b" || pending[0].Status != storage.QuestionPending {
		t.Fatalf("filtered = %+v", pending)
	}
	none, err := s.ListQuestions(t.Context(), storage.QuestionListFilter{Status: storage.QuestionPending, Issue: "issue-1"})
	if err != nil || len(none) != 0 {
		t.Fatalf("answered issue pending = %+v, %v", none, err)
	}
}
