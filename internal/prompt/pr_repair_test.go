package prompt

import (
	"strings"
	"testing"
)

func prRepairContinuation(migrations string) map[string]any {
	return map[string]any{"pr_repair": map[string]any{
		"trigger": "merge_queue_dequeue", "reasons": "removed from the merge queue at 2026-12-16T22:02:45Z (failed_checks)",
		"pr_number": 42, "pr_url": "u", "owner": "example", "repo": "repo", "branch": "sortie/101", "base": "main",
		"head_sha": "92b038e1", "round": 1, "max_rounds": 2,
		"failing_checks": []any{map[string]any{"name": "unit-tests", "conclusion": "FAILURE"}},
		"dequeue_reason": "failed_checks", "migration_dirs": migrations, "instructions": "",
	}}
}

func TestPRRepairBuiltinPrompt(t *testing.T) {
	t.Parallel()
	issue := map[string]any{"identifier": "101", "title": "Fix build"}
	got, builtin, err := BuildReactionTurnPrompt(mustParseAnalyze(t, "WORK"), issue, nil, 1, 3, prRepairContinuation("db/migrations/"))
	if err != nil || !builtin {
		t.Fatalf("BuildReactionTurnPrompt: builtin=%v err=%v", builtin, err)
	}
	for _, want := range []string{
		"## Repair the stalled pull request", "round 1 of 2", "pull request 42", "- unit-tests: FAILURE",
		"override any earlier instruction to stop", "merge origin/main into sortie/101 with git merge", "Never rebase",
		"Migrations live in db/migrations/", "next free number above the highest on origin/main",
		"do not arm auto-merge",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q:\n%s", want, got)
		}
	}
	none, _, err := BuildReactionTurnPrompt(mustParseAnalyze(t, "WORK"), issue, nil, 1, 3, prRepairContinuation(""))
	if err != nil || strings.Contains(none, "Migrations live in") {
		t.Errorf("prompt without migration dirs = %q, %v", none, err)
	}
	branch, builtin, err := BuildReactionTurnPrompt(mustParseAnalyze(t, "{{ if .pr_repair }}REPAIR {{ .pr_repair.pr_number }}{{ else }}WORK{{ end }}"), issue, nil, 1, 3, prRepairContinuation(""))
	if err != nil || builtin || branch != "REPAIR 42" {
		t.Errorf("operator branch = %q builtin=%v err=%v", branch, builtin, err)
	}
}
