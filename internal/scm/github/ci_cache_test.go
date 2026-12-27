package github

import (
	"context"
	"net/http/httptest"
	"testing"
)

// TestFetchCIStatus_CompletedJobLogExcerptCached proves a completed
// failing job's log is downloaded and scanned once: repeated polls of
// the same provider reuse the cached excerpt.
func TestFetchCIStatus_CompletedJobLogExcerptCached(t *testing.T) {
	t.Parallel()

	f := fakeForJob(t, 2001, loadFixture(t, "job_101566349874_steps.json"), loadFixture(t, "job_101566349874.log"))
	srv := httptest.NewServer(f)
	defer srv.Close()

	provider := newTestCIProvider(t, srv.URL, 50)
	var excerpts []string
	for i := range 3 {
		result, err := provider.FetchCIStatus(context.Background(), "owner", "repo", "main")
		if err != nil {
			t.Fatalf("FetchCIStatus call %d: %v", i, err)
		}
		if result.LogExcerpt == "" {
			t.Fatalf("FetchCIStatus call %d: empty log excerpt", i)
		}
		excerpts = append(excerpts, result.LogExcerpt)
	}
	for i := 1; i < len(excerpts); i++ {
		if excerpts[i] != excerpts[0] {
			t.Errorf("excerpt %d differs from the first, want the cached text", i)
		}
	}

	if n := f.requested("/repos/owner/repo/actions/jobs/2001/logs"); n != 1 {
		t.Errorf("job log downloaded %d times across 3 polls, want 1", n)
	}
	if n := f.requested("/repos/owner/repo/actions/jobs/2001"); n != 1 {
		t.Errorf("job object fetched %d times across 3 polls, want 1", n)
	}
}

func TestLogExcerptCacheBoundedLRU(t *testing.T) {
	t.Parallel()

	if maxLogExcerptCacheEntries != 512 {
		t.Fatalf("maxLogExcerptCacheEntries = %d, want 512", maxLogExcerptCacheEntries)
	}

	cache := newLogExcerptCache(3)
	key := func(id int64) logExcerptKey {
		return logExcerptKey{owner: "owner", repo: "repo", jobID: id, maxLogLines: 50}
	}
	cache.put(key(1), "one")
	cache.put(key(2), "two")
	cache.put(key(3), "three")

	// Touching 1 makes 2 the least recently used; adding 4 evicts 2.
	if got, ok := cache.get(key(1)); !ok || got != "one" {
		t.Fatalf("get(1) = %q, %v; want one, true", got, ok)
	}
	cache.put(key(4), "four")

	if _, ok := cache.get(key(2)); ok {
		t.Error("get(2) hit after eviction, want miss")
	}
	for id, want := range map[int64]string{1: "one", 3: "three", 4: "four"} {
		if got, ok := cache.get(key(id)); !ok || got != want {
			t.Errorf("get(%d) = %q, %v; want %q, true", id, got, ok, want)
		}
	}

	// The line budget is part of the key: the same job cut at a
	// different depth is a different excerpt.
	if _, ok := cache.get(logExcerptKey{owner: "owner", repo: "repo", jobID: 1, maxLogLines: 10}); ok {
		t.Error("get with a different maxLogLines hit, want miss")
	}
}
