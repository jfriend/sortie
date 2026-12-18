// Package webhook implements [domain.Notifier] for a generic outbound
// HTTP webhook. It posts a normalized notification as a JSON object to
// an operator-configured URL, using the generic notifier vocabulary so
// the body is backend-neutral. This is an outbound POST backend and is
// distinct from inbound tracker webhook ingress.
package webhook

import (
	"context"
	"fmt"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/notify/notifyhttp"
	"github.com/sortie-ai/sortie/internal/notify/render"
	"github.com/sortie-ai/sortie/internal/registry"
	"github.com/sortie-ai/sortie/internal/typeutil"
)

var _ domain.Notifier = (*notifier)(nil)

func init() {
	registry.Notifiers.Register("webhook", newNotifier)
}

// notifier posts notifications to a configured webhook URL.
type notifier struct {
	client *notifyhttp.Client
}

// newNotifier constructs a webhook [domain.Notifier] from the entry's
// pass-through config. It requires a non-empty url; an absent or empty
// value (including a secret reference that resolved to the empty string)
// is rejected. headers and signing_secret are optional. A forbidden
// header, an empty header value, or an empty signing secret is rejected,
// and neither a header value nor the secret appears in the error.
func newNotifier(config map[string]any) (domain.Notifier, error) {
	return buildNotifier(config, nil)
}

// buildNotifier is newNotifier with the clock used for request signatures.
// A nil now uses the current time.
func buildNotifier(config map[string]any, now func() time.Time) (domain.Notifier, error) {
	endpoint, err := typeutil.RequiredString(config, "url")
	if err != nil {
		return nil, fmt.Errorf("webhook notifier: %w", err)
	}
	notifyhttp.RegisterAuthSecrets("webhook", config)
	headers, secret, err := notifyhttp.NormalizeAuth(config)
	if err != nil {
		return nil, fmt.Errorf("webhook notifier: %w", err)
	}
	client := notifyhttp.NewClientWith(endpoint, notifyhttp.ClientOptions{
		Headers:       headers,
		SigningSecret: secret,
		Now:           now,
	})
	return &notifier{client: client}, nil
}

// wirePayload is the JSON object posted to the webhook endpoint. Field
// names use the generic notifier vocabulary so any machine consumer can
// correlate and route without backend-specific knowledge.
type wirePayload struct {
	NotificationID string `json:"notification_id"`
	Timestamp      string `json:"timestamp"`
	Source         string `json:"source"`
	IssueID        string `json:"issue_id"`
	Identifier     string `json:"identifier"`
	DispatchID     string `json:"dispatch_id"`
	SessionID      string `json:"session_id"`
	Attempt        *int   `json:"attempt"`
	Agent          string `json:"agent"`
	Severity       string `json:"severity"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Category       string `json:"category,omitempty"`

	// EventType and AgentText are set only for an orchestrator event, so
	// an agent message payload keeps its original field set.
	EventType string `json:"event_type,omitempty"`
	AgentText string `json:"agent_text,omitempty"`

	// Stage is set only for a stage event, so every other payload keeps
	// its field set.
	Stage *wireStage `json:"stage,omitempty"`

	// Question is set only for agent.question, so every other payload
	// keeps its field set.
	Question *wireQuestion `json:"question,omitempty"`
}

// wireQuestion is the operator question an agent.question event reports.
type wireQuestion struct {
	ID         string   `json:"id"`
	IssueURL   string   `json:"issue_url,omitempty"`
	RunID      string   `json:"run_id"`
	Question   string   `json:"question"`
	Choices    []string `json:"choices"`
	Context    string   `json:"context,omitempty"`
	CreatedAt  string   `json:"created_at"`
	ExpiresAt  string   `json:"expires_at"`
	AnswerPath string   `json:"answer_path"`
}

// wireStage is the hop decision a stage event reports.
type wireStage struct {
	SourceRule string `json:"source_rule"`
	TargetRule string `json:"target_rule"`
	ChainID    string `json:"chain_id"`
	HopCount   int    `json:"hop_count"`
	Reason     string `json:"reason,omitempty"`
}

// Send posts the notification as a JSON object and returns nil on any
// 2xx response. A non-2xx response or a transport failure yields a
// classified error that omits the URL, request body, and response body.
func (n *notifier) Send(ctx context.Context, notification domain.Notification) error {
	text := render.Notification(notification)
	payload := wirePayload{
		NotificationID: notification.Envelope.NotificationID,
		Timestamp:      notification.Envelope.Timestamp,
		Source:         notification.Envelope.Source,
		IssueID:        notification.Envelope.IssueID,
		Identifier:     notification.Envelope.Identifier,
		DispatchID:     notification.Envelope.DispatchID,
		SessionID:      notification.Envelope.SessionID,
		Attempt:        notification.Envelope.Attempt,
		Agent:          notification.Envelope.Agent,
		Severity:       notification.Message.Severity,
		Title:          text.Title,
		Body:           text.Body,
		Category:       notification.Message.Category,
	}
	if notification.Envelope.EventType.FromOrchestrator() {
		payload.EventType = string(notification.Envelope.EventType)
		payload.AgentText = text.AgentText
	}
	if stage := notification.Envelope.Stage; stage != (domain.StageTransition{}) {
		payload.Stage = &wireStage{
			SourceRule: stage.SourceRule,
			TargetRule: stage.TargetRule,
			ChainID:    stage.ChainID,
			HopCount:   stage.HopCount,
			Reason:     stage.Reason,
		}
	}
	if question, ok := notification.Message.Facts.(domain.QuestionFacts); ok {
		payload.Question = questionWire(question)
	}

	return n.client.PostJSON(ctx, payload)
}

func questionWire(f domain.QuestionFacts) *wireQuestion {
	choices := f.Choices
	if choices == nil {
		choices = []string{}
	}
	return &wireQuestion{
		ID:         f.ID,
		IssueURL:   f.IssueURL,
		RunID:      f.RunID,
		Question:   f.Question,
		Choices:    choices,
		Context:    f.Context,
		CreatedAt:  questionWireTime(f.CreatedAt),
		ExpiresAt:  questionWireTime(f.ExpiresAt),
		AnswerPath: f.AnswerPath,
	}
}

func questionWireTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
