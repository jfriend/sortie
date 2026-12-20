package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/waittest"
)

const (
	testBearer     = "s3cret-token"
	connectedEvent = `{"connected":true}` + "\n"
	listToolsBody  = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
)

type lockedBuffer struct {
	sync.Mutex
	strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Builder.Write(p)
}

func (b *lockedBuffer) String() string {
	b.Lock()
	defer b.Unlock()
	return b.Builder.String()
}

func startHTTP(t *testing.T) (baseURL string, events *lockedBuffer) {
	t.Helper()
	return startHTTPServer(t, testRegistry(), 0)
}

func startHTTPServer(t *testing.T, registry *domain.ToolRegistry, keepAlive time.Duration) (baseURL string, events *lockedBuffer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	events = &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- NewServer(registry, nil, "1.0.0").ServeStreamableHTTP(waittest.Context(t), ln, HTTPOptions{Bearer: testBearer, Events: events, keepAlive: keepAlive})
	}()
	t.Cleanup(func() {
		if err := waittest.Receive(t, done, "ServeStreamableHTTP to return"); err != nil {
			t.Errorf("ServeStreamableHTTP() = %v, want nil", err)
		}
	})
	return "http://" + ln.Addr().String(), events
}

func post(t *testing.T, baseURL string, headers map[string]string, body string) (status int, header http.Header, got []byte) {
	t.Helper()
	req, _ := http.NewRequestWithContext(waittest.Context(t), http.MethodPost, baseURL+"/mcp", strings.NewReader(body))
	req.Host = headers["Host"]
	all := map[string]string{"Authorization": "Bearer " + testBearer, "Accept": "application/json, text/event-stream", "Content-Type": "application/json"}
	maps.Copy(all, headers)
	for k, v := range all {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ = io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, rpcBody(t, resp.Header, got)
}

// rpcBody returns the JSON-RPC payload of an HTTP MCP response. A streaming
// POST answers as SSE, so the payload is the last data event; error responses
// stay a raw body.
func rpcBody(t *testing.T, header http.Header, body []byte) []byte {
	t.Helper()
	mediaType, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || mediaType != "text/event-stream" {
		return body
	}
	var payload []byte
	var data []string
	flush := func() {
		if len(data) == 0 {
			return
		}
		payload = []byte(strings.Join(data, "\n"))
		data = nil
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "data:"):
			value, _ := strings.CutPrefix(line, "data:")
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	flush()
	if payload == nil {
		t.Fatalf("SSE body %q holds no data event", body)
	}
	return payload
}

func httpSend(baseURL string) sendFunc {
	id := 0
	return func(t *testing.T, method string, params map[string]any) json.RawMessage {
		t.Helper()
		id++
		headers := map[string]string{}
		if _, modern := params["_meta"]; modern {
			headers["Mcp-Protocol-Version"] = modernVersion
			headers["Mcp-Method"] = method
			headers["Mcp-Name"], _ = params["name"].(string)
		}
		_, _, got := post(t, baseURL, headers, string(rpcRequest(id, method, params)))
		return rpcResult(t, method, got)
	}
}

type spyResponseWriter struct {
	http.ResponseWriter
	log io.Writer
}

func (w spyResponseWriter) WriteHeader(int) { _, _ = io.WriteString(w.log, "status\n") }

func TestServeStreamableHTTP_RequestRules(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		headers    map[string]string
		wantStatus int
		wantAuth   string
		wantEvent  string
	}{
		{name: "missing bearer", headers: map[string]string{"Authorization": ""}, wantStatus: http.StatusUnauthorized, wantAuth: "Bearer"},
		{name: "wrong bearer", headers: map[string]string{"Authorization": "Bearer nope"}, wantStatus: http.StatusUnauthorized, wantAuth: "Bearer"},
		{name: "foreign origin", headers: map[string]string{"Origin": "https://evil.example"}, wantStatus: http.StatusForbidden},
		{name: "loopback host with another port", headers: map[string]string{"Host": "127.0.0.1:1"}, wantStatus: http.StatusOK, wantEvent: connectedEvent},
		{name: "accept lacking a media type", headers: map[string]string{"Accept": "application/json"}, wantStatus: http.StatusBadRequest, wantEvent: `{"refused":"accept","accept":"application/json"}` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			baseURL, events := startHTTP(t)

			status, header, _ := post(t, baseURL, tt.headers, listToolsBody)

			got := fmt.Sprintf("%d %q %q", status, header.Get("WWW-Authenticate"), events.String())
			if want := fmt.Sprintf("%d %q %q", tt.wantStatus, tt.wantAuth, tt.wantEvent); got != want {
				t.Errorf("POST (%s) = (status, WWW-Authenticate, events) %s, want %s", tt.name, got, want)
			}
		})
	}
}

func TestPipeline_ConnectedEventPrecedesFirstAnswer(t *testing.T) {
	t.Parallel()

	log := &lockedBuffer{}
	srv := NewServer(testRegistry(), nil, "1.0.0")
	p := &pipeline{
		sdk: mcp.NewStreamableHTTPHandler(
			func(*http.Request) *mcp.Server { return srv.sdk },
			&mcp.StreamableHTTPOptions{Stateless: true, StreamKeepAlive: defaultStreamKeepAlive},
		),
		bearer: []byte("Bearer " + testBearer),
		events: log,
		logger: srv.logger,
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(listToolsBody))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")

	p.ServeHTTP(spyResponseWriter{httptest.NewRecorder(), log}, req)

	if got, want := log.String(), connectedEvent+"status\n"; !strings.HasPrefix(got, want) {
		t.Errorf("ServeHTTP(tools/list) wrote %q, want it to begin with %q", got, want)
	}
}

func TestServeStreamableHTTP_ResultsMatchStdio(t *testing.T) {
	t.Parallel()

	for _, s := range sessions {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()

			baseURL, events := startHTTP(t)
			overHTTP, overStdio := s, s
			overHTTP.send, overStdio.send = httpSend(baseURL), startStdio(t)
			overHTTP.open(t)
			overStdio.open(t)

			for method, params := range map[string]map[string]any{"tools/list": nil, "tools/call": {"name": "echo", "arguments": map[string]any{"input": "hello"}}} {
				if got, want := overHTTP.call(t, method, params), overStdio.call(t, method, params); !bytes.Equal(got, want) {
					t.Errorf("HTTP %s result = %s, want stdio result %s", method, got, want)
				}
			}

			if got := events.String(); got != connectedEvent {
				t.Errorf("events after three HTTP requests = %q, want %q", got, connectedEvent)
			}
		})
	}
}

const (
	headerTimeout     = 150 * time.Millisecond
	testKeepAlive     = 50 * time.Millisecond
	slowToolName      = "slow"
	slowToolResult    = `{"ok":true}`
	mcpAccept         = "application/json, text/event-stream"
	mcpContentType    = "application/json"
	initializeBody    = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	initializedNotice = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
)

type waitTool struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (t *waitTool) Name() string                 { return slowToolName }
func (t *waitTool) Description() string          { return "blocks until released" }
func (t *waitTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t *waitTool) Execute(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	t.once.Do(func() { close(t.started) })
	select {
	case <-t.release:
		return json.RawMessage(slowToolResult), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func slowRegistry(tool *waitTool) *domain.ToolRegistry {
	reg := domain.NewToolRegistry()
	reg.Register(tool)
	return reg
}

func headerTimeoutClient() *http.Client {
	return &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: headerTimeout}}
}

func authorizedPOST(ctx context.Context, baseURL, body string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/mcp", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+testBearer)
	req.Header.Set("Accept", mcpAccept)
	req.Header.Set("Content-Type", mcpContentType)
	return req, nil
}

func TestServeStreamableHTTP_SlowToolStreamsHeadersAndKeepAlive(t *testing.T) {
	t.Parallel()

	tool := &waitTool{started: make(chan struct{}), release: make(chan struct{})}
	baseURL, _ := startHTTPServer(t, slowRegistry(tool), testKeepAlive)
	client := headerTimeoutClient()
	ctx := waittest.Context(t)

	initReq, err := authorizedPOST(ctx, baseURL, initializeBody)
	if err != nil {
		t.Fatalf("initialize request: %v", err)
	}
	initResp, err := client.Do(initReq)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	_, _ = io.Copy(io.Discard, initResp.Body)
	_ = initResp.Body.Close()
	noteReq, err := authorizedPOST(ctx, baseURL, initializedNotice)
	if err != nil {
		t.Fatalf("initialized request: %v", err)
	}
	noteResp, err := client.Do(noteReq)
	if err != nil {
		t.Fatalf("notifications/initialized: %v", err)
	}
	_, _ = io.Copy(io.Discard, noteResp.Body)
	_ = noteResp.Body.Close()

	callBody := string(rpcRequest(2, "tools/call", map[string]any{"name": slowToolName, "arguments": map[string]any{}}))
	req, err := authorizedPOST(ctx, baseURL, callBody)
	if err != nil {
		t.Fatalf("tools/call request: %v", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("tools/call headers: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call status = %d, want 200", resp.StatusCode)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/event-stream" {
		t.Fatalf("tools/call Content-Type = %q, want text/event-stream", resp.Header.Get("Content-Type"))
	}

	waittest.Receive(t, tool.started, "slow tool to start")
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(tool.release) })

	lines := make(chan string, 16)
	scanDone := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		scanDone <- scanner.Err()
		close(lines)
	}()

	var sawKeepAlive bool
	var payload []byte
	for line := range lines {
		if strings.HasPrefix(line, ":") {
			sawKeepAlive = true
			releaseOnce.Do(func() { close(tool.release) })
		}
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			payload = []byte(strings.TrimPrefix(data, " "))
		}
	}
	if err := waittest.Receive(t, scanDone, "SSE scanner to finish"); err != nil {
		t.Fatalf("reading SSE body: %v", err)
	}
	if !sawKeepAlive {
		t.Fatal("slow tools/call stream carried no SSE keepalive comment")
	}
	result := rpcResult(t, "tools/call", payload)
	got := decode[struct {
		Content []struct{ Text string }
		IsError bool
	}](t, result)
	if len(got.Content) != 1 || got.Content[0].Text != slowToolResult || got.IsError {
		t.Errorf("tools/call slow = %+v, want text %s", got, slowToolResult)
	}
}

func TestServeStreamableHTTP_SlowToolSDKClient(t *testing.T) {
	t.Parallel()

	tool := &waitTool{started: make(chan struct{}), release: make(chan struct{})}
	baseURL, _ := startHTTPServer(t, slowRegistry(tool), testKeepAlive)
	ctx := waittest.Context(t)

	httpClient := headerTimeoutClient()
	httpClient.Transport = bearerRoundTripper{base: httpClient.Transport, token: testBearer}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             baseURL + "/mcp",
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	done := make(chan error, 1)
	var result *mcp.CallToolResult
	go func() {
		var callErr error
		result, callErr = session.CallTool(ctx, &mcp.CallToolParams{Name: slowToolName, Arguments: map[string]any{}})
		done <- callErr
	}()
	waittest.Receive(t, tool.started, "slow tool to start")
	close(tool.release)
	if err := waittest.Receive(t, done, "SDK tools/call to return"); err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result == nil || len(result.Content) != 1 {
		t.Fatalf("CallTool result = %+v, want one content block", result)
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok || text.Text != slowToolResult || result.IsError {
		t.Errorf("CallTool = (%T, isError %t), want text %s", result.Content[0], result.IsError, slowToolResult)
	}
}

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (t bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func TestServeStreamableHTTP_SlowToolClientCancel(t *testing.T) {
	t.Parallel()

	tool := &waitTool{started: make(chan struct{}), release: make(chan struct{})}
	baseURL, _ := startHTTPServer(t, slowRegistry(tool), testKeepAlive)

	ctx, cancel := context.WithCancel(waittest.Context(t))
	defer cancel()
	initReq, err := authorizedPOST(ctx, baseURL, initializeBody)
	if err != nil {
		t.Fatalf("initialize request: %v", err)
	}
	initResp, err := headerTimeoutClient().Do(initReq)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	_, _ = io.Copy(io.Discard, initResp.Body)
	_ = initResp.Body.Close()

	callBody := string(rpcRequest(2, "tools/call", map[string]any{"name": slowToolName, "arguments": map[string]any{}}))
	req, err := authorizedPOST(ctx, baseURL, callBody)
	if err != nil {
		t.Fatalf("tools/call request: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		resp, err := headerTimeoutClient().Do(req)
		if err != nil {
			done <- err
			return
		}
		_, copyErr := io.Copy(io.Discard, resp.Body)
		closeErr := resp.Body.Close()
		if copyErr != nil {
			done <- copyErr
			return
		}
		done <- closeErr
	}()

	waittest.Receive(t, tool.started, "slow tool to start")
	cancel()
	if err := waittest.Receive(t, done, "cancelled tools/call to return"); err == nil {
		t.Fatal("cancelled tools/call returned nil, want a client error")
	}
}

func TestServeStreamableHTTP_ErrorResponsesAreNotEventStreams(t *testing.T) {
	t.Parallel()

	baseURL, _ := startHTTP(t)
	status, header, body := post(t, baseURL, map[string]string{"Authorization": ""}, listToolsBody)
	if status != http.StatusUnauthorized {
		t.Errorf("missing bearer status = %d, want 401", status)
	}
	mediaType, _, _ := mime.ParseMediaType(header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		t.Errorf("missing bearer Content-Type = %q, want a non-stream error", header.Get("Content-Type"))
	}
	if bytes.Contains(body, []byte(": keepalive")) {
		t.Errorf("missing bearer body = %q, want no SSE keepalive", body)
	}

	status, header, body = post(t, baseURL, map[string]string{"Accept": "application/json"}, listToolsBody)
	if status != http.StatusBadRequest {
		t.Errorf("bad Accept status = %d, want 400", status)
	}
	mediaType, _, _ = mime.ParseMediaType(header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		t.Errorf("bad Accept Content-Type = %q, want a non-stream error", header.Get("Content-Type"))
	}
	if bytes.Contains(body, []byte(": keepalive")) {
		t.Errorf("bad Accept body = %q, want no SSE keepalive", body)
	}
}
