package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/grantauth"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/storage/sqlite"
	"github.com/sortie-ai/sortie/internal/tool/ask"
	"github.com/sortie-ai/sortie/internal/waittest"
)

const questionSecret = "correct-horse"

func questionAuth() grantauth.Config {
	sum := sha256.Sum256([]byte(questionSecret))
	return grantauth.Config{Tokens: []grantauth.Token{{ID: "alice", Hash: sum}}}
}

func openQuestionStore(t *testing.T) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return s
}

func questionServer(t *testing.T, store *sqlite.Store, auth grantauth.Config) *Server {
	t.Helper()
	return New(Params{
		SnapshotFn: func() orchestrator.RuntimeSnapshotResult {
			return orchestrator.RuntimeSnapshotResult{
				Running: []orchestrator.SnapshotRunningEntry{{
					IssueID: "issue-1", Identifier: "PROJ-1", IssueURL: "https://tracker.example/PROJ-1",
				}},
			}
		},
		RefreshFn: func() bool { return true },
		Logger:    slog.New(slog.DiscardHandler),
		GrantAuth: auth,
		ListQuestionsFn: func(ctx context.Context, filter storage.QuestionListFilter) ([]storage.Question, error) {
			if store == nil {
				return nil, errors.New("no store")
			}
			return store.ListQuestions(ctx, filter)
		},
		AnswerQuestionFn: func(ctx context.Context, id, answer, answeredBy string) (storage.Question, error) {
			if store == nil {
				return storage.Question{}, errors.New("no store")
			}
			return store.AnswerQuestion(ctx, id, answer, answeredBy, time.Now().UTC())
		},
	})
}

func questionRequest(t *testing.T, method, target string, body []byte, bearer string, remote string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if remote != "" {
		req.RemoteAddr = remote
	}
	if bearer != "" {
		req.Header.Set("Authorization", bearer)
	}
	return req
}

func serveQuestion(srv *Server, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)
	return rec
}

func TestQuestionRoutesAuth(t *testing.T) {
	t.Parallel()

	store := openQuestionStore(t)
	created := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if _, err := store.CreateQuestion(t.Context(), storage.Question{
		ID: "q-1", IssueID: "issue-1", RunID: "run-1", Question: "Ship it?",
		CreatedAt: created, ExpiresAt: created.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	body := []byte(`{"answer":"yes","answered_by":"ada"}`)

	disabled := questionServer(t, store, grantauth.Config{})
	for _, req := range []*http.Request{
		questionRequest(t, http.MethodGet, "/api/v1/questions", nil, "Bearer "+questionSecret, "127.0.0.1:9"),
		questionRequest(t, http.MethodPost, "/api/v1/questions/q-1/answer", body, "Bearer "+questionSecret, "127.0.0.1:9"),
	} {
		rec := serveQuestion(disabled, req)
		if rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte("grants_disabled")) {
			t.Errorf("%s %s disabled = %d %s", req.Method, req.URL.Path, rec.Code, rec.Body.String())
		}
	}

	enabled := questionServer(t, store, questionAuth())
	missing := questionRequest(t, http.MethodGet, "/api/v1/questions", nil, "", "127.0.0.1:9")
	if rec := serveQuestion(enabled, missing); rec.Code != http.StatusUnauthorized || !bytes.Contains(rec.Body.Bytes(), []byte("bearer_required")) {
		t.Errorf("missing bearer = %d %s", rec.Code, rec.Body.String())
	}
	rejected := questionRequest(t, http.MethodPost, "/api/v1/questions/q-1/answer", body, "Bearer wrong", "127.0.0.1:9")
	if rec := serveQuestion(enabled, rejected); rec.Code != http.StatusUnauthorized || !bytes.Contains(rec.Body.Bytes(), []byte("bearer_rejected")) {
		t.Errorf("rejected bearer = %d %s", rec.Code, rec.Body.String())
	}
	remote := questionRequest(t, http.MethodGet, "/api/v1/questions", nil, "Bearer "+questionSecret, "203.0.113.4:1234")
	if rec := serveQuestion(enabled, remote); rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte("grants_not_loopback")) {
		t.Errorf("non-loopback = %d %s", rec.Code, rec.Body.String())
	}
	remotePost := questionRequest(t, http.MethodPost, "/api/v1/questions/q-1/answer", body, "Bearer "+questionSecret, "198.51.100.8:9")
	if rec := serveQuestion(enabled, remotePost); rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte("grants_not_loopback")) {
		t.Errorf("non-loopback post = %d %s", rec.Code, rec.Body.String())
	}

	wrongMethod := questionRequest(t, http.MethodPut, "/api/v1/questions", nil, "Bearer "+questionSecret, "127.0.0.1:9")
	if rec := serveQuestion(enabled, wrongMethod); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("list method = %d %s", rec.Code, rec.Body.String())
	}
	wrongMethod = questionRequest(t, http.MethodGet, "/api/v1/questions/q-1/answer", nil, "Bearer "+questionSecret, "127.0.0.1:9")
	if rec := serveQuestion(enabled, wrongMethod); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("answer method = %d %s", rec.Code, rec.Body.String())
	}

	row, err := store.GetQuestion(t.Context(), "q-1")
	if err != nil {
		t.Fatalf("GetQuestion: %v", err)
	}
	if row.Status != storage.QuestionPending {
		t.Fatalf("auth failures changed the question to %s", row.Status)
	}
}

func TestQuestionListAndAnswer(t *testing.T) {
	t.Parallel()

	store := openQuestionStore(t)
	created := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	expires := created.Add(time.Hour)
	for _, q := range []storage.Question{
		{ID: "q-pending", IssueID: "issue-1", RunID: "run-1", Question: "Ship it?", Choices: []string{"yes", "no"}, Context: "ready", CreatedAt: created, ExpiresAt: expires},
		{ID: "q-other", IssueID: "issue-2", RunID: "run-2", Question: "Other?", CreatedAt: created.Add(time.Second), ExpiresAt: expires},
	} {
		if _, err := store.CreateQuestion(t.Context(), q); err != nil {
			t.Fatalf("CreateQuestion %s: %v", q.ID, err)
		}
	}
	if _, err := store.ExpireQuestion(t.Context(), "q-other", created.Add(2*time.Second)); err != nil {
		t.Fatalf("ExpireQuestion: %v", err)
	}
	expired, err := store.GetQuestion(t.Context(), "q-other")
	if err != nil || !expired.ParkRequested {
		t.Fatalf("expired park = %+v, %v", expired, err)
	}

	srv := questionServer(t, store, questionAuth())
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)

	call := func(method, path string, body []byte) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+questionSecret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close() //nolint:errcheck // best-effort close
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	status, raw := call(http.MethodGet, "/api/v1/questions?status=nope", nil)
	if status != http.StatusBadRequest || !bytes.Contains(raw, []byte("invalid_parameter")) {
		t.Fatalf("bad status = %d %s", status, raw)
	}
	status, raw = call(http.MethodGet, "/api/v1/questions?status=pending&issue=issue-1", nil)
	if status != http.StatusOK {
		t.Fatalf("list = %d %s", status, raw)
	}
	var listed questionListResponse
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed.Questions) != 1 {
		t.Fatalf("list = %+v, want the pending question", listed.Questions)
	}
	got := listed.Questions[0]
	if got.ID != "q-pending" || got.IssueID != "issue-1" || got.IssueIdentifier != "PROJ-1" || got.IssueURL != "https://tracker.example/PROJ-1" {
		t.Fatalf("issue info = %+v", got)
	}
	if got.RunID != "run-1" || got.Question != "Ship it?" || got.Context != "ready" || got.Status != "pending" {
		t.Fatalf("question = %+v", got)
	}
	if len(got.Choices) != 2 || got.Answer != "" || got.AnsweredBy != "" || got.AnsweredAt != nil {
		t.Fatalf("choices or answer = %+v", got)
	}
	if got.AnswerPath != "/api/v1/questions/q-pending/answer" {
		t.Fatalf("answer_path = %q", got.AnswerPath)
	}

	status, raw = call(http.MethodPost, "/api/v1/questions/q-pending/answer", []byte(`{"answer":"  ","answered_by":"ada"}`))
	if status != http.StatusBadRequest || !bytes.Contains(raw, []byte("empty_answer")) {
		t.Fatalf("empty answer = %d %s", status, raw)
	}
	status, raw = call(http.MethodPost, "/api/v1/questions/q-pending/answer", []byte(`not json`))
	if status != http.StatusBadRequest || !bytes.Contains(raw, []byte("invalid_body")) {
		t.Fatalf("invalid body = %d %s", status, raw)
	}
	status, raw = call(http.MethodPost, "/api/v1/questions/q-pending/answer", []byte(`{"answer":"yes","extra":1}`))
	if status != http.StatusBadRequest || !bytes.Contains(raw, []byte("invalid_body")) {
		t.Fatalf("unknown field = %d %s", status, raw)
	}
	status, raw = call(http.MethodPost, "/api/v1/questions/missing/answer", []byte(`{"answer":"yes"}`))
	if status != http.StatusNotFound || !bytes.Contains(raw, []byte("question_not_found")) {
		t.Fatalf("missing = %d %s", status, raw)
	}
	status, raw = call(http.MethodPost, "/api/v1/questions/q-other/answer", []byte(`{"answer":"later"}`))
	if status != http.StatusConflict || !bytes.Contains(raw, []byte("question_not_pending")) {
		t.Fatalf("expired = %d %s", status, raw)
	}
	again, err := store.GetQuestion(t.Context(), "q-other")
	if err != nil {
		t.Fatalf("GetQuestion: %v", err)
	}
	if again.Status != storage.QuestionExpired || !again.ParkRequested || again.Answer != "" {
		t.Fatalf("expired row changed: %+v", again)
	}

	status, raw = call(http.MethodPost, "/api/v1/questions/q-pending/answer", []byte(`{"answer":" yes ","answered_by":" ada "}`))
	if status != http.StatusOK {
		t.Fatalf("answer = %d %s", status, raw)
	}
	var answered questionResponse
	if err := json.Unmarshal(raw, &answered); err != nil {
		t.Fatalf("decode answer: %v", err)
	}
	if answered.Status != storage.QuestionAnswered || answered.Answer != "yes" || answered.AnsweredBy != "ada" || answered.AnsweredAt == nil {
		t.Fatalf("answered = %+v", answered)
	}
	status, raw = call(http.MethodPost, "/api/v1/questions/q-pending/answer", []byte(`{"answer":"no"}`))
	if status != http.StatusConflict || !bytes.Contains(raw, []byte("question_not_pending")) {
		t.Fatalf("second answer = %d %s", status, raw)
	}

	if _, err := store.CreateQuestion(t.Context(), storage.Question{
		ID: "q-cancelled", IssueID: "issue-1", Question: "Still there?",
		CreatedAt: created, ExpiresAt: expires,
	}); err != nil {
		t.Fatalf("create cancelled: %v", err)
	}
	if _, err := store.CancelQuestion(t.Context(), "q-cancelled", created); err != nil {
		t.Fatalf("CancelQuestion: %v", err)
	}
	status, raw = call(http.MethodPost, "/api/v1/questions/q-cancelled/answer", []byte(`{"answer":"no"}`))
	if status != http.StatusConflict {
		t.Fatalf("cancelled = %d %s", status, raw)
	}
}

func TestQuestionAnswerUnblocksAskOperator(t *testing.T) {
	t.Parallel()

	store := openQuestionStore(t)
	srv := questionServer(t, store, questionAuth())
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)

	tool := ask.New(ask.Config{
		Store:     store,
		IssueID:   "issue-1",
		RunID:     "run-1",
		SessionID: func() string { return "sess-1" },
		Timeout:   time.Hour,
		Label:     "needs-input",
	})
	type askOut struct {
		raw []byte
		err error
	}
	done := make(chan askOut, 1)
	go func() {
		raw, err := tool.Execute(t.Context(), []byte(`{"question":"Ship it?","choices":["yes","no"]}`))
		done <- askOut{raw: raw, err: err}
	}()
	var id string
	waittest.Until(t, func() error {
		rows, err := store.ListQuestions(t.Context(), storage.QuestionListFilter{Status: storage.QuestionPending})
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return errors.New("question is not pending yet")
		}
		id = rows[0].ID
		return nil
	})

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/questions/"+id+"/answer", bytes.NewReader([]byte(`{"answer":"yes","answered_by":"ada"}`)))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+questionSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort close
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST = %d %s", resp.StatusCode, raw)
	}

	out := waittest.Receive(t, done, "ask_operator result")
	if out.err != nil {
		t.Fatalf("Execute: %v", out.err)
	}
	var envelope struct {
		Success bool `json:"success"`
		Data    struct {
			Answer     string `json:"answer"`
			AnsweredBy string `json:"answered_by"`
			QuestionID string `json:"question_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.raw, &envelope); err != nil {
		t.Fatalf("decode tool result: %v\n%s", err, out.raw)
	}
	if !envelope.Success || envelope.Data.Answer != "yes" || envelope.Data.AnsweredBy != "ada" || envelope.Data.QuestionID != id {
		t.Fatalf("tool result = %+v", envelope)
	}
}

func TestQuestionRoutesUnavailable(t *testing.T) {
	t.Parallel()

	srv := New(Params{
		SnapshotFn: func() orchestrator.RuntimeSnapshotResult { return orchestrator.RuntimeSnapshotResult{} },
		RefreshFn:  func() bool { return true },
		Logger:     slog.New(slog.DiscardHandler),
		GrantAuth:  questionAuth(),
	})
	req := questionRequest(t, http.MethodGet, "/api/v1/questions", nil, "Bearer "+questionSecret, "127.0.0.1:9")
	rec := serveQuestion(srv, req)
	if rec.Code != http.StatusServiceUnavailable || !bytes.Contains(rec.Body.Bytes(), []byte("questions_unavailable")) {
		t.Fatalf("list unavailable = %d %s", rec.Code, rec.Body.String())
	}
	req = questionRequest(t, http.MethodPost, "/api/v1/questions/q-1/answer", []byte(`{"answer":"yes"}`), "Bearer "+questionSecret, "127.0.0.1:9")
	rec = serveQuestion(srv, req)
	if rec.Code != http.StatusServiceUnavailable || !bytes.Contains(rec.Body.Bytes(), []byte("questions_unavailable")) {
		t.Fatalf("answer unavailable = %d %s", rec.Code, rec.Body.String())
	}
}
