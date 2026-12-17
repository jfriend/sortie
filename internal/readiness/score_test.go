package readiness

import (
	"context"
	"strings"
	"testing"
)

func TestHeuristicCriteria(t *testing.T) {
	t.Parallel()

	cfg := DefaultSettings()
	tests := []struct {
		name      string
		in        Input
		id        string
		want      Grade
		overrides func(*Settings)
	}{
		{
			name: "acceptance heading with outcomes",
			in:   Input{Body: "## Acceptance criteria\n\n- [ ] The comment is edited in place.\n- [ ] Dispatch still runs.\n"},
			id:   CriterionAcceptance, want: GradePass,
		},
		{
			name: "done when heading",
			in:   Input{Body: "## Done when\n\nThe worker starts after the check returns.\n"},
			id:   CriterionAcceptance, want: GradePass,
		},
		{
			name: "acceptance checklist without a heading",
			in:   Input{Body: "- [ ] one outcome\n- [ ] another outcome\n"},
			id:   CriterionAcceptance, want: GradePass,
		},
		{
			name: "acceptance heading with no outcomes",
			in:   Input{Body: "## Acceptance criteria\n\n"},
			id:   CriterionAcceptance, want: GradePartial,
		},
		{
			name: "acceptance one checklist item",
			in:   Input{Body: "- [ ] only one\n"},
			id:   CriterionAcceptance, want: GradePartial,
		},
		{
			name: "acceptance missing",
			in:   Input{Body: "Please fix the bug."},
			id:   CriterionAcceptance, want: GradeFail,
		},
		{
			name: "acceptance extra heading",
			in:   Input{Body: "## Ready when\n\nThe comment shows the score.\n"},
			id:   CriterionAcceptance, want: GradePass,
			overrides: func(s *Settings) { s.AcceptanceHeadings = []string{"Ready when"} },
		},
		{
			name: "files path",
			in:   Input{Body: "Change `internal/readiness/score.go`."},
			id:   CriterionFiles, want: GradePass,
		},
		{
			name: "files package",
			in:   Input{Body: "Update package readiness."},
			id:   CriterionFiles, want: GradePass,
		},
		{
			name: "files component",
			in:   Input{Title: "Dashboard", Body: "Touch component IssueTable."},
			id:   CriterionFiles, want: GradePass,
		},
		{
			name: "files label path",
			in:   Input{Labels: []string{"area:internal/server"}},
			id:   CriterionFiles, want: GradePass,
		},
		{
			name: "files vague area",
			in:   Input{Body: "Look at the backend."},
			id:   CriterionFiles, want: GradePartial,
		},
		{
			name: "files missing",
			in:   Input{Body: "Fix the thing."},
			id:   CriterionFiles, want: GradeFail,
		},
		{
			name: "files extra pattern",
			in:   Input{Body: "Touch the WORKFLOW front matter."},
			id:   CriterionFiles, want: GradePass,
			overrides: func(s *Settings) { s.FilePatterns = []string{`WORKFLOW`} },
		},
		{
			name: "test plan heading and command",
			in:   Input{Body: "## Test plan\n\nRun `go test ./internal/readiness/`.\n"},
			id:   CriterionTestPlan, want: GradePass,
		},
		{
			name: "test plan command only",
			in:   Input{Body: "Verify with make test."},
			id:   CriterionTestPlan, want: GradePass,
		},
		{
			name: "test plan heading only",
			in:   Input{Body: "## How to verify\n\nExercise the dispatch path by hand.\n"},
			id:   CriterionTestPlan, want: GradePass,
		},
		{
			name: "test plan mention without a command",
			in:   Input{Body: "Add a test."},
			id:   CriterionTestPlan, want: GradePartial,
		},
		{
			name: "test plan missing",
			in:   Input{Body: "Ship it."},
			id:   CriterionTestPlan, want: GradeFail,
		},
		{
			name: "scope small",
			in:   Input{Body: "Rename one helper."},
			id:   CriterionScope, want: GradePass,
		},
		{
			name: "scope one and also",
			in:   Input{Body: "Rename the helper and also its test."},
			id:   CriterionScope, want: GradePartial,
		},
		{
			name: "scope two and also",
			in:   Input{Title: "Fix the parser and also the logs and also the docs"},
			id:   CriterionScope, want: GradeFail,
		},
		{
			name: "scope epic",
			in:   Input{Body: "This is an epic rewrite."},
			id:   CriterionScope, want: GradeFail,
		},
		{
			name: "scope long body",
			in:   Input{Body: strings.Repeat("word ", 5000)},
			id:   CriterionScope, want: GradeFail,
		},
		{
			name: "scope many checklist items",
			in:   Input{Body: strings.Repeat("- [ ] item\n", 16)},
			id:   CriterionScope, want: GradeFail,
		},
		{
			name: "questions clean",
			in:   Input{Body: "The change is specified."},
			id:   CriterionQuestions, want: GradePass,
		},
		{
			name: "questions one mark",
			in:   Input{Body: "Should the comment be edited?"},
			id:   CriterionQuestions, want: GradePartial,
		},
		{
			name: "questions two marks",
			in:   Input{Body: "Which file? Which test?"},
			id:   CriterionQuestions, want: GradeFail,
		},
		{
			name: "questions tbd",
			in:   Input{Body: "The format is TBD."},
			id:   CriterionQuestions, want: GradeFail,
		},
		{
			name: "questions todo",
			in:   Input{Body: "TODO pick a threshold."},
			id:   CriterionQuestions, want: GradeFail,
		},
		{
			name: "questions open question",
			in:   Input{Body: "Open question: which lane runs the check."},
			id:   CriterionQuestions, want: GradeFail,
		},
		{
			name: "questions decide",
			in:   Input{Body: "Please decide the verdict names."},
			id:   CriterionQuestions, want: GradeFail,
		},
		{
			name: "questions decided colon is not a marker",
			in:   Input{Body: "Decided: use option (a)."},
			id:   CriterionQuestions, want: GradePass,
		},
		{
			name: "questions decided is not a marker",
			in:   Input{Body: "Jonathan decided to use option (a)."},
			id:   CriterionQuestions, want: GradePass,
		},
		{
			name: "questions decision is not a marker",
			in:   Input{Body: "Decision: use option (a)."},
			id:   CriterionQuestions, want: GradePass,
		},
		{
			name: "questions todo decide which",
			in:   Input{Body: "TODO: decide which file owns the change."},
			id:   CriterionQuestions, want: GradeFail,
		},
		{
			name: "questions unclear",
			in:   Input{Body: "The scope is unclear."},
			id:   CriterionQuestions, want: GradeFail,
		},
		{
			name: "questions mark inside code is ignored",
			in:   Input{Body: "See `a ? b : c` and the rest is decided."},
			id:   CriterionQuestions, want: GradePass,
		},
		{
			name: "questions code fence is ignored",
			in:   Input{Body: "```\nfmt.Println(ok ? 1 : 0)\n```\nThe behavior is specified.\n"},
			id:   CriterionQuestions, want: GradePass,
		},
		{
			name: "questions comment with the marker is ignored",
			in: Input{
				Body:     "The behavior is specified.",
				Comments: []string{Marker + "\nIs this ready? TBD"},
			},
			id: CriterionQuestions, want: GradePass,
		},
		{
			name: "questions park comment is ignored",
			in: Input{
				Body:     "The behavior is specified.",
				Comments: []string{ParkMarker + "\nIs this ready? TBD"},
			},
			id: CriterionQuestions, want: GradePass,
		},
		{
			name: "questions extra marker",
			in:   Input{Body: "The name is WIP."},
			id:   CriterionQuestions, want: GradeFail,
			overrides: func(s *Settings) { s.QuestionMarkers = []string{"WIP"} },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			settings := cfg
			if tt.overrides != nil {
				tt.overrides(&settings)
			}
			report, err := (Heuristic{}).Score(context.Background(), tt.in, settings)
			if err != nil {
				t.Fatalf("Score: %v", err)
			}
			got := criterionByID(t, report, tt.id)
			if got.Grade != tt.want {
				t.Errorf("%s grade = %q, want %q (reason %q)", tt.id, got.Grade, tt.want, got.Reason)
			}
			if got.Grade == GradePass && got.Gap != "" {
				t.Errorf("pass gap = %q, want empty", got.Gap)
			}
			if got.Grade != GradePass && got.Gap == "" {
				t.Errorf("non-pass gap is empty")
			}
		})
	}
}

func TestQuestionMarkersMatchWholeWords(t *testing.T) {
	t.Parallel()

	cfg := DefaultSettings()
	cases := []struct {
		body   string
		want   Grade
		reason string
	}{
		{body: "Decided: use option (a).", want: GradePass, reason: "No open questions."},
		{body: "Jonathan decided to use option (a).", want: GradePass, reason: "No open questions."},
		{body: "Decision: use option (a).", want: GradePass, reason: "No open questions."},
		{body: "TODO: decide which file owns the change.", want: GradeFail, reason: "Unresolved: TODO, decide."},
	}
	for _, tt := range cases {
		t.Run(tt.body, func(t *testing.T) {
			t.Parallel()
			report, err := (Heuristic{}).Score(context.Background(), Input{Body: tt.body}, cfg)
			if err != nil {
				t.Fatalf("Score: %v", err)
			}
			got := criterionByID(t, report, CriterionQuestions)
			if got.Grade != tt.want || got.Reason != tt.reason {
				t.Errorf("questions = %s %q, want %s %q", got.Grade, got.Reason, tt.want, tt.reason)
			}
		})
	}
}

func TestHeuristicVerdict(t *testing.T) {
	t.Parallel()

	cfg := DefaultSettings()
	ready, err := (Heuristic{}).Score(context.Background(), readyIssue(), cfg)
	if err != nil {
		t.Fatalf("Score ready: %v", err)
	}
	if ready.Score != 5 || ready.Verdict != VerdictReady {
		t.Fatalf("ready score/verdict = %v/%s, want 5/ready", ready.Score, ready.Verdict)
	}

	weak, err := (Heuristic{}).Score(context.Background(), weakIssue(), cfg)
	if err != nil {
		t.Fatalf("Score weak: %v", err)
	}
	if weak.Score != 0 || weak.Verdict != VerdictNotReady {
		t.Fatalf("weak score/verdict = %v/%s, want 0/not_ready", weak.Score, weak.Verdict)
	}

	borderline := DefaultSettings()
	borderline.ReadyAt = 5
	borderline.BorderlineAt = 0
	report, err := (Heuristic{}).Score(context.Background(), Input{
		Body: "## Acceptance criteria\n\n- [ ] one\n- [ ] two\n",
	}, borderline)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	if report.Verdict != VerdictBorderline {
		t.Errorf("verdict = %s, want borderline (score %v)", report.Verdict, report.Score)
	}
}

func TestHeuristicIgnoresContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (Heuristic{}).Score(ctx, readyIssue(), DefaultSettings()); err != nil {
		t.Fatalf("Score on a canceled context: %v", err)
	}
}

func criterionByID(t *testing.T, report Report, id string) Criterion {
	t.Helper()
	for _, c := range report.Criteria {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("criterion %q missing", id)
	return Criterion{}
}

func readyIssue() Input {
	return Input{
		Title: "Edit the readiness comment in place",
		Body: `## Acceptance criteria

- [ ] A later dispatch edits the existing readiness comment instead of posting another.
- [ ] Dispatch still starts when the comment call fails.

## Files

Change ` + "`internal/readiness/score.go`" + ` and ` + "`internal/orchestrator/readiness.go`" + `.

## Test plan

Run ` + "`go test ./internal/readiness/`" + `.
`,
		Labels: []string{"area:orchestrator"},
	}
}

func weakIssue() Input {
	return Input{
		Title: "Fix stuff and also the widgets and also the reports",
		Body: `Can someone look at this?

TBD what the outcome is. It is unclear whether we should rewrite everything. Please decide.

This is an epic.
`,
	}
}
