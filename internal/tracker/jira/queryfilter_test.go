package jira

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestSetQueryFilter_ChangesNextFetch(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var jqls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		jqls = append(jqls, r.URL.Query().Get("jql"))
		mu.Unlock()
		w.Write(loadFixture(t, "search_empty.json")) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	a := mustAdapter(t, validConfig(srv.URL))

	fetch := func(step string) string {
		t.Helper()
		if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
			t.Fatalf("%s: FetchCandidateIssues: %v", step, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return jqls[len(jqls)-1]
	}

	if got := fetch("no filter"); strings.Contains(got, "component =") {
		t.Errorf("no filter: JQL = %q, want no filter fragment", got)
	}

	if err := a.SetQueryFilter("component = 'api'"); err != nil {
		t.Fatalf("SetQueryFilter: %v", err)
	}
	if got := fetch("filter set"); !strings.Contains(got, "AND (component = 'api')") {
		t.Errorf("filter set: JQL = %q, want AND (component = 'api')", got)
	}

	if err := a.SetQueryFilter(""); err != nil {
		t.Fatalf("SetQueryFilter(cleared): %v", err)
	}
	if got := fetch("filter cleared"); strings.Contains(got, "component =") {
		t.Errorf("filter cleared: JQL = %q, want no filter fragment", got)
	}
}

func TestSetQueryFilter_MidFetchKeepsSnapshotAcrossPages(t *testing.T) {
	t.Parallel()

	page1 := loadFixture(t, "search_multi_page_1.json")
	page2 := loadFixture(t, "search_multi_page_2.json")

	var a *JiraAdapter
	var mu sync.Mutex
	var jqls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		jqls = append(jqls, r.URL.Query().Get("jql"))
		page := len(jqls)
		mu.Unlock()
		if page == 1 {
			// Flip the filter while the first page is in hand; the
			// second page of this fetch must keep the snapshot filter.
			if err := a.SetQueryFilter("component = 'web'"); err != nil {
				t.Errorf("SetQueryFilter: %v", err)
			}
			w.Write(page1) //nolint:errcheck // test helper
			return
		}
		w.Write(page2) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	cfg := validConfig(srv.URL)
	cfg["query_filter"] = "component = 'api'"
	a = mustAdapter(t, cfg)

	if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("FetchCandidateIssues: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(jqls) != 2 {
		t.Fatalf("search calls = %d, want 2 pages", len(jqls))
	}
	for i, jql := range jqls {
		if !strings.Contains(jql, "component = 'api'") || strings.Contains(jql, "component = 'web'") {
			t.Errorf("page %d JQL = %q, want component = 'api' only", i+1, jql)
		}
	}
}

func TestSetQueryFilter_ConcurrentFetches(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var jqls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		jqls = append(jqls, r.URL.Query().Get("jql"))
		mu.Unlock()
		w.Write(loadFixture(t, "search_empty.json")) //nolint:errcheck // test helper
	}))
	defer srv.Close()

	a := mustAdapter(t, validConfig(srv.URL))
	if err := a.SetQueryFilter("component = 'api'"); err != nil {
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
		filter := "component = 'web'"
		if i%2 == 0 {
			filter = "component = 'api'"
		}
		if err := a.SetQueryFilter(filter); err != nil {
			t.Fatalf("SetQueryFilter: %v", err)
		}
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(jqls) == 0 {
		t.Fatal("no search calls recorded")
	}
	for _, jql := range jqls {
		hasAPI := strings.Contains(jql, "component = 'api'")
		hasWeb := strings.Contains(jql, "component = 'web'")
		if hasAPI == hasWeb {
			t.Errorf("JQL = %q, want exactly one filter version", jql)
		}
	}
}
