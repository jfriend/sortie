package domain

import (
	"errors"
	"regexp"
	"strings"
)

// ErrTargetBranchInvalid reports a declared target branch that fails
// validation. The error never carries the declared value.
var ErrTargetBranchInvalid = errors.New("invalid target branch declaration")

// ErrTargetBranchAmbiguous reports two distinct declared target branches.
var ErrTargetBranchAmbiguous = errors.New("ambiguous target branch declaration")

// TargetBranchErrorKind names the kind of a target-branch declaration
// error for logging, without the declared value. It returns "" for any
// other error.
// TargetBranchErrorForKind returns the sentinel declaration error for
// a kind named by [TargetBranchErrorKind]; an unknown kind reads as
// invalid, so a hold never carries a nil error.
func TargetBranchErrorForKind(kind string) error {
	if kind == "ambiguous" {
		return ErrTargetBranchAmbiguous
	}
	return ErrTargetBranchInvalid
}

func TargetBranchErrorKind(err error) string {
	switch {
	case errors.Is(err, ErrTargetBranchAmbiguous):
		return "ambiguous"
	case errors.Is(err, ErrTargetBranchInvalid):
		return "invalid"
	default:
		return ""
	}
}

// targetBranchLinePattern is the strict declaration grammar: single
// ASCII spaces in the separator positions, no tabs, no non-breaking
// spaces, no trailing whitespace. A line that presents the label and a
// colon in any looser form (see targetBranchCandidate) but does not
// match this pattern is a malformed declaration, not an absent one.
var targetBranchLinePattern = regexp.MustCompile(`(?i)^[ ]{0,3}(?:(?:[-*+]|\d+[.)]) )?(?:\*\*)?(?:target branch|base branch)(?:\*\*)?:(?:\*\*)? (?:\*\*)?(?:` + "`" + `([^` + "`" + `\s]+)` + "`" + `|(\S+))(?:\*\*)?$`)

var targetBranchValuePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// ParseTargetBranch reads the target branch declared in an issue
// description. A declaration is a whole line (never inside a fenced
// code block, an HTML comment, or a quoted line) of the form
// `Target branch: <name>` or `Base branch: <name>`, case-insensitive,
// with single ASCII spaces as separators, an optional bullet, bold
// markers and backticks around the value, and no trailing tokens or
// whitespace. A line that presents the label and a colon in a looser
// form (empty value, trailing tokens, tabs, non-breaking spaces, a
// byte-order mark, irregular spacing, a space before the colon) is
// malformed and fails with
// [ErrTargetBranchInvalid] rather than being ignored. One leading
// `origin/` or `refs/heads/` prefix is stripped. Repeated identical
// declarations are allowed; distinct ones are ambiguous. The returned
// value is validated by [ValidateTargetBranch] against the issue
// identifier; errors never carry the declared value.
func ParseTargetBranch(description, identifier string) (string, bool, error) {
	text := strings.ReplaceAll(description, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	var found string
	var fence *fenceRun
	inComment := false
	for line := range strings.SplitSeq(text, "\n") {
		// Fences are tracked on the raw line before HTML comments are
		// stripped, so a comment marker inside a fence never opens a
		// comment that hides a later real declaration.
		if fence != nil {
			if run, rest, ok := parseFenceRun(strings.TrimSpace(line)); ok &&
				run.char == fence.char && run.length >= fence.length && strings.TrimSpace(rest) == "" {
				fence = nil
			}
			continue
		}
		cleaned, stripped := stripHTMLComments(line, inComment)
		inComment = stripped
		trimmed := strings.TrimSpace(cleaned)
		if run, _, ok := parseFenceRun(trimmed); ok {
			fence = &run
			continue
		}
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		if !targetBranchCandidate(cleaned) {
			continue
		}
		m := targetBranchLinePattern.FindStringSubmatch(cleaned)
		if m == nil {
			return "", false, ErrTargetBranchInvalid
		}
		value := m[1]
		if value == "" {
			value = m[2]
		}
		value = strings.Trim(value, "*")
		for _, prefix := range []string{"refs/heads/", "origin/"} {
			if rest, ok := strings.CutPrefix(value, prefix); ok {
				value = rest
				break
			}
		}
		if found == "" {
			found = value
			continue
		}
		if found != value {
			return "", false, ErrTargetBranchAmbiguous
		}
	}
	if found == "" {
		return "", false, nil
	}
	if err := ValidateTargetBranch(found, identifier); err != nil {
		return "", false, err
	}
	return found, true, nil
}

// fenceRun is one opening or closing fence marker run: its character
// (backtick or tilde) and its length in characters.
type fenceRun struct {
	char   byte
	length int
}

// parseFenceRun reports the fence run a trimmed line starts with and
// the rest of the line after the run. A run needs at least three
// identical marker characters.
func parseFenceRun(trimmed string) (fenceRun, string, bool) {
	if trimmed == "" || (trimmed[0] != '`' && trimmed[0] != '~') {
		return fenceRun{}, "", false
	}
	length := 0
	for length < len(trimmed) && trimmed[length] == trimmed[0] {
		length++
	}
	if length < 3 {
		return fenceRun{}, "", false
	}
	return fenceRun{char: trimmed[0], length: length}, trimmed[length:], true
}

// stripHTMLComments removes HTML comment spans from one line. inComment
// carries an unterminated comment from a previous line; the returned
// bool reports whether the line ends inside a comment. When a comment
// was removed, trailing ASCII spaces left behind by the removal are
// trimmed so a declaration followed by a comment still parses strictly.
func stripHTMLComments(line string, inComment bool) (string, bool) {
	removed := false
	var out strings.Builder
	rest := line
	for {
		if inComment {
			end := strings.Index(rest, "-->")
			if end < 0 {
				return strings.TrimRight(out.String(), " "), true
			}
			rest = rest[end+len("-->"):]
			inComment = false
			removed = true
			continue
		}
		start := strings.Index(rest, "<!--")
		if start < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:start])
		removed = true
		rest = rest[start+len("<!--"):]
		inComment = true
	}
	cleaned := out.String()
	if removed {
		cleaned = strings.TrimRight(cleaned, " ")
	}
	return cleaned, inComment
}

// targetBranchCandidate reports whether a line presents the target or
// base branch label followed by a colon, in any spacing form. It runs
// on a normalized copy (non-breaking spaces folded to spaces, a
// leading byte-order mark removed) so irregular whitespace still
// counts as presenting the label; the strict pattern then decides
// whether the line is a well-formed declaration.
func targetBranchCandidate(line string) bool {
	s := strings.TrimPrefix(line, "\ufeff")
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.TrimSpace(s)
	s = targetBranchBulletPattern.ReplaceAllString(s, "")
	s = strings.TrimPrefix(s, "**")
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return false
	}
	first := strings.ToLower(strings.ReplaceAll(fields[0], "*", ""))
	second := strings.ToLower(strings.ReplaceAll(fields[1], "*", ""))
	if first != "target" && first != "base" {
		return false
	}
	if second == "branch:" || strings.HasPrefix(second, "branch:") {
		return true
	}
	// A colon separated by whitespace ("Target branch : name") still
	// presents the label, so the line is a candidate and the strict
	// pattern rejects it as malformed instead of ignoring it.
	return second == "branch" && len(fields) > 2 && strings.HasPrefix(fields[2], ":")
}

var targetBranchBulletPattern = regexp.MustCompile(`^(?:[-*+]|\d+[.)])?\s*`)

// ValidateTargetBranch reports whether value is a branch name safe to
// hand to hooks and prompts as data: a narrow character whitelist plus
// the git ref-format rules (no `..`, `//`, `/.`, trailing `/` or `.`,
// or a component ending `.lock`), never `HEAD` and never the issue's
// own work branch (`sortie/<identifier>`). The error never carries the
// value.
func ValidateTargetBranch(value, identifier string) error {
	if len(value) == 0 || len(value) > 255 || !targetBranchValuePattern.MatchString(value) {
		return ErrTargetBranchInvalid
	}
	if value == "HEAD" {
		return ErrTargetBranchInvalid
	}
	if identifier != "" && value == "sortie/"+identifier {
		return ErrTargetBranchInvalid
	}
	if strings.Contains(value, "..") || strings.Contains(value, "//") || strings.Contains(value, "/.") {
		return ErrTargetBranchInvalid
	}
	if strings.HasSuffix(value, "/") || strings.HasSuffix(value, ".") {
		return ErrTargetBranchInvalid
	}
	for component := range strings.SplitSeq(value, "/") {
		if component == "" || component == "." || component == ".." || strings.HasSuffix(component, ".lock") {
			return ErrTargetBranchInvalid
		}
	}
	return nil
}

// DefaultTargetBranch is the effective target when neither the issue
// declares one nor the configuration names one.
const DefaultTargetBranch = "main"

// TargetBranchResolution is the outcome of resolving one issue's
// target branch: the branch itself, whether an issue-body declaration
// supplied it, and the configured branch it fell back to when it did
// not. Planning happens once per dispatch and the resolution is
// carried to execution, so a hot reload between the two cannot change
// the branch mid-dispatch.
type TargetBranchResolution struct {
	Branch     string
	Declared   bool
	Configured string
}

// ResolveTargetBranch resolves the branch a dispatch targets. When
// fromBody is set, a declaration in the issue description wins;
// otherwise, and when the body declares none, the configured branch
// (or [DefaultTargetBranch] when empty) is the target. Issue bodies
// are untrusted: a malformed declaration is an error, never a silent
// fall back to the configured branch.
func ResolveTargetBranch(issue Issue, configured string, fromBody bool) (TargetBranchResolution, error) {
	fallback := strings.TrimSpace(configured)
	if fallback == "" {
		fallback = DefaultTargetBranch
	}
	resolution := TargetBranchResolution{Branch: fallback, Configured: fallback}
	if !fromBody {
		return resolution, nil
	}
	declared, ok, err := ParseTargetBranch(issue.Description, issue.Identifier)
	if err != nil {
		return TargetBranchResolution{}, err
	}
	if ok {
		resolution.Branch = declared
		resolution.Declared = true
	}
	return resolution, nil
}

// EffectiveTargetBranch is [ResolveTargetBranch] without the declared
// and configured detail.
func EffectiveTargetBranch(issue Issue, configured string, fromBody bool) (string, error) {
	resolution, err := ResolveTargetBranch(issue, configured, fromBody)
	if err != nil {
		return "", err
	}
	return resolution.Branch, nil
}
