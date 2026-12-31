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
	"github.com/sortie-ai/sortie/internal/prompt"
	"github.com/sortie-ai/sortie/internal/registry"

	_ "github.com/sortie-ai/sortie/internal/scm/github"
)

func githubIssueJSONCounts(number int, label string, blockedBy, totalBlockedBy int) string {
	return fmt.Sprintf(`{"id":%d,"number":%d,"title":"Issue %d","body":null,"state":"open","html_url":"https://github.com/owner/repo/issues/%d","repository_url":"https://api.github.com/repos/owner/repo","labels":[{"name":%q}],"assignees":[],"type":null,"pull_request":null,"issue_dependencies_summary":{"blocked_by":%d,"total_blocked_by":%d},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		number*100, number, number, number, label, blockedBy, totalBlockedBy)
}

func githubIssueJSONNoSummary(number int, label string) string {
	return fmt.Sprintf(`{"id":%d,"number":%d,"title":"Issue %d","body":null,"state":"open","html_url":"https://github.com/owner/repo/issues/%d","repository_url":"https://api.github.com/repos/owner/repo","labels":[{"name":%q}],"assignees":[],"type":null,"pull_request":null,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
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
	onBlockedBy     func(id string)
	labelWrites     atomic.Int32
}

func (s *githubBlockerServer) setOnBlockedBy(fn func(id string)) {
	s.blockedByMu.Lock()
	defer s.blockedByMu.Unlock()
	s.onBlockedBy = fn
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
			hook := s.onBlockedBy
			s.blockedByMu.Unlock()
			if hook != nil {
				hook(id)
			}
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
	return newGitHubBlockedByOrchestratorWithTemplate(t, srv, "do {{.issue.identifier}}")
}

func newGitHubBlockedByOrchestratorWithTemplate(t *testing.T, srv *httptest.Server, templateBody string) (*Orchestrator, *lockedBuf, domain.TrackerAdapter) {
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
		WorkflowManager: &stubWorkflowManager{config: cfg, template: mustParseTemplate(t, templateBody)},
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
			issues:    []string{githubIssueJSONCounts(1, "backlog", 0, 2)},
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
		if fake.blockedByCalls.Load() != 0 {
			t.Errorf("blocked_by calls = %d, want 0: the prompt does not use the blocker list", fake.blockedByCalls.Load())
		}
	})

	t.Run("closed blockers leave the issue eligible", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues:    []string{githubIssueJSONCounts(1, "backlog", 0, 1)},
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
			issues: []string{githubIssueJSONCounts(1, "backlog", 1, 2)},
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
		if len(held.Blockers) != 0 {
			t.Errorf("Held[1].Blockers = %+v, want empty for a count-decided hold", held.Blockers)
		}
		if held.BlockerCount == nil || *held.BlockerCount != 1 {
			t.Errorf("Held[1].BlockerCount = %v, want 1", held.BlockerCount)
		}
		if fake.blockedByCalls.Load() != 0 {
			t.Errorf("blocked_by calls = %d, want 0: the count decides the hold", fake.blockedByCalls.Load())
		}

		snap := RuntimeSnapshot(o.state, time.Now())
		if len(snap.Held) != 1 || snap.Held[0].Hold.Reason != SkipBlockedBy {
			t.Fatalf("snapshot held = %+v, want one blocked_by row", snap.Held)
		}
		if len(snap.Held[0].Hold.Blockers) != 0 {
			t.Errorf("snapshot blockers = %+v, want empty for a count-decided hold", snap.Held[0].Hold.Blockers)
		}
		if snap.Held[0].Hold.BlockerCount == nil || *snap.Held[0].Hold.BlockerCount != 1 {
			t.Errorf("snapshot blocker_count = %v, want 1", snap.Held[0].Hold.BlockerCount)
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
			issues:          []string{githubIssueJSONNoSummary(1, "backlog")},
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
		if held == nil || held.Reason != SkipBlockersIncomplete {
			t.Fatalf("Held[1] = %+v, want blockers_incomplete for a failed fallback read", held)
		}
		if !strings.Contains(logs.String(), "candidate blocker list incomplete, holding issue") {
			t.Errorf("logs missing unresolved hold:\n%s", logs.String())
		}
	})

	t.Run("missing issue on blocked_by does not crash the poll", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues:          []string{githubIssueJSONNoSummary(1, "backlog")},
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
		if held == nil || held.Reason != SkipBlockersIncomplete {
			t.Fatalf("Held[1] = %+v, want blockers_incomplete after a 410 fallback read", held)
		}
	})

	t.Run("running and inactive issues skip blocked_by", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{
				githubIssueJSONCounts(1, "backlog", 0, 0),
				githubIssueJSONNoSummary(2, "backlog"),
				githubIssueJSONCounts(4, "done", 0, 0),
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

func TestGitHubBlockedBy_DispatchReadUsesPromptTemplate(t *testing.T) {
	t.Parallel()

	const blockedByTemplate = `Blockers:{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}`

	capturingAgent := func(prompts *[]string, mu *sync.Mutex) *mockAgentAdapter {
		return &mockAgentAdapter{runTurnFn: func(_ context.Context, sess domain.Session, params domain.RunTurnParams) (domain.TurnResult, error) {
			mu.Lock()
			*prompts = append(*prompts, params.Prompt)
			mu.Unlock()
			return domain.TurnResult{SessionID: sess.ID, ExitReason: domain.EventTurnCompleted}, nil
		}}
	}

	t.Run("prompt without blockers makes no dispatch read", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{githubIssueJSONCounts(1, "backlog", 0, 1)},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(5, "closed", "done") + `]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if o.state.Running["1"] == nil {
			t.Fatal("issue with open count 0 was not dispatched")
		}
		if fake.blockedByCalls.Load() != 0 {
			t.Errorf("blocked_by calls = %d, want 0 when the prompt does not use the list", fake.blockedByCalls.Load())
		}
	})

	t.Run("prompt with blockers reads once and renders the resolved list", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{githubIssueJSONCounts(1, "backlog", 0, 1)},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(5, "closed", "done") + `]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		var prompts []string
		var mu sync.Mutex
		o, _, _ := newGitHubBlockedByOrchestratorWithTemplate(t, srv, blockedByTemplate)
		capturing := capturingAgent(&prompts, &mu)
		o.agentAdapter = capturing
		o.agentAdapterByKind = func(string) (domain.AgentAdapter, error) { return capturing, nil }
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		entry := o.state.Running["1"]
		if entry == nil {
			t.Fatal("issue with open count 0 was not dispatched")
		}
		if len(entry.Issue.BlockedBy) != 1 || entry.Issue.BlockedBy[0].Identifier != "5" {
			t.Errorf("dispatched issue BlockedBy = %+v, want the resolved list with blocker 5", entry.Issue.BlockedBy)
		}
		if fake.blockedByCalls.Load() != 1 {
			t.Errorf("blocked_by calls = %d, want exactly 1 dispatch read", fake.blockedByCalls.Load())
		}
		mu.Lock()
		rendered := strings.Join(prompts, "\n")
		mu.Unlock()
		if !strings.Contains(rendered, "Blockers: 5") {
			t.Errorf("rendered prompt = %q, want the resolved blocker list rendered", rendered)
		}
	})

	t.Run("total zero dispatches with no read and an empty list", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{githubIssueJSONCounts(1, "backlog", 0, 0)},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestratorWithTemplate(t, srv, blockedByTemplate)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		entry := o.state.Running["1"]
		if entry == nil {
			t.Fatal("issue with total_blocked_by 0 was not dispatched")
		}
		if entry.Issue.BlockersUnresolved {
			t.Error("dispatched issue still reads unresolved, want resolved empty list")
		}
		if fake.blockedByCalls.Load() != 0 {
			t.Errorf("blocked_by calls = %d, want 0 for total 0", fake.blockedByCalls.Load())
		}
	})

	t.Run("held issue causes no prompt read", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{githubIssueJSONCounts(1, "backlog", 1, 2)},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestratorWithTemplate(t, srv, blockedByTemplate)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		held := o.state.Held["1"]
		if held == nil || held.Reason != SkipBlockedBy {
			t.Fatalf("Held[1] = %+v, want blocked_by", held)
		}
		if fake.blockedByCalls.Load() != 0 {
			t.Errorf("blocked_by calls = %d, want 0 for a held issue", fake.blockedByCalls.Load())
		}
	})

	t.Run("dispatch read failure holds only that candidate and later candidates dispatch", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{
				githubIssueJSONCounts(1, "backlog", 0, 2),
				githubIssueJSONCounts(2, "backlog", 0, 0),
			},
			blockedByStatus: map[string]int{"1": http.StatusForbidden},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, logs, _ := newGitHubBlockedByOrchestratorWithTemplate(t, srv, blockedByTemplate)
		spy := &spyMetrics{}
		o.metrics = spy
		o.once = newOnceState()
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if entry := o.state.Running["1"]; entry != nil {
			t.Fatal("issue whose dispatch-time read failed was dispatched")
		}
		held := o.state.Held["1"]
		if held == nil || held.Reason != SkipBlockersUnresolved {
			t.Fatalf("Held[1] = %+v, want blockers_unresolved", held)
		}
		if entry := o.state.Running["2"]; entry == nil {
			t.Fatal("later ready candidate was not dispatched in the same pass")
		}
		// The failed candidate's host is released; only the dispatched
		// candidate holds an assignment.
		pool := o.poolFor("")
		if _, acquired := pool.assignments["1"]; acquired {
			t.Error("host assignment for the failed candidate was not released")
		}
		if got := pool.Used(); got != 1 {
			t.Errorf("pool Used() = %d, want 1 (only the dispatched candidate)", got)
		}
		// The hold goes through the declined-decision path: the
		// candidate hold metric, the tick's blockers_unresolved count,
		// and the once-mode deferral to a later tick.
		spy.mu.Lock()
		holds := append([]string(nil), spy.candidateHolds...)
		spy.mu.Unlock()
		if len(holds) != 1 || holds[0] != string(SkipBlockersUnresolved) {
			t.Errorf("IncCandidateHolds reasons = %v, want one blockers_unresolved", holds)
		}
		if !strings.Contains(logs.String(), "blockers_unresolved=1") {
			t.Errorf("tick summary missing blockers_unresolved=1:\n%s", logs.String())
		}
		if kind, deferred := o.once.deferred["1"]; !deferred || kind != deferTick {
			t.Errorf("once deferred[1] = %v, %t, want a deferTick deferral", kind, deferred)
		}
	})
}

func TestGitHubBlockedBy_PositionThirtyFallbackFailureDoesNotStarveLaterCandidates(t *testing.T) {
	t.Parallel()

	issues := make([]string, 0, 36)
	for n := 1; n <= 36; n++ {
		issues = append(issues, fmt.Sprintf(`{"id":%d,"number":%d,"title":"Issue %d","body":null,"state":"open","html_url":"https://github.com/owner/repo/issues/%d","repository_url":"https://api.github.com/repos/owner/repo","labels":[{"name":"backlog"}],"assignees":[],"type":null,"pull_request":null,"created_at":"2026-01-01T00:00:%02dZ","updated_at":"2026-01-01T00:00:00Z"}`, n*100, n, n, n, n))
	}
	fake := &githubBlockerServer{
		issues:          issues,
		blockedByStatus: map[string]int{"30": http.StatusForbidden},
	}
	srv := fake.start(t)
	defer srv.Close()

	o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
	o.workflowManager.(*stubWorkflowManager).config.Agent.MaxConcurrentAgents = 50
	o.handleTick(context.Background())
	o.state.WorkerWg.Wait()

	if held := o.state.Held["30"]; held == nil || held.Reason != SkipBlockersIncomplete {
		t.Fatalf("Held[30] = %+v, want blockers_incomplete for the failed fallback read", held)
	}
	for n := 1; n <= 36; n++ {
		id := fmt.Sprintf("%d", n)
		if n == 30 {
			continue
		}
		if _, ok := o.state.Running[id]; !ok {
			t.Errorf("candidate %s behind the failing position was not dispatched in the same pass", id)
		}
	}
}

func githubIssueJSONCountsTitle(number int, title string, blockedBy, totalBlockedBy int) string {
	return fmt.Sprintf(`{"id":%d,"number":%d,"title":%q,"body":null,"state":"open","html_url":"https://github.com/owner/repo/issues/%d","repository_url":"https://api.github.com/repos/owner/repo","labels":[{"name":"backlog"}],"assignees":[],"type":null,"pull_request":null,"issue_dependencies_summary":{"blocked_by":%d,"total_blocked_by":%d},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`,
		number*100, number, title, number, blockedBy, totalBlockedBy)
}

func TestGitHubBlockedBy_PerRulePromptControlsDispatchRead(t *testing.T) {
	t.Parallel()

	fake := &githubBlockerServer{
		issues: []string{
			githubIssueJSONCountsTitle(1, "Alpha issue", 0, 1),
			githubIssueJSONCountsTitle(2, "Beta issue", 0, 1),
		},
		blockedBy: map[string]string{
			"1": `[` + githubBlockerJSON(5, "closed", "done") + `]`,
			"2": `[` + githubBlockerJSON(6, "closed", "done") + `]`,
		},
	}
	srv := fake.start(t)
	defer srv.Close()

	o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
	wm := o.workflowManager.(*stubWorkflowManager)
	wm.config.Dispatch = config.DispatchConfig{Rules: []config.DispatchRule{
		{Name: "alpha", Match: config.DispatchMatch{Title: []string{"Alpha"}}, Selection: config.DispatchSelection{TemplateID: "tmpl-alpha"}},
		{Name: "beta", Match: config.DispatchMatch{Title: []string{"Beta"}}, Selection: config.DispatchSelection{TemplateID: "tmpl-beta"}},
	}}
	wm.templateIndex = map[string]*prompt.Template{
		"tmpl-alpha": mustParseTemplate(t, `{{ range .issue.blocked_by }}{{ .identifier }}{{ end }}`),
		"tmpl-beta":  mustParseTemplate(t, `plain {{ .issue.title }}`),
	}

	o.handleTick(context.Background())
	o.state.WorkerWg.Wait()

	if o.state.Running["1"] == nil {
		t.Fatal("alpha issue was not dispatched")
	}
	if o.state.Running["2"] == nil {
		t.Fatal("beta issue was not dispatched")
	}
	if got := fake.blockedByCalls.Load(); got != 1 {
		t.Errorf("blocked_by calls = %d, want 1 (only the alpha rule's prompt uses the list)", got)
	}
	fake.blockedByMu.Lock()
	ids := append([]string(nil), fake.blockedByIDs...)
	fake.blockedByMu.Unlock()
	if len(ids) != 1 || ids[0] != "1" {
		t.Errorf("blocked_by read for issues %v, want only issue 1", ids)
	}
	if entry := o.state.Running["2"]; entry != nil && len(entry.Issue.BlockedBy) != 0 {
		t.Errorf("beta issue BlockedBy = %+v, want no dispatch read", entry.Issue.BlockedBy)
	}
}

func TestMakeWorkerFn_CapturedTemplateSurvivesReload(t *testing.T) {
	t.Parallel()

	fake := &githubBlockerServer{}
	srv := fake.start(t)
	defer srv.Close()

	o, _, _ := newGitHubBlockedByOrchestratorWithTemplate(t, srv, `OLD{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}`)

	var prompts []string
	var mu sync.Mutex
	o.agentAdapter = &mockAgentAdapter{runTurnFn: func(_ context.Context, sess domain.Session, params domain.RunTurnParams) (domain.TurnResult, error) {
		mu.Lock()
		prompts = append(prompts, params.Prompt)
		mu.Unlock()
		return domain.TurnResult{SessionID: sess.ID, ExitReason: domain.EventTurnCompleted}, nil
	}}

	issue := domain.Issue{
		ID: "1", Identifier: "1", Title: "T", State: "backlog",
		BlockersUnresolved: false,
		BlockedBy:          []domain.BlockerRef{{ID: "5", Identifier: "5", State: "done"}},
	}
	o.state.Running["1"] = &RunningEntry{Identifier: "1", Issue: issue}

	wm := o.workflowManager.(*stubWorkflowManager)
	captured := wm.PromptTemplateByID("")
	wfn := o.makeWorkerFn("", "", "", "mock", "", "", nil, captured, AttemptSettings{})

	// A reload between dispatch and worker start replaces the template
	// the manager serves; the worker must still render the captured one.
	wm.setTemplate(mustParseTemplate(t, `NEW{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}`))

	done := make(chan struct{})
	go func() {
		wfn(context.Background(), issue, nil)
		close(done)
	}()
	<-done

	mu.Lock()
	rendered := strings.Join(prompts, "\n")
	mu.Unlock()
	if !strings.Contains(rendered, "OLD 5") {
		t.Errorf("rendered prompt = %q, want the captured template's render of blocker 5", rendered)
	}
	if strings.Contains(rendered, "NEW") {
		t.Errorf("rendered prompt = %q, want no trace of the reloaded template", rendered)
	}
}

func TestGitHubBlockedBy_RetryLaneReadsBlockersOnce(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, reactionKind string, templateBody string) (*githubBlockerServer, *Orchestrator, []string, *sync.Mutex) {
		t.Helper()
		fake := &githubBlockerServer{
			issues: []string{githubIssueJSONCounts(1, "backlog", 0, 1)},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(5, "closed", "done") + `]`,
			},
		}
		srv := fake.start(t)
		t.Cleanup(srv.Close)

		o, _, adapter := newGitHubBlockedByOrchestratorWithTemplate(t, srv, templateBody)
		var prompts []string
		var mu sync.Mutex
		capturing := &mockAgentAdapter{runTurnFn: func(_ context.Context, sess domain.Session, params domain.RunTurnParams) (domain.TurnResult, error) {
			mu.Lock()
			prompts = append(prompts, params.Prompt)
			mu.Unlock()
			return domain.TurnResult{SessionID: sess.ID, ExitReason: domain.EventTurnCompleted}, nil
		}}
		o.agentAdapter = capturing
		o.agentAdapterByKind = func(string) (domain.AgentAdapter, error) { return capturing, nil }

		entry := &RetryEntry{IssueID: "1", Identifier: "1", Attempt: 1, AgentKind: "mock", ReactionKind: reactionKind}
		if reactionKind != "" {
			entry.ContinuationContext = map[string]any{reactionKind: map[string]any{"ref": "main"}}
		}
		o.state.RetryAttempts["1"] = entry
		o.state.Claimed["1"] = struct{}{}

		cfg := o.workflowManager.Config()
		HandleRetryTimer(o.state, "1", HandleRetryTimerParams{
			Store:          &stubStore{},
			TrackerAdapter: adapter,
			ActiveStates:   []string{"backlog", "in-progress"},
			TerminalStates: []string{"done"},
			Dispatch:       cfg.Dispatch,
			MakeWorkerFn: func(resumeSessionID, sshHost, ruleName, agentKind, templateID, reaction string, adapter domain.AgentAdapter, settings AttemptSettings) WorkerFunc {
				return o.makeWorkerFn(resumeSessionID, sshHost, ruleName, agentKind, templateID, reaction, adapter, nil, settings)
			},
			AgentAdapterByKind: func(kind string) (domain.AgentAdapter, error) { return o.agentAdapterByKind(kind) },
			ResolveAttemptSettings: func(sel DispatchResolution) AttemptSettings {
				return o.resolveAttemptSettings(cfg, sel)
			},
			OnRetryFire:      func(string) {},
			Ctx:              context.Background(),
			Logger:           o.logger,
			DefaultAgentKind: "mock",
			HostPool:         o.hostPool,
			WorkflowFile:     o.workflowFile(),
		})
		o.state.WorkerWg.Wait()
		return fake, o, prompts, &mu
	}

	t.Run("plain retry renders blockers from the re-read", func(t *testing.T) {
		t.Parallel()
		fake, o, prompts, mu := run(t, "", `Blockers:{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}`)
		if o.state.Running["1"] == nil {
			t.Fatal("retried issue was not dispatched")
		}
		if got := fake.blockedByCalls.Load(); got != 1 {
			t.Errorf("blocked_by calls = %d, want exactly 1 from the retry re-read and none at dispatch", got)
		}
		mu.Lock()
		rendered := strings.Join(prompts, "\n")
		mu.Unlock()
		if !strings.Contains(rendered, "Blockers: 5") {
			t.Errorf("rendered prompt = %q, want blocker 5 from the re-read", rendered)
		}
	})

	t.Run("reaction retry renders blockers from the re-read", func(t *testing.T) {
		t.Parallel()
		fake, o, prompts, mu := run(t, "ci_failure", `{{ if .ci_failure }}Blockers:{{ range .issue.blocked_by }} {{ .identifier }}{{ end }}{{ else }}plain{{ end }}`)
		if o.state.Running["1"] == nil {
			t.Fatal("retried issue was not dispatched")
		}
		if got := fake.blockedByCalls.Load(); got != 1 {
			t.Errorf("blocked_by calls = %d, want exactly 1 from the retry re-read and none at dispatch", got)
		}
		mu.Lock()
		rendered := strings.Join(prompts, "\n")
		mu.Unlock()
		if !strings.Contains(rendered, "Blockers: 5") {
			t.Errorf("rendered prompt = %q, want blocker 5 from the re-read", rendered)
		}
	})
}

func enableLogBlockerDetails(t *testing.T, o *Orchestrator) {
	t.Helper()
	wm := o.workflowManager.(*stubWorkflowManager)
	cfg := wm.Config()
	cfg.Tracker.LogBlockerDetails = true
	wm.setConfig(cfg)
}

func blockedByReadIDs(fake *githubBlockerServer) []string {
	fake.blockedByMu.Lock()
	defer fake.blockedByMu.Unlock()
	return append([]string(nil), fake.blockedByIDs...)
}

func TestGitHubBlockedBy_LogBlockerDetails(t *testing.T) {
	t.Parallel()

	t.Run("fills held blockers before publication, logs each and suppresses the count debug line", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{githubIssueJSONCounts(1, "backlog", 2, 2)},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(5, "closed", "done") + `,` + githubBlockerJSON(6, "open", "in-progress") + `,` + githubBlockerJSON(7, "open", "backlog") + `]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, logs, _ := newGitHubBlockedByOrchestrator(t, srv)
		spy := &spyMetrics{}
		o.metrics = spy
		enableLogBlockerDetails(t, o)

		var publishedDuringRead atomic.Bool
		fake.setOnBlockedBy(func(id string) {
			if _, held := o.state.Held[id]; held {
				publishedDuringRead.Store(true)
			}
		})

		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if publishedDuringRead.Load() {
			t.Error("the held entry was published while its diagnostics read was running, want the fill to land before state.Held is replaced")
		}
		held := o.state.Held["1"]
		if held == nil || held.Reason != SkipBlockedBy {
			t.Fatalf("Held[1] = %+v, want blocked_by", held)
		}
		if len(held.Blockers) != 2 || held.Blockers[0].Identifier != "6" || held.Blockers[1].Identifier != "7" {
			t.Errorf("Held[1].Blockers = %+v, want the non-terminal blockers 6 and 7", held.Blockers)
		}
		if held.BlockerCount == nil || *held.BlockerCount != 2 {
			t.Errorf("Held[1].BlockerCount = %v, want 2", held.BlockerCount)
		}
		snap := RuntimeSnapshot(o.state, time.Now())
		if len(snap.Held) != 1 || len(snap.Held[0].Hold.Blockers) != 2 {
			t.Fatalf("snapshot held = %+v, want one row with the two filled blockers", snap.Held)
		}
		if snap.Held[0].Hold.BlockerCount == nil || *snap.Held[0].Hold.BlockerCount != 2 {
			t.Errorf("snapshot blocker_count = %v, want 2", snap.Held[0].Hold.BlockerCount)
		}
		if ids := blockedByReadIDs(fake); len(ids) != 1 || ids[0] != "1" {
			t.Errorf("blocked_by read ids = %v, want [1]", ids)
		}
		out := logs.String()
		if strings.Contains(out, "blocker_count=") {
			t.Errorf("count-only Debug line was not suppressed at recording time:\n%s", out)
		}
		if !strings.Contains(out, "blocker_identifier=6") || !strings.Contains(out, "blocker_identifier=7") {
			t.Errorf("logs missing one Debug line per filled blocker:\n%s", out)
		}
		if strings.Contains(out, "blocker_identifier=5") {
			t.Errorf("logs name the terminal blocker 5, want only non-terminal names:\n%s", out)
		}
		spy.mu.Lock()
		holds := append([]string(nil), spy.candidateHolds...)
		spy.mu.Unlock()
		if len(holds) != 1 || holds[0] != string(SkipBlockedBy) {
			t.Errorf("IncCandidateHolds reasons = %v, want one blocked_by despite the suppressed Debug line", holds)
		}
	})

	t.Run("capacity-held candidates are not read", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{
				githubIssueJSONCounts(1, "backlog", 1, 1),
				githubIssueJSONCounts(2, "backlog", 0, 0),
				githubIssueJSONCounts(3, "backlog", 1, 1),
			},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(6, "open", "in-progress") + `]`,
				"3": `[` + githubBlockerJSON(8, "open", "in-progress") + `]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
		o.workflowManager.(*stubWorkflowManager).config.Agent.MaxConcurrentAgents = 1
		enableLogBlockerDetails(t, o)

		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if ids := blockedByReadIDs(fake); len(ids) != 1 || ids[0] != "1" {
			t.Errorf("blocked_by read ids = %v, want only [1]: the capacity-held candidate 3 must not be read", ids)
		}
		held := o.state.Held["1"]
		if held == nil || len(held.Blockers) != 1 || held.Blockers[0].Identifier != "6" {
			t.Errorf("Held[1] = %+v, want blocked_by filled with blocker 6", held)
		}
		if held3 := o.state.Held["3"]; held3 == nil || held3.Reason != SkipAgentSlotsFull {
			t.Errorf("Held[3] = %+v, want agent_slots_full", held3)
		}
		if o.state.Running["2"] == nil {
			t.Fatal("ready candidate 2 was not dispatched to fill the single slot")
		}
	})

	t.Run("failed read leaves the count-only hold and does not affect other issues", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{
				githubIssueJSONCounts(1, "backlog", 1, 1),
				githubIssueJSONCounts(2, "backlog", 1, 1),
			},
			blockedBy: map[string]string{
				"2": `[` + githubBlockerJSON(6, "open", "in-progress") + `]`,
			},
			blockedByStatus: map[string]int{"1": http.StatusInternalServerError},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, logs, _ := newGitHubBlockedByOrchestrator(t, srv)
		enableLogBlockerDetails(t, o)

		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		held1 := o.state.Held["1"]
		if held1 == nil || held1.Reason != SkipBlockedBy {
			t.Fatalf("Held[1] = %+v, want blocked_by kept after the failed read", held1)
		}
		if held1.Blockers == nil || len(held1.Blockers) != 0 {
			t.Errorf("Held[1].Blockers = %+v, want the unchanged empty count-only list", held1.Blockers)
		}
		if held1.BlockerCount == nil || *held1.BlockerCount != 1 {
			t.Errorf("Held[1].BlockerCount = %v, want 1", held1.BlockerCount)
		}
		held2 := o.state.Held["2"]
		if held2 == nil || len(held2.Blockers) != 1 || held2.Blockers[0].Identifier != "6" {
			t.Errorf("Held[2] = %+v, want blocked_by filled with blocker 6", held2)
		}
		if ids := blockedByReadIDs(fake); len(ids) != 2 || ids[0] != "1" || ids[1] != "2" {
			t.Errorf("blocked_by read ids = %v, want serial [1 2]", ids)
		}
		out := logs.String()
		if got := strings.Count(out, "blocker diagnostics read failed"); got != 1 {
			t.Errorf("diagnostics Warn lines = %d, want 1:\n%s", got, out)
		}
		if strings.Contains(out, "blocker_count=") {
			t.Errorf("the suppressed count Debug line was emitted retroactively:\n%s", out)
		}
	})

	t.Run("rate-limit stop ends the phase", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{
				githubIssueJSONCounts(1, "backlog", 1, 1),
				githubIssueJSONCounts(2, "backlog", 1, 1),
			},
			blockedBy: map[string]string{
				"2": `[` + githubBlockerJSON(6, "open", "in-progress") + `]`,
			},
			blockedByStatus: map[string]int{"1": http.StatusTooManyRequests},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
		enableLogBlockerDetails(t, o)

		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if ids := blockedByReadIDs(fake); len(ids) != 1 || ids[0] != "1" {
			t.Errorf("blocked_by read ids = %v, want only [1]: a rate-limit stop ends the phase", ids)
		}
		for _, id := range []string{"1", "2"} {
			held := o.state.Held[id]
			if held == nil || held.Reason != SkipBlockedBy || len(held.Blockers) != 0 {
				t.Errorf("Held[%s] = %+v, want a count-only blocked_by hold", id, held)
			}
		}
	})

	t.Run("cancelled tick stops the phase", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{
				githubIssueJSONCounts(1, "backlog", 1, 1),
				githubIssueJSONCounts(2, "backlog", 1, 1),
			},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(6, "open", "in-progress") + `]`,
				"2": `[` + githubBlockerJSON(7, "open", "in-progress") + `]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestrator(t, srv)
		enableLogBlockerDetails(t, o)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fake.setOnBlockedBy(func(string) { cancel() })

		o.handleTick(ctx)
		o.state.WorkerWg.Wait()

		if ids := blockedByReadIDs(fake); len(ids) != 1 || ids[0] != "1" {
			t.Errorf("blocked_by read ids = %v, want only [1]: a cancelled tick stops the phase", ids)
		}
	})

	t.Run("all-terminal read keeps the count-only hold", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{githubIssueJSONCounts(1, "backlog", 1, 1)},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(5, "closed", "done") + `]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, logs, _ := newGitHubBlockedByOrchestrator(t, srv)
		enableLogBlockerDetails(t, o)

		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if got := fake.blockedByCalls.Load(); got != 1 {
			t.Errorf("blocked_by calls = %d, want 1 diagnostics read", got)
		}
		held := o.state.Held["1"]
		if held == nil || held.Reason != SkipBlockedBy {
			t.Fatalf("Held[1] = %+v, want blocked_by", held)
		}
		if held.Blockers == nil || len(held.Blockers) != 0 {
			t.Errorf("Held[1].Blockers = %+v, want an empty list after the all-terminal read", held.Blockers)
		}
		if held.BlockerCount == nil || *held.BlockerCount != 1 {
			t.Errorf("Held[1].BlockerCount = %v, want 1 kept", held.BlockerCount)
		}
		if strings.Contains(logs.String(), "blocker_identifier=") {
			t.Errorf("logs name a terminal blocker:\n%s", logs.String())
		}
	})

	t.Run("reload applies the switch on the next poll", func(t *testing.T) {
		t.Parallel()

		fake := &githubBlockerServer{
			issues: []string{githubIssueJSONCounts(1, "backlog", 1, 1)},
			blockedBy: map[string]string{
				"1": `[` + githubBlockerJSON(6, "open", "in-progress") + `]`,
			},
		}
		srv := fake.start(t)
		defer srv.Close()

		o, _, _ := newGitHubBlockedByOrchestrator(t, srv)

		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()
		if got := fake.blockedByCalls.Load(); got != 0 {
			t.Fatalf("blocked_by calls with the switch off = %d, want 0", got)
		}
		if held := o.state.Held["1"]; held == nil || len(held.Blockers) != 0 {
			t.Fatalf("Held[1] with the switch off = %+v, want a count-only hold", held)
		}

		enableLogBlockerDetails(t, o)
		o.handleTick(context.Background())
		o.state.WorkerWg.Wait()

		if got := fake.blockedByCalls.Load(); got != 1 {
			t.Fatalf("blocked_by calls after the reload flipped the switch = %d, want 1", got)
		}
		held := o.state.Held["1"]
		if held == nil || len(held.Blockers) != 1 || held.Blockers[0].Identifier != "6" {
			t.Errorf("Held[1] after the reload = %+v, want blocked_by filled with blocker 6", held)
		}
	})
}
