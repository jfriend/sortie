package usagesource

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/sortie-ai/sortie/internal/agent/jsonrpc"
)

// transientHTTP reports whether status is a transient provider HTTP status:
// 429, or any 5xx. Any other status, including 400, 401, and 403, is the
// caller's own error.
func transientHTTP(status int) bool {
	return status == http.StatusTooManyRequests || (status >= 500 && status <= 599)
}

// promptProviderVerdict reads a session/prompt error for a transient provider
// failure. A structured status or failure code decides on its own. The
// message is read only when the error carries neither, because some runtimes
// copy the provider's text into the JSON-RPC message and leave the status
// out of the object.
func promptProviderVerdict(e jsonrpc.Error) PromptVerdict {
	transient, decisive := structuredProviderTransient(e)
	if !decisive || !transient {
		return PromptVerdict{}
	}
	return PromptVerdict{Transient: true}
}

// structuredProviderTransient reports what the error's code and data say.
// decisive is false when they carry no status and no known failure code.
func structuredProviderTransient(e jsonrpc.Error) (transient, decisive bool) {
	if status, ok := httpStatusOf(e.Code); ok {
		return transientHTTP(status), true
	}
	status, code := providerFacts(e.Data)
	return classifyProviderFacts(status, code)
}

// classifyProviderFacts reports whether a status and failure code are a
// transient provider failure. decisive is false when both are absent or the
// code is not one this package knows.
func classifyProviderFacts(status int, code string) (transient, decisive bool) {
	if status != 0 {
		return transientHTTP(status), true
	}
	switch code {
	case "":
		return false, false
	case "RATE_LIMIT", "SERVER":
		return true, true
	case "AUTH", "QUOTA", "ACCOUNT_QUOTA", "INVALID_REQUEST", "INVALID_CREDENTIAL",
		"MISSING_CREDENTIAL", "CONTEXT_WINDOW_EXCEEDED":
		return false, true
	}
	rest, ok := strings.CutPrefix(code, "HTTP_")
	if !ok {
		return false, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || !httpStatusOfN(n) {
		return false, false
	}
	return transientHTTP(n), true
}

func httpStatusOf(code int) (int, bool) {
	if httpStatusOfN(code) {
		return code, true
	}
	return 0, false
}

func httpStatusOfN(code int) bool {
	return code >= 100 && code <= 599
}

var (
	statusKeys = []string{"status", "statusCode", "httpStatus"}
	codeKeys   = []string{"code", "errorCode", "failureCode"}
	nestKeys   = []string{"error", "failure", "data"}
)

// providerFacts reads an HTTP status and a failure code from a JSON-RPC
// error's data object, including one nested error, failure, or data object.
func providerFacts(raw json.RawMessage) (status int, code string) {
	members, ok := jsonObject(raw)
	if !ok {
		return 0, ""
	}
	status, code = factsFrom(members)
	for _, key := range nestKeys {
		inner, ok := jsonObject(members[key])
		if !ok {
			continue
		}
		nestedStatus, nestedCode := factsFrom(inner)
		if status == 0 {
			status = nestedStatus
		}
		if code == "" {
			code = nestedCode
		}
	}
	return status, code
}

func factsFrom(members map[string]json.RawMessage) (status int, code string) {
	for _, key := range statusKeys {
		if n, ok := jsonInt(members[key]); ok && httpStatusOfN(n) {
			status = n
			break
		}
	}
	for _, key := range codeKeys {
		text, ok := jsonString(members[key])
		if ok && text != "" {
			code = text
			break
		}
	}
	return status, code
}

func jsonInt(raw json.RawMessage) (int, bool) {
	if text, ok := jsonString(raw); ok {
		n, err := strconv.Atoi(text)
		return n, err == nil
	}
	var n int
	if len(raw) == 0 || json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

func dataText(raw json.RawMessage) string {
	text, ok := jsonString(raw)
	if !ok {
		return ""
	}
	return text
}

var (
	failureCodeInText = regexp.MustCompile(`\b(?:RATE_LIMIT|SERVER|HTTP_\d{3})\b`)
	labeledHTTPStatus = regexp.MustCompile(`(?i)(?:\bHTTP[_ /]|\bstatus(?:Code)?\s*[:=]\s*|\()(\d{3})\b`)
	transientPhrase   = regexp.MustCompile(`(?i)\b(?:rate[- ]limit|too many requests|internal server error|bad gateway|service unavailable|gateway timeout)\b`)
)

// transientProviderText reports whether text names a transient provider
// failure. A labeled status or a known failure code decides on its own, so a
// 400 beside the words "rate limit" stays non-transient.
func transientProviderText(parts ...string) bool {
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if text == "" {
		return false
	}
	if code := failureCodeInText.FindString(text); code != "" {
		transient, _ := classifyProviderFacts(0, code)
		return transient
	}
	if match := labeledHTTPStatus.FindStringSubmatch(text); match != nil {
		n, err := strconv.Atoi(match[1])
		return err == nil && transientHTTP(n)
	}
	return transientPhrase.MatchString(text)
}
