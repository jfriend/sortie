package gitlab

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"testing"
)

func TestSetQueryFilter_ChangesNextFetch(t *testing.T) {
	t.Parallel()

	s := newPreflightServer(t)
	var mu sync.Mutex
	var queries []url.Values
	s.handle("/api/v4/projects/"+testEscapedProject+"/issues", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	})
	a := mustAdapter(t, s)

	fetch := func(step string) url.Values {
		t.Helper()
		if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
			t.Fatalf("%s: FetchCandidateIssues: %v", step, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return queries[len(queries)-1]
	}

	if got := fetch("no filter"); got.Get("search") != "" {
		t.Errorf("no filter: search param = %q, want absent", got.Get("search"))
	}

	if err := a.SetQueryFilter("search=api"); err != nil {
		t.Fatalf("SetQueryFilter: %v", err)
	}
	if got := fetch("filter set"); got.Get("search") != "api" {
		t.Errorf("filter set: search param = %q, want api", got.Get("search"))
	}

	if err := a.SetQueryFilter(""); err != nil {
		t.Fatalf("SetQueryFilter(cleared): %v", err)
	}
	if got := fetch("filter cleared"); got.Get("search") != "" {
		t.Errorf("filter cleared: search param = %q, want absent", got.Get("search"))
	}
}

func TestSetQueryFilter_RejectedKeepsPrevious(t *testing.T) {
	t.Parallel()

	s := newPreflightServer(t)
	var mu sync.Mutex
	var queries []url.Values
	s.handle("/api/v4/projects/"+testEscapedProject+"/issues", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	})
	a := mustAdapter(t, s)

	if err := a.SetQueryFilter("search=api"); err != nil {
		t.Fatalf("SetQueryFilter: %v", err)
	}
	for _, raw := range []string{"state=closed", "labels=%zz", "unknown_key=1", "per_page=50"} {
		if err := a.SetQueryFilter(raw); err == nil {
			t.Errorf("SetQueryFilter(%q) = nil error, want rejection", raw)
		}
	}

	if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("FetchCandidateIssues: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := queries[len(queries)-1].Get("search"); got != "api" {
		t.Errorf("after rejected updates: search param = %q, want api (previous filter kept)", got)
	}
}

func TestSetQueryFilter_MidFetchKeepsSnapshotAcrossIssueTypes(t *testing.T) {
	t.Parallel()

	s := newPreflightServer(t)
	var a *GitLabAdapter
	var mu sync.Mutex
	var queries []url.Values
	s.handle("/api/v4/projects/"+testEscapedProject+"/issues", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		first := len(queries) == 1
		mu.Unlock()
		if first {
			// Flip while the first issue-type listing is in hand; the
			// second type's listing is a fresh request built by this
			// fetch and must still carry the snapshot filter.
			if err := a.SetQueryFilter("search=web"); err != nil {
				t.Errorf("SetQueryFilter mid-fetch: %v", err)
			}
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	})
	a = mustAdapterWithConfig(t, s, map[string]any{"issue_types": []string{"issue", "task"}})
	if err := a.SetQueryFilter("search=api"); err != nil {
		t.Fatalf("SetQueryFilter: %v", err)
	}

	if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("FetchCandidateIssues: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(queries) < 2 {
		t.Fatalf("issues requests = %d, want one per served issue type (>= 2)", len(queries))
	}
	for i, q := range queries {
		if got := q.Get("search"); got != "api" {
			t.Errorf("request %d (%s): search = %q, want api (snapshot)", i+1, q.Get("issue_type"), got)
		}
	}
}

func TestSetQueryFilter_ConcurrentFetches(t *testing.T) {
	t.Parallel()

	s := newPreflightServer(t)
	var mu sync.Mutex
	var queries []url.Values
	s.handle("/api/v4/projects/"+testEscapedProject+"/issues", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	})
	a := mustAdapter(t, s)
	if err := a.SetQueryFilter("search=api"); err != nil {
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
		filter := "search=web"
		if i%2 == 0 {
			filter = "search=api"
		}
		if err := a.SetQueryFilter(filter); err != nil {
			t.Fatalf("SetQueryFilter: %v", err)
		}
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(queries) == 0 {
		t.Fatal("no issues requests recorded")
	}
	for _, q := range queries {
		switch q.Get("search") {
		case "api", "web":
		default:
			t.Errorf("search = %q, want exactly one filter version", q.Get("search"))
		}
	}
}
