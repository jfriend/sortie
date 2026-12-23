package httpkit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sortie-ai/sortie/internal/domain"
)

func TestResolveLinkURL_rebasesOntoEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		baseURL string
		target  string
		want    string
	}{
		{
			name:    "loopback proxy discards upstream authority",
			baseURL: "http://127.0.0.1:8644",
			target:  "https://api.github.com/search/issues?q=repo%3Ao%2Fr+state%3Aopen&page=2&per_page=50",
			want:    "http://127.0.0.1:8644/search/issues?q=repo%3Ao%2Fr+state%3Aopen&page=2&per_page=50",
		},
		{
			name:    "proxy base path is prefixed exactly once",
			baseURL: "http://127.0.0.1:8644/github-api",
			target:  "https://api.github.com/search/issues?q=x&page=2",
			want:    "http://127.0.0.1:8644/github-api/search/issues?q=x&page=2",
		},
		{
			name:    "target already carrying the base path is not prefixed again",
			baseURL: "http://127.0.0.1:8644/github-api",
			target:  "https://api.github.com/github-api/search/issues?q=x&page=2",
			want:    "http://127.0.0.1:8644/github-api/search/issues?q=x&page=2",
		},
		{
			name:    "GHES base path already in the target is not duplicated",
			baseURL: "https://ghe.example.com/api/v3",
			target:  "https://ghe.example.com/api/v3/repos/o/r/issues?page=2",
			want:    "https://ghe.example.com/api/v3/repos/o/r/issues?page=2",
		},
		{
			name:    "GHES path behind a proxy prefix gains the prefix once",
			baseURL: "https://proxy.example.com/github-api",
			target:  "https://ghe.example.com/api/v3/repos/o/r/issues?page=2",
			want:    "https://proxy.example.com/github-api/api/v3/repos/o/r/issues?page=2",
		},
		{
			name:    "base path must match as a whole segment",
			baseURL: "https://ghe.example.com/api/v3",
			target:  "https://ghe.example.com/api/v3evil/repos/o/r/issues?page=2",
			want:    "https://ghe.example.com/api/v3/api/v3evil/repos/o/r/issues?page=2",
		},
		{
			name:    "direct endpoint with matching host is unchanged",
			baseURL: "https://api.github.com",
			target:  "https://api.github.com/repos/o/r/issues?page=2",
			want:    "https://api.github.com/repos/o/r/issues?page=2",
		},
		{
			name:    "different host is rewritten, not rejected",
			baseURL: "https://api.github.com",
			target:  "https://evil.example.com/repos/o/r/issues?page=2",
			want:    "https://api.github.com/repos/o/r/issues?page=2",
		},
		{
			name:    "scheme is taken from the endpoint and the fragment is dropped",
			baseURL: "http://127.0.0.1:8644",
			target:  "HTTPS://api.github.com/repos/o/r/issues?page=2#section",
			want:    "http://127.0.0.1:8644/repos/o/r/issues?page=2",
		},
		{
			name:    "scheme-relative target is rebased",
			baseURL: "http://127.0.0.1:8644/github-api",
			target:  "//api.github.com/repos/o/r/issues?page=2",
			want:    "http://127.0.0.1:8644/github-api/repos/o/r/issues?page=2",
		},
		{
			name:    "absolute-path relative target resolves onto the endpoint",
			baseURL: "https://ghe.example.com/api/v3",
			target:  "/repos/o/r/issues?page=2",
			want:    "https://ghe.example.com/api/v3/repos/o/r/issues?page=2",
		},
		{
			name:    "bare relative target resolves onto the endpoint",
			baseURL: "http://127.0.0.1:8644/github-api",
			target:  "repos/o/r/issues?page=2",
			want:    "http://127.0.0.1:8644/github-api/repos/o/r/issues?page=2",
		},
		{
			name:    "raw query is preserved byte-for-byte",
			baseURL: "http://127.0.0.1:8644",
			target:  "https://api.github.com/search/issues?q=a%2Fb%26c+d&page=2&cursor=Ab%3D%3D",
			want:    "http://127.0.0.1:8644/search/issues?q=a%2Fb%26c+d&page=2&cursor=Ab%3D%3D",
		},
		{
			name:    "endpoint port is preserved",
			baseURL: "http://127.0.0.1:9999/api/v3",
			target:  "https://api.github.com/repos/o/r/issues?page=2",
			want:    "http://127.0.0.1:9999/api/v3/repos/o/r/issues?page=2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := mustClient(t, ClientOptions{BaseURL: tt.baseURL})
			got, err := client.ResolveLinkURL(tt.target)
			if err != nil {
				t.Fatalf("ResolveLinkURL(%q): %v", tt.target, err)
			}
			if got != tt.want {
				t.Errorf("ResolveLinkURL(%q) = %q, want %q", tt.target, got, tt.want)
			}

			// Resolving an already-resolved URL (as happens when a
			// caller resolves first and GetURL resolves again) must
			// be a fixed point.
			again, err := client.ResolveLinkURL(got)
			if err != nil {
				t.Fatalf("second ResolveLinkURL(%q): %v", got, err)
			}
			if again != got {
				t.Errorf("second ResolveLinkURL = %q, want %q (idempotent)", again, got)
			}
		})
	}
}

func TestResolveLinkURL_rejections(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		target     string
		secretFree string
	}{
		{"empty", "", ""},
		{"whitespace only", "   ", ""},
		{"file scheme", "file:///etc/passwd", ""},
		{"javascript scheme", "javascript:alert(1)", ""},
		{"data scheme", "data:text/plain;base64,SGVsbG8=", ""},
		{"ftp scheme", "ftp://example.com/items?page=2", ""},
		{"userinfo with password", "https://operator:hunter2secret@example.com/items?page=2", "hunter2secret"},
		{"userinfo token", "https://hunter2secret@example.com/items?page=2", "hunter2secret"},
		{"scheme-relative userinfo", "//operator:hunter2secret@example.com/items?page=2", "hunter2secret"},
		{"dot segment", "https://example.com/../items?page=2", ""},
		{"nested dot segment", "https://example.com/repos/../items?page=2", ""},
		{"single dot segment", "https://example.com/./items?page=2", ""},
		{"percent-encoded dotdot", "https://example.com/%2e%2e/items?page=2", ""},
		{"percent-encoded mixed dotdot", "https://example.com/.%2e/items?page=2", ""},
		{"percent-encoded trailing dotdot", "https://example.com/items/%2e%2e", ""},
		{"encoded slash revealing dotdot", "https://example.com/%2e%2e%2fitems?page=2", ""},
		{"empty path with host", "https://example.com", ""},
		{"empty path with query", "https://example.com?page=2", ""},
		{"query-only relative reference", "?page=2", ""},
		{"absolute URL with no host", "https:///items?page=2", ""},
		{"garbage with spaces", "not a proper link", ""},
		{"malformed percent-encoding", "https://example.com/%zz", ""},
		{"malformed bracket host", "http://[::1/items", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := mustClient(t, ClientOptions{BaseURL: "http://127.0.0.1:8644/github-api"})
			got, err := client.ResolveLinkURL(tt.target)
			if err == nil {
				t.Fatalf("ResolveLinkURL(%q) = %q, want error", tt.target, got)
			}
			if got != "" {
				t.Errorf("ResolveLinkURL(%q) returned %q alongside the error, want empty", tt.target, got)
			}
			var trackerErr *domain.TrackerError
			if !errors.As(err, &trackerErr) || trackerErr.Kind != domain.ErrTrackerPayload {
				t.Errorf("ResolveLinkURL(%q) error = %v, want TrackerError payload kind", tt.target, err)
			}
			if tt.secretFree != "" && strings.Contains(err.Error(), tt.secretFree) {
				t.Errorf("ResolveLinkURL(%q) error %q leaks the credential %q", tt.target, err.Error(), tt.secretFree)
			}
		})
	}
}

func TestLinkPaginator_rebasesNextOntoProxyEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		baseSuffix string
		linkPath   string
		wantPath   string
	}{
		{
			name:     "proxy without a base path",
			linkPath: "https://api.github.com/search/issues?q=repo%3Ao%2Fr&page=2",
			wantPath: "/search/issues",
		},
		{
			name:       "proxy with a base path prefix",
			baseSuffix: "/github-api",
			linkPath:   "https://api.github.com/search/issues?q=repo%3Ao%2Fr&page=2",
			wantPath:   "/github-api/search/issues",
		},
		{
			name:       "endpoint already carrying the link path prefix",
			baseSuffix: "/github-api",
			linkPath:   "https://api.github.com/github-api/search/issues?q=repo%3Ao%2Fr&page=2",
			wantPath:   "/github-api/search/issues",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var evilHits atomic.Int32
			evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				evilHits.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer evil.Close()

			var paths []string
			var pageTwoAuth, pageTwoRawQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				if r.URL.Query().Get("page") == "2" {
					pageTwoAuth = r.Header.Get("Authorization")
					pageTwoRawQuery = r.URL.RawQuery
					serveLinkPage(w, []int{3, 4}, "")
					return
				}
				serveLinkPage(w, []int{1, 2}, fmt.Sprintf(`<%s>; rel="next"`, tt.linkPath))
			}))
			defer srv.Close()

			client := mustClient(t, ClientOptions{
				BaseURL: srv.URL + tt.baseSuffix,
				Authorize: func(req *http.Request) {
					req.Header.Set("Authorization", "Bearer proxy-token")
				},
			})
			params := url.Values{"q": {"repo:o/r"}}
			// The first request goes to BaseURL+path; a prefixed base
			// therefore serves page 1 under the prefix too.
			paginator := NewLinkPaginator(client, "/search/issues", params, decodeInts, PaginatorOptions{})

			got, err := paginator.All(context.Background())
			if err != nil {
				t.Fatalf("All: %v", err)
			}
			if !slices.Equal(got, []int{1, 2, 3, 4}) {
				t.Errorf("All() = %v, want [1 2 3 4]", got)
			}
			if len(paths) != 2 || paths[1] != tt.wantPath {
				t.Errorf("proxy paths = %v, want page 2 at %q", paths, tt.wantPath)
			}
			if pageTwoAuth != "Bearer proxy-token" {
				t.Errorf("page 2 Authorization = %q, want the proxy credential", pageTwoAuth)
			}
			if !strings.Contains(pageTwoRawQuery, "page=2") {
				t.Errorf("page 2 raw query = %q, want it to carry page=2 from the Link target", pageTwoRawQuery)
			}
			if n := evilHits.Load(); n != 0 {
				t.Errorf("stand-in upstream host received %d requests, want 0", n)
			}
		})
	}
}

func TestLinkPaginator_crossOriginLinkNeverLeavesEndpoint(t *testing.T) {
	t.Parallel()

	var evilHits atomic.Int32
	var evilAuth atomic.Value
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		evilAuth.Store(r.Header.Get("Authorization"))
		serveLinkPage(w, []int{3, 4}, "")
	}))
	defer evil.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			serveLinkPage(w, []int{3, 4}, "")
			return
		}
		serveLinkPage(w, []int{1, 2}, fmt.Sprintf(`<%s/items?page=2>; rel="next"`, evil.URL))
	}))
	defer srv.Close()

	client := mustClient(t, ClientOptions{
		BaseURL: srv.URL,
		Authorize: func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer endpoint-token")
		},
	})
	paginator := NewLinkPaginator(client, "/items", nil, decodeInts, PaginatorOptions{})

	got, err := paginator.All(context.Background())
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if !slices.Equal(got, []int{1, 2, 3, 4}) {
		t.Errorf("All() = %v, want [1 2 3 4] fetched from the configured endpoint", got)
	}
	if n := evilHits.Load(); n != 0 {
		t.Errorf("cross-origin Link host received %d requests, want 0", n)
	}
	if auth, _ := evilAuth.Load().(string); auth != "" {
		t.Errorf("cross-origin Link host saw Authorization %q, want none", auth)
	}
}

func TestLinkPaginator_GHESNoDuplicatedBasePath(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/p1":
			serveLinkPage(w, []int{1, 2}, fmt.Sprintf(`<%s/api/v3/p2>; rel="next"`, "https://ghe.example.com"))
		case "/api/v3/p2":
			serveLinkPage(w, []int{3, 4}, "")
		default:
			// A duplicated /api/v3 lands here and fails the read.
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// The GHES host in the Link target is not dialed: the base URL is
	// the test server under an /api/v3 prefix, and the rebased path
	// must keep that prefix exactly once.
	client := mustClient(t, ClientOptions{BaseURL: srv.URL + "/api/v3"})
	paginator := NewLinkPaginator(client, "/p1", nil, decodeInts, PaginatorOptions{})

	got, err := paginator.All(context.Background())
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if !slices.Equal(got, []int{1, 2, 3, 4}) {
		t.Errorf("All() = %v, want [1 2 3 4]", got)
	}
}

func TestLinkPaginator_relativeNextResolvesOntoEndpoint(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/github-api/p1":
			serveLinkPage(w, []int{1, 2}, `</p2>; rel="next"`)
		case "/github-api/p2":
			serveLinkPage(w, []int{3, 4}, "")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := mustClient(t, ClientOptions{BaseURL: srv.URL + "/github-api"})
	paginator := NewLinkPaginator(client, "/p1", nil, decodeInts, PaginatorOptions{})

	got, err := paginator.All(context.Background())
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if !slices.Equal(got, []int{1, 2, 3, 4}) {
		t.Errorf("All() = %v, want [1 2 3 4]", got)
	}
}

func TestLinkPaginator_rejectsUnsafeNext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		link       string
		secretFree string
	}{
		{"file scheme", `<file:///etc/passwd>; rel="next"`, ""},
		{"javascript scheme", `<javascript:alert(1)>; rel="next"`, ""},
		{"userinfo", `<https://operator:hunter2secret@api.github.com/items?page=2>; rel="next"`, "hunter2secret"},
		{"dot segment", `<https://api.github.com/../items?page=2>; rel="next"`, ""},
		{"percent-encoded dot segment", `<https://api.github.com/%2e%2e/items?page=2>; rel="next"`, ""},
		{"empty target", `< >; rel="next"`, ""},
		{"malformed percent-encoding", `<https://api.github.com/%zz>; rel="next"`, ""},
		{"non-http scheme", `<ftp://example.com/items?page=2>; rel="next"`, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				serveLinkPage(w, []int{1, 2}, tt.link)
			}))
			defer srv.Close()

			client := mustClient(t, ClientOptions{BaseURL: srv.URL})
			paginator := NewLinkPaginator(client, "/items", nil, decodeInts, PaginatorOptions{})

			items, err := paginator.All(context.Background())
			if err == nil {
				t.Fatalf("All() = %v, want error for the unsafe next target", items)
			}
			if items != nil {
				t.Errorf("All() items = %v, want nil (no partial list on rejection)", items)
			}
			if n := hits.Load(); n != 1 {
				t.Errorf("server received %d requests, want 1 (no request from the rejected target)", n)
			}
			if tt.secretFree != "" && strings.Contains(err.Error(), tt.secretFree) {
				t.Errorf("error %q leaks the credential %q", err.Error(), tt.secretFree)
			}
		})
	}
}

func TestLinkPaginator_multiPageThroughProxy(t *testing.T) {
	t.Parallel()

	const pageSize = 50
	pageOne := make([]int, pageSize)
	for i := range pageOne {
		pageOne[i] = i + 1
	}
	pageTwo := make([]int, 3)
	for i := range pageTwo {
		pageTwo[i] = pageSize + i + 1
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			serveLinkPage(w, pageTwo, "")
			return
		}
		serveLinkPage(w, pageOne, `<https://api.github.com/search/issues?q=repo%3Ao%2Fr&page=2>; rel="next"`)
	}))
	defer srv.Close()

	client := mustClient(t, ClientOptions{BaseURL: srv.URL})
	paginator := NewLinkPaginator(client, "/search/issues", url.Values{"q": {"repo:o/r"}}, decodeInts, PaginatorOptions{})

	got, err := paginator.All(context.Background())
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if len(got) != pageSize+len(pageTwo) {
		t.Fatalf("All() len = %d, want %d across both pages", len(got), pageSize+len(pageTwo))
	}
	if got[0] != 1 || got[len(got)-1] != pageSize+len(pageTwo) {
		t.Errorf("All() = [%d...%d], want [1...%d]", got[0], got[len(got)-1], pageSize+len(pageTwo))
	}
}

func TestClient_GetURL_rebasesOntoEndpoint(t *testing.T) {
	t.Parallel()

	var evilHits atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer evil.Close()

	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	client := mustClient(t, ClientOptions{
		BaseURL: srv.URL + "/github-api",
		Authorize: func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer endpoint-token")
		},
	})

	_, _, err := client.GetURL(context.Background(), evil.URL+"/repos/o/r/issues?page=2")
	if err != nil {
		t.Fatalf("GetURL: %v", err)
	}
	if gotPath != "/github-api/repos/o/r/issues" {
		t.Errorf("request path = %q, want %q", gotPath, "/github-api/repos/o/r/issues")
	}
	if gotAuth != "Bearer endpoint-token" {
		t.Errorf("Authorization = %q, want the endpoint credential on the endpoint request", gotAuth)
	}
	if n := evilHits.Load(); n != 0 {
		t.Errorf("named host received %d requests, want 0", n)
	}
}

func TestClient_redirectDoesNotForwardAuthorizationCrossOrigin(t *testing.T) {
	t.Parallel()

	var targetAuth atomic.Value
	targetAuth.Store("not-called")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()

	targetURL, err := url.Parse(target.URL)
	if err != nil {
		t.Fatalf("parse target URL: %v", err)
	}
	// The endpoint is addressed by its numeric loopback host and the
	// redirect target by the localhost name for the same server, so
	// the redirect crosses origin as the Go client sees it and the
	// default policy strips sensitive headers.
	redirectTo := "http://" + targetURL.Host + "/items"
	redirectTo = strings.Replace(redirectTo, "127.0.0.1", "localhost", 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", redirectTo)
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	client := mustClient(t, ClientOptions{
		BaseURL: srv.URL,
		Authorize: func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer secret-token")
		},
	})

	body, _, err := client.Get(context.Background(), "/items", nil)
	if err != nil {
		t.Fatalf("Get through redirect: %v", err)
	}
	if string(body) != "ok" {
		t.Errorf("body = %q, want %q from the redirect target", body, "ok")
	}
	if auth, _ := targetAuth.Load().(string); auth != "" {
		t.Errorf("redirect target saw Authorization %q, want it stripped", auth)
	}
}
