package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/storage"
)

// questionResponse is one operator question.
type questionResponse struct {
	ID              string     `json:"id"`
	IssueID         string     `json:"issue_id"`
	IssueIdentifier string     `json:"issue_identifier,omitempty"`
	IssueURL        string     `json:"issue_url,omitempty"`
	RunID           string     `json:"run_id"`
	Question        string     `json:"question"`
	Choices         []string   `json:"choices"`
	Context         string     `json:"context"`
	Status          string     `json:"status"`
	Answer          string     `json:"answer,omitempty"`
	AnsweredBy      string     `json:"answered_by,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	AnsweredAt      *time.Time `json:"answered_at,omitempty"`
	ExpiresAt       time.Time  `json:"expires_at"`
	AnswerPath      string     `json:"answer_path"`
}

// questionListResponse is the body of GET /api/v1/questions.
type questionListResponse struct {
	Questions []questionResponse `json:"questions"`
}

type questionAnswerRequest struct {
	Answer     string `json:"answer"`
	AnsweredBy string `json:"answered_by"`
}

func (s *Server) routeQuestions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.methodNotAllowed(w, r, http.MethodGet)
		return
	}
	s.handleListQuestions(w, r)
}

func (s *Server) routeQuestionAnswer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.methodNotAllowed(w, r, http.MethodPost)
		return
	}
	s.handleAnswerQuestion(w, r)
}

func (s *Server) handleListQuestions(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authorizeGrant(w, r); !ok {
		return
	}
	if s.listQuestionsFn == nil {
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "questions_unavailable", "Sortie did not take the request")
		return
	}
	status := r.URL.Query().Get("status")
	if !knownQuestionStatus(status) {
		writeErrorJSON(w, s.logger, http.StatusBadRequest, "invalid_parameter", "status must be pending, answered, expired, or cancelled")
		return
	}
	rows, err := s.listQuestionsFn(r.Context(), storage.QuestionListFilter{
		Status: status,
		Issue:  r.URL.Query().Get("issue"),
	})
	if err != nil {
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "questions_unavailable", "Sortie did not take the request")
		return
	}
	if rows == nil {
		rows = []storage.Question{}
	}
	out := make([]questionResponse, len(rows))
	for i, q := range rows {
		out[i] = s.toQuestionResponse(q)
	}
	writeJSON(w, s.logger, http.StatusOK, questionListResponse{Questions: out})
}

func (s *Server) handleAnswerQuestion(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authorizeGrant(w, r); !ok {
		return
	}
	if s.answerQuestionFn == nil {
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "questions_unavailable", "Sortie did not take the request; nothing changed")
		return
	}
	id := r.PathValue("id")
	body, err := decodeGrantBody[questionAnswerRequest](r)
	if err != nil {
		writeErrorJSON(w, s.logger, http.StatusBadRequest, "invalid_body", "the request body is not a question answer")
		return
	}
	q, err := s.answerQuestionFn(r.Context(), id, body.Answer, body.AnsweredBy)
	if err == nil {
		writeJSON(w, s.logger, http.StatusOK, s.toQuestionResponse(q))
		return
	}
	switch {
	case errors.Is(err, storage.ErrEmptyAnswer):
		writeErrorJSON(w, s.logger, http.StatusBadRequest, "empty_answer", "answer must not be empty")
	case errors.Is(err, storage.ErrQuestionNotFound):
		writeErrorJSON(w, s.logger, http.StatusNotFound, "question_not_found", "no question has that id")
	case errors.Is(err, storage.ErrQuestionNotPending):
		writeErrorJSON(w, s.logger, http.StatusConflict, "question_not_pending", "the question is already answered, expired, or cancelled")
	default:
		writeErrorJSON(w, s.logger, http.StatusInternalServerError, "question_not_saved", "Sortie could not save the answer; nothing changed")
	}
}

func (s *Server) toQuestionResponse(q storage.Question) questionResponse {
	identifier, url := s.questionIssue(q.IssueID)
	choices := q.Choices
	if choices == nil {
		choices = []string{}
	}
	resp := questionResponse{
		ID:              q.ID,
		IssueID:         q.IssueID,
		IssueIdentifier: identifier,
		IssueURL:        url,
		RunID:           q.RunID,
		Question:        q.Question,
		Choices:         choices,
		Context:         q.Context,
		Status:          q.Status,
		Answer:          q.Answer,
		AnsweredBy:      q.AnsweredBy,
		CreatedAt:       q.CreatedAt.UTC(),
		ExpiresAt:       q.ExpiresAt.UTC(),
		AnswerPath:      domain.QuestionAnswerPath(q.ID),
	}
	if !q.AnsweredAt.IsZero() {
		answered := q.AnsweredAt.UTC()
		resp.AnsweredAt = &answered
	}
	return resp
}

func (s *Server) questionIssue(issueID string) (identifier, url string) {
	if s.snapshotFn == nil || issueID == "" {
		return "", ""
	}
	snap := s.snapshotFn()
	if id, link, ok := questionIssueFrom(snap, issueID); ok {
		return id, link
	}
	return "", ""
}

func questionIssueFrom(snap orchestrator.RuntimeSnapshotResult, issueID string) (identifier, url string, ok bool) {
	for _, row := range snap.Running {
		if row.IssueID == issueID {
			return row.Identifier, row.IssueURL, true
		}
	}
	for _, row := range snap.Retrying {
		if row.IssueID == issueID {
			return row.Identifier, row.IssueURL, true
		}
	}
	for _, row := range snap.Parked {
		if row.IssueID == issueID {
			return row.Identifier, row.IssueURL, true
		}
	}
	for _, row := range snap.BudgetExhausted {
		if row.IssueID == issueID {
			return row.Identifier, row.IssueURL, true
		}
	}
	return "", "", false
}

func knownQuestionStatus(status string) bool {
	switch status {
	case "", storage.QuestionPending, storage.QuestionAnswered, storage.QuestionExpired, storage.QuestionCancelled:
		return true
	default:
		return false
	}
}
