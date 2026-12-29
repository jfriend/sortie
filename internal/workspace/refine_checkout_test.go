package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func newScratch(t *testing.T) string {
	t.Helper()
	res, err := CreateRefineScratch(t.TempDir(), "PROJ-1", "run-1")
	if err != nil {
		t.Fatalf("CreateRefineScratch: %v", err)
	}
	return res.Path
}

func TestPopulateRefineScratchRunsTheHookInTheScratchDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	dir := newScratch(t)
	err := PopulateRefineScratch(context.Background(), RefineCheckoutParams{
		Path: dir, IssueID: "id-1", Identifier: "PROJ-1", Attempt: 2,
		Script:       "pwd -P > where.txt\nprintf '%s|%s|%s|%s|%s|%s' \"$SORTIE_REFINE\" \"$SORTIE_ISSUE_ID\" \"$SORTIE_ISSUE_IDENTIFIER\" \"$SORTIE_ATTEMPT\" \"$SORTIE_WORKSPACE\" \"$SORTIE_TARGET_BRANCH\" > env.txt\nmkdir src && echo package main > src/main.go\n",
		TargetBranch: "epic/PROJ-1",
		TimeoutMS:    10000,
	})
	if err != nil {
		t.Fatalf("PopulateRefineScratch: %v", err)
	}
	where, _ := os.ReadFile(filepath.Join(dir, "where.txt"))
	wantDir, _ := filepath.EvalSymlinks(dir)
	if strings.TrimSpace(string(where)) != wantDir {
		t.Errorf("hook cwd = %q, want %q", where, wantDir)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env.txt"))
	if want := "1|id-1|PROJ-1|2|" + dir + "|epic/PROJ-1"; string(env) != want {
		t.Errorf("hook env = %q, want %q", env, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "src", "main.go")); err != nil {
		t.Errorf("checkout file missing: %v", err)
	}
	if !HasCheckout(dir) {
		t.Error("HasCheckout = false after a populated directory")
	}
}

func TestPopulateRefineScratchFailureLeavesAnEmptyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	dir := newScratch(t)
	err := PopulateRefineScratch(context.Background(), RefineCheckoutParams{
		Path: dir, Identifier: "PROJ-1",
		Script:    "mkdir .git && echo half > .git/HEAD && echo partial > file.txt\nexit 7\n",
		TimeoutMS: 10000,
	})
	if err == nil {
		t.Fatal("a failing hook returned nil")
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatalf("scratch directory gone: %v", readErr)
	}
	if len(entries) != 0 {
		t.Errorf("failed checkout left %d entries behind", len(entries))
	}
	if HasCheckout(dir) {
		t.Error("HasCheckout = true after a failed checkout")
	}
}

func TestPopulateRefineScratchTimeoutClearsTheDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	dir := newScratch(t)
	err := PopulateRefineScratch(context.Background(), RefineCheckoutParams{
		Path: dir, Identifier: "PROJ-1",
		Script:    "echo partial > file.txt\nsleep 30\n",
		TimeoutMS: 300,
	})
	if err == nil {
		t.Fatal("a hook past its timeout returned nil")
	}
	if HasCheckout(dir) {
		t.Error("a timed-out checkout left files behind")
	}
}

func TestPopulateRefineScratchWithoutAScriptRunsNothing(t *testing.T) {
	t.Parallel()

	dir := newScratch(t)
	if err := PopulateRefineScratch(context.Background(), RefineCheckoutParams{Path: dir, Identifier: "PROJ-1"}); err != nil {
		t.Fatalf("empty script: %v", err)
	}
	if HasCheckout(dir) {
		t.Error("an empty script produced a checkout")
	}
}

func TestPopulateRefineScratchHonorsACancelledContext(t *testing.T) {
	t.Parallel()

	dir := newScratch(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := PopulateRefineScratch(ctx, RefineCheckoutParams{Path: dir, Identifier: "PROJ-1", Script: "touch ran\n"}); err == nil {
		t.Fatal("a cancelled context ran the hook")
	}
	if HasCheckout(dir) {
		t.Error("hook ran under a cancelled context")
	}
}

func TestHasCheckout(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if HasCheckout(dir) {
		t.Error("empty directory reported a checkout")
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !HasCheckout(dir) {
		t.Error("a file did not report a checkout")
	}
	if HasCheckout(filepath.Join(dir, "missing")) {
		t.Error("a missing directory reported a checkout")
	}
}

func TestPopulateRefineScratchRuleName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	for _, ruleName := range []string{"implement", ""} {
		dir := newScratch(t)
		err := PopulateRefineScratch(context.Background(), RefineCheckoutParams{
			Path: dir, IssueID: "id-1", Identifier: "PROJ-1", Attempt: 1,
			RuleName:  ruleName,
			Script:    `if [ -n "${SORTIE_RULE_NAME+x}" ]; then printf "set:%s" "$SORTIE_RULE_NAME" > rule.txt; else printf "unset" > rule.txt; fi` + "\n",
			TimeoutMS: 10000,
		})
		if err != nil {
			t.Fatalf("PopulateRefineScratch: %v", err)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "rule.txt"))
		want := "unset"
		if ruleName != "" {
			want = "set:" + ruleName
		}
		if string(got) != want {
			t.Errorf("rule %q: hook saw %q, want %q", ruleName, got, want)
		}
	}
}
