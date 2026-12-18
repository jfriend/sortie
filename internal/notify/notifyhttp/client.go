// Package notifyhttp provides the JSON-over-HTTP transport shared by the
// notifier kinds that post to an operator-configured endpoint. It owns
// the per-call timeout and the classification of transport and non-2xx
// failures, so no kind repeats them and no classified error carries the
// endpoint URL, the request body, or the response body.
//
// The package registers no notifier kind. Start with [NewClient].
package notifyhttp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/sortie-ai/sortie/internal/httpkit"
)

// sendTimeout bounds each outbound POST so a slow endpoint cannot stall
// the agent turn.
const sendTimeout = 10 * time.Second

// ClientOptions configures headers and request signing for a [Client].
// The zero value posts JSON exactly as [NewClient] does.
type ClientOptions struct {
	// Headers are set on every request. Names and values are copied at
	// construction. Content-Type stays the JSON type the transport sets.
	Headers map[string]string

	// SigningSecret, when non-empty, signs each body. The signature is
	// HMAC-SHA256 over the decimal Unix timestamp, a dot, and the exact
	// body bytes passed to the transport.
	SigningSecret string

	// Now supplies the signing timestamp. Nil means time.Now.
	Now func() time.Time
}

// Client posts JSON to one endpoint. It is immutable after construction,
// so PostJSON is safe for concurrent use.
type Client struct {
	http    *httpkit.Client
	headers map[string]string
	secret  string
	now     func() time.Time
}

// signatureContext carries the stamp for one request. The client is
// shared, so the stamp cannot live on the client.
type signatureContext struct{}

type signatureStamp struct {
	timestamp string
	signature string
}

// NewClient returns a Client that posts to endpoint. The endpoint may
// carry a secret, so it appears in no error the client returns.
func NewClient(endpoint string) *Client {
	return NewClientWith(endpoint, ClientOptions{})
}

// NewClientWith returns a Client that posts to endpoint and applies opts.
// The endpoint may carry a secret, so it appears in no error the client
// returns. Header values and the signing secret are likewise absent from
// every error.
func NewClientWith(endpoint string, opts ClientOptions) *Client {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	c := &Client{
		headers: cloneHeaders(opts.Headers),
		secret:  opts.SigningSecret,
		now:     now,
	}
	c.http = httpkit.NewClient(httpkit.ClientOptions{
		BaseURL:           endpoint,
		Timeout:           sendTimeout,
		Authorize:         c.authorize,
		ClassifyError:     classifyHTTPError,
		ClassifyTransport: classifyTransport,
	})
	return c
}

func cloneHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(headers))
	for name, value := range headers {
		cloned[name] = value
	}
	return cloned
}

// authorize writes the configured headers, then the signing stamp for
// this request when PostJSON attached one. The stamp is applied last so
// it is the value on the wire.
func (c *Client) authorize(req *http.Request) {
	for name, value := range c.headers {
		req.Header.Set(name, value)
	}
	stamp, ok := req.Context().Value(signatureContext{}).(signatureStamp)
	if !ok {
		return
	}
	req.Header.Set(TimestampHeader, stamp.timestamp)
	req.Header.Set(SignatureHeader, stamp.signature)
}

// PostJSON encodes payload as JSON, posts it to the endpoint, and returns
// nil on any 2xx response. A non-2xx response or a transport failure yields
// a classified error, and a done ctx yields ctx.Err(). When a signing
// secret is configured, the signature covers the encoded bytes that this
// call sends, not a later re-encoding of payload.
func (c *Client) PostJSON(ctx context.Context, payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode payload: %w", err)
	}
	if c.secret != "" {
		unix := c.now().Unix()
		ctx = context.WithValue(ctx, signatureContext{}, signatureStamp{
			timestamp: strconv.FormatInt(unix, 10),
			signature: Signature(c.secret, unix, encoded),
		})
	}

	if _, err := c.http.Send(ctx, http.MethodPost, "", bytes.NewReader(encoded)); err != nil {
		return err
	}
	return nil
}
