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

var targetBranchLinePattern = regexp.MustCompile(`(?i)^\s*(?:[-*+]|\d+[.)])?\s*(?:\*\*)?(?:target branch|base branch)(?:\*\*)?\s*:\s*(?:\*\*)?\s*(?:` + "`" + `([^` + "`" + `\s]+)` + "`" + `|(\S+))\s*(?:\*\*)?\s*$`)

var targetBranchValuePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// ParseTargetBranch reads the target branch declared in an issue
// description. A declaration is a whole line (never inside a fenced code
// block or a quoted line) of the form `Target branch: <name>` or
// `Base branch: <name>`, case-insensitive, with an optional bullet,
// bold markers and backticks around the value, and no trailing tokens.
// One leading `origin/` or `refs/heads/` prefix is stripped. Repeated
// identical declarations are allowed; distinct ones are ambiguous. The
// returned value is validated by [ValidateTargetBranch] against the
// issue identifier; errors never carry the declared value.
func ParseTargetBranch(description, identifier string) (string, bool, error) {
	text := strings.ReplaceAll(description, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	var found string
	inFence := false
	var fenceMarker string
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if marker := fenceLineMarker(trimmed); marker != "" {
			if !inFence {
				inFence = true
				fenceMarker = marker
			} else if strings.HasPrefix(marker, fenceMarker) {
				inFence = false
				fenceMarker = ""
			}
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		m := targetBranchLinePattern.FindStringSubmatch(line)
		if m == nil {
			continue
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

func fenceLineMarker(trimmed string) string {
	for _, marker := range []string{"```", "~~~"} {
		if strings.HasPrefix(trimmed, marker) {
			return marker
		}
	}
	return ""
}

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

// EffectiveTargetBranch resolves the branch a dispatch targets. When
// fromBody is set, a declaration in the issue description wins;
// otherwise, and when the body declares none, the configured branch
// (or [DefaultTargetBranch] when empty) is the target. Issue bodies
// are untrusted: a malformed declaration is an error, never a silent
// fall back to the configured branch.
func EffectiveTargetBranch(issue Issue, configured string, fromBody bool) (string, error) {
	fallback := strings.TrimSpace(configured)
	if fallback == "" {
		fallback = DefaultTargetBranch
	}
	if !fromBody {
		return fallback, nil
	}
	declared, ok, err := ParseTargetBranch(issue.Description, issue.Identifier)
	if err != nil {
		return "", err
	}
	if !ok {
		return fallback, nil
	}
	return declared, nil
}
