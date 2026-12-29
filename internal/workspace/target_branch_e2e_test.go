//go:build unix

package workspace

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func targetBranchGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

// targetBranchExampleHook extracts one hook script from the shipped sample
// workflow, so the test runs the example operators copy rather than a
// paraphrase of it.
func targetBranchExampleHook(t *testing.T, key string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "WORKFLOW.md"))
	if err != nil {
		t.Fatalf("read sample workflow: %v", err)
	}
	lines := strings.Split(string(data), "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == key+": |" {
			start = i + 1
			break
		}
	}
	if start < 0 {
		t.Fatalf("sample workflow has no %s hook block", key)
	}
	var script []string
	for _, line := range lines[start:] {
		if !strings.HasPrefix(line, "    ") {
			break
		}
		script = append(script, line[4:])
	}
	if len(script) == 0 {
		t.Fatalf("sample workflow %s hook block is empty", key)
	}
	return strings.Join(script, "\n") + "\n"
}

// targetBranchBareRepo builds a local bare repository whose epic/TB-1 branch
// carries a file main does not have, and returns the bare path and the epic
// tip commit.
func targetBranchBareRepo(t *testing.T) (string, string) {
	t.Helper()
	seed := t.TempDir()
	targetBranchGit(t, seed, "init", "-b", "main")
	targetBranchGit(t, seed, "config", "user.name", "Sortie Test")
	targetBranchGit(t, seed, "config", "user.email", "sortie@example.test")
	if err := os.WriteFile(filepath.Join(seed, "main.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The sample after_create hook ends with `go mod download`, so the
	// fixture is a Go module with no dependencies.
	if err := os.WriteFile(filepath.Join(seed, "go.mod"), []byte("module example.com/tb\n\ngo 1.23\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targetBranchGit(t, seed, "add", ".")
	targetBranchGit(t, seed, "commit", "-m", "main")
	targetBranchGit(t, seed, "checkout", "-b", "epic/TB-1")
	if err := os.WriteFile(filepath.Join(seed, "epic_symbol.txt"), []byte("epic only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targetBranchGit(t, seed, "add", ".")
	targetBranchGit(t, seed, "commit", "-m", "epic work")
	epicTip := targetBranchGit(t, seed, "rev-parse", "HEAD")

	bare := filepath.Join(t.TempDir(), "bare.git")
	targetBranchGit(t, t.TempDir(), "init", "--bare", bare)
	targetBranchGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")
	targetBranchGit(t, seed, "remote", "add", "origin", bare)
	targetBranchGit(t, seed, "push", "origin", "main", "epic/TB-1")
	return bare, epicTip
}

func TestExampleHooksHonourTheTargetBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	t.Setenv("SORTIE_REPO_URL", "")
	bare, epicTip := targetBranchBareRepo(t)
	t.Setenv("SORTIE_REPO_URL", bare)

	afterCreate := targetBranchExampleHook(t, "after_create")
	beforeRun := targetBranchExampleHook(t, "before_run")
	ctx := context.Background()

	// Refinement: the scratch checkout lands on the epic branch, so a
	// symbol that exists only there is visible to the refinement session.
	scratchRes, err := CreateRefineScratch(t.TempDir(), "TB-1", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	err = PopulateRefineScratch(ctx, RefineCheckoutParams{
		Path: scratchRes.Path, IssueID: "id-tb-1", Identifier: "TB-1", Attempt: 1,
		TargetBranch: "epic/TB-1", Script: afterCreate, TimeoutMS: 60000,
	})
	if err != nil {
		t.Fatalf("PopulateRefineScratch: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(scratchRes.Path, "epic_symbol.txt"))
	if err != nil {
		t.Fatalf("epic-only file not visible in refinement scratch: %v", err)
	}
	if string(content) != "epic only\n" {
		t.Errorf("epic_symbol.txt = %q, want the epic branch content", content)
	}
	if head := targetBranchGit(t, scratchRes.Path, "rev-parse", "HEAD"); head != epicTip {
		t.Errorf("scratch HEAD = %s, want epic tip %s", head, epicTip)
	}

	// Coding: the work branch is cut from the epic branch.
	root := t.TempDir()
	params := PrepareParams{
		Root: root, Identifier: "TB-1", IssueID: "id-tb-1", Attempt: 1,
		AfterCreate: afterCreate, BeforeRun: beforeRun, HookTimeoutMS: 60000,
		TargetBranch: "epic/TB-1", EnforceTargetBranch: true, ConfiguredBaseBranch: "main",
	}
	var hookLogs bytes.Buffer
	params.Logger = slog.New(slog.NewTextHandler(&hookLogs, nil))
	result, err := Prepare(ctx, params)
	if err != nil {
		t.Fatalf("Prepare: %v\n%s", err, hookLogs.String())
	}
	if branch := targetBranchGit(t, result.Path, "branch", "--show-current"); branch != "sortie/TB-1" {
		t.Errorf("current branch = %q, want sortie/TB-1", branch)
	}
	if head := targetBranchGit(t, result.Path, "rev-parse", "HEAD"); head != epicTip {
		t.Errorf("work branch HEAD = %s, want it cut from epic tip %s", head, epicTip)
	}

	// Retry: the existing work branch and its commits are reused, not reset.
	if err := os.WriteFile(filepath.Join(result.Path, "sentinel.txt"), []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targetBranchGit(t, result.Path, "add", "sentinel.txt")
	targetBranchGit(t, result.Path, "-c", "user.name=Sortie Test", "-c", "user.email=sortie@example.test",
		"commit", "-m", "sentinel")
	sentinelTip := targetBranchGit(t, result.Path, "rev-parse", "HEAD")

	retry := params
	retry.Attempt = 2
	if _, err := Prepare(ctx, retry); err != nil {
		t.Fatalf("retry Prepare: %v", err)
	}
	if head := targetBranchGit(t, result.Path, "rev-parse", "HEAD"); head != sentinelTip {
		t.Errorf("after retry HEAD = %s, want preserved sentinel tip %s", head, sentinelTip)
	}
	if branch := targetBranchGit(t, result.Path, "branch", "--show-current"); branch != "sortie/TB-1" {
		t.Errorf("after retry current branch = %q, want sortie/TB-1", branch)
	}

	// A target branch that does not exist on the remote fails; neither the
	// hooks nor Sortie substitute another branch.
	missing := params
	missing.Identifier = "TB-9"
	missing.TargetBranch = "missing/branch"
	if _, err := Prepare(ctx, missing); err == nil {
		t.Error("Prepare with a missing target branch error = nil, want the hook to fail")
	}
	scratch2, err := CreateRefineScratch(t.TempDir(), "TB-9", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	err = PopulateRefineScratch(ctx, RefineCheckoutParams{
		Path: scratch2.Path, IssueID: "id-tb-9", Identifier: "TB-9", Attempt: 1,
		TargetBranch: "missing/branch", Script: afterCreate, TimeoutMS: 60000,
	})
	if err == nil {
		t.Error("PopulateRefineScratch with a missing target branch error = nil, want the hook to fail")
	}
}

// TestExampleHooksRunWithSettingOffEnv runs the shipped sample hooks
// with the value the worker exports while the setting is off (the
// configured branch), proving the updated hooks are safe by default.
func TestExampleHooksRunWithSettingOffEnv(t *testing.T) {
	bare, _ := targetBranchBareRepo(t)
	mainTip := targetBranchGit(t, bare, "rev-parse", "main")
	ws := t.TempDir()
	env := append(os.Environ(),
		"SORTIE_REPO_URL="+bare,
		"SORTIE_TARGET_BRANCH=main",
		"SORTIE_REFINE=",
		"SORTIE_ISSUE_IDENTIFIER=TB-1",
	)
	run := func(script string) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir = ws
		cmd.Env = env
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("hook failed: %v\n%s\nscript:\n%s", err, output, script)
		}
	}
	run(targetBranchExampleHook(t, "after_create"))
	run(targetBranchExampleHook(t, "before_run"))
	if branch := targetBranchGit(t, ws, "branch", "--show-current"); branch != "sortie/TB-1" {
		t.Errorf("current branch = %q, want sortie/TB-1 cut from the configured branch", branch)
	}
	if head := targetBranchGit(t, ws, "rev-parse", "HEAD"); head != mainTip {
		t.Errorf("HEAD = %s, want main tip %s", head, mainTip)
	}
}
