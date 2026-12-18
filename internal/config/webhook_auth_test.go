package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/redact"
)

func TestNotificationsConfig_WebhookAuthExpansion(t *testing.T) {
	const (
		token   = "expanded-token-value-012345"
		signing = "expanded-signing-value-012345"
	)
	t.Setenv("SORTIE_TEST_WEBHOOK_TOKEN", token)
	t.Setenv("SORTIE_TEST_WEBHOOK_SIGNING", signing)

	cfg, err := NewServiceConfig(map[string]any{
		"notifications": []any{
			map[string]any{
				"kind": "webhook",
				"url":  "https://example.com/hook",
				"headers": map[string]any{
					"Authorization": "Bearer $SORTIE_TEST_WEBHOOK_TOKEN",
					"X-Request-Id":  "${SORTIE_TEST_WEBHOOK_TOKEN}",
				},
				"signing_secret": "$SORTIE_TEST_WEBHOOK_SIGNING",
			},
		},
	})
	if err != nil {
		t.Fatalf("NewServiceConfig: %v", err)
	}

	headers, _ := cfg.Notifications.Backends[0].Config["headers"].(map[string]any)
	if got := headers["Authorization"]; got != "Bearer "+token {
		t.Errorf("Authorization = %v, want the expanded token", got)
	}
	if got := headers["X-Request-Id"]; got != token {
		t.Errorf("X-Request-Id = %v, want the expanded token", got)
	}
	if got := cfg.Notifications.Backends[0].Config["signing_secret"]; got != signing {
		t.Errorf("signing_secret = %v, want the expanded secret", got)
	}
	requireConfigMasked(t, token)
	requireConfigMasked(t, signing)
}

func TestNotificationsConfig_WebhookAuthMissingEnv(t *testing.T) {
	tests := []struct {
		name    string
		config  map[string]any
		field   string
		wantVar string
	}{
		{
			name: "signing secret",
			config: map[string]any{
				"kind":           "webhook",
				"url":            "https://example.com/hook",
				"signing_secret": "$SORTIE_TEST_WEBHOOK_SIGNING_UNSET_XYZ",
			},
			field:   "notifications[0].signing_secret",
			wantVar: "SORTIE_TEST_WEBHOOK_SIGNING_UNSET_XYZ",
		},
		{
			name: "braced header value",
			config: map[string]any{
				"kind": "webhook",
				"url":  "https://example.com/hook",
				"headers": map[string]any{
					"Authorization": "Bearer ${SORTIE_TEST_WEBHOOK_HEADER_UNSET_XYZ}",
				},
			},
			field:   "notifications[0].headers.Authorization",
			wantVar: "SORTIE_TEST_WEBHOOK_HEADER_UNSET_XYZ",
		},
		{
			name: "empty variable",
			config: map[string]any{
				"kind":           "webhook",
				"url":            "https://example.com/hook",
				"signing_secret": "$SORTIE_TEST_WEBHOOK_SIGNING_EMPTY",
			},
			field:   "notifications[0].signing_secret",
			wantVar: "SORTIE_TEST_WEBHOOK_SIGNING_EMPTY",
		},
	}
	t.Setenv("SORTIE_TEST_WEBHOOK_SIGNING_EMPTY", "   ")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewServiceConfig(map[string]any{"notifications": []any{tt.config}})
			assertConfigErrorField(t, err, tt.field)
			var ce *ConfigError
			if !errorsAsConfig(err, &ce) {
				t.Fatalf("error type = %T, want *ConfigError", err)
			}
			if !strings.Contains(ce.Message, tt.wantVar) {
				t.Errorf("Message = %q, want it to name %s", ce.Message, tt.wantVar)
			}
			if strings.Contains(ce.Error(), "Bearer") {
				t.Errorf("error = %q, contains surrounding header text", ce.Error())
			}
		})
	}
}

func TestNotificationsConfig_WebhookAuthForbiddenHeaders(t *testing.T) {
	const secret = "forbidden-header-secret-0123456789"
	names := []string{
		"Host",
		"content-type",
		"CONTENT-TYPE",
		"Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"TE",
		"Trailer",
		"Transfer-Encoding",
		"Upgrade",
		"X-Sortie-Timestamp",
		"x-sortie-signature-256",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			_, err := NewServiceConfig(map[string]any{
				"notifications": []any{
					map[string]any{
						"kind": "webhook",
						"url":  "https://example.com/hook",
						"headers": map[string]any{
							name: secret,
						},
						"signing_secret": secret,
					},
				},
			})
			assertConfigErrorField(t, err, "notifications[0].headers."+name)
			if err == nil {
				return
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error = %q, contains the header value", err)
			}

			var logged bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{
				Level:       slog.LevelDebug,
				ReplaceAttr: redact.ReplaceAttr,
			}))
			logger.Debug("webhook config rejected",
				slog.Any("error", err),
				slog.String("header", secret),
				slog.String("signing_secret", secret),
			)
			if strings.Contains(logged.String(), secret) {
				t.Errorf("log = %q, contains the header value", logged.String())
			}
		})
	}
}

func TestNotificationsConfig_WebhookAuthDoesNotApplyToSlack(t *testing.T) {
	cfg, err := NewServiceConfig(map[string]any{
		"notifications": []any{
			map[string]any{
				"kind":           "slack",
				"webhook_url":    "https://hooks.slack.com/T/B/SECRET",
				"signing_secret": "$SORTIE_TEST_WEBHOOK_SLACK_IGNORED_UNSET",
			},
		},
	})
	if err != nil {
		t.Fatalf("NewServiceConfig: %v", err)
	}
	if got := cfg.Notifications.Backends[0].Config["signing_secret"]; got != "" {
		t.Errorf("signing_secret = %v, want the unset reference resolved to empty and not rejected", got)
	}
}

func errorsAsConfig(err error, target **ConfigError) bool {
	ce, ok := err.(*ConfigError)
	if !ok || ce == nil {
		return false
	}
	*target = ce
	return true
}
