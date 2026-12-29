package readiness

import (
	"strings"
	"testing"
)

func TestSanitizeSpecRemovesRebaseOnLatestMain(t *testing.T) {
	t.Parallel()

	in := "" +
		"## Acceptance criteria\n" +
		"- the report lists the total\n" +
		"\n" +
		"## Files and areas\n" +
		"- internal/report\n" +
		"- rebase on the latest origin/main\n" +
		"\n" +
		"## Test plan\n" +
		"- go test ./internal/report\n"
	got, n := SanitizeSpec(in)
	if n != 1 {
		t.Fatalf("removed = %d, want 1", n)
	}
	if strings.Contains(strings.ToLower(got), "rebase on the latest origin/main") {
		t.Fatalf("instruction kept:\n%s", got)
	}
	if strings.Count(got, RemovedHistoryNote) != 1 {
		t.Fatalf("note count = %d\n%s", strings.Count(got, RemovedHistoryNote), got)
	}
	if !strings.Contains(got, "- the report lists the total") || !strings.Contains(got, "- go test ./internal/report") {
		t.Fatalf("kept lines changed:\n%s", got)
	}
	again, n2 := SanitizeSpec(got)
	if n2 != 0 || again != got {
		t.Fatalf("second pass removed %d\n%s", n2, again)
	}
}

func TestSanitizeSpecLeavesACleanSpecUnchanged(t *testing.T) {
	t.Parallel()

	in := "" +
		"## Acceptance criteria\n" +
		"- the report lists the total from the database\n" +
		"\n" +
		"## Files and areas\n" +
		"- internal/report\n" +
		"\n" +
		"## Test plan\n" +
		"- go test ./internal/report\n" +
		"- reset the counter between cases\n" +
		"- use a squash merge on the pull request\n"
	got, n := SanitizeSpec(in)
	if n != 0 || got != in {
		t.Fatalf("clean spec changed (%d):\n%s", n, got)
	}
}

func TestSanitizeSpecCodeFenceMixedCaseAndPastTense(t *testing.T) {
	t.Parallel()

	// "rebased" is past-tense narration. The sanitizer matches the whole
	// words rebase and rebasing, so this prose stays. A fenced command is
	// still an instruction: the command line is replaced and the fence
	// markers stay. Mixed case matches the same way as lower case.
	in := "" +
		"## Files and areas\n" +
		"- internal/store\n" +
		"\n" +
		"```bash\n" +
		"git rebase origin/main\n" +
		"SELECT total FROM database\n" +
		"```\n" +
		"\n" +
		"The earlier attempt rebased onto main and dropped a commit.\n" +
		"REBASE on the latest origin/main before editing.\n" +
		"Then Force-Push the branch and git reset --hard HEAD.\n" +
		"Or squash the commit history.\n"
	got, n := SanitizeSpec(in)
	if n != 4 {
		t.Fatalf("removed = %d, want 4\n%s", n, got)
	}
	for _, kept := range []string{
		"```bash",
		"SELECT total FROM database",
		"```",
		"The earlier attempt rebased onto main and dropped a commit.",
		"- internal/store",
	} {
		if !strings.Contains(got, kept) {
			t.Fatalf("missing %q\n%s", kept, got)
		}
	}
	for _, gone := range []string{
		"git rebase",
		"REBASE on the latest",
		"Force-Push",
		"reset --hard",
		"squash the commit history",
	} {
		if strings.Contains(got, gone) {
			t.Fatalf("kept %q\n%s", gone, got)
		}
	}
	if strings.Count(got, RemovedHistoryNote) != 4 {
		t.Fatalf("notes = %d\n%s", strings.Count(got, RemovedHistoryNote), got)
	}
}

func TestSanitizeSpecForBranchNamesTheBranch(t *testing.T) {
	t.Parallel()

	in := "- rebase on the latest origin/main\n"
	got, n := SanitizeSpecForBranch(in, "epic/PROJ-1")
	if n != 1 {
		t.Fatalf("removed = %d, want 1", n)
	}
	want := RemovedHistoryNoteForBranch("epic/PROJ-1")
	if !strings.Contains(got, want) || strings.Contains(got, RemovedHistoryNote) {
		t.Fatalf("note = %q, want the epic note only:\n%s", got, want)
	}
	again, n2 := SanitizeSpecForBranch(got, "epic/PROJ-1")
	if n2 != 0 || again != got {
		t.Fatalf("second pass removed %d:\n%s", n2, again)
	}
	// A note stored against the epic branch survives a default-branch
	// pass (the comment-feed path), instead of being rewritten to main.
	again, n3 := SanitizeSpec(got)
	if n3 != 0 || again != got {
		t.Fatalf("default pass over epic note removed %d:\n%s", n3, again)
	}
	if got, n := SanitizeSpecForBranch(in, ""); n != 1 || !strings.Contains(got, RemovedHistoryNote) {
		t.Fatalf("empty branch note = %q (%d), want the default note", got, n)
	}
}

func TestSanitizeSpecForcePushForms(t *testing.T) {
	t.Parallel()

	in := strings.Join([]string{
		"git push --force origin HEAD",
		"git push -f origin HEAD",
		"git push --force-with-lease",
		"force-push the branch",
		"force push the branch",
		"Push --Force origin",
		"database",
		"push --follow",
		"a forceful note",
		"prebase",
	}, "\n")
	got, n := SanitizeSpec(in)
	if n != 6 {
		t.Fatalf("removed = %d, want 6\n%s", n, got)
	}
	for _, kept := range []string{"database", "push --follow", "a forceful note", "prebase"} {
		if !strings.Contains(got, kept) {
			t.Fatalf("missing %q\n%s", kept, got)
		}
	}
}
