package orchestrator

import (
	"context"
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
		{"hook fails", gateWithCheckout(true), config.HooksConfig{AfterCreate: "echo partial > README.md\nexit 3\n", TimeoutMS: 10000}},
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
				t.Fatalf("sessions started = %d, want 1: a missing checkout must not fail the pass", probe.started)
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
			if got := refineCheckoutOutcome(context.Background(), tt.cfg, issue, 0, tt.ssh, "", dir, logger, nil, "main"); got != tt.want {
				t.Errorf("outcome = %q, want %q", got, tt.want)
			}
		})
	}
}

func scriptVerdicts(names ...string) []readiness.Verdict {
	out := make([]readiness.Verdict, len(names))
	for i, n := range names {
		out[i] = readiness.Verdict(n)
	}
	return out
}
