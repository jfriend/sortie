package usagesource

import (
	"encoding/json"
	"testing"

	"github.com/sortie-ai/sortie/internal/agent/jsonrpc"
)

func TestDSHPromptErrorHTTPStatus(t *testing.T) {
	t.Parallel()

	transient := []int{429, 500, 502, 503, 504}
	for _, code := range transient {
		if got := dshPromptError(jsonrpc.Error{Code: code}); !got.Transient || got.Refusal != nil {
			t.Errorf("dshPromptError(code %d) = {transient %t, refusal %t}, want transient", code, got.Transient, got.Refusal != nil)
		}
	}

	for _, code := range []int{400, 401, 403, 404, -32603, -32000} {
		if got := dshPromptError(jsonrpc.Error{Code: code, Message: "bad request"}); got.Transient || got.Refusal != nil {
			t.Errorf("dshPromptError(code %d) = {transient %t, refusal %t}, want neither", code, got.Transient, got.Refusal != nil)
		}
	}
}

func TestDSHPromptErrorStructuredData(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		data string
		want bool
	}{
		{"status 429", `{"status":429}`, true},
		{"statusCode 500", `{"statusCode":500}`, true},
		{"nested httpStatus 502", `{"error":{"httpStatus":502}}`, true},
		{"string status 503", `{"status":"503"}`, true},
		{"RATE_LIMIT", `{"code":"RATE_LIMIT"}`, true},
		{"SERVER", `{"failure":{"code":"SERVER"}}`, true},
		{"HTTP_504", `{"code":"HTTP_504"}`, true},
		{"HTTP_429", `{"code":"HTTP_429"}`, true},
		{"status 400", `{"status":400}`, false},
		{"status 401", `{"status":401}`, false},
		{"status 403", `{"status":403}`, false},
		{"HTTP_400", `{"code":"HTTP_400"}`, false},
		{"HTTP_401", `{"code":"HTTP_401"}`, false},
		{"HTTP_403", `{"code":"HTTP_403"}`, false},
		{"AUTH", `{"code":"AUTH"}`, false},
		{"QUOTA", `{"code":"QUOTA"}`, false},
		{"INVALID_REQUEST", `{"code":"INVALID_REQUEST"}`, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := dshPromptError(jsonrpc.Error{Code: -32603, Data: json.RawMessage(tt.data)})
			if got.Transient != tt.want || got.Refusal != nil {
				t.Errorf("dshPromptError(%s) transient = %t, want %t and no refusal", tt.data, got.Transient, tt.want)
			}
		})
	}
}

func TestDSHPromptErrorMessage(t *testing.T) {
	t.Parallel()

	transient := []string{
		"turn failed: DeepSeek Messages request failed (429)",
		"turn failed: DeepSeek Messages request failed (503)",
		"turn failed: HTTP 502",
		"turn failed: HTTP_504",
		"turn failed: Rate limit exceeded",
		"turn failed: too many requests",
		"turn failed: internal server error",
		"turn failed: bad gateway",
		"turn failed: service unavailable",
		"turn failed: gateway timeout",
		"RATE_LIMIT",
	}
	for _, message := range transient {
		if got := dshPromptError(jsonrpc.Error{Code: -32603, Message: message}); !got.Transient {
			t.Errorf("dshPromptError(%q) transient = false, want true", message)
		}
	}

	ordinary := []string{
		"turn failed: DeepSeek Messages request failed (400)",
		"turn failed: HTTP 401",
		"turn failed: status: 403",
		"turn failed: HTTP_400",
		"turn failed: invalid API key",
		"turn failed: bad request",
	}
	for _, message := range ordinary {
		if got := dshPromptError(jsonrpc.Error{Code: -32603, Message: message}); got.Transient {
			t.Errorf("dshPromptError(%q) transient = true, want false", message)
		}
	}
}

func TestOpenCodePromptErrorRateLimit(t *testing.T) {
	t.Parallel()

	limit := opencodePromptError(jsonrpc.Error{Data: json.RawMessage(`{"errorName":"provider.rate-limit"}`)})
	if !limit.Transient || limit.Refusal != nil {
		t.Errorf("provider.rate-limit = {transient %t, refusal %t}, want transient", limit.Transient, limit.Refusal != nil)
	}

	quota := opencodePromptError(jsonrpc.Error{Data: json.RawMessage(`{"errorName":"provider.quota"}`)})
	if quota.Transient || quota.Refusal == nil {
		t.Errorf("provider.quota = {transient %t, refusal %t}, want a refusal", quota.Transient, quota.Refusal != nil)
	}

	server := opencodePromptError(jsonrpc.Error{Code: 503})
	if !server.Transient {
		t.Error("opencodePromptError(503) transient = false, want true")
	}
}

func TestGeminiPromptErrorTransientServer(t *testing.T) {
	t.Parallel()

	for _, code := range []int{500, 502, 503, 504} {
		got := geminiPromptError(jsonrpc.Error{Code: code})
		if !got.Transient || got.Refusal != nil {
			t.Errorf("geminiPromptError(%d) = {transient %t, refusal %t}, want transient", code, got.Transient, got.Refusal != nil)
		}
	}

	for _, code := range []int{400, 401, 403} {
		got := geminiPromptError(jsonrpc.Error{Code: code})
		if got.Transient || got.Refusal != nil {
			t.Errorf("geminiPromptError(%d) = {transient %t, refusal %t}, want neither", code, got.Transient, got.Refusal != nil)
		}
	}
}

func TestKiroPromptErrorHTTPStatus(t *testing.T) {
	t.Parallel()

	got := kiroPromptError(jsonrpc.Error{Code: 429})
	if !got.Transient || got.Refusal != nil {
		t.Errorf("kiroPromptError(429) = {transient %t, refusal %t}, want transient", got.Transient, got.Refusal != nil)
	}

	refused := kiroPromptError(jsonrpc.Error{Code: 503, Data: json.RawMessage(`{"errorType":"UsageLimitReachedError"}`)})
	if refused.Transient || refused.Refusal == nil {
		t.Errorf("kiro usage-limit error = {transient %t, refusal %t}, want a refusal", refused.Transient, refused.Refusal != nil)
	}
}
