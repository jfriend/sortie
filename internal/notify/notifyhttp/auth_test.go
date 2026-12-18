package notifyhttp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/redact"
)

const (
	vectorSecret    = "sortie-webhook-signing-secret"
	vectorUnix      = int64(1700000000)
	vectorBody      = `{"body":"a \u003c b \u0026 c","title":"Needs review"}`
	vectorSignature = "sha256=adc31571fb9f4e8e9ecd7d60b5ab3d7634e04fcef1a14c285b6a623b41d02fcc"
)

func TestSignature_KnownVector(t *testing.T) {
	t.Parallel()

	got := Signature(vectorSecret, vectorUnix, []byte(vectorBody))
	if got != vectorSignature {
		t.Fatalf("Signature() = %s, want %s", got, vectorSignature)
	}

	mac := hmac.New(sha256.New, []byte(vectorSecret))
	_, _ = mac.Write([]byte(strconv.FormatInt(vectorUnix, 10) + "." + vectorBody))
	independent := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got != independent {
		t.Fatalf("Signature() = %s, independent HMAC = %s", got, independent)
	}
}

func TestSignature_CoversEscapedBodyNotRawText(t *testing.T) {
	t.Parallel()

	raw := strings.ReplaceAll(vectorBody, `\u003c`, "<")
	raw = strings.ReplaceAll(raw, `\u0026`, "&")
	if Signature(vectorSecret, vectorUnix, []byte(raw)) == vectorSignature {
		t.Fatal("Signature(unescaped body) matched the vector for the escaped body")
	}
}

type escapedPayload struct {
	Body  string `json:"body"`
	Title string `json:"title"`
}

func TestClient_PostJSON_SignsTemplatedBody(t *testing.T) {
	t.Parallel()

	var body []byte
	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		body = captured
		header = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	client := NewClientWith(srv.URL, ClientOptions{
		Headers:       map[string]string{"Authorization": "Bearer " + vectorSecret, "X-Custom-Route": "route-secret-value"},
		SigningSecret: vectorSecret,
		Now:           func() time.Time { return time.Unix(vectorUnix, 0).UTC() },
	})
	payload := escapedPayload{Body: "a < b & c", Title: "Needs review"}
	if err := client.PostJSON(context.Background(), payload); err != nil {
		t.Fatalf("PostJSON: %v", err)
	}

	if string(body) != vectorBody {
		t.Fatalf("body = %s, want %s", body, vectorBody)
	}
	if got := header.Get(TimestampHeader); got != strconv.FormatInt(vectorUnix, 10) {
		t.Errorf("%s = %q, want %d", TimestampHeader, got, vectorUnix)
	}
	if got := header.Get(SignatureHeader); got != vectorSignature {
		t.Errorf("%s = %q, want %q", SignatureHeader, got, vectorSignature)
	}
	if got := header.Get("Authorization"); got != "Bearer "+vectorSecret {
		t.Errorf("Authorization = %q, want the configured value", got)
	}
	if got := header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if Signature(vectorSecret, vectorUnix, body) != header.Get(SignatureHeader) {
		t.Errorf("signature does not match HMAC over the body bytes on the wire")
	}
}

func TestClient_PostJSON_OmitsSignatureWithoutSecret(t *testing.T) {
	t.Parallel()

	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	client := NewClientWith(srv.URL, ClientOptions{Headers: map[string]string{"X-Request-Id": "req-12345678"}})
	if err := client.PostJSON(context.Background(), map[string]string{"text": "hi"}); err != nil {
		t.Fatalf("PostJSON: %v", err)
	}
	if got := header.Get(TimestampHeader); got != "" {
		t.Errorf("%s = %q, want it absent", TimestampHeader, got)
	}
	if got := header.Get(SignatureHeader); got != "" {
		t.Errorf("%s = %q, want it absent", SignatureHeader, got)
	}
	if got := header.Get("X-Request-Id"); got != "req-12345678" {
		t.Errorf("X-Request-Id = %q, want %q", got, "req-12345678")
	}
}

func TestNormalizeAuth(t *testing.T) {
	t.Parallel()

	const secret = "header-secret-value-0123456789"

	tests := []struct {
		name    string
		config  map[string]any
		wantErr string
	}{
		{
			name:   "absent fields",
			config: map[string]any{"url": "https://example.com/hook"},
		},
		{
			name: "trims values",
			config: map[string]any{
				"headers":        map[string]any{"Authorization": "  Bearer " + secret + "  "},
				"signing_secret": "  " + secret + "\n",
			},
		},
		{
			name:    "forbidden host",
			config:  map[string]any{"headers": map[string]any{"Host": secret}},
			wantErr: `headers.Host: header "Host" is forbidden`,
		},
		{
			name:    "forbidden content type",
			config:  map[string]any{"headers": map[string]any{"content-type": secret}},
			wantErr: `headers.content-type: header "content-type" is forbidden`,
		},
		{
			name:    "forbidden hop by hop",
			config:  map[string]any{"headers": map[string]any{"Transfer-Encoding": secret}},
			wantErr: `headers.Transfer-Encoding: header "Transfer-Encoding" is forbidden`,
		},
		{
			name:    "reserved timestamp",
			config:  map[string]any{"headers": map[string]any{"X-Sortie-Timestamp": secret}},
			wantErr: `headers.X-Sortie-Timestamp: header "X-Sortie-Timestamp" is reserved`,
		},
		{
			name:    "reserved signature",
			config:  map[string]any{"headers": map[string]any{"x-sortie-signature-256": secret}},
			wantErr: `headers.x-sortie-signature-256: header "x-sortie-signature-256" is reserved`,
		},
		{
			name:    "empty signing secret",
			config:  map[string]any{"signing_secret": "   "},
			wantErr: "signing_secret: resolved to empty (check environment variable)",
		},
		{
			name:    "empty header value",
			config:  map[string]any{"headers": map[string]any{"X-Token": "  "}},
			wantErr: "headers.X-Token: resolved to empty (check environment variable)",
		},
		{
			name:    "line break in value",
			config:  map[string]any{"headers": map[string]any{"X-Token": "Bearer " + secret + "\r\nX-Injected: 1"}},
			wantErr: "headers.X-Token: contains a line break",
		},
		{
			name:    "duplicate name",
			config:  map[string]any{"headers": map[string]any{"Authorization": secret, "authorization": secret}},
			wantErr: `headers.authorization: header "authorization" repeats "Authorization"`,
		},
		{
			name:    "header not a string",
			config:  map[string]any{"headers": map[string]any{"X-Token": 4242424242}},
			wantErr: "headers.X-Token: expected string, got integer",
		},
		{
			name:    "signing secret not a string",
			config:  map[string]any{"signing_secret": 4242424242},
			wantErr: "signing_secret: expected string, got integer",
		},
		{
			name:    "headers not a mapping",
			config:  map[string]any{"headers": []any{secret}},
			wantErr: "headers: expected mapping, got list",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := NormalizeAuth(tt.config)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("NormalizeAuth() error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("NormalizeAuth() error = nil, want an error")
			}
			if err.Error() != tt.wantErr {
				t.Errorf("NormalizeAuth() error = %q, want %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "4242424242") {
				t.Errorf("NormalizeAuth() error = %q, contains a secret value", err)
			}
		})
	}
}

func TestRegisterAuthSecrets_MasksArbitraryHeader(t *testing.T) {
	t.Parallel()

	const secret = "route-secret-value-0123456789"
	RegisterAuthSecrets("webhook", map[string]any{
		"headers":        map[string]any{"X-Custom-Route": secret},
		"signing_secret": vectorSecret,
	})
	if got := redact.Mask("sent " + secret + " with " + vectorSecret); strings.Contains(got, secret) || strings.Contains(got, vectorSecret) {
		t.Errorf("Mask = %q, want both secrets redacted", got)
	}
}
