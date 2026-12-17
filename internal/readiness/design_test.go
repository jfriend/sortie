package readiness

import (
	"context"
	"strings"
	"testing"
)

const settledBugBody = "## Acceptance criteria\n\n- [ ] The worker releases the lock when the callback panics.\n- [ ] Existing release behaviour is unchanged.\n\n## Files\n\nChange `internal/worker/lock.go`.\n\n## Test plan\n\nRun `go test ./internal/worker/`.\n"

func scoreDesign(t *testing.T, in Input) Report {
	t.Helper()
	report, err := (Heuristic{}).Score(context.Background(), in, DefaultSettings())
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	return report
}

func TestDesignUnsettledHoldsReadyAtBorderline(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		title string
		extra string
		want  string
	}{
		{"investigate in title", "Investigate why the worker hangs", "", "investigate"},
		{"root cause", "Worker hangs", "\nWe need to find the root cause first.\n", "find the root cause"},
		{"diagnose", "Worker hangs", "\nDiagnose the hang on shutdown.\n", "diagnose"},
		{"figure out why", "Worker hangs", "\nFigure out why it stalls.\n", "figure out why"},
		{"unknown cause", "Worker hangs", "\nThere is an unknown cause.\n", "unknown cause"},
		{"root cause unknown", "Worker hangs", "\nRoot cause is unknown.\n", "root cause is unknown"},
		{"needs investigation", "Worker hangs", "\nThis needs further investigation.\n", "needs further investigation"},
		{"not sure why", "Worker hangs", "\nI am not sure why it stalls.\n", "not sure why"},
		{"approach undecided", "Worker hangs", "\nThe fix approach is not decided.\n", "approach is not decided"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			report := scoreDesign(t, Input{Title: tt.title, Body: settledBugBody + tt.extra})
			if !report.DesignUnsettled {
				t.Fatalf("DesignUnsettled = false, want true (%+v)", report)
			}
			if report.Verdict != VerdictBorderline {
				t.Errorf("verdict = %s, want borderline (score %v)", report.Verdict, report.Score)
			}
			if report.Score != 4.5 {
				t.Errorf("score = %v, want 4.5: the questions criterion is partial, nothing else changes", report.Score)
			}
			q := criterionByID(t, report, CriterionQuestions)
			if q.Grade != GradePartial || !strings.Contains(q.Reason, tt.want) || q.Gap != designGap {
				t.Errorf("questions = %s %q gap %q, want partial naming %q", q.Grade, q.Reason, q.Gap, tt.want)
			}
		})
	}
}

func TestDesignSettledIsNotFlagged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   Input
	}{
		{"plain bug fix", Input{Title: "Release the lock on panic", Body: settledBugBody}},
		{"ready fixture", readyIssue()},
		{"investigation with a proposed fix section", Input{
			Title: "Investigate the lock leak",
			Body:  settledBugBody + "\n## Proposed fix\n\nRelease the lock in a deferred call inside Acquire so a panic cannot skip it.\n",
		}},
		{"investigation with an approach heading", Input{
			Title: "Worker hangs",
			Body:  settledBugBody + "\nWe will diagnose less and fix more.\n\n### Approach\n\nAdd a context deadline to the shutdown wait in Manager.Stop.\n",
		}},
		{"fix label line", Input{
			Title: "Worker hangs",
			Body:  settledBugBody + "\nInvestigated already.\n\nFix: wrap the shutdown wait in Manager.Stop with a deadline.\n",
		}},
		{"bold fix label line", Input{
			Title: "Investigate lock leak",
			Body:  settledBugBody + "\n**Proposed fix:** release the lock in a deferred call in Acquire.\n",
		}},
		{"refined spec comment settles it", Input{
			Title:    "Investigate why the worker hangs",
			Body:     settledBugBody,
			Comments: []string{RenderSpecComment("## Acceptance criteria\n- it stops hanging\n")},
		}},
		{"phrase inside a code fence", Input{
			Title: "Release the lock on panic",
			Body:  settledBugBody + "\n```\n// investigate why this hangs\n```\n",
		}},
		{"phrase inside inline code", Input{
			Title: "Release the lock on panic",
			Body:  settledBugBody + "\nRename `investigate()` to `inspect()`.\n",
		}},
		{"phrase inside a url", Input{
			Title: "Release the lock on panic",
			Body:  settledBugBody + "\nSee https://example.com/investigate/why-it-hangs for the log.\n",
		}},
		{"negated investigation", Input{
			Title: "Release the lock on panic",
			Body:  settledBugBody + "\nThere is no need to investigate the cause; it is the missing defer.\n",
		}},
		{"do not diagnose", Input{
			Title: "Release the lock on panic",
			Body:  settledBugBody + "\nDo not diagnose the callback, only the lock.\n",
		}},
		{"latency spike is not a spike task", Input{
			Title: "Release the lock on panic",
			Body:  settledBugBody + "\nIt caused a latency spike in production.\n",
		}},
		{"diagnostics is not diagnose", Input{
			Title: "Add lock diagnostics",
			Body:  settledBugBody + "\nExpose diagnostics through the health endpoint.\n",
		}},
		{"investigated is past tense", Input{
			Title: "Release the lock on panic",
			Body:  settledBugBody + "\nI investigated it and the missing defer in Acquire is the cause.\n",
		}},
		{"cause alone is not a signal", Input{
			Title: "Release the lock on panic",
			Body:  settledBugBody + "\nThe cause is the missing defer in Acquire.\n",
		}},
		{"a refined spec scored with the issue body", Input{
			Title:    "Worker hangs",
			Body:     settledBugBody + "\nFind the root cause.\n",
			Comments: []string{RenderSpecComment("## Acceptance criteria\n- done\n")},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			report := scoreDesign(t, tt.in)
			if report.DesignUnsettled {
				t.Fatalf("DesignUnsettled = true, want false (%+v)", criterionByID(t, report, CriterionQuestions))
			}
			if report.Verdict != VerdictReady {
				t.Errorf("verdict = %s, want ready (score %v)", report.Verdict, report.Score)
			}
		})
	}
}

func TestDesignFixSectionThatInvestigatesDoesNotSettle(t *testing.T) {
	t.Parallel()

	in := Input{
		Title: "Worker hangs",
		Body:  settledBugBody + "\n## Proposed fix\n\nInvestigate the shutdown path and work out what to change.\n",
	}
	if report := scoreDesign(t, in); !report.DesignUnsettled {
		t.Fatalf("a fix section that only says to investigate settled the design: %+v", report)
	}
	short := Input{Title: "Worker hangs", Body: settledBugBody + "\nInvestigate the hang.\n\n## Fix\n\nTBD.\n"}
	if report := scoreDesign(t, short); !report.DesignUnsettled {
		t.Fatalf("an empty fix section settled the design: %+v", report)
	}
}

func TestDesignNeverUpgradesOrFailsOnItsOwn(t *testing.T) {
	t.Parallel()

	weak := weakIssue()
	weak.Body += "\nInvestigate it.\n"
	report := scoreDesign(t, weak)
	if report.Verdict != VerdictNotReady {
		t.Errorf("weak verdict = %s, want not_ready", report.Verdict)
	}
	q := criterionByID(t, report, CriterionQuestions)
	if q.Grade != GradeFail {
		t.Errorf("questions = %s, want fail kept", q.Grade)
	}
	if !strings.Contains(q.Reason, "Unresolved:") || !strings.Contains(q.Reason, "Open-ended investigation") {
		t.Errorf("reason = %q, want both the marker and the design reason", q.Reason)
	}
	if !strings.Contains(q.Gap, "Resolve the open questions") || !strings.Contains(q.Gap, designGap) {
		t.Errorf("gap = %q, want both gaps", q.Gap)
	}
	if !report.DesignUnsettled {
		t.Error("DesignUnsettled = false on a weak investigation issue")
	}

	partialMarker := scoreDesign(t, Input{Title: "Investigate it", Body: settledBugBody + "\nIs this right?\n"})
	if g := criterionByID(t, partialMarker, CriterionQuestions).Grade; g != GradePartial {
		t.Errorf("one question mark plus a design signal = %s, want partial", g)
	}
}

func TestDesignIsDeterministicAndRendersInComment(t *testing.T) {
	t.Parallel()

	in := Input{Title: "Investigate why the worker hangs", Body: settledBugBody}
	a := scoreDesign(t, in)
	b := scoreDesign(t, in)
	if RenderComment(a) != RenderComment(b) {
		t.Fatal("same input rendered two comments")
	}
	text := RenderComment(a)
	for _, want := range []string{"Issue readiness: 4.5/5 (borderline)", "Open-ended investigation (investigate)", designGap} {
		if !strings.Contains(text, want) {
			t.Errorf("comment missing %q:\n%s", want, text)
		}
	}
}

func TestDesignSignalOnlyReadsTitleAndBody(t *testing.T) {
	t.Parallel()

	in := Input{
		Title:    "Release the lock on panic",
		Body:     settledBugBody,
		Comments: []string{"Someone asked: can we investigate later?"},
		Labels:   []string{"investigate"},
	}
	if report := scoreDesign(t, in); report.DesignUnsettled {
		t.Fatalf("a label or comment flagged the design: %+v", report)
	}
}
