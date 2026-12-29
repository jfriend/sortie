package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/readiness"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/waittest"
)

func TestOverlayRefineSettingsClaudeIsReadOnly(t *testing.T) {
	t.Parallel()

	// A lane that runs with bypassPermissions, an operator MCP config, and a
	// wide allow list, as a typical coding lane does.
	base := AttemptSettings{Settings: config.AgentSettings{Passthrough: map[string]any{
		"permission_mode":  "bypassPermissions",
		"model":            "sonnet",
		"mcp_config":       "/etc/sortie/tools.json",
		"allowed_tools":    "Bash Edit Write",
		"disallowed_tools": "Bash(gh pr merge:*)",
		"tools":            "Bash,Edit,Write",
		"max_turns":        60,
	}}}
	got := overlayRefineSettings(base, config.RefineAgentConfig{Kind: "claude-code", Model: "strong-model", MaxTurns: 25, MaxCostUSD: 4}).Settings.Passthrough

	if got["tools"] != "Read,Grep,Glob" {
		t.Errorf("tools = %v, want exactly Read,Grep,Glob", got["tools"])
	}
	if got["strict_mcp_config"] != true {
		t.Errorf("strict_mcp_config = %v, want true", got["strict_mcp_config"])
	}
	if _, ok := got["mcp_config"]; ok {
		t.Error("operator mcp_config survived into the refinement session")
	}
	if got["allowed_tools"] != "Read Grep Glob" {
		t.Errorf("allowed_tools = %v", got["allowed_tools"])
	}
	denied := strings.Fields(got["disallowed_tools"].(string))
	for _, tool := range []string{"Bash", "BashOutput", "KillShell", "Write", "Edit", "MultiEdit", "NotebookEdit", "TodoWrite", "Task", "Agent", "WebFetch", "WebSearch", "SlashCommand"} {
		if !contains(denied, tool) {
			t.Errorf("disallowed_tools missing %q: %v", tool, denied)
		}
	}
	for _, tool := range []string{"Read", "Grep", "Glob"} {
		if contains(denied, tool) {
			t.Errorf("disallowed_tools denies the read tool %q", tool)
		}
	}
	// The overlay's own limits and model still apply.
	if got["model"] != "strong-model" || got["max_turns"] != 25 || got["max_budget_usd"] != 4.0 {
		t.Errorf("model/turns/budget = %v/%v/%v", got["model"], got["max_turns"], got["max_budget_usd"])
	}
	// The lane's own map is not edited.
	if base.Settings.Passthrough["tools"] != "Bash,Edit,Write" || base.Settings.Passthrough["mcp_config"] == nil {
		t.Errorf("overlay mutated the lane settings: %v", base.Settings.Passthrough)
	}
}

func TestOverlayRefineSettingsACPStaysDenyAll(t *testing.T) {
	t.Parallel()

	got := overlayRefineSettings(AttemptSettings{}, config.RefineAgentConfig{Kind: "agent-client-protocol"}).Settings.Passthrough
	if got["permissions"] != "deny-all" {
		t.Errorf("permissions = %v, want deny-all", got["permissions"])
	}
	if _, ok := got["tools"]; ok {
		t.Error("claude tool policy leaked onto the ACP kind")
	}
}

func TestOverlayRefineSettingsForwardsArgs(t *testing.T) {
	t.Parallel()

	base := AttemptSettings{Settings: config.AgentSettings{Passthrough: map[string]any{
		"args": []any{"--from-lane"},
	}}}
	replaced := overlayRefineSettings(base, config.RefineAgentConfig{Kind: "claude-code", Args: []string{"--deny-tool", "shell"}}).Settings.Passthrough
	args, ok := replaced["args"].([]any)
	if !ok || len(args) != 2 || args[0] != "--deny-tool" || args[1] != "shell" {
		t.Fatalf("args = %#v, want the configured list as []any", replaced["args"])
	}
	if got := base.Settings.Passthrough["args"].([]any); len(got) != 1 || got[0] != "--from-lane" {
		t.Fatalf("overlay mutated the lane args: %#v", base.Settings.Passthrough["args"])
	}

	kept := overlayRefineSettings(base, config.RefineAgentConfig{Kind: "claude-code"}).Settings.Passthrough
	if got := kept["args"].([]any); len(got) != 1 || got[0] != "--from-lane" {
		t.Fatalf("absent args = %#v, want the inherited list", kept["args"])
	}

	cleared := overlayRefineSettings(base, config.RefineAgentConfig{Kind: "claude-code", Args: []string{}}).Settings.Passthrough
	if got, ok := cleared["args"].([]any); !ok || len(got) != 0 {
		t.Fatalf("empty args = %#v, want an empty []any", cleared["args"])
	}
}

func TestOverlayRefineSettingsACPConfirmsModelWithoutRewritingArgs(t *testing.T) {
	t.Parallel()

	base := AttemptSettings{Settings: config.AgentSettings{
		Model: "lane-model",
		Passthrough: map[string]any{
			"model":       "lane-model",
			"args":        []any{"--from-lane"},
			"effort":      "high",
			"permissions": "approve-all",
			"mcp_config":  "/etc/sortie/tools.json",
		},
	}}
	gotSettings := overlayRefineSettings(base, config.RefineAgentConfig{
		Kind:       "agent-client-protocol",
		Model:      "refine-model",
		Args:       []string{"--deny-tool", "shell"},
		MaxTurns:   8,
		MaxCostUSD: 1,
	})
	got := gotSettings.Settings.Passthrough
	if got["model"] != "refine-model" || gotSettings.Settings.Model != "refine-model" {
		t.Fatalf("model = passthrough %v settings %q, want refine-model on both", got["model"], gotSettings.Settings.Model)
	}
	args, ok := got["args"].([]any)
	if !ok || len(args) != 2 || args[0] != "--deny-tool" || args[1] != "shell" {
		t.Fatalf("args = %#v, want the configured launch list and not the model", got["args"])
	}
	for _, arg := range args {
		if arg == "refine-model" {
			t.Fatal("model was copied into args; the protocol confirms model on its own")
		}
	}
	if got["permissions"] != "deny-all" {
		t.Errorf("permissions = %v, want deny-all", got["permissions"])
	}
	if _, ok := got["mcp_config"]; ok {
		t.Error("operator mcp_config survived onto the ACP refinement session")
	}
	if _, ok := got["tools"]; ok {
		t.Error("claude tool policy leaked onto the ACP kind")
	}
	if got["effort"] != "high" {
		t.Errorf("effort = %v, want the inherited level", got["effort"])
	}
	if base.Settings.Passthrough["model"] != "lane-model" || base.Settings.Model != "lane-model" {
		t.Fatalf("overlay mutated the lane model: %#v", base.Settings)
	}
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}

// refineProbe is what the refinement session's start saw.
type refineProbe struct {
	mu          sync.Mutex
	workspace   string
	mcpConfig   string
	files       map[string]string
	hadCheckout bool
	started     int
}

func (p *refineProbe) capture(params domain.StartSessionParams) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.started++
	p.workspace = params.WorkspacePath
	p.mcpConfig = params.MCPConfigPath
	p.files = map[string]string{}
	for _, name := range []string{"README.md", "env.txt", filepath.Join("internal", "pkg", "pkg.go")} {
		if b, err := os.ReadFile(filepath.Join(params.WorkspacePath, name)); err == nil {
			p.files[name] = string(b)
		}
	}
	entries, _ := os.ReadDir(params.WorkspacePath)
	p.hadCheckout = len(entries) > 0
}

const checkoutHook = "mkdir -p internal/pkg && echo 'package pkg' > internal/pkg/pkg.go && echo readme > README.md\nprintf '%s|%s' \"$SORTIE_REFINE\" \"$SORTIE_ISSUE_IDENTIFIER\" > env.txt\n"

func gateWithCheckout(on bool) config.ReadinessGate {
	gate := armedGate()
	gate.RefineCheckout = on
	return gate
}

func TestRefinementSessionGetsACheckoutFromAfterCreate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	env := newGateEnvWith(t, gateWithCheckout(true),
		&scriptScorer{verdicts: scriptVerdicts("not_ready", "ready", "ready")},
		config.HooksConfig{AfterCreate: checkoutHook, BeforeRun: "touch before_run_ran", TimeoutMS: 10000},
		filepath.Join(t.TempDir(), "WORKFLOW.md"))
	probe := &refineProbe{}
	env.refine.startSessionFn = func(_ context.Context, params domain.StartSessionParams) (domain.Session, error) {
		probe.capture(params)
		return domain.Session{ID: "sess-refine"}, nil
	}
	root := env.root

	env.tick(t)
	env.finish(t)

	probe.mu.Lock()
	defer probe.mu.Unlock()
	if probe.started != 1 {
		t.Fatalf("refinement sessions started = %d, want 1", probe.started)
	}
	if !strings.Contains(filepath.ToSlash(probe.workspace), "/.refine/DSH-1-") {
		t.Errorf("session workspace = %q, want a .refine scratch directory", probe.workspace)
	}
	if probe.files["internal/pkg/pkg.go"] != "package pkg\n" || probe.files["README.md"] != "readme\n" {
		t.Errorf("checkout files = %v", probe.files)
	}
	if probe.files["env.txt"] != "1|DSH-1" {
		t.Errorf("hook env = %q, want 1|DSH-1", probe.files["env.txt"])
	}
	if probe.mcpConfig != "" {
		t.Errorf("refinement session was handed MCP config %q, want none", probe.mcpConfig)
	}
	// Nothing outlives the session, and the coding workspace was never touched.
	if _, err := os.Stat(probe.workspace); !os.IsNotExist(err) {
		t.Errorf("scratch checkout still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "DSH-1")); !os.IsNotExist(err) {
		t.Errorf("per-issue workspace was created by refinement: %v", err)
	}
}

func TestRefinementSessionWithoutCheckoutStillRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	tests := []struct {
		name  string
		gate  config.ReadinessGate
		hooks config.HooksConfig
	}{
		{"disabled", gateWithCheckout(false), config.HooksConfig{AfterCreate: checkoutHook, TimeoutMS: 10000}},
		{"no after_create hook", gateWithCheckout(true), config.HooksConfig{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newGateEnvWith(t, tt.gate, &scriptScorer{verdicts: scriptVerdicts("not_ready", "ready", "ready")}, tt.hooks, "")
			probe := &refineProbe{}
			env.refine.startSessionFn = func(_ context.Context, params domain.StartSessionParams) (domain.Session, error) {
				probe.capture(params)
				return domain.Session{ID: "sess-refine"}, nil
			}
			env.tick(t)
			env.finish(t)
			probe.mu.Lock()
			defer probe.mu.Unlock()
			if probe.started != 1 {
				t.Fatalf("sessions started = %d, want 1: a disabled checkout or a missing hook keeps the session running", probe.started)
			}
			if probe.hadCheckout || len(probe.files) != 0 {
				t.Errorf("session saw files %v, want an empty directory", probe.files)
			}
			rec, ok := env.record()
			if !ok || rec.Status == "failed" {
				t.Errorf("record = %+v ok=%v, want the pass to complete", rec, ok)
			}
		})
	}
}

func TestRefineCheckoutOutcome(t *testing.T) {
	t.Parallel()

	cfgWith := func(on bool, hook string) config.ServiceConfig {
		cfg := config.ServiceConfig{Hooks: config.HooksConfig{AfterCreate: hook, TimeoutMS: 10000}}
		cfg.Readiness.Gate.RefineCheckout = on
		return cfg
	}
	issue := domain.Issue{ID: "i", Identifier: "P-1"}
	logger := discardLogger()
	tests := []struct {
		name string
		cfg  config.ServiceConfig
		ssh  string
		want string
	}{
		{"ready", cfgWith(true, "echo x > f\n"), "", "ready"},
		{"empty", cfgWith(true, "true\n"), "", "empty"},
		{"failed", cfgWith(true, "exit 1\n"), "", "failed"},
		{"disabled", cfgWith(false, "echo x > f\n"), "", "disabled"},
		{"no hook", cfgWith(true, "  \n"), "", "no_after_create_hook"},
		{"remote host", cfgWith(true, "echo x > f\n"), "worker-1", "remote_host_unsupported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			// A 1ms backoff cap keeps the failure retries immediate.
			got, _ := refineCheckoutOutcome(context.Background(), tt.cfg, issue, 0, tt.ssh, "", dir, logger, nil, "main", refineCheckoutMaxTries, 1)
			if got != tt.want {
				t.Errorf("outcome = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		cfg := cfgWith(true, "echo partial > f\nsleep 30\n")
		cfg.Hooks.TimeoutMS = 300
		dir := t.TempDir()
		got, err := refineCheckoutOutcome(context.Background(), cfg, issue, 0, "", "", dir, logger, nil, "main", refineCheckoutMaxTries, 1)
		if got != "timeout" {
			t.Errorf("outcome = %q err=%v, want timeout", got, err)
		}
		if err == nil {
			t.Error("err = nil, want the hook timeout cause")
		}
	})
}

// setFastCheckoutBackoff caps the checkout retry backoff at 1ms so the
// exhausted path runs its bounded tries without real sleeps.
func setFastCheckoutBackoff(t *testing.T, env *gateEnv) {
	t.Helper()
	wm := env.o.workflowManager.(*stubWorkflowManager)
	wm.mu.Lock()
	defer wm.mu.Unlock()
	wm.config.Agent.MaxRetryBackoffMS = 1
}

func setCheckoutHook(t *testing.T, env *gateEnv, script string, timeoutMS int) {
	t.Helper()
	wm := env.o.workflowManager.(*stubWorkflowManager)
	wm.mu.Lock()
	defer wm.mu.Unlock()
	wm.config.Hooks.AfterCreate = script
	if timeoutMS > 0 {
		wm.config.Hooks.TimeoutMS = timeoutMS
	}
}

func assertRefineScratchRemoved(t *testing.T, env *gateEnv) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(env.root, ".refine"))
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read refine scratch parent: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("refine scratch leftovers = %v, want none", names)
	}
}

func TestRefinementCheckoutExhaustedParksWithoutSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	tests := []struct {
		name      string
		script    func(counter string) string
		timeoutMS int
		outcome   string
	}{
		{"hook fails", func(c string) string {
			return "printf x >> " + c + "; echo SECRET-TOKEN-9x7; echo partial > README.md; exit 3\n"
		}, 10000, "failed"},
		{"hook times out", func(c string) string {
			return "printf x >> " + c + "; echo partial > README.md; sleep 30\n"
		}, 300, "timeout"},
		{"hook leaves empty directory", func(c string) string {
			return "printf x >> " + c + "; true\n"
		}, 10000, "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			counter := filepath.Join(t.TempDir(), "clone-attempts")
			env := newGateEnvWith(t, gateWithCheckout(true),
				&scriptScorer{verdicts: scriptVerdicts("not_ready", "ready", "ready")},
				config.HooksConfig{AfterCreate: tt.script(counter), TimeoutMS: tt.timeoutMS}, "")
			setFastCheckoutBackoff(t, env)
			probe := &refineProbe{}
			env.refine.startSessionFn = func(_ context.Context, params domain.StartSessionParams) (domain.Session, error) {
				probe.capture(params)
				return domain.Session{ID: "sess-refine"}, nil
			}
			env.tick(t)
			result := env.finish(t)

			if result.ExitKind != WorkerExitHold || !result.RefinementCheckoutExhausted {
				t.Fatalf("exit = %+v, want a checkout-exhausted hold", result)
			}
			if result.RefinementCheckoutAttempts != refineCheckoutMaxTries {
				t.Errorf("checkout attempts = %d, want %d", result.RefinementCheckoutAttempts, refineCheckoutMaxTries)
			}
			probe.mu.Lock()
			started := probe.started
			probe.mu.Unlock()
			if started != 0 {
				t.Errorf("sessions started = %d, want 0 after a failed required checkout", started)
			}
			if len(env.prompts) != 0 {
				t.Errorf("prompts = %q, want no refinement session", env.prompts)
			}
			attempts, err := os.ReadFile(counter)
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) != refineCheckoutMaxTries {
				t.Errorf("hook tries = %d, want %d", len(attempts), refineCheckoutMaxTries)
			}
			rec, ok := env.record()
			if !ok || rec.Status != storage.RefinementCheckoutFailed {
				t.Fatalf("record = %+v ok=%v, want status checkout_failed", rec, ok)
			}
			if !strings.Contains(rec.Detail, "no refinement session ran") || !strings.Contains(rec.Detail, tt.outcome) {
				t.Errorf("record detail = %q, want the outcome %q and that no session ran", rec.Detail, tt.outcome)
			}
			if len(rec.CompletedStages) != 0 {
				t.Errorf("completed stages = %+v, want none recorded for a stage that never ran", rec.CompletedStages)
			}
			if !slices.Contains(env.labels(), config.DefaultParkLabel) {
				t.Errorf("labels = %v, want the park label", env.labels())
			}
			joined := strings.Join(env.comments(), "\n")
			if !strings.Contains(joined, "checkout could not be prepared") {
				t.Errorf("comments = %q, want the infrastructure checkout_failed reason", joined)
			}
			if strings.Contains(joined, "SECRET-TOKEN-9x7") {
				t.Error("tracker comment contains raw hook output")
			}
			if strings.Contains(joined, "OPEN_QUESTION") {
				t.Error("tracker comment presents the failure as an open question")
			}
			if len(env.store.runHistories) != 0 {
				t.Errorf("run histories = %d, want 0: a session that never started spends no budget", len(env.store.runHistories))
			}
			assertRefineScratchRemoved(t, env)
		})
	}
}

func TestRefinementCheckoutFailOnceThenSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	counter := filepath.Join(t.TempDir(), "clone-attempts")
	script := "c=$(cat " + counter + " 2>/dev/null || printf 0); c=$((c+1)); printf %s \"$c\" > " + counter + "; " +
		"if [ \"$c\" -lt 2 ]; then echo partial > partial.txt; exit 1; fi; echo readme > README.md\n"
	env := newGateEnvWith(t, gateWithCheckout(true),
		&scriptScorer{verdicts: scriptVerdicts("not_ready", "ready", "ready")},
		config.HooksConfig{AfterCreate: script, TimeoutMS: 10000}, "")
	setFastCheckoutBackoff(t, env)
	probe := &refineProbe{}
	env.refine.startSessionFn = func(_ context.Context, params domain.StartSessionParams) (domain.Session, error) {
		probe.capture(params)
		entries, err := os.ReadDir(params.WorkspacePath)
		if err == nil {
			probe.mu.Lock()
			for _, e := range entries {
				probe.files["entry:"+e.Name()] = "x"
			}
			probe.mu.Unlock()
		}
		return domain.Session{ID: "sess-refine"}, nil
	}
	env.tick(t)
	env.finish(t)

	probe.mu.Lock()
	defer probe.mu.Unlock()
	if probe.started != 1 {
		t.Fatalf("sessions started = %d, want 1 after the successful retry", probe.started)
	}
	if probe.files["README.md"] != "readme\n" {
		t.Errorf("session files = %v, want the successful try's README.md", probe.files)
	}
	if _, ok := probe.files["entry:partial.txt"]; ok {
		t.Errorf("session saw %v, want no files from the failed try", probe.files)
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "2" {
		t.Errorf("hook tries = %q, want 2", data)
	}
	if n := len(env.labels()); n != 0 {
		t.Errorf("park labels added = %d, want 0", n)
	}
	rec, ok := env.record()
	if !ok || rec.Status != storage.RefinementRefined {
		t.Errorf("record = %+v ok=%v, want the pass to complete refined", rec, ok)
	}
}

func TestRefinementCheckoutCancellationRestoresRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	counter := filepath.Join(t.TempDir(), "clone-attempts")
	script := "printf x >> " + counter + "; echo partial > f.txt; sleep 30\n"
	env := newGateEnvWith(t, gateWithCheckout(true),
		&scriptScorer{verdicts: scriptVerdicts("not_ready", "not_ready", "ready")},
		config.HooksConfig{AfterCreate: script, TimeoutMS: 60000}, "")
	probe := &refineProbe{}
	env.refine.startSessionFn = func(_ context.Context, params domain.StartSessionParams) (domain.Session, error) {
		probe.capture(params)
		return domain.Session{ID: "sess-refine"}, nil
	}
	env.tick(t)
	entry := env.running()
	if entry == nil {
		t.Fatal("running = nil, want the refinement dispatch")
	}
	if entry.CancelFunc == nil {
		t.Fatal("running entry has no CancelFunc")
	}
	waittest.Until(t, func() error {
		data, err := os.ReadFile(counter)
		if err == nil && len(data) >= 1 {
			return nil
		}
		return fmt.Errorf("checkout hook tries = %q err=%v, want the first try running", data, err)
	})
	entry.CancelFunc()
	result := env.finish(t)

	if result.ExitKind != WorkerExitHold || !result.RefinementCheckoutAborted {
		t.Fatalf("exit = %+v, want a checkout-aborted hold", result)
	}
	probe.mu.Lock()
	started := probe.started
	probe.mu.Unlock()
	if started != 0 {
		t.Errorf("sessions started = %d, want 0", started)
	}
	if _, ok := env.record(); ok {
		rec, _ := env.record()
		t.Errorf("record = %+v, want the pre-dispatch state restored (no row)", rec)
	}
	if n := len(env.labels()); n != 0 {
		t.Errorf("park labels added = %d, want 0 on cancellation", n)
	}
	for _, comment := range env.comments() {
		if strings.Contains(comment, "did not dispatch") {
			t.Errorf("comment = %q, want no park comment on cancellation", comment)
		}
	}
	if len(env.store.runHistories) != 0 {
		t.Errorf("run histories = %d, want 0", len(env.store.runHistories))
	}
	assertRefineScratchRemoved(t, env)

	// The next poll dispatches the same stage again once the hook works.
	setCheckoutHook(t, env, "echo ok > f.txt\n", 10000)
	env.tick(t)
	if entry := env.running(); entry == nil {
		t.Fatal("running = nil after cancellation, want the stage dispatched again")
	}
	env.finish(t)
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if probe.started != 1 {
		t.Errorf("sessions started after re-dispatch = %d, want 1", probe.started)
	}
}

func TestRefinementCheckoutLabelRemovalRetriesSameStage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	counter := filepath.Join(t.TempDir(), "clone-attempts")
	env := newGateEnvWith(t, gateWithCheckout(true),
		&scriptScorer{verdicts: scriptVerdicts("not_ready", "not_ready", "ready")},
		config.HooksConfig{AfterCreate: "printf x >> " + counter + "; exit 1\n", TimeoutMS: 10000}, "")
	setFastCheckoutBackoff(t, env)
	probe := &refineProbe{}
	env.refine.startSessionFn = func(_ context.Context, params domain.StartSessionParams) (domain.Session, error) {
		probe.capture(params)
		return domain.Session{ID: "sess-refine"}, nil
	}
	env.tick(t)
	env.finish(t)
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementCheckoutFailed {
		t.Fatalf("record = %+v ok=%v, want checkout_failed before label removal", rec, ok)
	}

	// While the label is present the gate holds: no dispatch, no new tries.
	// The fake tracker records the AddLabel call without mutating the
	// fetched issue, so mirror the label onto the issue as a real
	// tracker would return it.
	env.issue.Labels = append(slices.Clone(env.issue.Labels), config.DefaultParkLabel)
	env.tick(t)
	if entry := env.running(); entry != nil {
		t.Fatalf("running = %+v, want a hold while the park label is present", entry)
	}
	if data, err := os.ReadFile(counter); err != nil || len(data) != refineCheckoutMaxTries {
		t.Fatalf("hook tries = %q err=%v, want %d held", data, err, refineCheckoutMaxTries)
	}

	// Removing the label retries the same stage instead of releasing
	// the issue to the coding lane unrefined.
	env.issue.Labels = slices.DeleteFunc(slices.Clone(env.issue.Labels), func(l string) bool {
		return l == config.DefaultParkLabel
	})
	setCheckoutHook(t, env, "echo ok > f.txt\n", 10000)
	env.tick(t)
	entry := env.running()
	if entry == nil || entry.JobKind == "" {
		t.Fatalf("running = %+v, want the same refinement stage dispatched after label removal", entry)
	}
	env.finish(t)
	probe.mu.Lock()
	started := probe.started
	probe.mu.Unlock()
	if started != 1 {
		t.Errorf("sessions started = %d, want 1 (the retried stage)", started)
	}
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementRefined {
		t.Errorf("record = %+v ok=%v, want refined after the retried stage", rec, ok)
	}
	if n := len(env.labels()); n != 1 {
		t.Errorf("park labels added = %d, want exactly the original 1", n)
	}
}

func TestRefinementCheckoutFailedRecordAfterRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	for _, tt := range []struct {
		name      string
		withLabel bool
		wantRun   bool
	}{
		{"label removed retries the stage", false, true},
		{"label present holds", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newGateEnvWith(t, gateWithCheckout(true),
				&scriptScorer{verdicts: scriptVerdicts("not_ready", "ready")},
				config.HooksConfig{AfterCreate: checkoutHook, TimeoutMS: 10000}, "")
			probe := &refineProbe{}
			env.refine.startSessionFn = func(_ context.Context, params domain.StartSessionParams) (domain.Session, error) {
				probe.capture(params)
				return domain.Session{ID: "sess-refine"}, nil
			}
			// A fresh orchestrator over this store stands in for a
			// restarted process: only the persisted record carries
			// the checkout_failed park across.
			if err := env.store.PutRefinement(context.Background(), storage.RefinementRecord{
				IssueID: env.issue.ID, Status: storage.RefinementCheckoutFailed,
				Detail: "Refinement checkout failed (outcome: failed, attempts: 3); no refinement session ran.",
			}); err != nil {
				t.Fatal(err)
			}
			if tt.withLabel {
				env.issue.Labels = append(slices.Clone(env.issue.Labels), config.DefaultParkLabel)
			}
			env.tick(t)
			entry := env.running()
			if tt.wantRun {
				if entry == nil || entry.JobKind == "" {
					t.Fatalf("running = %+v, want the refinement stage retried after restart", entry)
				}
				env.finish(t)
			} else if entry != nil {
				t.Fatalf("running = %+v, want a hold while the label is present after restart", entry)
			}
			probe.mu.Lock()
			defer probe.mu.Unlock()
			wantStarted := 0
			if tt.wantRun {
				wantStarted = 1
			}
			if probe.started != wantStarted {
				t.Errorf("sessions started = %d, want %d", probe.started, wantStarted)
			}
		})
	}
}

func TestRefinementCheckoutLaterStageFailurePreservesEarlierStages(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	gate := stagesGate()
	gate.RefineCheckout = true
	checkoutOff := false
	checkoutOn := true
	gate.Stages[0].Checkout = &checkoutOff
	gate.Stages[1].Checkout = &checkoutOn
	counter := filepath.Join(t.TempDir(), "clone-attempts")
	env := newGateEnvWith(t, gate, &scriptScorer{verdicts: []readiness.Verdict{
		readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictNotReady, readiness.VerdictReady,
	}}, config.HooksConfig{AfterCreate: "printf x >> " + counter + "; exit 1\n", TimeoutMS: 10000}, "")
	setFastCheckoutBackoff(t, env)
	var prompts []string
	stage := stageAdapter(&prompts, evalRefineJSON)
	origByKind := env.o.agentAdapterByKind
	env.o.agentAdapterByKind = func(kind string) (domain.AgentAdapter, error) {
		if kind == "stage" {
			return stage, nil
		}
		return origByKind(kind)
	}

	// The eval stage needs no checkout and completes.
	env.tick(t)
	if entry := env.running(); entry == nil || entry.StageName != "eval" {
		t.Fatalf("running = %+v, want the eval stage", env.running())
	}
	env.finish(t)
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementInProgress || len(rec.CompletedStages) != 1 {
		t.Fatalf("record = %+v ok=%v, want in_progress with the eval completed", rec, ok)
	}

	// The refine stage's checkout exhausts its retries: the issue
	// parks checkout_failed with the eval stage still recorded.
	env.tick(t)
	if entry := env.running(); entry == nil || entry.StageName != "refine-primary" {
		t.Fatalf("running = %+v, want the refine-primary stage", env.running())
	}
	result := env.finish(t)
	if !result.RefinementCheckoutExhausted {
		t.Fatalf("exit = %+v, want a checkout-exhausted hold", result)
	}
	rec, ok := env.record()
	if !ok || rec.Status != storage.RefinementCheckoutFailed {
		t.Fatalf("record = %+v ok=%v, want checkout_failed", rec, ok)
	}
	if len(rec.CompletedStages) != 1 || rec.CompletedStages[0].Name != "eval" {
		t.Fatalf("completed stages = %+v, want only the earlier eval preserved", rec.CompletedStages)
	}
	if !slices.Contains(env.labels(), config.DefaultParkLabel) {
		t.Fatalf("labels = %v, want the park label", env.labels())
	}

	// Removing the label retries refine-primary, which now completes
	// the pipeline without re-running the eval stage.
	env.issue.Labels = slices.DeleteFunc(slices.Clone(env.issue.Labels), func(l string) bool {
		return l == config.DefaultParkLabel
	})
	setCheckoutHook(t, env, "echo ok > f.txt\n", 10000)
	env.tick(t)
	if entry := env.running(); entry == nil || entry.StageName != "refine-primary" {
		t.Fatalf("running = %+v, want refine-primary retried after label removal", env.running())
	}
	env.finish(t)
	rec, ok = env.record()
	if !ok || rec.Status != storage.RefinementRefined {
		t.Fatalf("record = %+v ok=%v, want refined after the retried stage", rec, ok)
	}
	if len(rec.CompletedStages) != 2 || rec.CompletedStages[1].Name != "refine-primary" {
		t.Fatalf("completed stages = %+v, want eval and refine-primary", rec.CompletedStages)
	}
	if len(prompts) != 2 {
		t.Errorf("stage prompts = %d, want 2 (eval once, refine-primary once)", len(prompts))
	}
}

func scriptVerdicts(names ...string) []readiness.Verdict {
	out := make([]readiness.Verdict, len(names))
	for i, n := range names {
		out[i] = readiness.Verdict(n)
	}
	return out
}
