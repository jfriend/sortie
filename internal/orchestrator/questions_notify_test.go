package orchestrator

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/notify/notifyhttp"
	"github.com/sortie-ai/sortie/internal/notify/route"
	"github.com/sortie-ai/sortie/internal/registry"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/waittest"

	_ "github.com/sortie-ai/sortie/internal/notify/webhook"
)

func TestReconcileEmitsAgentQuestion(t *testing.T) {
	t.Parallel()

	const (
		secret = "hook-secret"
		token  = "hook-token"
	)
	var hits atomic.Int32
	bodies := make(chan []byte, 1)
	headers := make(chan http.Header, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		hits.Add(1)
		select {
		case bodies <- raw:
			headers <- r.Header.Clone()
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hook.Close)

	store := openQuestionDB(t)
	created := reconcileBaseTime.Add(-time.Minute)
	expires := reconcileBaseTime.Add(30 * time.Minute)
	insertQuestion(t, store, storage.Question{
		ID: "q-ask", IssueID: "issue-1", RunID: "run-1", SessionID: "sess-1",
		Question: "Ship a < b?", Choices: []string{"yes", "no"}, Context: "the diff is ready",
		CreatedAt: created, ExpiresAt: expires,
	})

	router := questionWebhookRouter(t, hook.URL, secret, token)
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	state.Running["issue-1"] = &RunningEntry{
		Identifier: "PROJ-1",
		Issue: domain.Issue{
			ID: "issue-1", Identifier: "PROJ-1", DisplayID: "PROJ-1",
			URL: "https://tracker.example/PROJ-1", State: "In Progress",
		},
		SessionID:  "sess-1",
		DispatchID: "run-1",
		AgentKind:  "claude-code",
	}
	params := questionReconcileParams(t, store, "needs-input")
	params.Router = router

	ReconcileRunningIssues(state, params)
	raw := waittest.Receive(t, bodies, "agent.question webhook")
	hdr := waittest.Receive(t, headers, "agent.question headers")
	state.TrackerOpsWg.Wait()

	if got := hdr.Get("Authorization"); got != "Bearer "+token {
		t.Errorf("Authorization = %q, want the configured bearer", got)
	}
	unix, err := strconv.ParseInt(hdr.Get(notifyhttp.TimestampHeader), 10, 64)
	if err != nil {
		t.Fatalf("timestamp header: %v", err)
	}
	if got, want := hdr.Get(notifyhttp.SignatureHeader), notifyhttp.Signature(secret, unix, raw); got != want {
		t.Errorf("signature = %q, want %q over the raw body", got, want)
	}

	var payload struct {
		EventType  string `json:"event_type"`
		IssueID    string `json:"issue_id"`
		Identifier string `json:"identifier"`
		DispatchID string `json:"dispatch_id"`
		SessionID  string `json:"session_id"`
		Severity   string `json:"severity"`
		Question   struct {
			ID         string   `json:"id"`
			IssueURL   string   `json:"issue_url"`
			RunID      string   `json:"run_id"`
			Question   string   `json:"question"`
			Choices    []string `json:"choices"`
			Context    string   `json:"context"`
			CreatedAt  string   `json:"created_at"`
			ExpiresAt  string   `json:"expires_at"`
			AnswerPath string   `json:"answer_path"`
		} `json:"question"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode payload: %v\n%s", err, raw)
	}
	if payload.EventType != string(domain.EventAgentQuestion) || payload.Severity != "warning" {
		t.Errorf("event = %s severity %s", payload.EventType, payload.Severity)
	}
	if payload.IssueID != "issue-1" || payload.Identifier != "PROJ-1" || payload.DispatchID != "run-1" || payload.SessionID != "sess-1" {
		t.Errorf("envelope = %+v", payload)
	}
	q := payload.Question
	if q.ID != "q-ask" || q.IssueURL != "https://tracker.example/PROJ-1" || q.RunID != "run-1" || q.Question != "Ship a < b?" {
		t.Errorf("question = %+v", q)
	}
	if len(q.Choices) != 2 || q.Choices[0] != "yes" || q.Choices[1] != "no" || q.Context != "the diff is ready" {
		t.Errorf("choices/context = %+v", q)
	}
	if q.CreatedAt != created.Format(time.RFC3339Nano) || q.ExpiresAt != expires.Format(time.RFC3339Nano) {
		t.Errorf("times created=%s expires=%s", q.CreatedAt, q.ExpiresAt)
	}
	if q.AnswerPath != "/api/v1/questions/q-ask/answer" {
		t.Errorf("answer_path = %q", q.AnswerPath)
	}

	ReconcileRunningIssues(state, params)
	state.TrackerOpsWg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("webhook calls = %d, want 1", hits.Load())
	}
}

func questionWebhookRouter(t *testing.T, url, secret, token string) *route.Router {
	t.Helper()
	router := route.NewRouter(nil, nil, registry.Notifiers, discardLogger())
	err := router.Update(route.Inputs{Entries: []config.NotificationBackend{{
		Kind:           "webhook",
		Events:         []domain.EventType{domain.EventAgentQuestion},
		EventsDeclared: true,
		Config: map[string]any{
			"url":            url,
			"signing_secret": secret,
			"headers":        map[string]any{"Authorization": "Bearer " + token},
		},
	}}})
	if err != nil {
		t.Fatalf("router update: %v", err)
	}
	return router
}
