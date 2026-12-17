package readiness

import (
	"strings"
	"testing"
)

func TestParseRefinement(t *testing.T) {
	t.Parallel()

	spec := ParseRefinement("REFINED_SPEC\n## Acceptance criteria\n- done when it builds\n")
	if spec.Outcome != OutcomeSpec || !strings.Contains(spec.Spec, "Acceptance criteria") {
		t.Fatalf("spec = %+v", spec)
	}

	question := ParseRefinement("OPEN_QUESTION\n- which account owns the data\n")
	if question.Outcome != OutcomeQuestion || len(question.Questions) != 1 || question.Questions[0] != "which account owns the data" {
		t.Fatalf("question = %+v", question)
	}

	both := ParseRefinement("OPEN_QUESTION\n- which one\n\nREFINED_SPEC\n## Acceptance criteria\n- guessed\n")
	if both.Outcome != OutcomeQuestion {
		t.Fatalf("a question ahead of a spec = %+v, want the question", both)
	}
	after := ParseRefinement("REFINED_SPEC\n## Acceptance criteria\n- guessed\n\nOPEN_QUESTION\n- which one\n")
	if after.Outcome != OutcomeQuestion || len(after.Questions) != 1 || after.Questions[0] != "which one" {
		t.Fatalf("a question after a spec = %+v, want the question", after)
	}
	emptyQ := ParseRefinement("REFINED_SPEC\n## Acceptance criteria\n- guessed\n\nOPEN_QUESTION\n")
	if emptyQ.Outcome != OutcomeUnusable {
		t.Fatalf("a question marker with no question = %+v, want unusable", emptyQ)
	}

	if got := ParseRefinement("I rewrote the design."); got.Outcome != OutcomeUnusable {
		t.Fatalf("prose = %+v, want unusable", got)
	}
}

func TestRenderSpecAndParkComments(t *testing.T) {
	t.Parallel()

	spec := RenderSpecComment("## Acceptance criteria\n- it builds\n")
	if !strings.Contains(spec, RefinedMarker) || !strings.Contains(spec, RefinedHeading) {
		t.Fatalf("spec comment = %s", spec)
	}
	if strings.Contains(spec, Marker) {
		t.Fatalf("spec comment carries the readiness marker: %s", spec)
	}

	park := RenderParkComment("needs-input", "open_question", []string{"which account owns the data"})
	if !strings.Contains(park, ParkMarker) || !strings.Contains(park, "which account owns the data") || !strings.Contains(park, "needs-input") {
		t.Fatalf("park comment = %s", park)
	}
	if !strings.Contains(park, "will not run another refinement") && !strings.Contains(park, "will not be refined again") && !strings.Contains(park, "does not guess") {
		if !strings.Contains(park, "did not guess") {
			t.Fatalf("park comment does not say the pass is finished: %s", park)
		}
	}
}

func TestDispatchNote(t *testing.T) {
	t.Parallel()

	if !strings.Contains(DispatchNote(false), "does not block") {
		t.Fatalf("report note = %s", DispatchNote(false))
	}
	if !strings.Contains(DispatchNote(true), "gated") {
		t.Fatalf("gated note = %s", DispatchNote(true))
	}
	report := Report{Score: 4, Verdict: VerdictReady}
	if strings.Contains(RenderComment(report), "gated") {
		t.Fatal("RenderComment used the gated sentence")
	}
	if !strings.Contains(RenderGatedComment(report), "gated") {
		t.Fatal("RenderGatedComment omitted the gated sentence")
	}
}
