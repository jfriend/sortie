package webhook

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/notify/notifyhttp"
	"github.com/sortie-ai/sortie/internal/redact"
)

const (
	signingSecret = "sortie-webhook-signing-secret"
	signingUnix   = int64(1700000000)
	escapedBody   = `{"notification_id":"notif-uuid-001","timestamp":"2026-06-10T14:00:00Z","source":"test-host","issue_id":"issue-7","identifier":"PROJ-7","dispatch_id":"dispatch-uuid-001","session_id":"sess-xyz","attempt":2,"agent":"claude-code","severity":"warning","title":"Needs review","body":"a \u003c b \u0026 c","category":"decision_needed"}`
	escapedSig    = "sha256=b32313cd540592425913f2fdffd807cb7e9a2cd2399d3a4727f978af6d464497"
	completedBody = `{"notification_id":"notif-uuid-001","timestamp":"2026-06-10T14:00:00Z","source":"test-host","issue_id":"issue-7","identifier":"PROJ-7","dispatch_id":"dispatch-uuid-001","session_id":"sess-xyz","attempt":2,"agent":"claude-code","severity":"warning","title":"PROJ-7: session.completed","body":"Sortie session completed.\nDuration: 1h2m3s\nTurns: 4","event_type":"session.completed"}`
	completedSig  = "sha256=bd9372ed1145660e45eb7a60b62e7a6e987eb3622886031f5ba379116da4068c"
	headerSecret  = "header-secret-value-0123456789"
)

func fixedSigningClock() func() time.Time {
	return func() time.Time { return time.Unix(signingUnix, 0).UTC() }
}

func captureRequest(t *testing.T) (serverURL string, body func() []byte, header func(string) string) {
	t.Helper()
	var captured []byte
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		captured = b
		hdr = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []byte { return captured }, func(name string) string {
		if hdr == nil {
			return ""
		}
		return hdr.Get(name)
	}
}

func TestWebhook_Send_CustomHeaderWithoutSignature(t *testing.T) {
	t.Parallel()

	endpoint, _, header := captureRequest(t)
	n, err := newNotifier(map[string]any{
		"url":     endpoint,
		"headers": map[string]any{"Authorization": "Bearer " + headerSecret},
	})
	if err != nil {
		t.Fatalf("newNotifier: %v", err)
	}
	if err := n.Send(context.Background(), makeNotification()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := header("Authorization"); got != "Bearer "+headerSecret {
		t.Errorf("Authorization = %q, want the configured value", got)
	}
	if got := header(notifyhttp.TimestampHeader); got != "" {
		t.Errorf("%s = %q, want it absent", notifyhttp.TimestampHeader, got)
	}
	if got := header(notifyhttp.SignatureHeader); got != "" {
		t.Errorf("%s = %q, want it absent", notifyhttp.SignatureHeader, got)
	}
	if got := header("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
}

func TestWebhook_Send_SignatureOverEscapedBody(t *testing.T) {
	t.Parallel()

	endpoint, getBody, header := captureRequest(t)
	n, err := buildNotifier(map[string]any{
		"url":            endpoint,
		"headers":        map[string]any{"X-Custom-Route": "  " + headerSecret + "  "},
		"signing_secret": "  " + signingSecret + "\n",
	}, fixedSigningClock())
	if err != nil {
		t.Fatalf("buildNotifier: %v", err)
	}

	notif := makeNotification()
	notif.Message.Body = "a < b & c"
	if err := n.Send(context.Background(), notif); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if got := string(getBody()); got != escapedBody {
		t.Fatalf("body = %s, want %s", got, escapedBody)
	}
	if got := header(notifyhttp.TimestampHeader); got != strconv.FormatInt(signingUnix, 10) {
		t.Errorf("%s = %q, want %d", notifyhttp.TimestampHeader, got, signingUnix)
	}
	if got := header(notifyhttp.SignatureHeader); got != escapedSig {
		t.Errorf("%s = %q, want %q", notifyhttp.SignatureHeader, got, escapedSig)
	}
	if got := header("X-Custom-Route"); got != headerSecret {
		t.Errorf("X-Custom-Route = %q, want the trimmed value", got)
	}
	unescaped := strings.ReplaceAll(escapedBody, `\u003c`, "<")
	unescaped = strings.ReplaceAll(unescaped, `\u0026`, "&")
	if notifyhttp.Signature(signingSecret, signingUnix, []byte(unescaped)) == header(notifyhttp.SignatureHeader) {
		t.Error("signature matched the unescaped body; it must cover the JSON bytes on the wire")
	}
}

func TestWebhook_Send_SignatureOverRenderedEventBody(t *testing.T) {
	t.Parallel()

	endpoint, getBody, header := captureRequest(t)
	n, err := buildNotifier(map[string]any{
		"url":            endpoint,
		"signing_secret": signingSecret,
	}, fixedSigningClock())
	if err != nil {
		t.Fatalf("buildNotifier: %v", err)
	}

	notif := makeNotification()
	notif.Message.Category = ""
	notif.Message.Facts = domain.SessionCompletedFacts{
		Elapsed: time.Hour + 2*time.Minute + 3*time.Second,
		Turns:   4,
	}
	notif.Envelope.EventType = domain.EventSessionCompleted
	if err := n.Send(context.Background(), notif); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if got := string(getBody()); got != completedBody {
		t.Fatalf("body = %s, want %s", got, completedBody)
	}
	if got := header(notifyhttp.SignatureHeader); got != completedSig {
		t.Errorf("%s = %q, want %q", notifyhttp.SignatureHeader, got, completedSig)
	}
	if notifyhttp.Signature(signingSecret, signingUnix, getBody()) != completedSig {
		t.Error("signature does not match HMAC over the rendered body bytes")
	}
}

func TestWebhook_NewNotifier_RedactsSecretsInErrorsAndLogs(t *testing.T) {
	t.Parallel()

	_, err := newNotifier(map[string]any{
		"url": "https://example.com/hook",
		"headers": map[string]any{
			"Host":        headerSecret,
			"X-Api-Token": "token-secret-value-0123456789",
		},
		"signing_secret": signingSecret,
	})
	if err == nil {
		t.Fatal("newNotifier() error = nil, want a forbidden-header error")
	}
	text := err.Error()
	for _, secret := range []string{headerSecret, "token-secret-value-0123456789", signingSecret} {
		if strings.Contains(text, secret) {
			t.Errorf("error = %q, contains %q", text, secret)
		}
	}
	if !strings.Contains(text, "forbidden") {
		t.Errorf("error = %q, want it to name the forbidden header", text)
	}

	var logged bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{
		Level:       slog.LevelDebug,
		ReplaceAttr: redact.ReplaceAttr,
	}))
	logger.Debug("webhook notifier rejected",
		slog.Any("error", err),
		slog.String("header", headerSecret),
		slog.String("signing_secret", signingSecret),
		slog.String("token", "token-secret-value-0123456789"),
	)
	out := logged.String()
	for _, secret := range []string{headerSecret, "token-secret-value-0123456789", signingSecret} {
		if strings.Contains(out, secret) {
			t.Errorf("log = %q, contains %q", out, secret)
		}
	}
}
