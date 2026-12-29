package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestExampleHooksFetchOnlyTargetAndWorkBranch verifies the shipped
// sample hooks never clone or fetch every branch: they fetch only the
// target branch (fatally) and the issue's work branch.
func TestExampleHooksFetchOnlyTargetAndWorkBranch(t *testing.T) {
	t.Parallel()

	var paths []string
	entries, err := os.ReadDir(filepath.Join("..", "..", "examples"))
	if err != nil {
		t.Fatalf("read examples: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "WORKFLOW") || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		paths = append(paths, filepath.Join("..", "..", "examples", entry.Name()))
	}
	paths = append(paths, filepath.Join("..", "..", "docs", "workflow-reference.md"))

	targetFetch := `git fetch origin "+refs/heads/${SORTIE_TARGET_BRANCH}:refs/remotes/origin/${SORTIE_TARGET_BRANCH}" || exit 1`
	shallowTargetFetch := `git fetch origin --depth=1 "+refs/heads/${SORTIE_TARGET_BRANCH}:refs/remotes/origin/${SORTIE_TARGET_BRANCH}" || exit 1`
	workFetch := `git fetch origin "+refs/heads/sortie/${SORTIE_ISSUE_IDENTIFIER}:refs/remotes/origin/sortie/${SORTIE_ISSUE_IDENTIFIER}" || true`

	checked := 0
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(data)
		if strings.Contains(text, "--no-single-branch") {
			t.Errorf("%s still clones every branch (--no-single-branch)", path)
		}
		for line := range strings.SplitSeq(text, "\n") {
			if strings.TrimSpace(line) == "git fetch origin" {
				t.Errorf("%s still fetches every branch with a bare git fetch origin", path)
			}
		}
		if !strings.Contains(text, "git clone") {
			continue
		}
		checked++
		if !strings.Contains(text, targetFetch) {
			t.Errorf("%s does not fetch only the target branch with a fatal missing-target failure", path)
		}
		if !strings.Contains(text, shallowTargetFetch) {
			t.Errorf("%s does not keep the initial (after_create) target fetch shallow", path)
		}
		if !strings.Contains(text, workFetch) {
			t.Errorf("%s does not fetch only the work branch for retry reuse", path)
		}
	}
	if checked == 0 {
		t.Fatal("no sample workflow with a clone hook was checked")
	}
}
