package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sortie-ai/sortie/internal/workspacekit"
)

// removeWorkspaceTree removes path and its contents. A missing path is
// a success, matching os.RemoveAll.
//
// Trees tooling installs read-only, such as a Go module cache with 0444
// files inside 0555 directories, cannot be unlinked by a plain
// os.RemoveAll: unlinking an entry needs write and execute permission
// on its parent directory. So when the first removal fails with a
// permission error, the tree is made owner-writable where that is
// missing and the removal is retried once. A writable tree keeps the
// plain removal behaviour and gets no permission changes. An error
// that remains after the retry is returned unchanged.
func removeWorkspaceTree(path string) error {
	err := os.RemoveAll(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	unlockReadOnlyTree(path)
	return os.RemoveAll(path)
}

// unlockReadOnlyTree adds owner write permission, plus owner execute
// on directories, to every non-symlink entry in the tree at path that
// lacks it, so a retried removal can unlink the entries. It is
// best-effort: entries it cannot inspect or chmod are left for the
// retried removal to report.
//
// Symlinks are never followed, descended into, or chmodded, and path
// itself is not chmodded through a symlink: a path that is a symlink
// is left alone entirely. Permission changes go through os.Root
// handles confined to the tree (or, for the tree's own top entry, to
// its parent), so a changed entry cannot redirect a chmod outside
// the tree.
func unlockReadOnlyTree(path string) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 {
		return
	}
	if !info.IsDir() {
		if info.Mode().Perm()&0o200 == 0 {
			chmodViaParentRoot(path, info.Mode().Perm()|0o200)
		}
		return
	}
	ensureDirOwnerWritable(path)
	root, err := workspacekit.OpenDir(path)
	if err != nil {
		return
	}
	defer root.Close() //nolint:errcheck // read-only handle used only to chmod entries in the tree
	unlockDirEntries(root, ".")
}

// ensureDirOwnerWritable adds owner write and execute permission to
// the directory at path when either is missing, plus owner read when
// missing so the directory can be listed for the unlock walk. A
// symlink, a non-directory, or a directory that already has all three
// is left alone.
func ensureDirOwnerWritable(path string) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if perm := info.Mode().Perm(); perm&0o700 != 0o700 {
		chmodViaParentRoot(path, perm|0o700)
	}
}

// chmodViaParentRoot chmods the final element of path through a root
// handle confined to its parent directory.
func chmodViaParentRoot(path string, mode fs.FileMode) {
	clean := filepath.Clean(path)
	parent := filepath.Dir(clean)
	if parent == clean {
		return
	}
	root, err := workspacekit.OpenDir(parent)
	if err != nil {
		return
	}
	defer root.Close() //nolint:errcheck // read-only handle used only to chmod the entry below it
	_ = root.Chmod(filepath.Base(clean), mode)
}

// unlockDirEntries adds the missing owner permissions to each entry
// under rel in root and recurses into subdirectories. Entries are
// inspected with Lstat; symlinks are skipped without descending into
// them or touching their targets.
func unlockDirEntries(root *os.Root, rel string) {
	dir, err := root.Open(rel)
	if err != nil {
		return
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return
	}
	for _, entry := range entries {
		child := filepath.Join(rel, entry.Name())
		info, err := root.Lstat(child)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		perm := info.Mode().Perm()
		if info.IsDir() {
			if perm&0o700 != 0o700 {
				_ = root.Chmod(child, perm|0o700)
			}
			unlockDirEntries(root, child)
			continue
		}
		if perm&0o200 == 0 {
			_ = root.Chmod(child, perm|0o200)
		}
	}
}
