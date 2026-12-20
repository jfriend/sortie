package orchestrator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/notify/route"
	"github.com/sortie-ai/sortie/internal/readiness"
	"github.com/sortie-ai/sortie/internal/registry"
	"github.com/sortie-ai/sortie/internal/waittest"

	_ "github.com/sortie-ai/sortie/internal/notify/webhook"
)

func TestParkRefinementEmitsEscalation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		reason string
		detail string
		setup  func(*gateEnv)
	}{
		{
			name:   "open question",
			reason: domain.RefinementParkReasonOpenQuestion,
			detail: "which account owns the data",
			setup: func(env *gateEnv) {
				env.refine.runTurnFn = func(context.Context, domain.Session, domain.RunTurnParams) (domain.TurnResult, error) {
					return domain.TurnResult{SessionID: "sess-refine", ExitReason: domain.EventTurnCompleted, Output: openQuestion}, nil
				}
			},
		},
		{
			name:   "failed pass",
			reason: domain.RefinementParkReasonFailed,
			detail: "The refinement pass did not return a spec or an open question.",
			setup: func(env *gateEnv) {
				env.refine.runTurnFn = func(context.Context, domain.Session, domain.RunTurnParams) (domain.TurnResult, error) {
					return domain.TurnResult{SessionID: "sess-refine", ExitReason: domain.EventTurnCompleted, Output: "I redesigned it."}, nil
				}
			},
		},
		{
			name:   "still not ready",
			reason: domain.RefinementParkReasonNotReady,
			detail: "acceptance criteria",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int32
			bodies := make(chan []byte, 1)
			hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				hits.Add(1)
				select {
				case bodies <- raw:
				default:
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(hook.Close)

			env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: []readiness.Verdict{readiness.VerdictNotReady}})
			env.issue.URL = "https://tracker.example/DSH-1"
			if tt.setup != nil {
				tt.setup(env)
			}

			entries := []config.NotificationBackend{
				{
					Kind:           "webhook",
					Events:         []domain.EventType{domain.EventEscalationRefinementPark},
					EventsDeclared: true,
					Config:         map[string]any{"url": hook.URL},
				},
				{
					Kind:           domain.TrackerCommentKind,
					Events:         []domain.EventType{domain.EventEscalationRefinementPark},
					EventsDeclared: true,
				},
			}
			wm := env.o.workflowManager.(*stubWorkflowManager)
			wm.mu.Lock()
			wm.config.Notifications.Backends = entries
			wm.mu.Unlock()

			router := route.NewRouter(env.tracker, nil, registry.Notifiers, discardLogger())
			env.o.router = router
			env.o.updateRouter(wm.Config())

			env.tick(t)
			env.finish(t)
			raw := waittest.Receive(t, bodies, "escalation.refinement_park webhook")
			env.o.state.TrackerOpsWg.Wait()

			var payload struct {
				EventType  string `json:"event_type"`
				IssueID    string `json:"issue_id"`
				Identifier string `json:"identifier"`
				Severity   string `json:"severity"`
				Body       string `json:"body"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("decode payload: %v\n%s", err, raw)
			}
			if payload.EventType != string(domain.EventEscalationRefinementPark) || payload.Severity != "warning" {
				t.Errorf("event = %s severity %s", payload.EventType, payload.Severity)
			}
			if payload.IssueID != env.issue.ID || payload.Identifier != env.issue.Identifier {
				t.Errorf("envelope = %+v", payload)
			}
			for _, want := range []string{"refinement", "parked", config.DefaultParkLabel, tt.reason, tt.detail, env.issue.Identifier, env.issue.URL} {
				if !strings.Contains(payload.Body, want) {
					t.Errorf("body %q missing %q", payload.Body, want)
				}
			}

			parkComments := 0
			for _, text := range env.comments() {
				if strings.Contains(text, readiness.ParkMarker) {
					parkComments++
				}
			}
			if parkComments != 1 {
				t.Fatalf("park comments = %d, want 1; comments = %v", parkComments, env.comments())
			}
			if hits.Load() != 1 {
				t.Fatalf("webhook calls = %d, want 1", hits.Load())
			}
		})
	}
}
