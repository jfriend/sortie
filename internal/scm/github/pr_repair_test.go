package github

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/domain"
)

func TestListPRRepairCandidates(t *testing.T) {
	t.Parallel()

	var detailQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(body, &req)
		if strings.Contains(req.Query, "pullRequests(states: OPEN") {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[
				{"number":42,"headRefName":"sortie/101"},{"number":43,"headRefName":"feature/x"}]}}}}`))
			return
		}
		detailQuery = req.Query
		_, _ = w.Write([]byte(`{"data":{"repository":{"pr42":{
			"number":42,"url":"https://github.com/o/r/pull/42","headRefName":"sortie/101","headRefOid":"92b038e1","baseRefName":"main",
			"isDraft":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","isInMergeQueue":false,"updatedAt":"2026-12-16T22:11:35Z",
			"autoMergeRequest":null,"labels":{"nodes":[{"name":"risk:R2"}]},
			"timelineItems":{"nodes":[
				{"__typename":"AddedToMergeQueueEvent","createdAt":"2026-12-16T21:51:31Z","actor":{"login":"maintainer"}},
				{"__typename":"RemovedFromMergeQueueEvent","createdAt":"2026-12-16T22:02:45Z","reason":"failed_checks","actor":{"login":"github-merge-queue"},
				 "beforeCommit":{"oid":"962058dd","statusCheckRollup":{"contexts":{"nodes":[
					{"__typename":"CheckRun","name":"unit-tests","conclusion":"FAILURE","status":"COMPLETED","startedAt":"2026-12-16T21:52:00Z"}]}}}}]},
			"commits":{"nodes":[{"commit":{"oid":"92b038e1","committedDate":"2026-12-16T20:38:00Z","statusCheckRollup":{"contexts":{"nodes":[
				{"__typename":"CheckRun","name":"CI passed","conclusion":"SUCCESS","status":"COMPLETED","startedAt":"2026-12-16T20:43:14Z","isRequired":true},
				{"__typename":"StatusContext","context":"legacy","state":"FAILURE","createdAt":"2026-12-16T20:43:14Z","isRequired":false}]}}}}]}
		}}}}`))
	}))
	defer srv.Close()

	a := newTestSCMAdapter(t, srv.URL)
	got, err := a.ListPRRepairCandidates(t.Context(), "o", "r", "sortie/")
	if err != nil {
		t.Fatalf("ListPRRepairCandidates: %v", err)
	}
	if !strings.Contains(detailQuery, "pr42: pullRequest(number: 42)") || !strings.Contains(detailQuery, "isRequired(pullRequestNumber: 42)") || strings.Contains(detailQuery, "43") {
		t.Fatalf("detail query = %s", detailQuery)
	}
	if len(got) != 1 {
		t.Fatalf("candidates = %d, want 1", len(got))
	}
	c := got[0]
	if c.Number != 42 || c.HeadSHA != "92b038e1" || c.Mergeable != "MERGEABLE" || c.AutoMergeArmed || c.HeadCommittedAt.IsZero() {
		t.Fatalf("candidate = %+v", c)
	}
	if len(c.QueueEvents) != 2 || c.QueueEvents[1].Kind != domain.PRQueueEventRemoved || c.QueueEvents[1].Reason != "failed_checks" ||
		c.QueueEvents[1].MergeGroupSHA != "962058dd" || len(c.QueueEvents[1].MergeGroupChecks) != 1 {
		t.Fatalf("queue events = %+v", c.QueueEvents)
	}
	if len(c.HeadChecks) != 2 || !c.HeadChecks[0].Required || c.HeadChecks[1].Name != "legacy" || c.HeadChecks[1].Conclusion != "FAILURE" {
		t.Fatalf("head checks = %+v", c.HeadChecks)
	}
}

func TestListPullRequestFiles_Pages(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/pulls/7/files") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("page") == "1" {
			files := make([]map[string]string, 100)
			for i := range files {
				files[i] = map[string]string{"filename": "f.go", "status": "modified"}
			}
			files[0] = map[string]string{"filename": "b.go", "status": "renamed", "previous_filename": ".github/a.go"}
			_ = json.NewEncoder(w).Encode(files)
			return
		}
		_, _ = w.Write([]byte(`[{"filename":"scripts/merge-integrity-allow.d/issue-7.txt","status":"added"}]`))
	}))
	defer srv.Close()

	a := newTestSCMAdapter(t, srv.URL)
	files, err := a.ListPullRequestFiles(t.Context(), "o", "r", 7)
	if err != nil {
		t.Fatalf("ListPullRequestFiles: %v", err)
	}
	if len(files) != 101 || files[0].PreviousPath != ".github/a.go" || files[100].Status != "added" {
		t.Fatalf("files = %d, first %+v, last %+v", len(files), files[0], files[len(files)-1])
	}
}
