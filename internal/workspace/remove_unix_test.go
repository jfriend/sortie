//go:build unix

package workspace

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func skipIfRootUser(t *testing.T) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("skipping: test requires non-root to enforce directory permissions")
	}
}

// restoreWritableTree chmods every non-symlink entry under root back to
// a removable mode, so a failed removal does not strand the tree for
// the temp-dir cleanup that follows the test.
func restoreWritableTree(rootPath string) {
	_ = filepath.WalkDir(rootPath, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			_ = os.Chmod(path, 0o755)
		} else {
			_ = os.Chmod(path, 0o644)
		}
		return nil
	})
}

// writeReadOnlyModuleCache builds a module-cache-like tree inside
// wsPath: a 0444 file inside 0555 directories.
func writeReadOnlyModuleCache(t *testing.T, wsPath string) string {
	t.Helper()
	modDir := filepath.Join(wsPath, ".gomodcache", "example.com", "mod@v1.0.0", "sub")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", modDir, err)
	}
	file := filepath.Join(modDir, "file.go")
	if err := os.WriteFile(file, []byte("package sub\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", file, err)
	}
	for _, path := range []string{
		file,
		modDir,
		filepath.Join(wsPath, ".gomodcache", "example.com", "mod@v1.0.0"),
		filepath.Join(wsPath, ".gomodcache", "example.com"),
		filepath.Join(wsPath, ".gomodcache"),
	} {
		mode := os.FileMode(0o555)
		if path == file {
			mode = 0o444
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("Chmod(%q, %o): %v", path, mode, err)
		}
	}
	t.Cleanup(func() { restoreWritableTree(wsPath) })
	return file
}

func permOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q): %v", path, err)
	}
	return info.Mode().Perm()
}

func TestCleanup_ReadOnlyModuleCache(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	root := t.TempDir()
	res := mustEnsure(t, root, "RO-1")
	writeReadOnlyModuleCache(t, res.Path)

	if err := Cleanup(context.Background(), CleanupParams{
		Root:          root,
		Identifier:    "RO-1",
		IssueID:       "id-ro-1",
		HookTimeoutMS: 5000,
	}); err != nil {
		t.Fatalf("Cleanup() error: %v", err)
	}
	assertFileNotExists(t, res.Path)
}

func TestCleanupByPath_ReadOnlyModuleCache(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "RO-2")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", wsDir, err)
	}
	writeReadOnlyModuleCache(t, wsDir)

	if err := CleanupByPath(context.Background(), CleanupByPathParams{
		Path:          wsDir,
		Identifier:    "RO-2",
		IssueID:       "id-ro-2",
		HookTimeoutMS: 5000,
	}); err != nil {
		t.Fatalf("CleanupByPath() error: %v", err)
	}
	assertFileNotExists(t, wsDir)
}

func TestCleanupTerminal_ReadOnlyModuleCache(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	root := t.TempDir()
	res := mustEnsure(t, root, "RO-3")
	writeReadOnlyModuleCache(t, res.Path)

	result := CleanupTerminal(context.Background(), CleanupTerminalParams{
		Root:          root,
		Identifiers:   []string{"RO-3"},
		HookTimeoutMS: 5000,
	})
	if len(result.Errors) != 0 {
		t.Fatalf("CleanupTerminal() errors: %v", result.Errors)
	}
	if len(result.Removed) != 1 {
		t.Errorf("CleanupTerminal().Removed = %v, want [RO-3]", result.Removed)
	}
	assertFileNotExists(t, res.Path)
}

func TestCleanup_ReadOnlyWorkspaceDirectory(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	root := t.TempDir()
	res := mustEnsure(t, root, "RO-4")
	if err := os.WriteFile(filepath.Join(res.Path, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(res.Path, "sub"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(res.Path, "sub", "nested.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(res.Path, 0o555); err != nil {
		t.Fatalf("Chmod workspace: %v", err)
	}
	t.Cleanup(func() { restoreWritableTree(res.Path) })

	if err := Cleanup(context.Background(), CleanupParams{
		Root:          root,
		Identifier:    "RO-4",
		IssueID:       "id-ro-4",
		HookTimeoutMS: 5000,
	}); err != nil {
		t.Fatalf("Cleanup() error: %v", err)
	}
	assertFileNotExists(t, res.Path)
}

func TestCleanup_DirectoryWithoutReadPermission(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	root := t.TempDir()
	res := mustEnsure(t, root, "RO-NOREAD")
	sub := filepath.Join(res.Path, "locked")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(sub, 0o111); err != nil {
		t.Fatalf("Chmod sub: %v", err)
	}
	t.Cleanup(func() { restoreWritableTree(res.Path) })

	if err := Cleanup(context.Background(), CleanupParams{
		Root:          root,
		Identifier:    "RO-NOREAD",
		IssueID:       "id-ro-noread",
		HookTimeoutMS: 5000,
	}); err != nil {
		t.Fatalf("Cleanup() error: %v", err)
	}
	assertFileNotExists(t, res.Path)
}

func TestCleanup_SymlinkTargetsOutsideUnchanged(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	outsideDir := filepath.Join(outside, "outside-dir")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	innerFile := filepath.Join(outsideDir, "inner.txt")
	if err := os.WriteFile(innerFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	for path, mode := range map[string]os.FileMode{outsideFile: 0o444, innerFile: 0o444, outsideDir: 0o555} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("Chmod(%q): %v", path, err)
		}
	}
	t.Cleanup(func() { restoreWritableTree(outside) })

	root := t.TempDir()
	res := mustEnsure(t, root, "RO-5")
	// A read-only tree inside the workspace forces the permission
	// retry; the symlinks must survive that retry untouched.
	writeReadOnlyModuleCache(t, res.Path)
	if err := os.Symlink(outsideFile, filepath.Join(res.Path, "file-link")); err != nil {
		t.Fatalf("Symlink file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(res.Path, "dir-link")); err != nil {
		t.Fatalf("Symlink dir: %v", err)
	}

	if err := Cleanup(context.Background(), CleanupParams{
		Root:          root,
		Identifier:    "RO-5",
		IssueID:       "id-ro-5",
		HookTimeoutMS: 5000,
	}); err != nil {
		t.Fatalf("Cleanup() error: %v", err)
	}
	assertFileNotExists(t, res.Path)
	assertFileExists(t, outsideFile)
	if got := permOf(t, outsideFile); got != 0o444 {
		t.Errorf("outside file perm = %o, want 0444 (unchanged)", got)
	}
	assertFileExists(t, innerFile)
	if got := permOf(t, innerFile); got != 0o444 {
		t.Errorf("file inside linked dir perm = %o, want 0444 (unchanged)", got)
	}
	if got := permOf(t, outsideDir); got != 0o555 {
		t.Errorf("linked dir perm = %o, want 0555 (unchanged)", got)
	}
}

func TestRemoveWorkspaceTree_SymlinkPathDoesNotChmodTarget(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	outside := t.TempDir()
	outsideDir := filepath.Join(outside, "target")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	inner := filepath.Join(outsideDir, "inner.txt")
	if err := os.WriteFile(inner, []byte("keep"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(inner, 0o444); err != nil {
		t.Fatalf("Chmod inner: %v", err)
	}
	if err := os.Chmod(outsideDir, 0o555); err != nil {
		t.Fatalf("Chmod dir: %v", err)
	}
	t.Cleanup(func() { restoreWritableTree(outside) })

	linkPath := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(outsideDir, linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	if err := removeWorkspaceTree(linkPath); err != nil {
		t.Fatalf("removeWorkspaceTree(symlink) error: %v", err)
	}
	assertFileNotExists(t, linkPath)
	assertFileExists(t, inner)
	if got := permOf(t, outsideDir); got != 0o555 {
		t.Errorf("symlink target dir perm = %o, want 0555 (unchanged)", got)
	}
	if got := permOf(t, inner); got != 0o444 {
		t.Errorf("symlink target file perm = %o, want 0444 (unchanged)", got)
	}
}

func TestPrepare_AfterCreateRollbackReadOnlyTree(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	root := t.TempDir()
	t.Cleanup(func() { restoreWritableTree(root) })

	script := `mkdir -p .gomodcache/example.com/mod@v1.0.0/sub && printf x > .gomodcache/example.com/mod@v1.0.0/sub/file.go && chmod 0444 .gomodcache/example.com/mod@v1.0.0/sub/file.go && chmod 0555 .gomodcache/example.com/mod@v1.0.0/sub .gomodcache/example.com/mod@v1.0.0 .gomodcache/example.com .gomodcache; exit 1`
	_, err := Prepare(context.Background(), PrepareParams{
		Root:          root,
		Identifier:    "RO-ROLLBACK",
		IssueID:       "id-ro-rollback",
		Attempt:       1,
		AfterCreate:   script,
		HookTimeoutMS: 5000,
	})
	_ = requireHookError(t, err)
	assertFileNotExists(t, filepath.Join(root, "RO-ROLLBACK"))
}

func TestClearIncompleteWorkspace_ReadOnlyTree(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	writeReadOnlyModuleCache(t, wsDir)
	if err := os.Chmod(wsDir, 0o555); err != nil {
		t.Fatalf("Chmod workspace: %v", err)
	}
	t.Cleanup(func() { restoreWritableTree(wsDir) })

	if err := clearIncompleteWorkspace(wsDir); err != nil {
		t.Fatalf("clearIncompleteWorkspace() error: %v", err)
	}
	assertFileExists(t, wsDir)
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", wsDir, err)
	}
	if len(entries) != 0 {
		t.Errorf("workspace entries after clear = %d, want 0", len(entries))
	}
}

func TestRemoveRefineScratch_ReadOnlyTree(t *testing.T) {
	t.Parallel()
	skipIfRootUser(t)

	root := t.TempDir()
	scratch, err := CreateRefineScratch(root, "RO-6", "run")
	if err != nil {
		t.Fatalf("CreateRefineScratch: %v", err)
	}
	writeReadOnlyModuleCache(t, scratch.Path)

	if err := RemoveRefineScratch(root, scratch.Path); err != nil {
		t.Fatalf("RemoveRefineScratch() error: %v", err)
	}
	assertFileNotExists(t, scratch.Path)
}
