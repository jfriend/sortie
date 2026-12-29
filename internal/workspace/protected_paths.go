package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/pathglob"
	"github.com/sortie-ai/sortie/internal/workspacekit"
)

// ProtectedPathRequest selects the commits and worktree a protected-path
// check compares. Patterns are repository-relative globs.
//
// From is the merge base, or the remote commit a push updates. An empty
// From asks the check to resolve a merge base of To. RequireBase makes a
// missing base an error, which a pre-push check of a new ref uses so a
// push is not treated as clean when its range cannot be named.
//
// AlsoSince, when set, is a second lower bound. The post-run check passes
// the commit captured before the agent session so commits made during the
// run are visible even when no merge base can be resolved.
//
// To empty means HEAD. IncludeWorktree adds staged, unstaged, and untracked
// paths. The post-run check sets it. A pre-push check does not: only the
// commits being pushed are in the range.
type ProtectedPathRequest struct {
	Patterns        []string
	From            string
	To              string
	AlsoSince       string
	IncludeWorktree bool
	RequireBase     bool

	// TargetBranch is the run's resolved target branch. When set, the
	// merge-base search tries origin/<TargetBranch> first, so commits
	// that arrived on the target branch (for example an epic branch the
	// work was cut from) are not attributed to the agent when the
	// default branch is older than the cut point.
	TargetBranch string
}

// ProtectedPathResult is the authoritative list of repository-relative
// paths a check found. Paths is sorted and de-duplicated. Reason is empty
// when Paths is empty.
type ProtectedPathResult struct {
	Paths  []string
	Reason string
}

// ProtectedPathViolationPrefix leads the reason a check records when one
// or more protected paths changed.
const ProtectedPathViolationPrefix = "protected path violation: "

// CheckProtectedPaths compares the workspace to the requested baseline and
// returns every protected path the diff touches. A symlink is checked at
// both its path and its target, and a target that leaves the repository
// counts as a violation when the link itself is protected, because the
// check cannot see the bytes the link names. A submodule change counts
// when any pattern could match a path inside that submodule.
//
// The error is an inspection failure. Callers that configured protected
// paths treat it as a violation: a diff that cannot be read is not evidence
// that the protected paths are untouched.
func CheckProtectedPaths(ctx context.Context, workspacePath string, req ProtectedPathRequest) (ProtectedPathResult, error) {
	if len(req.Patterns) == 0 {
		return ProtectedPathResult{}, nil
	}
	for i, pattern := range req.Patterns {
		if err := pathglob.Validate(pattern); err != nil {
			return ProtectedPathResult{}, fmt.Errorf("protected path pattern %d: %w", i, err)
		}
	}

	root, err := gitWorkTreeRoot(ctx, workspacePath)
	if err != nil {
		return ProtectedPathResult{}, err
	}

	to := req.To
	if to == "" {
		to = "HEAD"
	}
	if _, ok, err := gitQuiet(ctx, root, "rev-parse", "--verify", "--quiet", to); err != nil {
		return ProtectedPathResult{}, err
	} else if !ok {
		return ProtectedPathResult{}, fmt.Errorf("revision %q does not resolve", to)
	}

	from := req.From
	if from == "" {
		base, ok, err := resolveMergeBase(ctx, root, to, req.TargetBranch)
		if err != nil {
			return ProtectedPathResult{}, err
		}
		if ok {
			from = base
		} else if req.RequireBase {
			return ProtectedPathResult{}, fmt.Errorf("no merge base for %s", to)
		}
	} else if _, ok, err := gitQuiet(ctx, root, "rev-parse", "--verify", "--quiet", from); err != nil {
		return ProtectedPathResult{}, err
	} else if !ok {
		return ProtectedPathResult{}, fmt.Errorf("revision %q does not resolve", from)
	}

	var entries []diffEntry
	if from != "" {
		ranged, err := diffRange(ctx, root, from, to)
		if err != nil {
			return ProtectedPathResult{}, err
		}
		entries = append(entries, ranged...)
	}
	if req.AlsoSince != "" && req.AlsoSince != from && req.AlsoSince != to {
		if _, ok, err := gitQuiet(ctx, root, "rev-parse", "--verify", "--quiet", req.AlsoSince); err != nil {
			return ProtectedPathResult{}, err
		} else if !ok {
			return ProtectedPathResult{}, fmt.Errorf("revision %q does not resolve", req.AlsoSince)
		}
		extra, err := diffRange(ctx, root, req.AlsoSince, to)
		if err != nil {
			return ProtectedPathResult{}, err
		}
		entries = append(entries, extra...)
	}
	if req.IncludeWorktree {
		work, err := diffWorktree(ctx, root, to)
		if err != nil {
			return ProtectedPathResult{}, err
		}
		entries = append(entries, work...)
		untracked, err := untrackedEntries(ctx, root)
		if err != nil {
			return ProtectedPathResult{}, err
		}
		entries = append(entries, untracked...)
	}

	revs := make([]string, 0, 3)
	for _, rev := range []string{from, to, req.AlsoSince} {
		if rev != "" {
			revs = append(revs, rev)
		}
	}
	links, err := collectSymlinks(ctx, root, revs, req.IncludeWorktree)
	if err != nil {
		return ProtectedPathResult{}, err
	}

	hits := protectedPathHits(entries, links, req.Patterns)
	if len(hits) == 0 {
		return ProtectedPathResult{}, nil
	}
	return ProtectedPathResult{
		Paths:  hits,
		Reason: ProtectedPathViolationPrefix + strings.Join(hits, ", "),
	}, nil
}

// resolveMergeBase returns the merge base of head and the first related
// ref that resolves. The search order is origin/<targetBranch> when a
// target branch was resolved, then the upstream of head, then
// origin/HEAD, origin/main, origin/master, main, and master. A ref that is
// head itself is skipped. ok is false when none of those refs exist.
func resolveMergeBase(ctx context.Context, dir, head, targetBranch string) (string, bool, error) {
	headName := head
	if name, ok, err := gitQuiet(ctx, dir, "rev-parse", "--abbrev-ref", head); err != nil {
		return "", false, err
	} else if ok && name != "" && name != "HEAD" {
		headName = name
	}

	var candidates []string
	// The resolved target branch comes first: on a work branch cut from
	// a long-lived epic branch, the merge base with the default branch
	// predates the cut and would attribute the epic's own commits to
	// the agent. The target is validated before it becomes a ref.
	if targetBranch != "" && domain.ValidateTargetBranch(targetBranch, "") == nil {
		candidates = append(candidates, "origin/"+targetBranch)
	}
	// A missing upstream is a fatal exit from rev-parse, not "not found".
	// That absence is one of the later candidates' job.
	if upstream, err := runGit(ctx, dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", head+"@{upstream}"); err == nil {
		name := strings.TrimSpace(string(upstream))
		if name != "" && name != headName && name != "HEAD" {
			candidates = append(candidates, name)
		}
	}
	candidates = append(candidates, "origin/HEAD", "origin/main", "origin/master", "main", "master")

	seen := map[string]bool{}
	for _, ref := range candidates {
		if ref == headName || ref == "refs/heads/"+headName || seen[ref] {
			continue
		}
		seen[ref] = true
		if _, ok, err := gitQuiet(ctx, dir, "rev-parse", "--verify", "--quiet", ref); err != nil {
			return "", false, err
		} else if !ok {
			continue
		}
		base, ok, err := gitQuiet(ctx, dir, "merge-base", head, ref)
		if err != nil {
			return "", false, err
		}
		if ok && base != "" {
			return base, true, nil
		}
	}
	return "", false, nil
}

func gitWorkTreeRoot(ctx context.Context, workspacePath string) (string, error) {
	if workspacePath == "" {
		return "", fmt.Errorf("workspace path is empty")
	}
	absPath, err := filepath.Abs(workspacePath)
	if err != nil {
		return "", fmt.Errorf("resolve workspace path: %w", err)
	}
	if err := workspacekit.VerifyDir(absPath); err != nil {
		return "", fmt.Errorf("verify workspace directory: %w", err)
	}
	absPath, err = filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", fmt.Errorf("resolve workspace symlinks: %w", err)
	}
	inside, err := runGit(ctx, absPath, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(string(inside)) != "true" {
		return "", ErrNotGitWorkspace
	}
	topRaw, err := runGit(ctx, absPath, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("resolve Git work-tree root: %w", err)
	}
	top := filepath.Clean(strings.TrimSpace(string(topRaw)))
	relWorkspace, err := filepath.Rel(top, absPath)
	if err != nil || relWorkspace == ".." || strings.HasPrefix(relWorkspace, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace %q is outside Git work-tree root %q", absPath, top)
	}
	return top, nil
}

func gitQuiet(ctx context.Context, dir string, args ...string) (string, bool, error) {
	out, err := runGit(ctx, dir, args...)
	if err == nil {
		return strings.TrimSpace(string(out)), true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return "", false, nil
	}
	return "", false, err
}

type diffEntry struct {
	path    string
	oldPath string
	oldMode string
	newMode string
}

type linkTarget struct {
	path   string
	target string
}

func diffRange(ctx context.Context, dir, from, to string) ([]diffEntry, error) {
	out, err := runGit(ctx, dir, "diff", "--raw", "-z", "--find-renames", "--ignore-submodules=none", from, to)
	if err != nil {
		return nil, fmt.Errorf("diff %s %s: %w", from, to, err)
	}
	return parseRawDiff(out)
}

func diffWorktree(ctx context.Context, dir, to string) ([]diffEntry, error) {
	out, err := runGit(ctx, dir, "diff", "--raw", "-z", "--find-renames", "--ignore-submodules=none", to)
	if err != nil {
		return nil, fmt.Errorf("diff worktree against %s: %w", to, err)
	}
	return parseRawDiff(out)
}

func untrackedEntries(ctx context.Context, dir string) ([]diffEntry, error) {
	out, err := runGit(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z", "--full-name")
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	var entries []diffEntry
	for raw := range bytes.SplitSeq(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		rel, err := cleanRepoPath(string(raw))
		if err != nil {
			return nil, err
		}
		mode := "100644"
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, fmt.Errorf("inspect untracked path %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			mode = "120000"
		}
		entries = append(entries, diffEntry{path: rel, newMode: mode})
	}
	return entries, nil
}

func parseRawDiff(out []byte) ([]diffEntry, error) {
	if len(out) == 0 {
		return nil, nil
	}
	fields := bytes.Split(out, []byte{0})
	var entries []diffEntry
	for i := 0; i < len(fields); {
		rec := fields[i]
		if len(rec) == 0 {
			i++
			continue
		}
		meta := strings.Fields(string(rec))
		if len(meta) < 5 || !strings.HasPrefix(meta[0], ":") {
			return nil, fmt.Errorf("unrecognized diff record %q", rec)
		}
		status := meta[4]
		i++
		if i >= len(fields) {
			return nil, fmt.Errorf("diff record %q has no path", rec)
		}
		first, err := cleanRepoPath(string(fields[i]))
		if err != nil {
			return nil, err
		}
		i++
		entry := diffEntry{
			path:    first,
			oldMode: strings.TrimPrefix(meta[0], ":"),
			newMode: meta[1],
		}
		// A rename or copy names the old path first and the new path second.
		if status != "" && (status[0] == 'R' || status[0] == 'C') {
			if i >= len(fields) {
				return nil, fmt.Errorf("diff record %q has no new path", rec)
			}
			second, err := cleanRepoPath(string(fields[i]))
			if err != nil {
				return nil, err
			}
			i++
			entry.oldPath = first
			entry.path = second
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func cleanRepoPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	p = filepath.ToSlash(p)
	p = strings.TrimPrefix(p, "./")
	if p == "" || p == "." {
		return "", fmt.Errorf("diff named an empty path")
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, ":") {
		return "", fmt.Errorf("diff named a non-relative path %q", p)
	}
	cleaned := path.Clean(p)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("diff named a path that leaves the repository: %q", p)
	}
	return cleaned, nil
}

func collectSymlinks(ctx context.Context, dir string, revs []string, worktree bool) ([]linkTarget, error) {
	var links []linkTarget
	seenRev := map[string]bool{}
	for _, rev := range revs {
		if rev == "" || seenRev[rev] {
			continue
		}
		seenRev[rev] = true
		found, err := symlinksAtRev(ctx, dir, rev)
		if err != nil {
			return nil, err
		}
		links = append(links, found...)
	}
	if worktree {
		found, err := symlinksInIndex(ctx, dir)
		if err != nil {
			return nil, err
		}
		links = append(links, found...)
		// A worktree target is recorded beside the committed one. Replacing
		// the committed target would hide a retarget away from a protected path.
		var live []linkTarget
		seen := map[string]bool{}
		for _, link := range links {
			if seen[link.path] {
				continue
			}
			seen[link.path] = true
			target, ok, err := worktreeSymlinkTarget(dir, link.path)
			if err != nil {
				return nil, err
			}
			if ok && target != link.target {
				live = append(live, linkTarget{path: link.path, target: target})
			}
		}
		links = append(links, live...)
		untracked, err := untrackedSymlinks(ctx, dir)
		if err != nil {
			return nil, err
		}
		links = append(links, untracked...)
	}
	return links, nil
}

func symlinksAtRev(ctx context.Context, dir, rev string) ([]linkTarget, error) {
	out, err := runGit(ctx, dir, "ls-tree", "-r", "-z", rev)
	if err != nil {
		return nil, fmt.Errorf("list tree %s: %w", rev, err)
	}
	return symlinksFromRecords(ctx, dir, out, true)
}

func symlinksInIndex(ctx context.Context, dir string) ([]linkTarget, error) {
	out, err := runGit(ctx, dir, "ls-files", "-s", "-z")
	if err != nil {
		return nil, fmt.Errorf("list index: %w", err)
	}
	return symlinksFromRecords(ctx, dir, out, false)
}

func symlinksFromRecords(ctx context.Context, dir string, out []byte, tree bool) ([]linkTarget, error) {
	var links []linkTarget
	for rec := range bytes.SplitSeq(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaPart, pathPart, found := bytes.Cut(rec, []byte("\t"))
		if !found {
			return nil, fmt.Errorf("unrecognized git record %q", rec)
		}
		meta := strings.Fields(string(metaPart))
		rel, err := cleanRepoPath(string(pathPart))
		if err != nil {
			return nil, err
		}
		if len(meta) < 3 {
			return nil, fmt.Errorf("unrecognized git record %q", rec)
		}
		mode := meta[0]
		blob := meta[1]
		if tree {
			// ls-tree: mode SP type SP object
			if len(meta) < 3 {
				return nil, fmt.Errorf("unrecognized tree record %q", rec)
			}
			mode = meta[0]
			blob = meta[2]
		}
		if mode != "120000" {
			continue
		}
		target, err := gitBlobText(ctx, dir, blob)
		if err != nil {
			return nil, fmt.Errorf("read symlink %s: %w", rel, err)
		}
		links = append(links, linkTarget{path: rel, target: target})
	}
	return links, nil
}

func gitBlobText(ctx context.Context, dir, blob string) (string, error) {
	out, err := runGit(ctx, dir, "cat-file", "blob", blob)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\n"), nil
}

func worktreeSymlinkTarget(dir, rel string) (string, bool, error) {
	full := filepath.Join(dir, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("inspect %s: %w", rel, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return "", false, nil
	}
	target, err := os.Readlink(full)
	if err != nil {
		return "", false, fmt.Errorf("read symlink %s: %w", rel, err)
	}
	return target, true, nil
}

func untrackedSymlinks(ctx context.Context, dir string) ([]linkTarget, error) {
	out, err := runGit(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z", "--full-name")
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	var links []linkTarget
	for raw := range bytes.SplitSeq(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		rel, err := cleanRepoPath(string(raw))
		if err != nil {
			return nil, err
		}
		target, ok, err := worktreeSymlinkTarget(dir, rel)
		if err != nil {
			return nil, err
		}
		if ok {
			links = append(links, linkTarget{path: rel, target: target})
		}
	}
	return links, nil
}

func protectedPathHits(entries []diffEntry, links []linkTarget, patterns []string) []string {
	changed := map[string]struct{}{}
	submodules := map[string]struct{}{}
	for _, entry := range entries {
		if entry.path != "" {
			changed[entry.path] = struct{}{}
		}
		if entry.oldPath != "" {
			changed[entry.oldPath] = struct{}{}
		}
		if entry.oldMode == "160000" || entry.newMode == "160000" {
			if entry.path != "" {
				submodules[entry.path] = struct{}{}
			}
			if entry.oldPath != "" {
				submodules[entry.oldPath] = struct{}{}
			}
		}
	}

	hits := map[string]struct{}{}
	add := func(p string) {
		if p != "" {
			hits[p] = struct{}{}
		}
	}
	for p := range changed {
		if pathMatches(patterns, p) {
			add(p)
		}
	}
	for sub := range submodules {
		for _, pattern := range patterns {
			if pathglob.CoversPrefix(pattern, sub) {
				add(sub)
			}
		}
	}

	for _, link := range links {
		inRepo, escaped := resolveLinkTarget(link.path, link.target)
		_, linkChanged := changed[link.path]
		targetChanged := false
		if inRepo != "" {
			_, targetChanged = changed[inRepo]
		}
		linkProtected := pathMatches(patterns, link.path)
		targetProtected := inRepo != "" && pathMatches(patterns, inRepo)
		switch {
		case linkProtected && escaped:
			add(link.path)
		case linkProtected && (linkChanged || targetChanged):
			add(link.path)
			if targetChanged {
				add(inRepo)
			}
		case targetProtected && (linkChanged || targetChanged):
			add(link.path)
			if targetChanged {
				add(inRepo)
			}
		case escaped && linkChanged && linkProtected:
			add(link.path)
		}
	}

	if len(hits) == 0 {
		return nil
	}
	out := make([]string, 0, len(hits))
	for p := range hits {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func pathMatches(patterns []string, repoPath string) bool {
	for _, pattern := range patterns {
		if pathglob.Match(pattern, repoPath) {
			return true
		}
	}
	return false
}

// resolveLinkTarget joins a symlink target onto its repository-relative
// directory. escaped is true when the target is absolute or leaves the
// repository, which a protected-path check cannot follow.
func resolveLinkTarget(linkPath, target string) (inRepo string, escaped bool) {
	target = strings.TrimSpace(target)
	target = strings.ReplaceAll(target, "\\", "/")
	if target == "" {
		return "", true
	}
	if strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.Contains(target, ":") {
		return "", true
	}
	joined := path.Clean(path.Join(path.Dir(linkPath), target))
	if joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
		return "", true
	}
	return joined, false
}
