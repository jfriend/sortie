package notifyhttp

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/sortie-ai/sortie/internal/redact"
	"github.com/sortie-ai/sortie/internal/typeutil"
)

const (
	// TimestampHeader is the decimal Unix-second timestamp covered by
	// [SignatureHeader].
	TimestampHeader = "X-Sortie-Timestamp"

	// SignatureHeader is "sha256=" plus the lowercase hex HMAC-SHA256 of
	// the timestamp, a dot, and the request body.
	SignatureHeader = "X-Sortie-Signature-256"
)

// forbiddenHeaders are rejected case-insensitively. Host and Content-Type
// are owned by the transport. The hop-by-hop names are Connection,
// Keep-Alive, Proxy-Authenticate, Proxy-Authorization, TE, Trailer,
// Transfer-Encoding, and Upgrade. The two signature headers are ones this
// package writes when a secret is configured.
var forbiddenHeaders = map[string]string{
	"host":                   "forbidden",
	"content-type":           "forbidden",
	"connection":             "forbidden",
	"keep-alive":             "forbidden",
	"proxy-authenticate":     "forbidden",
	"proxy-authorization":    "forbidden",
	"te":                     "forbidden",
	"trailer":                "forbidden",
	"transfer-encoding":      "forbidden",
	"upgrade":                "forbidden",
	"x-sortie-timestamp":     "reserved",
	"x-sortie-signature-256": "reserved",
}

// AuthError is a webhook header or signing-secret failure. Message never
// contains a header value or the secret.
type AuthError struct {
	// Field is the path under the notification entry, such as
	// "signing_secret" or "headers.Authorization".
	Field string

	// Message describes the failure without quoting the value.
	Message string
}

// Error renders the field and the message.
func (e *AuthError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return e.Field + ": " + e.Message
}

// Signature returns the X-Sortie-Signature-256 value for secret, the
// decimal Unix timestamp unixSeconds, and body. The MAC input is the
// timestamp, a single dot, and body, with nothing added or removed.
func Signature(secret string, unixSeconds int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strconv.FormatInt(unixSeconds, 10)))
	_, _ = mac.Write([]byte{'.'})
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// RegisterAuthSecrets registers every webhook header value and the
// signing secret so later logs and stored text mask them. Header values
// are registered whole whatever the header is named. A short value is
// left readable by the masker, which warns once under source.
func RegisterAuthSecrets(source string, config map[string]any) {
	if config == nil {
		return
	}
	if secret, ok := config["signing_secret"].(string); ok {
		registerSecret(source+".signing_secret", secret)
	}
	headers, _ := config["headers"].(map[string]any)
	for name, raw := range headers {
		value, ok := raw.(string)
		if !ok {
			continue
		}
		registerSecret(source+".headers."+name, value)
	}
}

func registerSecret(source, value string) {
	redact.Add(source, value)
	trimmed := strings.TrimSpace(value)
	if trimmed != value {
		redact.Add(source, trimmed)
	}
}

// NormalizeAuth reads headers and signing_secret from a webhook entry's
// pass-through config. An absent or null field is left unset. A present
// signing secret must be a non-empty string. Header names are checked
// against the forbidden set, and values are trimmed. The returned headers
// use the names as written. config is not modified. An error is an
// [*AuthError] and holds no header value or secret.
func NormalizeAuth(config map[string]any) (headers map[string]string, secret string, err error) {
	secret, err = signingSecret(config)
	if err != nil {
		return nil, "", err
	}
	headers, err = headerMap(config)
	if err != nil {
		return nil, "", err
	}
	return headers, secret, nil
}

func signingSecret(config map[string]any) (string, error) {
	raw, ok := config["signing_secret"]
	if !ok || raw == nil {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", &AuthError{
			Field:   "signing_secret",
			Message: "expected string, got " + typeutil.DescribeYAMLType(raw),
		}
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", &AuthError{
			Field:   "signing_secret",
			Message: "resolved to empty (check environment variable)",
		}
	}
	return trimmed, nil
}

func headerMap(config map[string]any) (map[string]string, error) {
	raw, ok := config["headers"]
	if !ok || raw == nil {
		return nil, nil
	}
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil, &AuthError{
			Field:   "headers",
			Message: "expected mapping, got " + typeutil.DescribeYAMLType(raw),
		}
	}

	names := slices.Sorted(maps.Keys(entry))
	headers := make(map[string]string, len(names))
	seen := make(map[string]string, len(names))
	for _, name := range names {
		if strings.TrimSpace(name) == "" || !validHeaderToken(name) {
			return nil, &AuthError{
				Field:   "headers." + name,
				Message: fmt.Sprintf("header name %q is not a token", name),
			}
		}
		lower := strings.ToLower(name)
		if prev, dup := seen[lower]; dup {
			return nil, &AuthError{
				Field:   "headers." + name,
				Message: fmt.Sprintf("header %q repeats %q", name, prev),
			}
		}
		seen[lower] = name
		if reason, blocked := forbiddenHeaders[lower]; blocked {
			return nil, &AuthError{
				Field:   "headers." + name,
				Message: fmt.Sprintf("header %q is %s", name, reason),
			}
		}
		value, ok := entry[name].(string)
		if !ok {
			return nil, &AuthError{
				Field:   "headers." + name,
				Message: "expected string, got " + typeutil.DescribeYAMLType(entry[name]),
			}
		}
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return nil, &AuthError{
				Field:   "headers." + name,
				Message: "resolved to empty (check environment variable)",
			}
		}
		if strings.ContainsAny(trimmed, "\r\n\x00") {
			return nil, &AuthError{
				Field:   "headers." + name,
				Message: "contains a line break",
			}
		}
		headers[name] = trimmed
	}
	return headers, nil
}

// validHeaderToken reports whether name is an HTTP token: a non-empty
// run of tchars from RFC 9110.
func validHeaderToken(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isTChar(name[i]) {
			return false
		}
	}
	return true
}

func isTChar(c byte) bool {
	if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}
