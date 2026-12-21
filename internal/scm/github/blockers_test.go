package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sortie-ai/sortie/internal/adaptertest"
	"github.com/sortie-ai/sortie/internal/domain"
)

func blockerJSON(number int, state, owner, repo string, labels ...string) string {
	labelParts := make([]string, 0, len(labels))
	for _, name := range labels {
		labelParts = append(labelParts, fmt.Sprintf(`{"name":%q}`, name))
	}
	return fmt.Sprintf(`{"id":%d,"number":%d,"title":"Blocker %d","body":null,"state":%q,"html_url":"https://github.com/%s/%s/issues/%d","repository_url":"https://api.github.com/repos/%s/%s","labels":[%s],"assignees":[],"type":null,"pull_request":null,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		number*100, number, number, state, owner, repo, number, owner, repo, strings.Join(labelParts, ","))
}

func TestFetchIssueBlockers_EmptyAndClosedAreResolved(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want int
	}{
		{name: "empty list", body: `[]`, want: 0},
		{name: "only closed blockers", body: `[` + blockerJSON(5, "closed", "owner", "repo", "done") + `]`, want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/owner/repo/issues/42/dependencies/blocked_by" {
					t.Errorf("path = %q, want blocked_by route", r.URL.Path)
				}
				if got := r.URL.Query().Get("per_page"); got != "100" {
					t.Errorf("per_page = %q, want 100", got)
				}
				if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
					t.Errorf("Accept = %q, want application/vnd.github+json", got)
				}
				if got := r.Header.Get("X-GitHub-Api-Version"); got != "2026-03-10" {
					t.Errorf("X-GitHub-Api-Version = %q, want 2026-03-10", got)
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			a := mustAdapter(t, validConfig(srv.URL))
			got, err := a.FetchIssueBlockers(context.Background(), "42")
			if err != nil {
				t.Fatalf("FetchIssueBlockers: %v", err)
			}
			if got == nil {
				t.Fatal("FetchIssueBlockers returned nil, want a non-nil slice")
			}
			if len(got) != tt.want {
				t.Fatalf("len = %d, want %d", len(got), tt.want)
			}
			if tt.want == 1 && got[0].State != "done" {
				t.Errorf("closed blocker state = %q, want done", got[0].State)
			}
			adaptertest.AssertBlockerRefsNormalized(t, got)
		})
	}
}

func TestFetchIssueBlockers_OpenAndPaginated(t *testing.T) {
	t.Parallel()

	page1 := `[` + blockerJSON(5, "closed", "owner", "repo", "done") + `,` + blockerJSON(6, "open", "owner", "repo", "in-progress") + `]`
	page2 := `[` + blockerJSON(9, "open", "other", "tools") + `]`

	var srvURL string
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/repos/owner/repo/issues/42/dependencies/blocked_by" {
			t.Errorf("path = %q, want blocked_by route", r.URL.Path)
		}
		if n == 1 {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/owner/repo/issues/42/dependencies/blocked_by?per_page=100&page=2>; rel="next"`, srvURL))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(page1))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(page2))
	}))
	defer srv.Close()
	srvURL = srv.URL

	a := mustAdapter(t, validConfig(srv.URL))
	got, err := a.FetchIssueBlockers(context.Background(), "42")
	if err != nil {
		t.Fatalf("FetchIssueBlockers: %v", err)
	}
	if calls.Load() != 2 {
		t.Errorf("blocked_by calls = %d, want 2 pages", calls.Load())
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3 across mixed open/closed pages", len(got))
	}
	if got[0].State != "done" {
		t.Errorf("got[0].State = %q, want done", got[0].State)
	}
	if got[1].State != "in-progress" {
		t.Errorf("got[1].State = %q, want in-progress", got[1].State)
	}
	if got[2].DisplayID != "other/tools#9" {
		t.Errorf("cross-repo DisplayID = %q, want other/tools#9", got[2].DisplayID)
	}
	if got[2].State != "" {
		t.Errorf("open cross-repo blocker state = %q, want empty so the gate treats it as non-terminal", got[2].State)
	}
	adaptertest.AssertBlockerRefsNormalized(t, got)
	adaptertest.AssertBlockerIdentifiersMatchIssue(t, domain.Issue{Identifier: "42", DisplayID: "owner/repo#42"}, got)
}

func TestFetchIssueBlockers_TransientAndMissing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   int
		body     string
		wantKind domain.TrackerErrorKind
	}{
		{name: "500", status: http.StatusInternalServerError, wantKind: domain.ErrTrackerTransport},
		{name: "429", status: http.StatusTooManyRequests, wantKind: domain.ErrTrackerAPI},
		{name: "403 rate limited", status: http.StatusForbidden, wantKind: domain.ErrTrackerAPI},
		{name: "404", status: http.StatusNotFound, wantKind: domain.ErrTrackerNotFound},
		{name: "410", status: http.StatusGone, wantKind: domain.ErrTrackerAPI},
		{name: "malformed json", status: http.StatusOK, body: `{`, wantKind: domain.ErrTrackerPayload},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.status == http.StatusForbidden {
					w.Header().Set("X-Ratelimit-Remaining", "0")
				}
				w.WriteHeader(tt.status)
				if tt.body != "" {
					_, _ = w.Write([]byte(tt.body))
				}
			}))
			defer srv.Close()

			a := mustAdapter(t, validConfig(srv.URL))
			got, err := a.FetchIssueBlockers(context.Background(), "42")
			assertTrackerErrorKind(t, err, tt.wantKind)
			if got != nil {
				t.Errorf("FetchIssueBlockers returned %v on error, want nil", got)
			}
		})
	}
}

func TestFetchIssueBlockers_NetworkError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	endpoint := srv.URL
	srv.Close()

	a := mustAdapter(t, validConfig(endpoint))
	_, err := a.FetchIssueBlockers(context.Background(), "42")
	assertTrackerErrorKind(t, err, domain.ErrTrackerTransport)
}

func TestFetchCandidateIssues_DoesNotReadBlockedBy(t *testing.T) {
	t.Parallel()

	var blockedByCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/dependencies/blocked_by") {
			blockedByCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/repos/owner/repo/labels":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"name":"backlog"},{"name":"in-progress"},{"name":"review"},{"name":"done"}]`))
		case "/repos/owner/repo/issues":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[" + issueJSON(1, "backlog") + "," + issueJSON(4, "done") + "]"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a := mustAdapter(t, validConfig(srv.URL))
	issues, err := a.FetchCandidateIssues(context.Background())
	if err != nil {
		t.Fatalf("FetchCandidateIssues: %v", err)
	}
	if blockedByCalls.Load() != 0 {
		t.Errorf("candidate fetch called blocked_by %d times, want 0", blockedByCalls.Load())
	}
	if len(issues) != 1 || issues[0].ID != "1" {
		t.Fatalf("candidates = %+v, want only active issue 1", issues)
	}
	if !issues[0].BlockersUnresolved {
		t.Error("candidate BlockersUnresolved = false, want true so the shared resolver reads later")
	}
}

func TestNormalizeBlockers_CrossRepo(t *testing.T) {
	t.Parallel()

	active := []string{"backlog", "in-progress"}
	terminal := []string{"done"}

	blockers := []githubIssue{
		{
			Number:        5,
			State:         "open",
			HTMLURL:       "https://github.com/other/tools/issues/5",
			RepositoryURL: "https://api.github.com/repos/other/tools",
			Labels:        []githubLabel{{Name: "done"}},
		},
		{
			Number:        6,
			State:         "closed",
			RepositoryURL: "https://ghe.example.com/api/v3/repos/other/tools",
			Labels:        []githubLabel{{Name: "in-progress"}},
		},
	}

	got := normalizeBlockersUnder(blockers, active, terminal)
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0].DisplayID != "other/tools#5" {
		t.Errorf("got[0].DisplayID = %q, want other/tools#5", got[0].DisplayID)
	}
	if got[0].State != "" {
		t.Errorf("open foreign blocker with a local terminal label: state = %q, want empty", got[0].State)
	}
	if got[1].DisplayID != "other/tools#6" {
		t.Errorf("got[1].DisplayID = %q, want other/tools#6", got[1].DisplayID)
	}
	if got[1].State != "done" {
		t.Errorf("closed foreign blocker state = %q, want done", got[1].State)
	}
}

func TestRepoFromGitHubURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw       string
		wantOwner string
		wantRepo  string
		wantOK    bool
	}{
		{raw: "https://api.github.com/repos/octocat/Hello-World", wantOwner: "octocat", wantRepo: "Hello-World", wantOK: true},
		{raw: "https://ghe.example.com/api/v3/repos/octocat/Hello-World", wantOwner: "octocat", wantRepo: "Hello-World", wantOK: true},
		{raw: "https://github.com/octocat/Hello-World/issues/1347", wantOwner: "octocat", wantRepo: "Hello-World", wantOK: true},
		{raw: "", wantOK: false},
		{raw: "://bad", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			t.Parallel()
			owner, repo, ok := repoFromGitHubURL(tt.raw)
			if ok != tt.wantOK || owner != tt.wantOwner || repo != tt.wantRepo {
				t.Errorf("repoFromGitHubURL(%q) = %q, %q, %v, want %q, %q, %v",
					tt.raw, owner, repo, ok, tt.wantOwner, tt.wantRepo, tt.wantOK)
			}
		})
	}
}

func TestFetchIssueBlockers_DecodesFixture(t *testing.T) {
	t.Parallel()

	var decoded []githubIssue
	if err := json.Unmarshal(loadFixture(t, "blockers.json"), &decoded); err != nil {
		t.Fatalf("decode blockers.json: %v", err)
	}
	if len(decoded) != 1 || decoded[0].Number != 5 || decoded[0].State != "open" {
		t.Fatalf("fixture = %+v, want one open blocker numbered 5", decoded)
	}
}
