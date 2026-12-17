package readiness

import (
	"strings"
)

// DispatchNote is the sentence under the score. Gated is false on every
// lane the refinement gate does not hold: the score does not change
// dispatch. Gated is true on a lane the gate holds.
func DispatchNote(gated bool) string {
	if gated {
		return "This lane is gated. A triggering verdict is not sent to the lane agent. Sortie runs at most one refinement pass, then either dispatches or parks the issue."
	}
	return "Report only. This score does not block, delay, label, park, or change dispatch."
}

// RenderComment formats report as the single tracker comment. The body
// starts with [Marker] so a later dispatch can find and edit it.
// The same report always renders the same text.
func RenderComment(report Report) string {
	return renderComment(report, false)
}

// RenderGatedComment is [RenderComment] for an issue on a gated lane.
func RenderGatedComment(report Report) string {
	return renderComment(report, true)
}

func renderComment(report Report, gated bool) string {
	var b strings.Builder
	b.WriteString(Marker)
	b.WriteString("\n\n")
	b.WriteString("**Issue readiness: ")
	b.WriteString(FormatScore(report.Score))
	b.WriteString("/5 (")
	b.WriteString(string(report.Verdict))
	b.WriteString(")**\n\n")
	b.WriteString(DispatchNote(gated))
	b.WriteString("\n\n")
	b.WriteString("| Criterion | Result | Reason |\n")
	b.WriteString("| --- | --- | --- |\n")
	for _, c := range report.Criteria {
		b.WriteString("| ")
		b.WriteString(tableCell(c.Name))
		b.WriteString(" | ")
		b.WriteString(tableCell(string(c.Grade)))
		b.WriteString(" | ")
		b.WriteString(tableCell(c.Reason))
		b.WriteString(" |\n")
	}
	b.WriteString("\n### What would make this ready\n\n")
	gaps := 0
	for _, c := range report.Criteria {
		if c.Grade == GradePass || c.Gap == "" {
			continue
		}
		gaps++
		b.WriteString("- ")
		b.WriteString(oneLine(c.Gap))
		b.WriteString("\n")
	}
	if gaps == 0 {
		b.WriteString("- Nothing. Every criterion passed.\n")
	}
	return b.String()
}

func tableCell(s string) string {
	s = strings.ReplaceAll(s, "|", "/")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
