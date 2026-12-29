package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func protectedGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newProtectedRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	protectedGit(t, dir, "init", "-b", "main")
	protectedGit(t, dir, "config", "user.name", "Sortie Test")
	protectedGit(t, dir, "config", "user.email", "sortie@example.test")
	if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: ci\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, dir, "add", ".")
	protectedGit(t, dir, "commit", "-m", "base")
	return dir
}

func checkoutWork(t *testing.T, dir string) {
	t.Helper()
	protectedGit(t, dir, "checkout", "-b", "work")
}

func TestCheckProtectedPathsCleanBranch(t *testing.T) {
	dir := newProtectedRepo(t)
	checkoutWork(t, dir)
	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/**"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Paths) != 0 {
		t.Fatalf("paths = %v, want none", got.Paths)
	}
}

func TestCheckProtectedPathsWorktreeAndCommit(t *testing.T) {
	dir := newProtectedRepo(t)
	checkoutWork(t, dir)
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/workflows/**"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := ".github/workflows/ci.yml"
	if !slices.Contains(got.Paths, want) {
		t.Fatalf("paths = %v, want %s", got.Paths, want)
	}
	if !strings.Contains(got.Reason, want) {
		t.Fatalf("reason = %q, want it to name %s", got.Reason, want)
	}

	protectedGit(t, dir, "add", ".")
	protectedGit(t, dir, "commit", "-m", "touch ci")
	committed, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/**"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(committed.Paths, want) {
		t.Fatalf("committed paths = %v, want %s", committed.Paths, want)
	}
}

func TestCheckProtectedPathsUnprotectedChange(t *testing.T) {
	dir := newProtectedRepo(t)
	checkoutWork(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, dir, "add", "README.md")
	protectedGit(t, dir, "commit", "-m", "docs")
	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/**", "deploy/**"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Paths) != 0 {
		t.Fatalf("paths = %v, want none", got.Paths)
	}
}

func TestCheckProtectedPathsRenameChecksBothPaths(t *testing.T) {
	dir := newProtectedRepo(t)
	checkoutWork(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, dir, "mv", ".github/workflows/ci.yml", "public/ci.yml")
	protectedGit(t, dir, "commit", "-m", "rename workflow")
	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/**"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Paths, ".github/workflows/ci.yml") {
		t.Fatalf("paths = %v, want the old path", got.Paths)
	}

	gotNew, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{"public/**"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(gotNew.Paths, "public/ci.yml") {
		t.Fatalf("paths = %v, want the new path", gotNew.Paths)
	}
}

func TestCheckProtectedPathsSymlinkTargets(t *testing.T) {
	dir := newProtectedRepo(t)
	checkoutWork(t, dir)

	cmd := exec.Command("git", "-c", "commit.gpgsign=false", "hash-object", "-w", "--stdin")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader("../secure/key")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hash-object: %v\n%s", err, out)
	}
	blob := strings.TrimSpace(string(out))
	if err := os.MkdirAll(filepath.Join(dir, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, dir, "update-index", "--add", "--cacheinfo", "120000,"+blob+",notes/alias")
	protectedGit(t, dir, "commit", "-m", "link to protected file")

	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{"secure/key"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Paths, "notes/alias") {
		t.Fatalf("paths = %v, want the symlink whose target is protected", got.Paths)
	}
}

func TestCheckProtectedPathsEscapedSymlink(t *testing.T) {
	dir := newProtectedRepo(t)
	cmd := exec.Command("git", "-c", "commit.gpgsign=false", "hash-object", "-w", "--stdin")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader("../../../outside/secret")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hash-object: %v\n%s", err, out)
	}
	blob := strings.TrimSpace(string(out))
	protectedGit(t, dir, "update-index", "--add", "--cacheinfo", "120000,"+blob+",.github/workflows/ci.yml")
	protectedGit(t, dir, "commit", "-m", "replace workflow with an escaped link")

	// The escaped link is on main itself, so the branch diff is empty.
	// The link still masks a protected path.
	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/workflows/**"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Paths, ".github/workflows/ci.yml") {
		t.Fatalf("paths = %v, want the escaped symlink", got.Paths)
	}
}

func TestCheckProtectedPathsSubmodule(t *testing.T) {
	dir := newProtectedRepo(t)
	sub := t.TempDir()
	protectedGit(t, sub, "init", "-b", "main")
	protectedGit(t, sub, "config", "user.name", "Sortie Test")
	protectedGit(t, sub, "config", "user.email", "sortie@example.test")
	if err := os.WriteFile(filepath.Join(sub, "secret.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, sub, "add", "secret.txt")
	protectedGit(t, sub, "commit", "-m", "sub")
	protectedGit(t, dir, "fetch", sub, "HEAD")
	sha := protectedGit(t, sub, "rev-parse", "HEAD")

	checkoutWork(t, dir)
	protectedGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+sha+",vendor/lib")
	protectedGit(t, dir, "commit", "-m", "add submodule")

	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{"vendor/lib/secret.txt"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Paths, "vendor/lib") {
		t.Fatalf("paths = %v, want the submodule path", got.Paths)
	}
}

func TestCheckProtectedPathsSinceBaseline(t *testing.T) {
	dir := newProtectedRepo(t)
	base := protectedGit(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: on main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, dir, "add", ".")
	protectedGit(t, dir, "commit", "-m", "commit on the only branch")

	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/**"},
		AlsoSince:       base,
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Paths, ".github/workflows/ci.yml") {
		t.Fatalf("paths = %v, want the commit made since the baseline", got.Paths)
	}
}

func TestCheckProtectedPathsPushRange(t *testing.T) {
	dir := newProtectedRepo(t)
	remote := protectedGit(t, dir, "rev-parse", "HEAD")
	checkoutWork(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("safe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, dir, "add", "README.md")
	protectedGit(t, dir, "commit", "-m", "safe")
	local := protectedGit(t, dir, "rev-parse", "HEAD")

	got, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns: []string{".github/**"},
		From:     remote,
		To:       local,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Paths) != 0 {
		t.Fatalf("paths = %v, want none for a push that skips protected paths", got.Paths)
	}

	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: pushed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, dir, "add", ".")
	protectedGit(t, dir, "commit", "-m", "push workflow")
	local = protectedGit(t, dir, "rev-parse", "HEAD")
	got, err = CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns: []string{".github/**"},
		From:     remote,
		To:       local,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Paths, ".github/workflows/ci.yml") {
		t.Fatalf("paths = %v, want the pushed workflow", got.Paths)
	}
}

func TestCheckProtectedPathsNotGit(t *testing.T) {
	dir := t.TempDir()
	_, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{"*.yml"},
		IncludeWorktree: true,
	})
	if !errorsIsNotGit(err) {
		t.Fatalf("err = %v, want ErrNotGitWorkspace", err)
	}
}

func errorsIsNotGit(err error) bool {
	return err != nil && (err == ErrNotGitWorkspace || strings.Contains(err.Error(), ErrNotGitWorkspace.Error()))
}

func TestResolveLinkTarget(t *testing.T) {
	t.Parallel()
	in, escaped := resolveLinkTarget("notes/alias", "../secure/key")
	if escaped || in != "secure/key" {
		t.Fatalf("in-repo target = %q escaped=%v", in, escaped)
	}
	if _, escaped := resolveLinkTarget("ci.yml", "../outside"); !escaped {
		t.Fatal("expected an escaped target")
	}
	if _, escaped := resolveLinkTarget("a/b", "/etc/passwd"); !escaped {
		t.Fatal("expected an absolute target to escape")
	}
	if runtime.GOOS == "windows" {
		if _, escaped := resolveLinkTarget("a/b", `..\outside`); !escaped {
			t.Fatal("expected a windows relative escape")
		}
	}
}

func TestProtectedPathHitsRenameAndSubmodule(t *testing.T) {
	t.Parallel()
	hits := protectedPathHits([]diffEntry{{
		path:    "public/ci.yml",
		oldPath: ".github/workflows/ci.yml",
		oldMode: "100644",
		newMode: "100644",
	}}, nil, []string{".github/**"})
	if !slices.Contains(hits, ".github/workflows/ci.yml") {
		t.Fatalf("hits = %v", hits)
	}
	hits = protectedPathHits([]diffEntry{{
		path:    "vendor/lib",
		oldMode: "000000",
		newMode: "160000",
	}}, nil, []string{"vendor/lib/secret.txt"})
	if !slices.Contains(hits, "vendor/lib") {
		t.Fatalf("submodule hits = %v", hits)
	}
}

func TestCheckProtectedPathsTargetBranchAvoidsEpicAttribution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("git fixture uses POSIX paths")
	}
	dir := newProtectedRepo(t)
	protectedGit(t, dir, "checkout", "-b", "epic/TB-1")
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: epic ci\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedGit(t, dir, "add", ".")
	protectedGit(t, dir, "commit", "-m", "epic changes the workflow")
	epicTip := protectedGit(t, dir, "rev-parse", "HEAD")
	protectedGit(t, dir, "update-ref", "refs/remotes/origin/epic/TB-1", epicTip)
	protectedGit(t, dir, "update-ref", "refs/remotes/origin/main", protectedGit(t, dir, "rev-parse", "main"))
	protectedGit(t, dir, "checkout", "-b", "sortie/TB-1")

	without, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/**"},
		IncludeWorktree: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(without.Paths) == 0 {
		t.Fatalf("without a target branch: paths = %v, want the epic commit attributed (demonstrates the misattribution)", without.Paths)
	}

	with, err := CheckProtectedPaths(context.Background(), dir, ProtectedPathRequest{
		Patterns:        []string{".github/**"},
		IncludeWorktree: true,
		TargetBranch:    "epic/TB-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(with.Paths) != 0 {
		t.Fatalf("with target branch: paths = %v, want none (epic commits must not be attributed to the agent)", with.Paths)
	}
}
