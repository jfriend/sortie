package orchestrator

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
)

func TestNamedPoolsDispatchIndependently(t *testing.T) {
	t.Parallel()

	raw := map[string]any{
		"agent": map[string]any{"kind": "kind-a", "command": "a-cmd"},
		"worker": map[string]any{
			"pools": map[string]any{
				"local": map[string]any{"local": true},
				"macos": map[string]any{
					"ssh_hosts":               []any{"mac-build-1"},
					"max_concurrent_per_host": 1,
				},
				"linux": map[string]any{
					"ssh_hosts":               []any{"linux-build-1"},
					"max_concurrent_per_host": 1,
				},
			},
		},
		"dispatch": map[string]any{"rules": []any{
			map[string]any{"name": "app-build", "match": map[string]any{"labels": []any{"macos"}}, "agent": "kind-a", "worker_pool": "macos"},
			map[string]any{"name": "engine", "match": map[string]any{"labels": []any{"local"}}, "agent": "kind-a", "worker_pool": "local"},
			map[string]any{"name": "kernel", "match": map[string]any{"labels": []any{"linux"}}, "agent": "kind-a", "worker_pool": "linux"},
		}},
	}
	h := newRunHarness(t, runConfig(t, raw), "kind-a")
	h.tracker.candidates = []domain.Issue{
		candidate("mac-1", "M-1", "macos"),
		candidate("loc-1", "L-1", "local"),
		candidate("lin-1", "K-1", "linux"),
	}
	h.build()
	h.o.applyWorkerConfig(h.wm.Config())
	if _, ok := h.o.pools.For("macos").AcquireHost("already", ""); !ok {
		t.Fatal("AcquireHost() on an empty macos pool = false, want true")
	}

	h.o.handleTick(context.Background())

	requireHeld(t, h, "mac-1", SkipSSHHostsFull)
	if _, running := h.state.Running["loc-1"]; !running {
		t.Fatal("Running[loc-1] absent, want the local pool to dispatch while macos is full")
	}
	if _, running := h.state.Running["lin-1"]; !running {
		t.Fatal("Running[lin-1] absent, want the linux pool to dispatch while macos is full")
	}
	sessions := h.waitForSessions(2)
	got := map[string]string{}
	for _, params := range sessions["kind-a"] {
		got[filepath.Base(params.WorkspacePath)] = params.SSHHost
	}
	if got["L-1"] != "" || got["K-1"] != "linux-build-1" {
		t.Errorf("session hosts = %v, want L-1 local and K-1 on linux-build-1", got)
	}
	if h.o.pools.For("local").Used() != 1 || h.o.pools.For("linux").Used() != 1 || h.o.pools.For("macos").Used() != 1 {
		t.Errorf("used local %d linux %d macos %d, want 1 1 1", h.o.pools.For("local").Used(), h.o.pools.For("linux").Used(), h.o.pools.For("macos").Used())
	}

	h.o.updateGauges(h.state.Running["lin-1"].StartedAt)
	accounts := h.state.WorkerPools
	if len(accounts) != 4 {
		t.Fatalf("WorkerPools = %+v, want default plus three named pools", accounts)
	}
}

func TestNamedPoolsKeepTheGlobalSlotLimit(t *testing.T) {
	t.Parallel()

	raw := map[string]any{
		"agent": map[string]any{"kind": "kind-a", "command": "a-cmd", "max_concurrent_agents": 1},
		"worker": map[string]any{"pools": map[string]any{
			"local": map[string]any{"local": true},
			"macos": map[string]any{"ssh_hosts": []any{"mac-build-1"}},
		}},
		"dispatch": map[string]any{"rules": []any{
			map[string]any{"name": "engine", "match": map[string]any{"labels": []any{"local"}}, "agent": "kind-a", "worker_pool": "local"},
			map[string]any{"name": "app-build", "match": map[string]any{"labels": []any{"macos"}}, "agent": "kind-a", "worker_pool": "macos"},
		}},
	}
	h := newRunHarness(t, runConfig(t, raw), "kind-a")
	h.tracker.candidates = []domain.Issue{candidate("loc-1", "L-1", "local"), candidate("mac-1", "M-1", "macos")}
	h.build()

	h.o.handleTick(context.Background())

	if len(h.state.Running) != 1 {
		t.Fatalf("Running = %d, want 1 under the global slot limit", len(h.state.Running))
	}
	requireHeld(t, h, secondIssue(h), SkipAgentSlotsFull)
}

func secondIssue(h *runHarness) string {
	for _, id := range []string{"loc-1", "mac-1"} {
		if _, running := h.state.Running[id]; !running {
			return id
		}
	}
	return ""
}

func TestHandleRetryTimer_AcquiresThePoolInForce(t *testing.T) {
	t.Parallel()

	const id = "ISS-POOL"
	mac := NewHostPool([]string{"mac-1"}, 1)
	local := NewHostPool(nil, 0)
	dispatch := config.DispatchConfig{Rules: []config.DispatchRule{
		{Name: "app", WorkerPool: "local", Selection: config.DispatchSelection{AgentKind: "mock"}},
	}}
	store := &mockRetryStore{}
	tracker := &mockRetryTracker{fetchedIssue: candidateIssue(id, id, "To Do")}
	state := retryState(t, id, id, 1)
	state.RetryAttempts[id].AgentKind = "mock"
	state.RetryAttempts[id].RuleName = "app"
	state.RetryAttempts[id].LastSSHHost = "mac-1"

	params := defaultRetryParams(t, store, tracker)
	params.DefaultAgentKind = "mock"
	params.Dispatch = dispatch
	params.HostPool = mac
	params.HostPoolFor = func(name string) *HostPool {
		if name == "local" {
			return local
		}
		return mac
	}
	params.ResolveSelection = func(frozen DispatchResolution, issue domain.Issue) DispatchResolution {
		selection, _ := retrySelection(config.ServiceConfig{
			Agent:    config.AgentConfig{Kind: "mock"},
			Dispatch: dispatch,
		}, func(id string) bool { return id == "" }, frozen, issue, HopRoute{})
		return selection
	}
	var host string
	params.MakeWorkerFn = func(_, sshHost, _, _, _, _ string, _ domain.AgentAdapter, _ AttemptSettings) WorkerFunc {
		host = sshHost
		return func(context.Context, domain.Issue, *int) {}
	}

	HandleRetryTimer(state, id, params)

	if host != "" {
		t.Errorf("ssh host = %q, want empty: the rule's pool is local", host)
	}
	if local.Used() != 1 || mac.Used() != 0 || mac.HostFor(id) != "" {
		t.Errorf("local used %d, mac used %d host %q, want the local pool to hold the retry", local.Used(), mac.Used(), mac.HostFor(id))
	}
}

func TestHandleWorkerExit_ReleasesNamedPool(t *testing.T) {
	t.Parallel()

	pools := NewHostPools(NewHostPool(nil, 0))
	pools.ApplyNamed([]config.WorkerPool{{Name: "macos", SSHHosts: []string{"mac-1"}, MaxPerHost: 1}})
	if _, ok := pools.For("macos").AcquireHost("ISSUE-SSH", ""); !ok {
		t.Fatal("AcquireHost() = false, want true")
	}

	store := &mockExitStore{}
	state := exitState(t, "ISSUE-SSH", nil)
	params := defaultExitParams(t, store)
	params.HostPools = pools

	HandleWorkerExit(state, WorkerResult{
		IssueID:       "ISSUE-SSH",
		Identifier:    "ISSUE-SSH",
		ExitKind:      WorkerExitNormal,
		SSHHost:       "mac-1",
		AgentAdapter:  "mock",
		WorkspacePath: "/tmp/ws",
	}, params)

	if pools.For("macos").Used() != 0 || pools.HostUsage()["mac-1"] != 0 {
		t.Errorf("macos used %d host usage %d, want both 0", pools.For("macos").Used(), pools.HostUsage()["mac-1"])
	}
}

func TestUpdateGauges_NamedPoolHosts(t *testing.T) {
	t.Parallel()

	spy := &spyMetrics{}
	def := NewHostPool([]string{"shared"}, 2)
	def.AcquireHost("iss-1", "shared")
	pools := NewHostPools(def)
	pools.ApplyNamed([]config.WorkerPool{{Name: "macos", SSHHosts: []string{"shared", "mac-1"}, MaxPerHost: 2}})
	pools.For("macos").AcquireHost("iss-2", "shared")
	pools.For("macos").AcquireHost("iss-3", "mac-1")

	state := NewState(5000, 4, 0, nil, AgentTotals{})
	o := &Orchestrator{state: state, metrics: spy, hostPool: def, pools: pools}
	o.updateGauges(time.Now())

	usage := map[string]int{}
	for _, call := range spy.sshHostUsage {
		usage[call.host] = call.count
	}
	if usage["shared"] != 2 || usage["mac-1"] != 1 {
		t.Errorf("SetSSHHostUsage = %v, want shared 2 (sum of both pools) and mac-1 1", usage)
	}
	if len(state.WorkerPools) != 2 || state.WorkerPools[1].Name != "macos" {
		t.Errorf("WorkerPools = %+v, want default and macos", state.WorkerPools)
	}
}

func TestResolveRuleCarriesThePool(t *testing.T) {
	t.Parallel()

	dispatch := config.DispatchConfig{Rules: []config.DispatchRule{
		{Name: "engine", Match: config.DispatchMatch{Labels: []string{"app"}}, WorkerPool: "local", Selection: config.DispatchSelection{AgentKind: "kind-a"}},
		{Name: "build", Stage: "stage:build", WorkerPool: "macos", Selection: config.DispatchSelection{AgentKind: "kind-a"}},
	}}
	got := ResolveRule(issueWithLabels("app"), dispatch, HopRoute{}, "kind-a", "")
	if got.RuleName != "engine" || got.WorkerPool != "local" {
		t.Fatalf("ResolveRule() = %+v, want engine on local", got)
	}
	hopped := ResolveRule(issueWithLabels("stage:build"), dispatch, HopRoute{TargetRule: "build", TargetLabel: "stage:build"}, "kind-a", "")
	if hopped.RuleName != "build" || hopped.WorkerPool != "macos" {
		t.Fatalf("ResolveRule() after a hop = %+v, want build on macos", hopped)
	}

	cfg := config.ServiceConfig{Agent: config.AgentConfig{Kind: "kind-a"}, Dispatch: dispatch}
	frozen := DispatchResolution{AgentKind: "kind-a", RuleName: "engine", WorkerPool: "stale"}
	kept, fresh := retrySelection(cfg, func(id string) bool { return id == "" }, frozen, issueWithLabels("other"), HopRoute{})
	if fresh || kept.WorkerPool != "local" || kept.RuleName != "engine" {
		t.Fatalf("retrySelection() = %+v fresh %v, want the pool the rule carries now", kept, fresh)
	}
}

func TestShapeWorkerPools(t *testing.T) {
	t.Parallel()

	cfg := convertedConfig(t, map[string]any{
		"worker": map[string]any{"pools": map[string]any{
			"local": map[string]any{"local": true},
			"macos": map[string]any{"ssh_hosts": []any{"mac-1", "mac-1"}, "max_concurrent_per_host": 2},
		}},
	})
	shaped := (&Orchestrator{}).shapeWorker(cfg)
	if len(shaped.Pools) != 2 || shaped.Pools[0].Name != "local" || !shaped.Pools[0].Local || shaped.Pools[1].Name != "macos" || shaped.Pools[1].Local {
		t.Fatalf("Pools = %+v, want local then macos", shaped.Pools)
	}
	if len(shaped.Pools[1].SSHHosts) != 1 || shaped.Pools[1].SSHHosts[0] != "mac-1" || shaped.Pools[1].MaxConcurrentPerHost == nil || *shaped.Pools[1].MaxConcurrentPerHost != 2 {
		t.Errorf("macos shape = %+v, want one host and a cap of 2", shaped.Pools[1])
	}
}
