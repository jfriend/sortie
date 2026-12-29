package readiness

import (
	"strings"
)

// RefinedMarker is the hidden HTML comment on the one refined-spec
// comment. The comment feed keeps a comment that carries it. The
// readiness scorer scores it with the issue body.
const RefinedMarker = "<!-- sortie:refined-spec -->"

// RefinedHeading is the first visible line of the refined-spec comment.
const RefinedHeading = "Refined spec (added by Sortie refinement, original issue unchanged)"

// ParkMarker identifies the comment posted when an issue is parked
// after its one refinement pass.
const ParkMarker = "<!-- sortie:refinement-park -->"

// Outcome is what a refinement session returned.
type Outcome int

const (
	// OutcomeUnusable is text that is neither a spec nor an open question.
	OutcomeUnusable Outcome = iota
	// OutcomeSpec is a refined spec the caller can post.
	OutcomeSpec
	// OutcomeQuestion is one or more open questions.
	OutcomeQuestion
)

// Parsed is the structured result of a refinement session's final text.
type Parsed struct {
	Outcome   Outcome
	Spec      string
	Questions []string
}

// ParseRefinement reads the session's final text. An OPEN_QUESTION
// block wins over a spec in the same text, in either order: a real
// question is not guessed past. A question block with no questions is
// unusable even when a spec follows. The returned spec does not include
// the marker or the heading; [RenderSpecComment] adds those.
func ParseRefinement(text string) Parsed {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	qAt := sectionLine(lines, "OPEN_QUESTION")
	sAt := sectionLine(lines, "REFINED_SPEC")
	if qAt >= 0 {
		questions := bulletLines(lines[qAt+1:])
		if len(questions) == 0 {
			return Parsed{Outcome: OutcomeUnusable}
		}
		return Parsed{Outcome: OutcomeQuestion, Questions: questions}
	}
	if sAt >= 0 {
		body := strings.TrimSpace(strings.Join(lines[sAt+1:], "\n"))
		if body == "" {
			return Parsed{Outcome: OutcomeUnusable}
		}
		return Parsed{Outcome: OutcomeSpec, Spec: body}
	}
	return Parsed{Outcome: OutcomeUnusable}
}

func sectionLine(lines []string, name string) int {
	for i, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), name) {
			return i
		}
	}
	return -1
}

func bulletLines(lines []string) []string {
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if len(out) > 0 {
				break
			}
			continue
		}
		if strings.EqualFold(trimmed, "REFINED_SPEC") {
			break
		}
		trimmed = strings.TrimPrefix(trimmed, "- ")
		trimmed = strings.TrimPrefix(trimmed, "* ")
		trimmed = strings.TrimSpace(trimmed)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// RenderSpecComment is the one refined-spec comment. spec is the body
// under the heading, without the marker.
func RenderSpecComment(spec string) string {
	var b strings.Builder
	b.WriteString(RefinedMarker)
	b.WriteString("\n\n**")
	b.WriteString(RefinedHeading)
	b.WriteString("**\n\n")
	b.WriteString(strings.TrimSpace(spec))
	b.WriteString("\n")
	return b.String()
}

// RenderParkComment is the comment posted with the park label.
// reason is "not_ready", "open_question", "failed", or
// "checkout_failed". detail is what is still missing, the questions,
// or the failure.
func RenderParkComment(label, reason string, detail []string) string {
	var b strings.Builder
	b.WriteString(ParkMarker)
	b.WriteString("\n\n")
	switch reason {
	case "open_question":
		b.WriteString("Sortie did not dispatch this issue. The refinement pass found an open question and did not guess.\n\n")
	case "checkout_failed":
		b.WriteString("Sortie did not dispatch this issue. The refinement checkout could not be prepared, so no refinement session ran. This is an infrastructure failure, not an open question.\n\n")
	case "failed":
		b.WriteString("Sortie did not dispatch this issue. The refinement pass failed and will not be run again.\n\n")
	default:
		b.WriteString("Sortie did not dispatch this issue. It is still not ready after one refinement pass, and it will not be refined again.\n\n")
	}
	if len(detail) > 0 {
		b.WriteString("What's missing:\n\n")
		for _, line := range detail {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			b.WriteString("- ")
			b.WriteString(oneLine(line))
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("Remove the ")
	b.WriteString(label)
	if reason == "checkout_failed" {
		b.WriteString(" label to retry the same refinement stage. Sortie will not dispatch the coding lane for this issue while the label is present.\n")
	} else {
		b.WriteString(" label after this is resolved. Sortie will score the issue again and will not run another refinement.\n")
	}
	return b.String()
}
