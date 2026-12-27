package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/scm/scmcore"
)

// TestTickMemoSharesPullRequestAndCheckRuns proves that within one tick
// memo scope, GetMergeability, the CI provider's FetchCIStatus, and
// GetCIStatus share a single /pulls/{n} fetch and a single
// /commits/{sha}/check-runs fetch.
func TestTickMemoSharesPullRequestAndCheckRuns(t *testing.T) {
	t.Parallel()

	var pullHits, checkRunHits, statusHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/pulls/"):
			pullHits.Add(1)
			_, _ = w.Write([]byte(`{"head":{"sha":"abc123","ref":"feature/x"},"draft":false,"mergeable_state":"clean","state":"open","base":{"ref":"main"}}`))
		case strings.Contains(r.URL.Path, "/commits/abc123/check-runs"):
			checkRunHits.Add(1)
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":11,"name":"ci","status":"completed","conclusion":"success","app":{"slug":"github-actions"}}]}`))
		case strings.Contains(r.URL.Path, "/commits/abc123/status"):
			statusHits.Add(1)
			_, _ = w.Write([]byte(`{"state":"pending","statuses":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer srv.Close()

	scm := newTestSCMAdapter(t, srv.URL)
	ci := newTestCIProvider(t, srv.URL, 0)

	ctx := scmcore.WithTickMemo(context.Background())

	status, err := scm.GetMergeability(ctx, 7, "owner", "repo")
	if err != nil {
		t.Fatalf("GetMergeability: %v", err)
	}
	if status.HeadSHA != "abc123" {
		t.Fatalf("GetMergeability HeadSHA = %q, want abc123", status.HeadSHA)
	}

	result, err := ci.FetchCIStatus(ctx, "owner", "repo", status.HeadSHA)
	if err != nil {
		t.Fatalf("FetchCIStatus: %v", err)
	}
	if result.Status != domain.CIStatusPassing {
		t.Fatalf("FetchCIStatus Status = %q, want passing", result.Status)
	}

	verdict, err := scm.GetCIStatus(ctx, 7, "owner", "repo")
	if err != nil {
		t.Fatalf("GetCIStatus: %v", err)
	}
	if verdict != "success" {
		t.Fatalf("GetCIStatus = %q, want success", verdict)
	}

	if n := pullHits.Load(); n != 1 {
		t.Errorf("/pulls/{n} hits = %d, want 1", n)
	}
	if n := checkRunHits.Load(); n != 1 {
		t.Errorf("/commits/{sha}/check-runs hits = %d, want 1", n)
	}
	if n := statusHits.Load(); n != 1 {
		t.Errorf("/commits/{sha}/status hits = %d, want 1", n)
	}

	// A fresh tick scope refetches both shared reads.
	fresh := scmcore.WithTickMemo(context.Background())
	if _, err := scm.GetMergeability(fresh, 7, "owner", "repo"); err != nil {
		t.Fatalf("GetMergeability in a fresh tick: %v", err)
	}
	if _, err := ci.FetchCIStatus(fresh, "owner", "repo", "abc123"); err != nil {
		t.Fatalf("FetchCIStatus in a fresh tick: %v", err)
	}
	if n := pullHits.Load(); n != 2 {
		t.Errorf("/pulls/{n} hits after a fresh tick = %d, want 2", n)
	}
	if n := checkRunHits.Load(); n != 2 {
		t.Errorf("/commits/{sha}/check-runs hits after a fresh tick = %d, want 2", n)
	}
}

// TestTickMemoMergeForgetsPullRequest proves a successful MergePR drops
// the tick-memoized raw pull-request read, so a later same-tick read
// (merge-completion) observes the merge instead of the cached PR.
func TestTickMemoMergeForgetsPullRequest(t *testing.T) {
	t.Parallel()

	var pullHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/merge"):
			_, _ = w.Write([]byte(`{"sha":"m1","merged":true,"message":"Pull Request successfully merged"}`))
		case strings.Contains(r.URL.Path, "/pulls/"):
			pullHits.Add(1)
			_, _ = w.Write([]byte(`{"head":{"sha":"abc123","ref":"feature/x"},"draft":false,"mergeable_state":"clean","state":"open","base":{"ref":"main"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer srv.Close()

	scm := newTestSCMAdapter(t, srv.URL)
	ctx := scmcore.WithTickMemo(context.Background())

	if _, err := scm.GetMergeability(ctx, 7, "owner", "repo"); err != nil {
		t.Fatalf("GetMergeability: %v", err)
	}
	if _, err := scm.GetMergeability(ctx, 7, "owner", "repo"); err != nil {
		t.Fatalf("GetMergeability (cached): %v", err)
	}
	if got := pullHits.Load(); got != 1 {
		t.Fatalf("/pulls/ hits before merge = %d, want 1", got)
	}

	result, err := scm.MergePR(ctx, 7, "owner", "repo", domain.StrategyMerge, "", "", "abc123")
	if err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if !result.Merged {
		t.Fatalf("MergePR result = %+v, want merged", result)
	}

	if _, err := scm.GetMergeability(ctx, 7, "owner", "repo"); err != nil {
		t.Fatalf("GetMergeability after merge: %v", err)
	}
	if got := pullHits.Load(); got != 2 {
		t.Errorf("/pulls/ hits after merge = %d, want 2 (memoized read forgotten)", got)
	}
}
