// Package pathglob matches repository-relative paths against the glob
// patterns a workflow uses for protected paths.
package pathglob

import (
	"fmt"
	"path"
	"strings"
)

// Validate reports whether pattern is a repository-relative glob.
// Patterns use forward slashes. * and ? match inside one path segment.
// ** is a whole segment and matches across segments. A trailing /** also
// matches the directory it hangs from.
func Validate(pattern string) error {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return fmt.Errorf("must not be empty")
	}
	if strings.ContainsRune(pattern, 0) {
		return fmt.Errorf("must not contain a NUL")
	}
	if strings.Contains(pattern, "\\") {
		return fmt.Errorf("must use / as the separator")
	}
	if strings.HasPrefix(pattern, "/") || strings.Contains(pattern, ":") {
		return fmt.Errorf("must be a repository-relative path")
	}
	cleaned := path.Clean(pattern)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("must not contain a .. segment")
	}
	for seg := range strings.SplitSeq(pattern, "/") {
		if seg == "" {
			return fmt.Errorf("must not contain an empty path segment")
		}
		if seg == ".." {
			return fmt.Errorf("must not contain a .. segment")
		}
		if strings.Contains(seg, "**") && seg != "**" {
			return fmt.Errorf("** must be a whole path segment")
		}
		if err := validateSegment(seg); err != nil {
			return err
		}
	}
	return nil
}

func validateSegment(seg string) error {
	open := false
	for _, r := range seg {
		switch r {
		case '[':
			if open {
				return fmt.Errorf("has a nested character class")
			}
			open = true
		case ']':
			if !open {
				return fmt.Errorf("has an unmatched ]")
			}
			open = false
		}
	}
	if open {
		return fmt.Errorf("has an unmatched [")
	}
	return nil
}

// Match reports whether repoPath matches pattern. Both are slash-separated
// repository-relative paths. An invalid pattern matches nothing.
func Match(pattern, repoPath string) bool {
	if Validate(pattern) != nil {
		return false
	}
	repoPath = normalize(repoPath)
	if repoPath == "" || repoPath == "." {
		return false
	}
	return matchSegments(strings.Split(pattern, "/"), strings.Split(repoPath, "/"))
}

// CoversPrefix reports whether a change to the tree at prefix can touch a
// path pattern matches. A submodule change is that kind of change: the
// superproject diff names the submodule, not the files inside it.
func CoversPrefix(pattern, prefix string) bool {
	if Validate(pattern) != nil {
		return false
	}
	prefix = normalize(prefix)
	if prefix == "" {
		return false
	}
	if Match(pattern, prefix) {
		return true
	}
	pat := strings.TrimSuffix(strings.TrimSpace(pattern), "/")
	if strings.HasPrefix(pat, prefix+"/") {
		return true
	}
	literal := literalPrefix(pat)
	if literal == "" {
		return strings.Contains(pat, "**") || strings.ContainsAny(pat, "*?[")
	}
	if !strings.ContainsAny(pat, "*?[") {
		return false
	}
	return prefix == literal || strings.HasPrefix(prefix, literal+"/")
}

func literalPrefix(pattern string) string {
	var parts []string
	for seg := range strings.SplitSeq(pattern, "/") {
		if strings.ContainsAny(seg, "*?[") {
			break
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, "/")
}

func normalize(repoPath string) string {
	repoPath = strings.TrimSpace(repoPath)
	repoPath = strings.ReplaceAll(repoPath, "\\", "/")
	repoPath = strings.TrimPrefix(repoPath, "./")
	repoPath = path.Clean(repoPath)
	if repoPath == "." {
		return ""
	}
	return repoPath
}

func matchSegments(pat, segs []string) bool {
	for {
		if len(pat) == 0 {
			return len(segs) == 0
		}
		if pat[0] == "**" {
			if matchSegments(pat[1:], segs) {
				return true
			}
			if len(segs) == 0 {
				return false
			}
			segs = segs[1:]
			continue
		}
		if len(segs) == 0 || !matchSegment(pat[0], segs[0]) {
			return false
		}
		pat = pat[1:]
		segs = segs[1:]
	}
}

func matchSegment(pat, seg string) bool {
	for {
		if pat == "" {
			return seg == ""
		}
		switch pat[0] {
		case '*':
			rest := pat[1:]
			for {
				if matchSegment(rest, seg) {
					return true
				}
				if seg == "" {
					return false
				}
				seg = seg[1:]
			}
		case '?':
			if seg == "" {
				return false
			}
			pat = pat[1:]
			seg = seg[1:]
		case '[':
			end := strings.IndexByte(pat, ']')
			if end < 0 || seg == "" {
				return false
			}
			if !classMatch(pat[1:end], seg[0]) {
				return false
			}
			pat = pat[end+1:]
			seg = seg[1:]
		default:
			if seg == "" || pat[0] != seg[0] {
				return false
			}
			pat = pat[1:]
			seg = seg[1:]
		}
	}
}

func classMatch(class string, b byte) bool {
	negate := false
	if strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^") {
		negate = true
		class = class[1:]
	}
	matched := false
	for i := 0; i < len(class); i++ {
		if i+2 < len(class) && class[i+1] == '-' {
			if b >= class[i] && b <= class[i+2] {
				matched = true
				break
			}
			i += 2
			continue
		}
		if class[i] == b {
			matched = true
			break
		}
	}
	if negate {
		return !matched
	}
	return matched
}
