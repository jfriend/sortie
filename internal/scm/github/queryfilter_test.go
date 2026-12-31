package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sortie-ai/sortie/internal/domain"
)

// recordedSearch captures one candidate fetch's route choice and, for
// the search route, its q parameter.
type recordedSearch struct {
	viaSearch bool
	q         string
}

func TestSetQueryFilter_ChangesNextFetch(t *testing.T) {
	t.Parallel()

	searchFixture := loadFixture(t, "search.json")
	var mu sync.Mutex
	var fetches []recordedSearch
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveLabelCatalog(w, r) {
			return
		}
		mu.Lock()
		if r.URL.Path == "/search/issues" {
			fetches = append(fetches, recordedSearch{viaSearch: true, q: r.URL.Query().Get("q")})
		} else {
			fetches = append(fetches, recordedSearch{})
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		if r.URL.Path == "/search/issues" {
			w.Write(searchFixture) //nolint:errcheck // test helper
			return
		}
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	a := mustAdapter(t, validConfig(srv.URL))

	fetch := func(step string) recordedSearch {
		t.Helper()
		if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
			t.Fatalf("%s: FetchCandidateIssues: %v", step, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return fetches[len(fetches)-1]
	}

	if got := fetch("no filter"); got.viaSearch {
		t.Errorf("no filter: fetch used search endpoint (q=%q), want issues endpoint", got.q)
	}

	if err := a.SetQueryFilter("label:api"); err != nil {
		t.Fatalf("SetQueryFilter(label:api): %v", err)
	}
	if got := fetch("filter set"); !got.viaSearch || !strings.Contains(got.q, "label:api") {
		t.Errorf("filter set: fetch = %+v, want search with label:api in q", got)
	}

	if err := a.SetQueryFilter(""); err != nil {
		t.Fatalf("SetQueryFilter(cleared): %v", err)
	}
	if got := fetch("filter cleared"); got.viaSearch {
		t.Errorf("filter cleared: fetch used search endpoint (q=%q), want issues endpoint", got.q)
	}
}

func TestSetQueryFilter_MidFetchKeepsSnapshot(t *testing.T) {
	t.Parallel()

	searchFixture := loadFixture(t, "search.json")
	var a *GitHubAdapter
	var gotQ string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/owner/repo/labels" {
			// The fetch has already taken its filter snapshot when the
			// label check runs; flipping the filter now must not change
			// this fetch.
			if err := a.SetQueryFilter("label:bbb"); err != nil {
				t.Errorf("SetQueryFilter: %v", err)
			}
			serveLabelCatalog(w, r)
			return
		}
		gotQ = r.URL.Query().Get("q")
		w.WriteHeader(http.StatusOK)
		w.Write(searchFixture) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	cfg := validConfig(srv.URL)
	cfg["query_filter"] = "label:aaa"
	a = mustAdapter(t, cfg)

	if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("FetchCandidateIssues: %v", err)
	}
	if !strings.Contains(gotQ, "label:aaa") || strings.Contains(gotQ, "label:bbb") {
		t.Errorf("q = %q, want label:aaa only (the snapshot taken at fetch start)", gotQ)
	}
}

func TestSetQueryFilter_ConcurrentFetches(t *testing.T) {
	t.Parallel()

	searchFixture := loadFixture(t, "search.json")
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveLabelCatalog(w, r) {
			return
		}
		w.WriteHeader(http.StatusOK)
		if r.URL.Path == "/search/issues" {
			mu.Lock()
			queries = append(queries, r.URL.Query().Get("q"))
			mu.Unlock()
			w.Write(searchFixture) //nolint:errcheck // test helper
			return
		}
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	a := mustAdapter(t, validConfig(srv.URL))
	if err := a.SetQueryFilter("label:aaa"); err != nil {
		t.Fatalf("SetQueryFilter: %v", err)
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 25 {
				if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
					t.Errorf("FetchCandidateIssues: %v", err)
				}
			}
		})
	}
	for i := range 100 {
		filter := "label:bbb"
		if i%2 == 0 {
			filter = "label:aaa"
		}
		if err := a.SetQueryFilter(filter); err != nil {
			t.Fatalf("SetQueryFilter: %v", err)
		}
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(queries) == 0 {
		t.Fatal("no search fetches recorded")
	}
	for _, q := range queries {
		hasA := strings.Contains(q, "label:aaa")
		hasB := strings.Contains(q, "label:bbb")
		if hasA == hasB {
			t.Errorf("q = %q, want exactly one of label:aaa / label:bbb", q)
		}
	}
}

// TestSetQueryFilter_MultiPageMidFetchKeepsSnapshot flips the filter
// while page 1 of a two-page search fetch is in flight. Page 2 must
// still run under the snapshot taken at fetch start, and the flipped
// filter applies from the next fetch.
func TestSetQueryFilter_MultiPageMidFetchKeepsSnapshot(t *testing.T) {
	t.Parallel()

	searchFixture := loadFixture(t, "search.json")
	var a *GitHubAdapter
	var srvURL string
	var mu sync.Mutex
	var queries []string
	flipped := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveLabelCatalog(w, r) {
			return
		}
		q := r.URL.Query()
		mu.Lock()
		queries = append(queries, q.Get("q"))
		flip := !flipped && q.Get("page") != "2"
		if flip {
			flipped = true
		}
		mu.Unlock()
		if flip {
			if err := a.SetQueryFilter("label:bbb"); err != nil {
				t.Errorf("SetQueryFilter: %v", err)
			}
		}
		if q.Get("page") == "2" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"total_count":0,"items":[]}`)) //nolint:errcheck // test helper
			return
		}
		next := q
		next.Set("page", "2")
		w.Header().Set("Link", fmt.Sprintf(`<%s/search/issues?%s>; rel="next"`, srvURL, next.Encode()))
		w.WriteHeader(http.StatusOK)
		w.Write(searchFixture) //nolint:errcheck // test helper
	}))
	defer srv.Close()
	srvURL = srv.URL

	cfg := validConfig(srv.URL)
	cfg["query_filter"] = "label:aaa"
	a = mustAdapter(t, cfg)

	if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("first FetchCandidateIssues: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), queries...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("first fetch made %d search requests, want 2 pages: %v", len(got), got)
	}
	for i, q := range got {
		if !strings.Contains(q, "label:aaa") || strings.Contains(q, "label:bbb") {
			t.Errorf("page %d q = %q, want label:aaa only (fetch snapshot)", i+1, q)
		}
	}

	// The mid-fetch flip took effect, so the next fetch runs under it.
	if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("second FetchCandidateIssues: %v", err)
	}
	mu.Lock()
	got = append([]string(nil), queries...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("after second fetch: %d search requests, want 4: %v", len(got), got)
	}
	for i, q := range got[2:] {
		if !strings.Contains(q, "label:bbb") || strings.Contains(q, "label:aaa") {
			t.Errorf("next fetch page %d q = %q, want label:bbb only", i+1, q)
		}
	}
}

func TestFetchCandidates_CountsOnBothRoutesNoBlockerReads(t *testing.T) {
	t.Parallel()

	issuesPage := []byte(`[
		{"id":1,"number":1,"title":"Issue 1","body":null,"state":"open","html_url":"https://github.com/owner/repo/issues/1","labels":[{"name":"backlog"}],"assignees":[],"issue_dependencies_summary":{"blocked_by":0,"total_blocked_by":2},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
		{"id":2,"number":2,"title":"Issue 2","body":null,"state":"open","html_url":"https://github.com/owner/repo/issues/2","labels":[{"name":"backlog"}],"assignees":[],"issue_dependencies_summary":{"blocked_by":3,"total_blocked_by":4},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
		{"id":3,"number":3,"title":"Issue 3","body":null,"state":"open","html_url":"https://github.com/owner/repo/issues/3","labels":[{"name":"backlog"}],"assignees":[],"issue_dependencies_summary":null,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}
	]`)
	searchPage := []byte(`{"total_count":3,"incomplete_results":false,"items":` + string(issuesPage) + `}`)

	var blockerCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveLabelCatalog(w, r) {
			return
		}
		if strings.HasSuffix(r.URL.Path, "/dependencies/blocked_by") {
			blockerCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
			return
		}
		w.WriteHeader(http.StatusOK)
		if r.URL.Path == "/search/issues" {
			_, _ = w.Write(searchPage)
			return
		}
		_, _ = w.Write(issuesPage)
	}))
	defer srv.Close()

	check := func(step string, issues []domain.Issue) {
		t.Helper()
		if len(issues) != 3 {
			t.Fatalf("%s: got %d candidates, want 3", step, len(issues))
		}
		byNumber := map[string]domain.Issue{}
		for _, issue := range issues {
			byNumber[issue.Identifier] = issue
		}
		if got := byNumber["1"]; got.OpenBlockerCount == nil || *got.OpenBlockerCount != 0 || got.TotalBlockerCount == nil || *got.TotalBlockerCount != 2 {
			t.Errorf("%s: issue 1 counts = %v, %v, want 0, 2", step, got.OpenBlockerCount, got.TotalBlockerCount)
		}
		if got := byNumber["2"]; got.OpenBlockerCount == nil || *got.OpenBlockerCount != 3 || got.TotalBlockerCount == nil || *got.TotalBlockerCount != 4 {
			t.Errorf("%s: issue 2 counts = %v, %v, want 3, 4", step, got.OpenBlockerCount, got.TotalBlockerCount)
		}
		if got := byNumber["3"]; got.OpenBlockerCount != nil || got.TotalBlockerCount != nil {
			t.Errorf("%s: issue 3 counts = %v, %v, want both unknown", step, got.OpenBlockerCount, got.TotalBlockerCount)
		}
	}

	a := mustAdapter(t, validConfig(srv.URL))
	issues, err := a.FetchCandidateIssues(context.Background())
	if err != nil {
		t.Fatalf("issues route: %v", err)
	}
	check("issues route", issues)

	cfg := validConfig(srv.URL)
	cfg["query_filter"] = "label:backlog"
	a2 := mustAdapter(t, cfg)
	issues, err = a2.FetchCandidateIssues(context.Background())
	if err != nil {
		t.Fatalf("search route: %v", err)
	}
	check("search route", issues)

	if got := blockerCalls.Load(); got != 0 {
		t.Errorf("blocked_by requests during candidate fetch = %d, want 0", got)
	}
}
