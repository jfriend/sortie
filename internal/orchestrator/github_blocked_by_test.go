package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/blockers"
	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/registry"

	_ "github.com/sortie-ai/sortie/internal/scm/github"
)

func githubIssueJSON(number int, label string) string {
	return fmt.Sprintf(`{"id":%d,"number":%d,"title":"Issue %d","body":null,"state":"open","html_url":"https://github.com/owner/repo/issues/%d","repository_url":"https://api.github.com/repos/owner/repo","labels":[{"name":%q}],"assignees":[],"type":null,"pull_request":null,"issue_dependencies_summary":{"blocked_by":1,"total_blocked_by":1},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		number*100, number, number, number, label)
}

func githubBlockerJSON(number int, state, label string) string {
	return fmt.Sprintf(`{"id":%d,"number":%d,"title":"Blocker %d","body":null,"state":%q,"html_url":"https://github.com/owner/repo/issues/%d","repository_url":"https://api.github.com/repos/owner/repo","labels":[{"name":%q}],"assignees":[],"type":null,"pull_request":null,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		number*100, number, number, state, number, label)
}

type githubBlockerServer struct {
	issues          []string
	blockedBy       map[string]string
	blockedByStatus map[string]int
	blockedByCalls  atomic.Int32
	blockedByIDs    []string
	blockedByMu     sync.Mutex
	labelWrites     atomic.Int32
}

func (s *githubBlockerServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/repos/owner/repo/labels":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"name":"backlog"},{"name":"in-progress"},{"name":"done"}]`))
		case path == "/repos/owner/repo/issues" && r.Method == http.MethodGet:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[" + strings.Join(s.issues, ",") + "]"))
		case strings.HasSuffix(path, "/dependencies/blocked_by"):
			s.blockedByCalls.Add(1)
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/repos/owner/repo/issues/"), "/dependencies/blocked_by")
			s.blockedByMu.Lock()
			s.blockedByIDs = append(s.blockedByIDs, id)
			s.blockedByMu.Unlock()
			if status, ok := s.blockedByStatus[id]; ok {
				w.WriteHeader(status)
				return
			}
			body, ok := s.blockedBy[id]
			if !ok {
				body = "[]"
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		case strings.Contains(path, "/labels") && r.Method != http.MethodGet:
			s.labelWrites.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(path, "/parent"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(path, "/comments"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(path, "/repos/owner/repo/issues/"):
			id := strings.TrimPrefix(path, "/repos/owner/repo/issues/")
			for _, issue := range s.issues {
				if strings.Contains(issue, `"number":`+id+`,`) {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(issue))
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func newGitHubBlockedByOrchestrator(t *testing.T, srv *httptest.Server) (*Orchestrator, *lockedBuf, domain.TrackerAdapter) {
	t.Helper()

	ctor, err := registry.Trackers.Get("github")
	if err != nil {
		t.Fatalf("registry.Trackers.Get(github): %v", err)
	}
	adapter, err := ctor(map[string]any{
		"endpoint":        srv.URL,
		"api_key":         "test-token",
		"project":         "owner/repo",
		"active_states":   []any{"backlog", "in-progress"},
		"terminal_states": []any{"done"},
	})
	if err != nil {
		t.Fatalf("construct github tracker: %v", err)
	}
	adapter.SetTrackerStates(func() domain.TrackerStates {
		return domain.TrackerStates{
			Active:   []string{"backlog", "in-progress"},
			Terminal: []string{"done"},
		}
	})

	tmpDir := t.TempDir()
	cfg := config.ServiceConfig{
		Tracker: config.TrackerConfig{
			Kind:           "github",
			ActiveStates:   []string{"backlog", "in-progress"},
			TerminalStates: []string{"done"},
		},
		Polling:   config.PollingConfig{IntervalMS: 1000},
		Workspace: config.WorkspaceConfig{Root: tmpDir},
		Hooks:     config.HooksConfig{TimeoutMS: 5000},
		Agent: config.AgentConfig{
			Kind:                "mock",
			Command:             "/usr/bin/agent",
			MaxConcurrentAgents: 10,
			MaxTurns:            1,
			ReadTimeoutMS:       1000,
		},
	}

	lb := &lockedBuf{}
	logger := slog.New(slog.NewTextHandler(lb, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pf := passingPreflightRegistries()
	pf.ReloadWorkflow = func() error { return nil }
	pf.ConfigFunc = func() config.ServiceConfig { return cfg }

	resolver := blockers.NewResolver(adapter, registry.BlockersPerIssue, logger)
	o := NewOrchestrator(OrchestratorParams{
		State:           NewState(1000, 10, 0, nil, AgentTotals{}),
		Logger:          logger,
		TrackerAdapter:  adapter,
		AgentAdapter:    &mockAgentAdapter{},
		WorkflowManager: &stubWorkflowManager{config: cfg, template: mustParseTemplate(t, "do {{.issue.identifier}}")},
		Store:           &stubStore{},
		PreflightParams: pf,
		BlockerResolver: resolver,
	})
	return o, lb, adapter
}

func TestGitHubBlockedBy_DispatchGate(t *testing.T) {
	t.Parallel()

	t.Run("unblocked issue is eligible", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues:    []string{githubIssueJSON(1, "backlog")},
			blockedBy: map[string]string{"1": `[]`},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if _, ok := o.state.Running["1"]; !ok {
			t.Fatal("unblocked GitHub issue was not dispatched")
		}
		if _, held := o.state.Held["1"]; held {
			t.Errorf("Held[1] = %+v, want none", o.state.Held["1"])
		}
		if fake.blockedByCalls.Load() != 1 {
			t.Errorf("blocked_by calls = %d, want 1 for the eligible candidate", fake.blockedByCalls.Load())
		}
	})

	t.Run("closed blockers leave the issue eligible", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues:    []string{githubIssueJSON(1, "backlog")},
			blockedBy: map[string]string{"1": `[` + githubBlockerJSON(5, "closed", "done") + `]`},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if _, ok := o.state.Running["1"]; !ok {
			t.Fatal("issue with only closed blockers was not dispatched")
		}
	})

	t.Run("open blocker holds without parking", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{githubIssueJSON(1, "backlog")},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(5, "closed", "done") + `,` + githubBlockerJSON(6, "open", "in-progress") + `]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, logs, _ := newGitHubBlockedByOrchestrator(t, srv)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if _, ok := o.state.Running["1"]; ok {
			t.Fatal("blocked GitHub issue was dispatched")
		}
		if _, parked := o.state.Parked["1"]; parked {
			t.Fatal("blocked GitHub issue was parked")
		}
		held := o.state.Held["1"]
		if held == nil || held.Reason != SkipBlockedBy {
			t.Fatalf("Held[1] = %+v, want blocked_by", held)
		}
		if len(held.Blockers) != 1 || held.Blockers[0].Identifier != "6" {
			t.Errorf("Held[1].Blockers = %+v, want open blocker 6", held.Blockers)
		}

		snap := RuntimeSnapshot(o.state, time.Now())
		if len(snap.Held) != 1 || snap.Held[0].Hold.Reason != SkipBlockedBy {
			t.Fatalf("snapshot held = %+v, want one blocked_by row", snap.Held)
		}
		if len(snap.Held[0].Hold.Blockers) != 1 || snap.Held[0].Hold.Blockers[0].Identifier != "6" {
			t.Errorf("snapshot blockers = %+v, want issue 6", snap.Held[0].Hold.Blockers)
		}
		if !strings.Contains(logs.String(), "candidate held by blocker") {
			t.Errorf("logs missing hold record:\n%s", logs.String())
		}
		if fake.labelWrites.Load() != 0 {
			t.Errorf("label writes = %d, want 0: a blocked issue is skipped, not parked", fake.labelWrites.Load())
		}
	})

	t.Run("transient blocked_by error fails closed", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues:          []string{githubIssueJSON(1, "backlog")},
			blockedByStatus: map[string]int{"1": http.StatusInternalServerError},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, logs, _ := newGitHubBlockedByOrchestrator(t, srv)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if _, ok := o.state.Running["1"]; ok {
			t.Fatal("issue whose blockers could not be verified was dispatched")
		}
		held := o.state.Held["1"]
		if held == nil || held.Reason != SkipBlockersUnresolved {
			t.Fatalf("Held[1] = %+v, want blockers_unresolved", held)
		}
		if !strings.Contains(logs.String(), "candidate blockers unresolved, holding issue") {
			t.Errorf("logs missing unresolved hold:\n%s", logs.String())
		}
	})

	t.Run("missing issue on blocked_by does not crash the poll", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues:          []string{githubIssueJSON(1, "backlog")},
			blockedByStatus: map[string]int{"1": http.StatusGone},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if _, ok := o.state.Running["1"]; ok {
			t.Fatal("issue with a 410 blocked_by read was dispatched")
		}
		held := o.state.Held["1"]
		if held == nil || held.Reason != SkipBlockersUnresolved {
			t.Fatalf("Held[1] = %+v, want blockers_unresolved after 410", held)
		}
	})

	t.Run("running and inactive issues skip blocked_by", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{
				githubIssueJSON(1, "backlog"),
				githubIssueJSON(2, "backlog"),
				githubIssueJSON(4, "done"),
			},
			blockedBy: map[string]string{
				"1": `[]`,
				"2": `[]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, adapter := newGitHubBlockedByOrchestrator(t, srv)
		candidates, err := adapter.FetchCandidateIssues(context.Background())
		if err != nil {
			t.Fatalf("FetchCandidateIssues: %v", err)
		}
		if fake.blockedByCalls.Load() != 0 {
			t.Fatalf("candidate fetch called blocked_by %d times, want 0", fake.blockedByCalls.Load())
		}

		var runningIssue domain.Issue
		for _, issue := range candidates {
			if issue.ID == "1" {
				runningIssue = issue
			}
		}
		if runningIssue.ID == "" {
			t.Fatal("candidate list missing issue 1")
		}
		o.state.Running["1"] = &RunningEntry{Issue: runningIssue}

		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		fake.blockedByMu.Lock()
		ids := append([]string(nil), fake.blockedByIDs...)
		fake.blockedByMu.Unlock()
		for _, id := range ids {
			if id == "1" || id == "4" {
				t.Errorf("blocked_by was read for issue %s, want reads only for eligible non-running candidates; ids=%v", id, ids)
			}
		}
		if len(ids) == 0 {
			t.Error("blocked_by was not read for eligible issue 2")
		}
		if _, ok := o.state.Running["2"]; !ok {
			t.Fatal("eligible issue 2 was not dispatched")
		}
		if _, held := o.state.Held["4"]; held {
			t.Errorf("inactive issue 4 appeared in Held: %+v", o.state.Held["4"])
		}
	})
}
