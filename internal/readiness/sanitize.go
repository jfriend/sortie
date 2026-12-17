package readiness

import (
	"regexp"
	"strings"
)

// RemovedHistoryNote replaces one line that told the builder to rewrite
// branch history. The line is this whole note, so a second pass leaves it.
const RemovedHistoryNote = "(Sortie removed a branch-history instruction; merge origin/main into the branch instead of rebasing.)"

// branchHistoryLine matches an instruction to rewrite branch history.
// The match is case-insensitive and uses whole words, so a word that only
// contains those letters, such as "database", stays.
//
// rebase and rebasing match. The past tense "rebased" does not: prose that
// reports a rebase already done stays as written. The refinement prompt
// forbids that prose as well; this pass removes the instruction forms.
//
// A match inside a fenced code block is removed the same way. The fence
// markers stay, because a fenced command is still an instruction the
// builder can copy.
var branchHistoryLine = regexp.MustCompile(`(?i)(?:` +
	`\brebase\b` +
	`|\brebasing\b` +
	`|\bgit\s+rebase\b` +
	`|\bpush\s+--force\b` +
	`|\bpush\s+-f\b` +
	`|--force-with-lease\b` +
	`|\bforce-push\b` +
	`|\bforce\s+push\b` +
	`|\breset\s+--hard\b` +
	`|\bsquash(?:ing)?\s+(?:(?:the|a|commit|commits)\s+){0,3}history\b` +
	`)`)

// SanitizeSpec removes lines that tell the builder to rewrite branch
// history. Each removed line is replaced with [RemovedHistoryNote].
// The returned count is the number of lines replaced. A second call on
// the result replaces nothing.
//
// A line matches when it contains rebase or rebasing (whole words), a
// force-push (push --force, push -f, --force-with-lease, force-push, or
// force push), reset --hard, or squash history. "rebased" is past-tense
// narration and stays. The same rules apply inside a code fence.
func SanitizeSpec(text string) (string, int) {
	if text == "" {
		return "", 0
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	removed := 0
	for i, line := range lines {
		if strings.TrimSpace(line) == RemovedHistoryNote {
			continue
		}
		if branchHistoryLine.MatchString(line) {
			lines[i] = RemovedHistoryNote
			removed++
		}
	}
	if removed == 0 && normalized == text {
		return text, 0
	}
	return strings.Join(lines, "\n"), removed
}
