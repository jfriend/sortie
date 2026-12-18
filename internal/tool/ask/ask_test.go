package ask

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/storage/sqlite"
)

type recordingParker struct {
	calls []parkCall
}

type parkCall struct {
	issueID string
	label   string
}

func (p *recordingParker) Park(_ context.Context, issueID, label string) error {
	p.calls = append(p.calls, parkCall{issueID: issueID, label: label})
	return nil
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

func testTool(t *testing.T, store storage.QuestionStore, timeout time.Duration) *Tool {
	t.Helper()
	tool := New(Config{
		Store:     store,
		IssueID:   "issue-1",
		RunID:     "run-1",
		SessionID: func() string { return "sess-1" },
		Timeout:   timeout,
		Label:     "needs-input",
	})
	tool.broker.watch = 0
	return tool
}

func decodeResult(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	return body
}

func TestToolSchemaAndValidation(t *testing.T) {
	t.Parallel()

	tool := testTool(t, openQuestionStore(t), time.Minute)
	if tool.Name() != ToolName {
		t.Fatalf("Name = %q", tool.Name())
	}
	var schema map[string]any
	if err := json.Unmarshal(tool.InputSchema(), &schema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v", schema["additionalProperties"])
	}
	required, _ := schema["required"].([]any)
	if len(required) != 1 || required[0] != "question" {
		t.Fatalf("required = %#v", required)
	}

	raw, err := tool.Execute(t.Context(), json.RawMessage(`{"question":"   ","choices":[]}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	body := decodeResult(t, raw)
	errObj, _ := body["error"].(map[string]any)
	if body["success"] != false || errObj["kind"] != "invalid_input" {
		t.Fatalf("blank question result = %#v", body)
	}

	raw, err = tool.Execute(t.Context(), json.RawMessage(`{"question":"ship?","choices":["  "]}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	body = decodeResult(t, raw)
	errObj, _ = body["error"].(map[string]any)
	if errObj["kind"] != "invalid_input" {
		t.Fatalf("blank choice result = %#v", body)
	}

	raw, err = tool.Execute(t.Context(), json.RawMessage(`{"question":"ship?","extra":true}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	body = decodeResult(t, raw)
	errObj, _ = body["error"].(map[string]any)
	if errObj["kind"] != "invalid_input" {
		t.Fatalf("unknown field result = %#v", body)
	}
}

func TestAskOperatorAnswerUnblocks(t *testing.T) {
	t.Parallel()

	store := openQuestionStore(t)
	tool := testTool(t, store, time.Minute)
	tool.broker.onPending = func(id string) {
		if _, err := tool.broker.Deliver(context.Background(), id, "use the west door", "ada"); err != nil {
			t.Errorf("Deliver: %v", err)
		}
	}
	raw, err := tool.Execute(t.Context(), json.RawMessage(`{"question":"Which door?","choices":["east","west"],"context":"the lock is open"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	body := decodeResult(t, raw)
	if body["success"] != true {
		t.Fatalf("result = %#v", body)
	}
	data, _ := body["data"].(map[string]any)
	if data["answer"] != "use the west door" || data["answered_by"] != "ada" || data["question_id"] == "" {
		t.Fatalf("data = %#v", data)
	}
	stored, err := store.GetQuestion(t.Context(), data["question_id"].(string))
	if err != nil {
		t.Fatalf("GetQuestion: %v", err)
	}
	if stored.Status != storage.QuestionAnswered || stored.SessionID != "sess-1" || stored.RunID != "run-1" {
		t.Fatalf("stored = %+v", stored)
	}
	if stored.Context != "the lock is open" || len(stored.Choices) != 2 {
		t.Fatalf("stored prompt = %+v", stored)
	}
	_, err = tool.broker.Deliver(t.Context(), stored.ID, "other", "bob")
	if !errors.Is(err, storage.ErrQuestionNotPending) {
		t.Fatalf("second Deliver = %v, want ErrQuestionNotPending", err)
	}
}

func TestAskOperatorStoreAnswerUnblocks(t *testing.T) {
	t.Parallel()

	store := openQuestionStore(t)
	tool := testTool(t, store, time.Minute)
	tool.broker.watch = 15 * time.Millisecond
	tool.broker.onPending = func(id string) {
		go func() {
			if _, err := store.AnswerQuestion(context.Background(), id, "ship it", "ada", time.Now().UTC()); err != nil {
				t.Errorf("AnswerQuestion: %v", err)
			}
		}()
	}
	raw, err := tool.Execute(t.Context(), json.RawMessage(`{"question":"Ship it?"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	body := decodeResult(t, raw)
	data, _ := body["data"].(map[string]any)
	if body["success"] != true || data["answer"] != "ship it" {
		t.Fatalf("result = %#v", body)
	}
}

func TestAskOperatorCancel(t *testing.T) {
	t.Parallel()

	store := openQuestionStore(t)
	tool := testTool(t, store, time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	tool.broker.onPending = func(string) { cancel() }
	raw, err := tool.Execute(ctx, json.RawMessage(`{"question":"Continue?"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	body := decodeResult(t, raw)
	errObj, _ := body["error"].(map[string]any)
	if body["success"] != false || errObj["kind"] != "cancelled" {
		t.Fatalf("result = %#v", body)
	}
}

func TestAskOperatorTimeoutParksInProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := openQuestionStore(t)
		tool := testTool(t, store, time.Hour)
		parker := &recordingParker{}
		tool.broker.park = parker
		raw, err := tool.Execute(t.Context(), json.RawMessage(`{"question":"Which name?"}`))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		body := decodeResult(t, raw)
		errObj, _ := body["error"].(map[string]any)
		if body["success"] != false || errObj["kind"] != "timeout" {
			t.Fatalf("result = %#v", body)
		}
		if len(parker.calls) != 1 || parker.calls[0].issueID != "issue-1" || parker.calls[0].label != "needs-input" {
			t.Fatalf("park calls = %+v", parker.calls)
		}
		rows, err := store.ListQuestionsNeedingPark(t.Context())
		if err != nil {
			t.Fatalf("ListQuestionsNeedingPark: %v", err)
		}
		if len(rows) != 1 || rows[0].Status != storage.QuestionExpired || !rows[0].ParkRequested {
			t.Fatalf("expired rows = %+v", rows)
		}
	})
}

func TestAskOperatorAnswerBeatsCancel(t *testing.T) {
	t.Parallel()

	for range 40 {
		store := openQuestionStore(t)
		tool := testTool(t, store, time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		tool.broker.onPending = func(id string) {
			wg.Add(2)
			go func() {
				defer wg.Done()
				cancel()
			}()
			go func() {
				defer wg.Done()
				_, _ = tool.broker.Deliver(context.Background(), id, "yes", "ada")
			}()
		}
		raw, err := tool.Execute(ctx, json.RawMessage(`{"question":"Go?"}`))
		wg.Wait()
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		body := decodeResult(t, raw)
		errObj, _ := body["error"].(map[string]any)
		data, _ := body["data"].(map[string]any)
		answered := body["success"] == true && data["answer"] == "yes"
		cancelled := body["success"] == false && errObj["kind"] == "cancelled"
		if !answered && !cancelled {
			t.Fatalf("result = %#v, want an answer or a cancellation", body)
		}
		if answered && len(errObj) != 0 {
			t.Fatalf("answered result also carried an error: %#v", body)
		}
	}
}
