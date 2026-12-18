// Package ask implements the ask_operator agent tool.
//
// The tool writes a question row and waits for an answer. A waiter in this
// process is woken by [Broker.Deliver]. An answer written from another
// process is observed by polling the row. The coordinator parks the issue
// after a timeout; this process only marks the question expired.
package ask

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/tool/toolresult"
)

const (
	// ToolName is the MCP tool name.
	ToolName = "ask_operator"

	// defaultWatch is how often a waiting call re-reads a question another
	// process may have answered.
	defaultWatch = 200 * time.Millisecond
)

var (
	errNonPositiveTimeout = errors.New("timeout must be positive")
	errMissingIssue       = errors.New("issue id is not available")
)

var inputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "question": { "type": "string", "minLength": 1 },
    "choices": {
      "type": "array",
      "items": { "type": "string", "minLength": 1 }
    },
    "context": { "type": "string" }
  },
  "required": ["question"],
  "additionalProperties": false
}`)

// Parker records that a question timed out. The tool server leaves it nil;
// the coordinator parks from the expired row.
type Parker interface {
	Park(ctx context.Context, issueID, label string) error
}

// Request is one wait for an operator answer.
type Request struct {
	IssueID   string
	RunID     string
	SessionID string
	Question  string
	Choices   []string
	Context   string
	Timeout   time.Duration
	Label     string
}

// Broker stores questions and wakes a waiter in this process.
type Broker struct {
	store     storage.QuestionStore
	park      Parker
	watch     time.Duration
	onPending func(id string)

	mu      sync.Mutex
	waiters map[string]*waitSlot
}

type waitSlot struct {
	done chan struct{}
	once sync.Once
}

func (s *waitSlot) signal() {
	s.once.Do(func() { close(s.done) })
}

// NewBroker returns a broker that polls store at the default interval.
// store must be non-nil.
func NewBroker(store storage.QuestionStore) *Broker {
	if store == nil {
		panic("ask.NewBroker: store must not be nil")
	}
	return &Broker{
		store:   store,
		watch:   defaultWatch,
		waiters: make(map[string]*waitSlot),
	}
}

// Deliver records an answer and wakes the waiter in this process, when one
// exists. A question that is no longer pending returns the row and
// [storage.ErrQuestionNotPending].
func (b *Broker) Deliver(ctx context.Context, id, answer, answeredBy string) (storage.Question, error) {
	q, err := b.store.AnswerQuestion(ctx, id, answer, answeredBy, time.Now().UTC())
	if err != nil {
		return q, err
	}
	b.signal(id)
	return q, nil
}

// Ask stores the question and waits until it is answered, the wait elapses,
// or ctx is cancelled. Only one of those outcomes is stored.
func (b *Broker) Ask(ctx context.Context, req Request) (storage.Question, error) {
	if err := ctx.Err(); err != nil {
		return storage.Question{}, err
	}
	if req.Timeout <= 0 {
		return storage.Question{}, errNonPositiveTimeout
	}
	if strings.TrimSpace(req.IssueID) == "" {
		return storage.Question{}, errMissingIssue
	}
	id := newQuestionID()
	now := time.Now().UTC()
	created, err := b.store.CreateQuestion(ctx, storage.Question{
		ID:        id,
		IssueID:   strings.TrimSpace(req.IssueID),
		RunID:     strings.TrimSpace(req.RunID),
		SessionID: strings.TrimSpace(req.SessionID),
		Question:  req.Question,
		Choices:   req.Choices,
		Context:   req.Context,
		CreatedAt: now,
		ExpiresAt: now.Add(req.Timeout),
	})
	if err != nil {
		return storage.Question{}, err
	}
	slot := b.register(created.ID)
	defer b.unregister(created.ID)
	if b.onPending != nil {
		b.onPending(created.ID)
	}

	readCtx := context.WithoutCancel(ctx)
	if q, done, err := b.settled(readCtx, created.ID); done || err != nil {
		return q, err
	}

	timer := time.NewTimer(req.Timeout)
	defer timer.Stop()
	var poll <-chan time.Time
	if b.watch > 0 {
		ticker := time.NewTicker(b.watch)
		defer ticker.Stop()
		poll = ticker.C
	}
	for {
		select {
		case <-slot.done:
			return b.current(readCtx, created.ID)
		case <-poll:
			if q, done, err := b.settled(readCtx, created.ID); done || err != nil {
				return q, err
			}
		case <-timer.C:
			return b.finish(readCtx, created.ID, storage.QuestionExpired, req.Label)
		case <-ctx.Done():
			return b.finish(readCtx, created.ID, storage.QuestionCancelled, req.Label)
		}
	}
}

func (b *Broker) finish(ctx context.Context, id, status, label string) (storage.Question, error) {
	at := time.Now().UTC()
	var q storage.Question
	var err error
	switch status {
	case storage.QuestionExpired:
		q, err = b.store.ExpireQuestion(ctx, id, at)
	case storage.QuestionCancelled:
		q, err = b.store.CancelQuestion(ctx, id, at)
	default:
		return storage.Question{}, fmt.Errorf("ask: unsupported question status %q", status)
	}
	if errors.Is(err, storage.ErrQuestionNotPending) {
		return q, nil
	}
	if err != nil {
		return storage.Question{}, err
	}
	if q.Status == storage.QuestionExpired && b.park != nil {
		// The coordinator parks from the expired row when this hook is unset
		// or the hook fails. The waiting call still reports the timeout.
		_ = b.park.Park(ctx, q.IssueID, label)
	}
	return q, nil
}

func (b *Broker) settled(ctx context.Context, id string) (storage.Question, bool, error) {
	q, err := b.store.GetQuestion(ctx, id)
	if err != nil {
		return storage.Question{}, false, err
	}
	if q.Status == storage.QuestionPending {
		return q, false, nil
	}
	return q, true, nil
}

func (b *Broker) current(ctx context.Context, id string) (storage.Question, error) {
	return b.store.GetQuestion(ctx, id)
}

func (b *Broker) register(id string) *waitSlot {
	slot := &waitSlot{done: make(chan struct{})}
	b.mu.Lock()
	b.waiters[id] = slot
	b.mu.Unlock()
	return slot
}

func (b *Broker) unregister(id string) {
	b.mu.Lock()
	delete(b.waiters, id)
	b.mu.Unlock()
}

func (b *Broker) signal(id string) {
	b.mu.Lock()
	slot := b.waiters[id]
	b.mu.Unlock()
	if slot != nil {
		slot.signal()
	}
}

// Config is the session data [New] freezes into a tool.
type Config struct {
	Store     storage.QuestionStore
	IssueID   string
	RunID     string
	SessionID func() string
	Timeout   time.Duration
	Label     string
}

// Tool is the ask_operator MCP tool.
type Tool struct {
	broker    *Broker
	issueID   string
	runID     string
	sessionID func() string
	timeout   time.Duration
	label     string
}

var _ domain.AgentTool = (*Tool)(nil)

// New returns a tool that waits through a broker over cfg.Store.
// cfg.Store must be non-nil.
func New(cfg Config) *Tool {
	if cfg.SessionID == nil {
		cfg.SessionID = func() string { return "" }
	}
	return &Tool{
		broker:    NewBroker(cfg.Store),
		issueID:   cfg.IssueID,
		runID:     cfg.RunID,
		sessionID: cfg.SessionID,
		timeout:   cfg.Timeout,
		label:     cfg.Label,
	}
}

type toolInput struct {
	Question string   `json:"question"`
	Choices  []string `json:"choices"`
	Context  string   `json:"context"`
}

// Name returns [ToolName].
func (t *Tool) Name() string { return ToolName }

// Description returns the prompt text for the tool.
func (t *Tool) Description() string {
	return "Ask the operator a question and wait for the answer. Use this only when a person " +
		"has to decide. The call waits until an answer arrives, the wait times out, or it is " +
		"cancelled. A timeout parks the issue so a person can answer it."
}

// InputSchema returns a copy of the JSON Schema for ask_operator input.
func (t *Tool) InputSchema() json.RawMessage {
	out := make(json.RawMessage, len(inputSchema))
	copy(out, inputSchema)
	return out
}

// Execute validates the question and waits for an answer. Domain outcomes,
// including a timeout, are encoded in the result envelope with a nil Go error.
func (t *Tool) Execute(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
	var in toolInput
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return toolresult.Failure("invalid_input", fmt.Sprintf("failed to parse input: %s", err))
	}
	if dec.More() {
		return toolresult.Failure("invalid_input", "unexpected trailing content after JSON object")
	}
	question := strings.TrimSpace(in.Question)
	if question == "" {
		return toolresult.Failure("invalid_input", "question must be non-empty")
	}
	choices, err := normalizeChoices(in.Choices)
	if err != nil {
		return toolresult.Failure("invalid_input", err.Error())
	}
	if t.timeout <= 0 {
		return toolresult.Failure("invalid_input", "timeout must be positive")
	}
	if strings.TrimSpace(t.issueID) == "" {
		return toolresult.Failure("state_unavailable", "issue id is not available")
	}

	q, err := t.broker.Ask(ctx, Request{
		IssueID:   t.issueID,
		RunID:     t.runID,
		SessionID: t.sessionID(),
		Question:  question,
		Choices:   choices,
		Context:   strings.TrimSpace(in.Context),
		Timeout:   t.timeout,
		Label:     t.label,
	})
	if err != nil {
		switch {
		case errors.Is(err, errNonPositiveTimeout):
			return toolresult.Failure("invalid_input", "timeout must be positive")
		case errors.Is(err, errMissingIssue):
			return toolresult.Failure("state_unavailable", "issue id is not available")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return toolresult.Failure("cancelled", "the question was cancelled before an answer arrived")
		default:
			return toolresult.Failure("query_failed", "the question could not be recorded")
		}
	}
	switch q.Status {
	case storage.QuestionAnswered:
		return toolresult.Success(map[string]any{
			"answer":      q.Answer,
			"answered_by": q.AnsweredBy,
			"question_id": q.ID,
		})
	case storage.QuestionExpired:
		return toolresult.Failure("timeout", "no answer arrived before the timeout")
	case storage.QuestionCancelled:
		return toolresult.Failure("cancelled", "the question was cancelled before an answer arrived")
	default:
		return toolresult.Failure("query_failed", "the question ended in an unexpected state")
	}
}

func normalizeChoices(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{}, nil
	}
	out := make([]string, len(in))
	for i, choice := range in {
		choice = strings.TrimSpace(choice)
		if choice == "" {
			return nil, errors.New("choices must be non-empty strings")
		}
		out[i] = choice
	}
	return out, nil
}

func newQuestionID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(fmt.Sprintf("ask: crypto/rand unavailable: %v", err))
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
}
