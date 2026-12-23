package readiness

import (
	"strings"
)

// The design check separates "structurally formatted" from
// "design-settled". An issue can have acceptance criteria, files, and a
// test plan and still be an open-ended investigation: the fix approach is
// not decided, so an implementing agent would have to invent it. The
// check is deterministic text matching, like the rest of [Heuristic].
//
// It reads the original title and body, with fenced code, inline code,
// and URLs removed. It reports an unsettled design when the text asks for
// an investigation and nothing settles the fix. Either of these settles it:
//
//   - a fix-shaped heading (Proposed fix, Approach, Design, and so on)
//     with real content under it, or a "Fix:" style line with content,
//     and no investigation phrase of its own;
//   - a refined-spec comment, which is the refinement pass's answer: it
//     either settled the design or parked the issue with a question.
//
// An unsettled design grades the questions criterion at most partial and
// holds a ready verdict at borderline. It never fails an issue by itself
// and never changes a verdict that is already below ready.

// defaultUnsettledPatterns are the investigation phrases. Each matches as whole
// words, ignoring case. They are deliberately specific: a bare "find" or
// "cause" is not a signal, and neither is "diagnostics" or "investigated".
var defaultUnsettledPatterns = []string{
	`(?i)\binvestigat(?:e|ion)\b`,
	`(?i)\bdiagnos(?:e|is|ing)\b`,
	`(?i)\b(?:find|identify|determine|establish|understand|track[ \t]+down)[ \t]+(?:out[ \t]+)?(?:the[ \t]+)?(?:root[ \t-]+)?cause\b`,
	`(?i)\broot[ \t-]+cause[ \t]+(?:is[ \t]+|remains[ \t]+)?(?:unknown|unclear|not[ \t]+known|not[ \t]+yet[ \t]+known)\b`,
	`(?i)\b(?:unknown|unclear)[ \t]+(?:root[ \t-]+)?cause\b`,
	`(?i)\b(?:figure|work|find)[ \t]+out[ \t]+(?:why|how|what|whether|if)\b`,
	`(?i)\bdetermine[ \t]+(?:why|how|whether|if)\b`,
	`(?i)\blook(?:ing)?[ \t]+into[ \t]+(?:why|how|whether|if)\b`,
	`(?i)\bnot[ \t]+(?:yet[ \t]+)?sure[ \t]+(?:why|how|what|whether|if)\b`,
	`(?i)\bno[ \t]+idea[ \t]+(?:why|how|what)\b`,
	`(?i)\bneeds?[ \t]+(?:further[ \t]+|more[ \t]+)?(?:investigation|diagnosis|analysis)\b`,
	`(?i)\b(?:explore|evaluate|compare)[ \t]+(?:the[ \t]+)?(?:options|approaches|alternatives)\b`,
	`(?i)\b(?:fix|approach|design|solution)[ \t]+(?:is[ \t]+)?(?:undecided|not[ \t]+(?:yet[ \t]+)?(?:decided|settled|known))\b`,
}

// defaultNegatedBeforePatterns match the words just before a phrase that turn it into
// "do not investigate" rather than a request to investigate.
var defaultNegatedBeforePatterns = []string{`(?i)(?:\bnot|n't|\bno[ \t]+need[ \t]+to|\bwithout|\bnever|\bavoid|\bno[ \t]+further)[ \t]+(?:\w+[ \t]+){0,2}$`}

// defaultSettledHeadings are headings whose section states the fix.
var defaultSettledHeadings = []string{
	"proposed fix",
	"suggested fix",
	"fix",
	"fix approach",
	"proposed approach",
	"approach",
	"proposed solution",
	"solution",
	"proposed design",
	"design",
	"technical approach",
	"technical design",
	"implementation plan",
	"implementation",
}

// defaultSettledInlinePatterns is a "Fix: ..." style line with content after the label.
var defaultSettledInlinePatterns = []string{`(?im)^[ \t]*(?:[-*+][ \t]+)?(?:\*\*|__)?(?:proposed[ \t]+|suggested[ \t]+)?(?:fix|solution|approach|design|implementation[ \t]+plan)(?:\*\*|__)?[ \t]*:(?:\*\*|__)?[ \t]*(\S.*)$`}

// minSettledChars is the least content that counts as a stated fix.
const minSettledChars = 20

// unsettledSignal returns the earliest investigation phrase in text,
// lower-cased, or "" when there is none.
func unsettledSignal(text string, cfg resolvedSettings) string {
	best := ""
	bestAt := -1
	for _, re := range cfg.designUnsettledPatterns {
		for _, loc := range re.FindAllStringIndex(text, -1) {
			start := max(loc[0]-40, 0)
			if anyPattern(text[start:loc[0]], cfg.designNegatedBeforePatterns) {
				continue
			}
			if bestAt < 0 || loc[0] < bestAt {
				bestAt = loc[0]
				best = strings.Join(strings.Fields(text[loc[0]:loc[1]]), " ")
			}
			break
		}
	}
	return strings.ToLower(best)
}

// fixStated reports whether prose names a concrete fix: a fix-shaped
// heading or a labelled line with real content that is not itself a
// request to investigate.
func fixStated(prose string, cfg resolvedSettings) bool {
	for _, sec := range sections(prose) {
		if !headingMatch(sec.title, cfg.designSettledHeadings) {
			continue
		}
		if contentLen(sec.body) >= minSettledChars && unsettledSignal(sec.body, cfg) == "" {
			return true
		}
	}
	for _, re := range cfg.designSettledInlinePatterns {
		for _, m := range re.FindAllStringSubmatch(prose, -1) {
			content := m[0]
			if len(m) > 1 && m[1] != "" {
				content = m[1]
			}
			if contentLen(content) >= minSettledChars && unsettledSignal(content, cfg) == "" {
				return true
			}
		}
	}
	return false
}

// hasRefinedSpec reports whether any comment is a refined spec.
func hasRefinedSpec(comments []string) bool {
	for _, c := range comments {
		if strings.Contains(c, RefinedMarker) {
			return true
		}
	}
	return false
}

// designSignal returns the investigation phrase that leaves the design
// unsettled, or "" when the design is settled or no signal is present.
func designSignal(in Input, cfg resolvedSettings) string {
	if hasRefinedSpec(in.Comments) {
		return ""
	}
	signal := unsettledSignal(stripCode(stripFences(in.Title+"\n"+in.Body)), cfg)
	if signal == "" {
		return ""
	}
	if fixStated(stripFences(in.Body), cfg) {
		return ""
	}
	return signal
}

const designGap = "State the concrete fix under a Proposed fix or Approach heading, or request a refinement pass that settles the design before a builder starts."

// applyDesign grades the questions criterion at most partial when the
// design is unsettled. A criterion that is already partial or fail keeps
// its grade and gains the design reason and gap.
func applyDesign(c Criterion, signal string) Criterion {
	reason := "Open-ended investigation (" + signal + ") and no settled fix approach."
	if c.Grade == GradePass {
		c.Grade = GradePartial
		c.Reason = reason
		c.Gap = designGap
		return c
	}
	c.Reason = strings.TrimSuffix(c.Reason, ".") + "; " + reason
	c.Gap = strings.TrimSpace(c.Gap + " " + designGap)
	return c
}
