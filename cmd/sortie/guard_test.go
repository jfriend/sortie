package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func guardGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func guardFixture(t *testing.T, patterns string) (repo, workflow string) {
	t.Helper()
	repo = t.TempDir()
	guardGit(t, repo, "init", "-b", "main")
	guardGit(t, repo, "config", "user.name", "Sortie Test")
	guardGit(t, repo, "config", "user.email", "sortie@example.test")
	if err := os.MkdirAll(filepath.Join(repo, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".github", "workflows", "ci.yml"), []byte("name: ci\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	guardGit(t, repo, "add", ".")
	guardGit(t, repo, "commit", "-m", "base")

	workflow = filepath.Join(t.TempDir(), "WORKFLOW.md")
	body := "---\nguardrails:\n  protected_paths:\n" + patterns + "---\nDo the work.\n"
	if err := os.WriteFile(workflow, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo, workflow
}

func TestGuardPrePushExitCodes(t *testing.T) {
	repo, workflow := guardFixture(t, "    - \".github/**\"\n")
	base := guardGit(t, repo, "rev-parse", "HEAD")
	guardGit(t, repo, "checkout", "-b", "work")

	code, stderr := runPrePush(t, repo, workflow, prePushLine("refs/heads/work", base, "refs/heads/work", base))
	if code != 0 {
		t.Fatalf("clean push exit = %d, stderr = %s", code, stderr)
	}

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	guardGit(t, repo, "add", "README.md")
	guardGit(t, repo, "commit", "-m", "docs")
	local := guardGit(t, repo, "rev-parse", "HEAD")
	code, stderr = runPrePush(t, repo, workflow, prePushLine("refs/heads/work", local, "refs/heads/work", base))
	if code != 0 {
		t.Fatalf("unprotected push exit = %d, stderr = %s", code, stderr)
	}

	if err := os.WriteFile(filepath.Join(repo, ".github", "workflows", "ci.yml"), []byte("name: changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	guardGit(t, repo, "add", ".")
	guardGit(t, repo, "commit", "-m", "workflow")
	local = guardGit(t, repo, "rev-parse", "HEAD")
	code, stderr = runPrePush(t, repo, workflow, prePushLine("refs/heads/work", local, "refs/heads/work", base))
	if code != 1 {
		t.Fatalf("protected push exit = %d, want 1; stderr = %s", code, stderr)
	}
	if !strings.Contains(stderr, ".github/workflows/ci.yml") {
		t.Fatalf("stderr = %q, want the violated path", stderr)
	}

	zero := strings.Repeat("0", 40)
	code, stderr = runPrePush(t, repo, workflow, prePushLine("refs/heads/work", zero, "refs/heads/work", base))
	if code != 0 {
		t.Fatalf("deleted ref exit = %d, stderr = %s", code, stderr)
	}
}

func TestGuardPrePushNoPatternsExitsZero(t *testing.T) {
	repo, workflow := guardFixture(t, "")
	// Rewrite the workflow without the key. An empty list is not valid YAML
	// in the helper when patterns is empty, so write a workflow that omits it.
	if err := os.WriteFile(workflow, []byte("---\ntracker:\n  kind: linear\n---\nDo the work.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head := guardGit(t, repo, "rev-parse", "HEAD")
	code, stderr := runPrePush(t, repo, workflow, prePushLine("refs/heads/main", head, "refs/heads/main", strings.Repeat("0", 40)))
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %s, want 0 when no paths are configured", code, stderr)
	}
}

func TestGuardPrePushBadLine(t *testing.T) {
	repo, workflow := guardFixture(t, "    - \"README.md\"\n")
	code, stderr := runPrePush(t, repo, workflow, "only three fields\n")
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(stderr, "expected local-ref") {
		t.Fatalf("stderr = %q", stderr)
	}
}

func TestGuardHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runGuard(context.Background(), []string{"-h"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("guard -h = %d", code)
	}
	if !strings.Contains(stdout.String(), "sortie guard pre-push") {
		t.Fatalf("help = %q", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), []string{"guard", "pre-push", "-h"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run guard pre-push -h = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "guardrails.protected_paths") {
		t.Fatalf("help = %q", stdout.String())
	}
}

func runPrePush(t *testing.T, repo, workflow, line string) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runGuard(context.Background(), []string{"pre-push", "--workflow", workflow, "--repo", repo}, strings.NewReader(line), &stdout, &stderr)
	return code, stderr.String()
}

func prePushLine(localRef, localSHA, remoteRef, remoteSHA string) string {
	return localRef + " " + localSHA + " " + remoteRef + " " + remoteSHA + "\n"
}
