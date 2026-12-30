package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/waittest"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/prompt"
)

// ruleNameHookProbe is a POSIX hook script that records whether
// SORTIE_RULE_NAME is set and, when set, its value, into out.
func ruleNameHookProbe(out string) string {
	return `if [ -n "${SORTIE_RULE_NAME+x}" ]; then printf "set:%s" "$SORTIE_RULE_NAME" > "` + out + `"; else printf "unset" > "` + out + `"; fi`
}

func readRuleNameProbe(t *testing.T, out string) string {
	t.Helper()
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", out, err)
	}
	return string(data)
}

func wantRuleNameProbe(ruleName string) string {
	if ruleName == "" {
		return "unset"
	}
	return "set:" + ruleName
}

// TestRunWorkerAttempt_RuleNameReachesWorkspaceHooks checks that the
// worker exports its WorkerDeps.RuleName to the before_run and after_run
// hooks, and leaves SORTIE_RULE_NAME unset when no rule applies.
func TestRunWorkerAttempt_RuleNameReachesWorkspaceHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hook probes are POSIX shell scripts")
	}
	t.Parallel()

	for _, ruleName := range []string{"implement", "default", ""} {
		t.Run("rule="+ruleName, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			outs := t.TempDir()
			before := filepath.Join(outs, "before_run.txt")
			after := filepath.Join(outs, "after_run.txt")

			cfg := defaultWorkerConfig(root)
			cfg.Agent.MaxTurns = 1
			cfg.Hooks.BeforeRun = ruleNameHookProbe(before)
			cfg.Hooks.AfterRun = ruleNameHookProbe(after)

			ec := newExitCapture()
			deps := WorkerDeps{
				TrackerAdapter:         &mockTrackerAdapter{},
				AgentAdapter:           &mockAgentAdapter{},
				ConfigFunc:             func() config.ServiceConfig { return cfg },
				PromptTemplateByIDFunc: func(_ string) *prompt.Template { return mustParseTemplate(t, "do work on {{ .issue.title }}") },
				OnEvent:                func(_ string, _ domain.AgentEvent) {},
				OnExit:                 ec.onExit,
				Logger:                 discardLogger(),
				RuleName:               ruleName,
			}
			RunWorkerAttempt(context.Background(), workerTestIssue(), nil, deps)
			if result := ec.waitResult(t); result.Error != nil {
				t.Fatalf("worker error: %v", result.Error)
			}

			if got := readRuleNameProbe(t, before); got != wantRuleNameProbe(ruleName) {
				t.Errorf("before_run saw SORTIE_RULE_NAME %q, want %q", got, wantRuleNameProbe(ruleName))
			}
			if got := readRuleNameProbe(t, after); got != wantRuleNameProbe(ruleName) {
				t.Errorf("after_run saw SORTIE_RULE_NAME %q, want %q", got, wantRuleNameProbe(ruleName))
			}
		})
	}
}

// TestMakeWorkerFn_ThreadsRuleNameToWorker checks that the rule name
func TestMakeWorkerFn_ThreadsRuleNameToWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hook probes are POSIX shell scripts")
	}
	t.Parallel()

	root := t.TempDir()
	before := filepath.Join(t.TempDir(), "before_run.txt")
	cfg := defaultWorkerConfig(root)
	cfg.Agent.MaxTurns = 1
	cfg.Hooks.BeforeRun = ruleNameHookProbe(before)

	o := NewOrchestrator(OrchestratorParams{
		State:           NewState(1000, 5, 0, nil, AgentTotals{}),
		Logger:          discardLogger(),
		TrackerAdapter:  &mockTrackerAdapter{},
		AgentAdapter:    &mockAgentAdapter{},
		WorkflowManager: &stubWorkflowManager{config: cfg, template: mustParseTemplate(t, "do {{ .issue.identifier }}")},
		Store:           &stubStore{},
	})
	wfn := o.makeWorkerFn("", "", "review-stage", "mock", "", "", &mockAgentAdapter{}, nil, AttemptSettings{})
	done := make(chan struct{})
	go func() {
		wfn(context.Background(), workerTestIssue(), nil)
		close(done)
	}()
	waittest.Receive(t, done, "worker exit")

	if got := readRuleNameProbe(t, before); got != "set:review-stage" {
		t.Errorf("before_run saw SORTIE_RULE_NAME %q, want %q", got, "set:review-stage")
	}
}

func TestRunReactionTriage_RuleName(t *testing.T) {
	t.Parallel()

	for _, ruleName := range []string{"implement", ""} {
		root := mustTriageWorkspace(t, "TEST-1")
		wsPath := filepath.Join(root, "TEST-1")
		req := ReactionTriageRequest{
			Kind:          ReactionKindCI,
			WorkspaceRoot: root,
			IssueID:       "issue-1",
			Identifier:    "TEST-1",
			RuleName:      ruleName,
		}
		cfg := config.ReactionTriageConfig{
			Script:    writeHookScript(t, triageChain(triageDumpEnvScript("captured_env.txt"), triageVerdictScript("dispatch-agent"))),
			TimeoutMS: 5000,
		}
		RunReactionTriage(context.Background(), cfg, req, discardLogger())
		envRaw, err := os.ReadFile(filepath.Join(wsPath, "captured_env.txt"))
		if err != nil {
			t.Fatalf("reading captured env: %v", err)
		}
		var found string
		seen := false
		for line := range strings.SplitSeq(strings.ReplaceAll(string(envRaw), "\r\n", "\n"), "\n") {
			if v, ok := strings.CutPrefix(line, "SORTIE_RULE_NAME="); ok {
				found, seen = v, true
			}
		}
		if ruleName == "" && seen {
			t.Errorf("SORTIE_RULE_NAME present (%q) with empty rule name, want absent", found)
		}
		if ruleName != "" && found != ruleName {
			t.Errorf("SORTIE_RULE_NAME = %q (seen=%v), want %q", found, seen, ruleName)
		}
	}
}
