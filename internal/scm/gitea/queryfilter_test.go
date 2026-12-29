package gitea

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"testing"
)

func TestSetQueryFilter_ChangesNextFetch(t *testing.T) {
	t.Parallel()

	mux := newCandidateMux(t)
	var mu sync.Mutex
	var queries []url.Values
	mux.HandleFunc("GET /api/v1/repos/"+testOwner+"/"+testRepo+"/issues", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	})
	a := mustAdapter(t, mux)

	fetch := func(step string) url.Values {
		t.Helper()
		if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
			t.Fatalf("%s: FetchCandidateIssues: %v", step, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return queries[len(queries)-1]
	}

	if got := fetch("no filter"); got.Get("assigned_by") != "" {
		t.Errorf("no filter: assigned_by = %q, want absent", got.Get("assigned_by"))
	}

	if err := a.SetQueryFilter("assigned_by=alice"); err != nil {
		t.Fatalf("SetQueryFilter: %v", err)
	}
	if got := fetch("filter set"); got.Get("assigned_by") != "alice" {
		t.Errorf("filter set: assigned_by = %q, want alice", got.Get("assigned_by"))
	}

	if err := a.SetQueryFilter(""); err != nil {
		t.Fatalf("SetQueryFilter(cleared): %v", err)
	}
	if got := fetch("filter cleared"); got.Get("assigned_by") != "" {
		t.Errorf("filter cleared: assigned_by = %q, want absent", got.Get("assigned_by"))
	}
}

func TestSetQueryFilter_RejectedKeepsPrevious(t *testing.T) {
	t.Parallel()

	mux := newCandidateMux(t)
	var mu sync.Mutex
	var queries []url.Values
	mux.HandleFunc("GET /api/v1/repos/"+testOwner+"/"+testRepo+"/issues", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	})
	a := mustAdapter(t, mux)

	if err := a.SetQueryFilter("assigned_by=alice"); err != nil {
		t.Fatalf("SetQueryFilter: %v", err)
	}
	for _, raw := range []string{"state=closed", "labels=%zz", "page=2"} {
		if err := a.SetQueryFilter(raw); err == nil {
			t.Errorf("SetQueryFilter(%q) = nil error, want rejection", raw)
		}
	}

	if _, err := a.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("FetchCandidateIssues: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := queries[len(queries)-1].Get("assigned_by"); got != "alice" {
		t.Errorf("after rejected updates: assigned_by = %q, want alice (previous filter kept)", got)
	}
}

func TestSetQueryFilter_ConcurrentFetches(t *testing.T) {
	t.Parallel()

	mux := newCandidateMux(t)
	var mu sync.Mutex
	var queries []url.Values
	mux.HandleFunc("GET /api/v1/repos/"+testOwner+"/"+testRepo+"/issues", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]")) //nolint:errcheck // test helper
	})
	a := mustAdapter(t, mux)
	if err := a.SetQueryFilter("assigned_by=alice"); err != nil {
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
		filter := "assigned_by=bob"
		if i%2 == 0 {
			filter = "assigned_by=alice"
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
		switch q.Get("assigned_by") {
		case "alice", "bob":
		default:
			t.Errorf("assigned_by = %q, want exactly one filter version", q.Get("assigned_by"))
		}
	}
}
