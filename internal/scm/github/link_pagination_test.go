package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/scm/scmcore"
)

// serveUpstreamPaged writes page 1 with a Link next target on the
// upstream host (never the configured endpoint) and page 2 without one,
// keying on the page query parameter the target carries.
func serveUpstreamPaged(w http.ResponseWriter, r *http.Request, linkHost, page1, page2 string) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Query().Get("page") == "2" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(page2))
		return
	}
	w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=2>; rel="next"`, linkHost, r.URL.Path))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page1))
}

func newUpstreamLinkServer(t *testing.T, route, page1, page2 string) *httptest.Server {
	t.Helper()
	return newUpstreamLinkServerWithHost(t, route, page1, page2, "https://api.github.com", false)
}

func newUpstreamLinkServerWithHost(t *testing.T, route, page1, page2, linkHost string, serveCatalog bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCatalog && serveLabelCatalog(w, r) {
			return
		}
		if r.URL.Path != route {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			return
		}
		serveUpstreamPaged(w, r, linkHost, page1, page2)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func searchEnvelope(items ...string) string {
	return `{"total_count":2,"incomplete_results":false,"items":[` + strings.Join(items, ",") + `]}`
}

func TestLinkPagination_rebasesEveryPaginatedReadOntoProxyEndpoint(t *testing.T) {
	t.Parallel()

	t.Run("candidate issues list", func(t *testing.T) {
		t.Parallel()
		page1 := "[" + issueJSON(1, "review") + "]"
		page2 := "[" + issueJSON(2, "backlog") + "]"
		srv := newUpstreamLinkServerWithHost(t, "/repos/owner/repo/issues", page1, page2, "https://api.github.com", true)

		adapter := mustAdapter(t, validConfig(srv.URL))
		issues, err := adapter.FetchCandidateIssues(context.Background())
		if err != nil {
			t.Fatalf("FetchCandidateIssues: %v", err)
		}
		if len(issues) != 2 {
			t.Errorf("candidates len = %d, want 2 across both pages", len(issues))
		}
	})

	t.Run("candidate search", func(t *testing.T) {
		t.Parallel()
		page1 := searchEnvelope(issueJSON(10, "review"))
		page2 := searchEnvelope(issueJSON(20, "backlog"))
		srv := newUpstreamLinkServerWithHost(t, "/search/issues", page1, page2, "https://api.github.com", true)

		cfg := validConfig(srv.URL)
		cfg["query_filter"] = "label:important"
		adapter := mustAdapter(t, cfg)
		issues, err := adapter.FetchCandidateIssues(context.Background())
		if err != nil {
			t.Fatalf("FetchCandidateIssues via search: %v", err)
		}
		if len(issues) != 2 {
			t.Errorf("candidates len = %d, want 2 across both search pages", len(issues))
		}
	})

	t.Run("blocked_by dependencies", func(t *testing.T) {
		t.Parallel()
		page1 := "[" + issueJSON(11, "review") + "]"
		page2 := "[" + issueJSON(12, "backlog") + "]"
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/issues/9/dependencies/blocked_by", page1, page2)

		adapter := mustAdapter(t, validConfig(srv.URL))
		blockers, err := adapter.fetchBlockers(context.Background(), "9", adapter.model.Snapshot())
		if err != nil {
			t.Fatalf("fetchBlockers: %v", err)
		}
		if len(blockers) != 2 {
			t.Errorf("blockers len = %d, want 2 across both pages", len(blockers))
		}
	})

	t.Run("open issues by states", func(t *testing.T) {
		t.Parallel()
		page1 := "[" + issueJSON(21, "review") + "]"
		page2 := "[" + issueJSON(22, "backlog") + "]"
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/issues", page1, page2)

		adapter := mustAdapter(t, validConfig(srv.URL))
		issues, err := adapter.fetchOpenIssuesByStates(context.Background(),
			map[string]struct{}{"review": {}, "backlog": {}}, map[string]struct{}{}, adapter.model.Snapshot())
		if err != nil {
			t.Fatalf("fetchOpenIssuesByStates: %v", err)
		}
		if len(issues) != 2 {
			t.Errorf("issues len = %d, want 2 across both pages", len(issues))
		}
	})

	t.Run("closed issues by label search", func(t *testing.T) {
		t.Parallel()
		page1 := searchEnvelope(issueJSON(31, "done"))
		page2 := searchEnvelope(issueJSON(32, "done"))
		srv := newUpstreamLinkServer(t, "/search/issues", page1, page2)

		adapter := mustAdapter(t, validConfig(srv.URL))
		issues, err := adapter.fetchClosedIssuesByLabel(context.Background(), "done",
			map[string]struct{}{}, adapter.model.Snapshot())
		if err != nil {
			t.Fatalf("fetchClosedIssuesByLabel: %v", err)
		}
		if len(issues) != 2 {
			t.Errorf("issues len = %d, want 2 across both pages", len(issues))
		}
	})

	t.Run("issue comments", func(t *testing.T) {
		t.Parallel()
		comment := func(id int) string {
			return fmt.Sprintf(`{"id":%d,"user":{"login":"alice"},"body":"note %d","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`, id, id)
		}
		page1 := "[" + comment(1) + "]"
		page2 := "[" + comment(2) + "]"
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/issues/7/comments", page1, page2)

		adapter := mustAdapter(t, validConfig(srv.URL))
		comments, err := adapter.fetchAllComments(context.Background(), "7")
		if err != nil {
			t.Fatalf("fetchAllComments: %v", err)
		}
		if len(comments) != 2 {
			t.Errorf("comments len = %d, want 2 across both pages", len(comments))
		}
	})

	t.Run("repository labels", func(t *testing.T) {
		t.Parallel()
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/labels", `[{"name":"bug"}]`, `[{"name":"urgent"}]`)

		adapter := mustAdapter(t, validConfig(srv.URL))
		names, err := readRepositoryLabelNames(context.Background(), adapter.client, "owner", "repo")
		if err != nil {
			t.Fatalf("readRepositoryLabelNames: %v", err)
		}
		if len(names) != 2 || names[0] != "bug" || names[1] != "urgent" {
			t.Errorf("label names = %v, want [bug urgent] across both pages", names)
		}
	})

	t.Run("issue labels", func(t *testing.T) {
		t.Parallel()
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/issues/7/labels", `[{"name":"bug"}]`, `[{"name":"urgent"}]`)

		adapter := mustAdapter(t, validConfig(srv.URL))
		labels, err := readIssueLabels(context.Background(), adapter.client, "/repos/owner/repo/issues/7/labels")
		if err != nil {
			t.Fatalf("readIssueLabels: %v", err)
		}
		if len(labels) != 2 {
			t.Errorf("labels len = %d, want 2 across both pages", len(labels))
		}
	})

	t.Run("PR reviews", func(t *testing.T) {
		t.Parallel()
		review := func(id int) string {
			return fmt.Sprintf(`{"id":%d,"state":"APPROVED","body":"ok","user":{"login":"alice","type":"User"},"submitted_at":"2026-01-01T00:00:00Z"}`, id)
		}
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/pulls/7/reviews", "["+review(1)+"]", "["+review(2)+"]")

		adapter := newTestSCMAdapter(t, srv.URL)
		reviews, err := adapter.fetchAllReviews(context.Background(), 7, "owner", "repo")
		if err != nil {
			t.Fatalf("fetchAllReviews: %v", err)
		}
		if len(reviews) != 2 {
			t.Errorf("reviews len = %d, want 2 across both pages", len(reviews))
		}
	})

	t.Run("PR review comments", func(t *testing.T) {
		t.Parallel()
		comment := func(id int) string {
			return fmt.Sprintf(`{"id":%d,"path":"a.go","line":1,"body":"note","user":{"login":"alice"},"created_at":"2026-01-01T00:00:00Z"}`, id)
		}
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/pulls/7/comments", "["+comment(1)+"]", "["+comment(2)+"]")

		adapter := newTestSCMAdapter(t, srv.URL)
		comments, err := adapter.fetchAllReviewComments(context.Background(), 7, "owner", "repo")
		if err != nil {
			t.Fatalf("fetchAllReviewComments: %v", err)
		}
		if len(comments) != 2 {
			t.Errorf("review comments len = %d, want 2 across both pages", len(comments))
		}
	})

	t.Run("check runs", func(t *testing.T) {
		t.Parallel()
		run := func(id int, name string) string {
			return fmt.Sprintf(`{"id":%d,"name":%q,"status":"completed","conclusion":"success","html_url":"https://example.invalid/runs/%d","started_at":"2026-01-01T00:00:00Z","completed_at":"2026-01-01T00:01:00Z"}`, id, name, id)
		}
		page1 := `{"total_count":2,"check_runs":[` + run(1, "first") + `]}`
		page2 := `{"total_count":2,"check_runs":[` + run(2, "second") + `]}`
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/commits/abc123/check-runs", page1, page2)

		provider := newTestCIProvider(t, srv.URL, 0)
		runs, err := provider.fetchAllCheckRuns(context.Background(), "owner", "repo", "abc123")
		if err != nil {
			t.Fatalf("fetchAllCheckRuns: %v", err)
		}
		if len(runs) != 2 {
			t.Errorf("check runs len = %d, want 2 across both pages", len(runs))
		}
	})

	t.Run("changed files", func(t *testing.T) {
		t.Parallel()
		page1 := `[{"filename":"a.go","status":"modified","additions":1,"deletions":0}]`
		page2 := `[{"filename":"b.go","status":"added","additions":2,"deletions":0}]`
		srv := newUpstreamLinkServer(t, "/repos/owner/repo/pulls/7/files", page1, page2)

		adapter := newTestSCMAdapter(t, srv.URL)
		files, err := adapter.ListChangedFiles(context.Background(), 7, "owner", "repo")
		if err != nil {
			t.Fatalf("ListChangedFiles: %v", err)
		}
		if len(files) != 2 || files[0].Path != "a.go" || files[1].Path != "b.go" {
			t.Errorf("files = %+v, want a.go then b.go across both pages", files)
		}
	})
}

func TestLinkPagination_crossOriginLinkSendsNoCredentialToNamedHost(t *testing.T) {
	t.Parallel()

	var evilHits atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer evil.Close()

	page1 := `[{"filename":"a.go","status":"modified","additions":1,"deletions":0}]`
	page2 := `[{"filename":"b.go","status":"added","additions":2,"deletions":0}]`
	srv := newUpstreamLinkServerWithHost(t, "/repos/owner/repo/pulls/7/files", page1, page2, evil.URL, false)

	adapter := newTestSCMAdapter(t, srv.URL)
	files, err := adapter.ListChangedFiles(context.Background(), 7, "owner", "repo")
	if err != nil {
		t.Fatalf("ListChangedFiles: %v", err)
	}
	if len(files) != 2 {
		t.Errorf("files len = %d, want 2 fetched from the configured endpoint", len(files))
	}
	if n := evilHits.Load(); n != 0 {
		t.Errorf("host named only by the Link header received %d requests, want 0", n)
	}
}

func TestListLabelEvents_rebasesLastAndPrevOntoProxyEndpoint(t *testing.T) {
	t.Parallel()

	var pageTwoPlusAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		if page == "" {
			w.Header().Set("Link", `<https://api.github.com/repos/o/r/issues/1/events?per_page=100&page=3>; rel="last"`)
			_, _ = w.Write([]byte(`[]`))
			return
		}
		pageTwoPlusAuth = append(pageTwoPlusAuth, r.Header.Get("Authorization"))
		pageNum := page
		body := fmt.Sprintf(`[{"id":%s,"event":"labeled","actor":{"login":"alice"},"label":{"name":"bug"},"created_at":"2026-01-01T00:00:0%sZ"}]`, pageNum, pageNum)
		switch pageNum {
		case "3":
			w.Header().Set("Link", `<https://api.github.com/repos/o/r/issues/1/events?per_page=100&page=2>; rel="prev"`)
		case "2":
			w.Header().Set("Link", `<https://api.github.com/repos/o/r/issues/1/events?per_page=100&page=1>; rel="prev"`)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	adapter := newTestSCMAdapter(t, srv.URL)
	events, err := adapter.ListLabelEvents(context.Background(), 1, "o", "r")
	if err != nil {
		t.Fatalf("ListLabelEvents: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("events len = %d, want 3 walked last-to-first then flattened oldest-first", len(events))
	}
	wantIDs := []string{
		scmcore.SortableEventID(1),
		scmcore.SortableEventID(2),
		scmcore.SortableEventID(3),
	}
	for i, want := range wantIDs {
		if events[i].ID != want {
			t.Errorf("events[%d].ID = %q, want %q", i, events[i].ID, want)
		}
	}
	for i, auth := range pageTwoPlusAuth {
		if auth != "Bearer test-token" {
			t.Errorf("rebased page %d Authorization = %q, want the endpoint credential", i, auth)
		}
	}
}

func TestListLabelEvents_rejectsUnsafeLinkTargets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		lastLink   string
		prevLink   string
		secretFree string
		secondPage bool
	}{
		{
			name:       "unsafe last target fails before any page-2 request",
			lastLink:   `<https://operator:hunter2secret@api.github.com/repos/o/r/issues/1/events?page=3>; rel="last"`,
			secretFree: "hunter2secret",
		},
		{
			name:     "empty last target fails the read",
			lastLink: `< >; rel="last"`,
		},
		{
			name:       "unsafe prev target fails instead of returning a partial journal",
			lastLink:   `<https://api.github.com/repos/o/r/issues/1/events?per_page=100&page=2>; rel="last"`,
			prevLink:   `<https://operator:hunter2secret@api.github.com/%2e%2e/events?page=1>; rel="prev"`,
			secretFree: "hunter2secret",
			secondPage: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("page") == "" {
					w.Header().Set("Link", tt.lastLink)
					_, _ = w.Write([]byte(`[]`))
					return
				}
				if tt.prevLink != "" {
					w.Header().Set("Link", tt.prevLink)
				}
				_, _ = w.Write([]byte(`[{"id":2,"event":"labeled","actor":{"login":"alice"},"label":{"name":"bug"},"created_at":"2026-01-01T00:00:02Z"}]`))
			}))
			defer srv.Close()

			adapter := newTestSCMAdapter(t, srv.URL)
			events, err := adapter.ListLabelEvents(context.Background(), 1, "o", "r")
			if err == nil {
				t.Fatalf("ListLabelEvents() = %v, want error for the unsafe Link target", events)
			}
			if events != nil {
				t.Errorf("ListLabelEvents() events = %v, want nil (no partial journal)", events)
			}
			assertSCMErrorKind(t, err, domain.ErrSCMPayload)
			if tt.secretFree != "" && strings.Contains(err.Error(), tt.secretFree) {
				t.Errorf("error %q leaks the credential %q", err.Error(), tt.secretFree)
			}
			wantHits := int32(1)
			if tt.secondPage {
				wantHits = 2
			}
			if n := hits.Load(); n != wantHits {
				t.Errorf("server received %d requests, want %d", n, wantHits)
			}
		})
	}
}
