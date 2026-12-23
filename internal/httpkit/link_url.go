package httpkit

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/sortie-ai/sortie/internal/domain"
)

// ResolveLinkURL validates a URL taken from a Link header and rebuilds it
// on the configured endpoint. The target's scheme and authority are
// discarded entirely: the result always uses the scheme, host, and port
// of the client's BaseURL, so a request derived from a Link header can
// only ever go to the configured endpoint and the authorization applied
// to every request is never sent to a host named only by the header. A
// target on a different host is not an error.
//
// The target's escaped path is preserved, prefixed with the endpoint's
// base path only when the path does not already start with that base
// path as a whole path segment. The target's raw query is preserved
// byte-for-byte and any fragment is dropped. Relative references
// resolve against the endpoint under the same base-path rule.
//
// Empty, whitespace-only, or unparsable targets are rejected, as are
// targets carrying userinfo, targets with a scheme other than http or
// https (scheme-relative targets carry no scheme and are allowed), an
// empty path, and any path segment that is a dot segment after
// percent-decoding. A rejection is a [*domain.TrackerError] of kind
// [domain.ErrTrackerPayload] whose message carries only the redacted
// form of the target, never any credential it contained.
func (c *Client) ResolveLinkURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", linkTargetError(trimmed, "empty link URL")
	}
	// A Link target is a single header value token; embedded whitespace
	// or controls mark a malformed value rather than a URL to repair.
	if strings.IndexFunc(trimmed, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", linkTargetError(trimmed, "link URL contains whitespace or control characters")
	}

	base, err := url.Parse(strings.TrimSpace(c.baseURL))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return "", linkTargetError(trimmed, "configured endpoint is not a valid http(s) URL")
	}

	target, err := url.Parse(trimmed)
	if err != nil {
		return "", linkTargetError(trimmed, "unparsable link URL")
	}
	if target.User != nil {
		return "", linkTargetError(trimmed, "link URL carries userinfo")
	}
	if target.Scheme != "" {
		if scheme := strings.ToLower(target.Scheme); scheme != "http" && scheme != "https" {
			return "", linkTargetError(trimmed, "link URL scheme is not http or https")
		}
		if target.Host == "" {
			return "", linkTargetError(trimmed, "absolute link URL carries no host")
		}
	} else if strings.HasPrefix(trimmed, "//") && target.Host == "" {
		return "", linkTargetError(trimmed, "scheme-relative link URL carries no host")
	}
	if target.Opaque != "" {
		return "", linkTargetError(trimmed, "link URL has no hierarchical path")
	}

	escapedPath := target.EscapedPath()
	if escapedPath == "" {
		return "", linkTargetError(trimmed, "link URL path is empty")
	}
	decodedPath, err := url.PathUnescape(escapedPath)
	if err != nil {
		return "", linkTargetError(trimmed, "link URL path is not valid percent-encoding")
	}
	// Dot segments must never reach the request path, where a server or
	// intermediary could collapse them onto a different resource than
	// the literal path names. The check runs on the fully decoded path
	// so encoded forms (%2e%2e, .%2e, %2e.) and encoded separators that
	// would reveal a dot segment are caught as well.
	for segment := range strings.SplitSeq(decodedPath, "/") {
		if segment == "." || segment == ".." {
			return "", linkTargetError(trimmed, "link URL path contains a dot segment")
		}
	}

	if !strings.HasPrefix(escapedPath, "/") {
		escapedPath = "/" + escapedPath
	}
	basePath := strings.TrimRight(base.EscapedPath(), "/")
	if basePath != "" && escapedPath != basePath && !strings.HasPrefix(escapedPath, basePath+"/") {
		escapedPath = basePath + escapedPath
	}
	decodedPath, err = url.PathUnescape(escapedPath)
	if err != nil {
		return "", linkTargetError(trimmed, "link URL path is not valid percent-encoding")
	}

	rebuilt := &url.URL{
		Scheme:     strings.ToLower(base.Scheme),
		Host:       base.Host,
		Path:       decodedPath,
		RawPath:    escapedPath,
		RawQuery:   target.RawQuery,
		ForceQuery: target.ForceQuery,
	}
	return rebuilt.String(), nil
}

func linkTargetError(raw, reason string) error {
	return &domain.TrackerError{
		Kind:    domain.ErrTrackerPayload,
		Message: fmt.Sprintf("invalid link URL %q: %s", RedactURLUserinfo(raw), reason),
	}
}
