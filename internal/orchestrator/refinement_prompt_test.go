package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/prompt"
	"github.com/sortie-ai/sortie/internal/readiness"
)

// TestIssueWithSpecAndRefinedSpecBodyNameResolvedBranch verifies the
// scoring and stage-context sanitizers name the resolved target
// branch, so prompts and hooks never name different branches.
func TestIssueWithSpecAndRefinedSpecBodyNameResolvedBranch(t *testing.T) {
	t.Parallel()
	stored := readiness.RefinedMarker + "\n**" + readiness.RefinedHeading + "**\n\n- rebase on origin/main\n"
	want := readiness.RemovedHistoryNoteForBranch("epic/STAGE-1")

	issue := domain.Issue{ID: "iss-1", Identifier: "X-1"}
	got := issueWithSpec(issue, stored, "epic/STAGE-1")
	found := false
	for _, c := range got.Comments {
		if strings.Contains(c.Body, want) {
			found = true
		}
	}
	if !found {
		t.Errorf("issueWithSpec comments = %+v, want one naming %q", got.Comments, want)
	}
	if body := refinedSpecBody(stored, "epic/STAGE-1"); !strings.Contains(body, want) {
		t.Errorf("refinedSpecBody = %q, want the note %q", body, want)
	}
}

func renderRefinementPrompt(t *testing.T, title, body string) string {
	t.Helper()
	return renderRefinementPromptBranch(t, "", title, body, "main")
}

func renderRefinementPromptBranch(t *testing.T, template, title, body, branch string) string {
	t.Helper()
	out, err := stageTemplate(config.ReadinessStageConfig{Kind: config.StageKindSpecRefine, Prompt: template}).Render(
		map[string]any{"title": title, "description": body},
		nil,
		prompt.RunContext{},
		prompt.WithBaseBranch(branch),
	)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	return out
}

func TestRefinementPromptRequiresSettledDesign(t *testing.T) {
	t.Parallel()

	out := renderRefinementPrompt(t, "ISSUE-TITLE-MARK", "ISSUE-BODY-MARK")
	for _, want := range []string{
		"ISSUE-TITLE-MARK", "ISSUE-BODY-MARK",
		// 1: structurally formatted is not design-settled.
		"A well-formatted issue is not necessarily a settled one",
		"open-ended investigation",
		"read the relevant code and specify the concrete, minimal design",
		"the builder implements it and does not invent architecture",
		"needs a diagnosis-first pass that has to run the code, needs a human decision, or needs a stronger implementer",
		"write OPEN_QUESTION",
		"Do not send an open-ended brief to the builder",
		"cannot be settled from the issue and the code",
		"genuine product or architecture choice",
		"do not guess",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestRefinementPromptDescribesTheReadOnlyCheckout(t *testing.T) {
	t.Parallel()

	out := renderRefinementPrompt(t, "t", "b")
	for _, want := range []string{
		"read-only checkout of the repository",
		"search and read it with the read-only tools this session provides",
		"cannot edit files, run commands, or reach the network",
		"turns out to be empty or lacks the files you need, the checkout failed",
		"do not describe code you have not read",
		"limited number of turns",
		"search first, read only the files that matter",
		"write your answer before you run out",
		"Verify that every path, function, and type you name exists",
		"Find the existing behaviour in the touched code that must stay intact",
		"Find the production entry point that new tests must exercise",
		"as paths you verified exist",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	for _, stale := range []string{"empty scratch directory", "the repository is not checked out", "Read only code you can actually reach", "Grep, Glob, and Read", "Sortie sandbox"} {
		if strings.Contains(out, stale) {
			t.Errorf("prompt still says %q", stale)
		}
	}
}

func TestRefinementPromptRequiresTheSpecSections(t *testing.T) {
	t.Parallel()

	out := renderRefinementPrompt(t, "t", "b")
	var order []string
	for _, heading := range []string{
		"## Acceptance criteria",
		"## Files and areas",
		// 2a and 2b.
		"## Invariants to preserve",
		"## Production test entry point",
		// 3.
		"## Non-goals / keep it minimal",
		"## Test plan",
	} {
		at := strings.Index(out, heading)
		if at < 0 {
			t.Fatalf("prompt missing heading %q", heading)
		}
		order = append(order, heading)
		if len(order) > 1 && at < strings.Index(out, order[len(order)-2]) {
			t.Errorf("heading %q is out of order", heading)
		}
	}
	for _, want := range []string{
		"lifecycle hooks, timeouts, cleanup and ownership of resources, and error paths",
		"the public entry point the new tests must exercise",
		"do not test only internal helpers or test-only hooks",
		"must not refactor, add, or over-engineer",
		"extra retries, wrappers, configuration, or unrelated abstractions",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestRefinementPromptKeepsTheTestPlanInTheSandbox(t *testing.T) {
	t.Parallel()

	out := renderRefinementPrompt(t, "t", "b")
	for _, want := range []string{
		"only commands that run in a normal local check of this repository",
		"its test runner, its static checks",
		"must never depend on a shared runner, a production host",
		"## Post-merge checks (informational)",
		"keep it out of the acceptance criteria and the test plan",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	for _, stale := range []string{"go test", "go vet", "Sortie sandbox"} {
		if strings.Contains(out, stale) {
			t.Errorf("prompt still says %q", stale)
		}
	}
}

func TestRefinementPromptKeepsTheExistingContract(t *testing.T) {
	t.Parallel()

	out := renderRefinementPrompt(t, "t", "b")
	for _, want := range []string{
		"Do not tell it to rebase, force-push, reset, squash, or rewrite history",
		"merge origin/main into the branch",
		"Write exactly one of these two shapes",
		"\nREFINED_SPEC\n",
		"\nOPEN_QUESTION\n",
		"do not guess",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	// A shape line must stay alone on its line: ParseRefinement matches the
	// whole trimmed line, so prose that merely starts with one is harmless
	// but a changed shape name would stop the parse.
	if strings.Count(out, "\nREFINED_SPEC\n") != 1 || strings.Count(out, "\nOPEN_QUESTION\n") != 1 {
		t.Error("REFINED_SPEC and OPEN_QUESTION must each appear alone on exactly one line")
	}
	if strings.Contains(out, "You do not make design decisions") {
		t.Error("prompt still forbids design decisions")
	}
}

func TestRefinementPromptRendersTheConfiguredBaseBranch(t *testing.T) {
	t.Parallel()

	out := renderRefinementPromptBranch(t, "", "t", "b", "develop")
	if !strings.Contains(out, "merge origin/develop into the branch") || !strings.Contains(out, "cut from develop") {
		t.Fatalf("prompt = %q, want the configured base branch", out)
	}
	if strings.Contains(out, "origin/main") {
		t.Fatalf("prompt still names origin/main: %q", out)
	}
}

func TestRefinementPromptUsesACustomBody(t *testing.T) {
	t.Parallel()

	out := renderRefinementPromptBranch(t, "Custom {{ .issue.title }} on {{ .base_branch }}", "ISSUE-TITLE-MARK", "body", "release/2.0")
	if out != "Custom ISSUE-TITLE-MARK on release/2.0" {
		t.Fatalf("rendered custom prompt = %q", out)
	}
}

// A spec written to the new template must parse, survive the sanitizer
// unchanged, and score as a ready, settled issue, so the one refinement
// pass does not park the issue it just refined.
func TestRefinedSpecFromTheTemplateParsesAndScoresReady(t *testing.T) {
	t.Parallel()

	spec := "REFINED_SPEC\n" +
		"## Acceptance criteria\n- Manager.Accept closes the peer once when the pre-auth timeout fires.\n- Existing accepted peers are unaffected.\n\n" +
		"## Files and areas\n- internal/ssh/manager.go\n\n" +
		"## Invariants to preserve\n- watchPreAuth and PreAuthTimeout keep their current behaviour.\n- closePeer stays the only owner of peer cleanup.\n\n" +
		"## Production test entry point\n- Manager.Accept, not the internal helpers.\n\n" +
		"## Non-goals / keep it minimal\n- No extra retry loop, wrapper type, or new configuration.\n\n" +
		"## Test plan\n- go test ./internal/ssh/ -run TestManagerAccept\n- go vet ./internal/ssh/\n\n" +
		"## Post-merge checks (informational)\n- Watch the shared runner for one nightly run.\n"
	parsed := readiness.ParseRefinement(spec)
	if parsed.Outcome != readiness.OutcomeSpec {
		t.Fatalf("outcome = %v, want spec", parsed.Outcome)
	}
	if cleaned, n := readiness.SanitizeSpec(parsed.Spec); n != 0 || cleaned != parsed.Spec {
		t.Fatalf("sanitizer changed the template-shaped spec (%d lines): %s", n, cleaned)
	}

	issue := domain.Issue{
		ID:          "1",
		Identifier:  "T-1",
		Title:       "Investigate why Accept leaks a peer",
		Description: "Find the root cause of the peer leak after a pre-auth timeout.",
	}
	score := func(issue domain.Issue) readiness.Report {
		t.Helper()
		in := readiness.Input{Title: issue.Title, Body: issue.Description}
		for _, c := range issue.Comments {
			in.Comments = append(in.Comments, c.Body)
		}
		report, err := (readiness.Heuristic{}).Score(context.Background(), in, readiness.DefaultSettings())
		if err != nil {
			t.Fatalf("Score: %v", err)
		}
		return report
	}
	if before := score(issue); !before.DesignUnsettled {
		t.Fatalf("the bare investigation issue was not flagged: %+v", before)
	}

	stored := readiness.RenderSpecComment(parsed.Spec)
	after := score(issueWithSpec(issue, stored, "main"))
	if after.DesignUnsettled || after.Verdict != readiness.VerdictReady {
		t.Fatalf("refined issue = %+v, want a settled ready issue", after)
	}
}
