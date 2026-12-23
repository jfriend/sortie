package readiness

import (
	"context"
	"strings"
	"testing"
)

func overridePtr(values ...string) *[]string {
	out := append([]string{}, values...)
	return &out
}

func emptyOverride() *[]string {
	out := []string{}
	return &out
}

func scoreWith(t *testing.T, in Input, mutate func(*Settings)) Report {
	t.Helper()
	cfg := DefaultSettings()
	if mutate != nil {
		mutate(&cfg)
	}
	report, err := (Heuristic{}).Score(context.Background(), in, cfg)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	return report
}

func TestDefaultParityEpicBranchReferenceCountsAsEpic(t *testing.T) {
	t.Parallel()
	// With no ignore pattern configured, today's behaviour is kept:
	// \b matches between "c" and "/", so epic/<id> counts as "epic".
	report := scoreWith(t, Input{Body: "Relates to epic/PROJ-1 for tracking."}, nil)
	if got := criterionByID(t, report, CriterionScope); got.Grade != GradeFail {
		t.Errorf("scope = %s %q, want fail (default epic behaviour)", got.Grade, got.Reason)
	}
}

func TestScopeIgnorePatternExcludesEpicBranchReference(t *testing.T) {
	t.Parallel()
	ignore := func(s *Settings) { s.ScopeIgnorePatterns = []string{`epic/\S+`} }

	report := scoreWith(t, Input{Body: "Relates to epic/PROJ-1 for tracking."}, ignore)
	if got := criterionByID(t, report, CriterionScope); got.Grade != GradePass {
		t.Errorf("scope with ignore = %s %q, want pass", got.Grade, got.Reason)
	}

	// A plain "epic" elsewhere still matches.
	report = scoreWith(t, Input{Body: "Relates to epic/PROJ-1. This is an epic rewrite."}, ignore)
	if got := criterionByID(t, report, CriterionScope); got.Grade != GradeFail {
		t.Errorf("scope with ignore and plain epic = %s %q, want fail", got.Grade, got.Reason)
	}
}

func TestAcceptanceHeadingsOverrideAndAddition(t *testing.T) {
	t.Parallel()
	body := "## Acceptance criteria\n\nThe comment shows the score.\n"

	// Default passes.
	if got := criterionByID(t, scoreWith(t, Input{Body: body}, nil), CriterionAcceptance); got.Grade != GradePass {
		t.Fatalf("default acceptance = %s, want pass", got.Grade)
	}
	// Override replaces the built-in headings.
	report := scoreWith(t, Input{Body: body}, func(s *Settings) {
		s.AcceptanceHeadingsOverride = overridePtr("Ready when")
	})
	if got := criterionByID(t, report, CriterionAcceptance); got.Grade != GradeFail {
		t.Errorf("override acceptance = %s %q, want fail", got.Grade, got.Reason)
	}
	// Override heading itself passes.
	report = scoreWith(t, Input{Body: "## Ready when\n\nThe comment shows the score.\n"}, func(s *Settings) {
		s.AcceptanceHeadingsOverride = overridePtr("Ready when")
	})
	if got := criterionByID(t, report, CriterionAcceptance); got.Grade != GradePass {
		t.Errorf("override heading acceptance = %s %q, want pass", got.Grade, got.Reason)
	}
	// Additive headings still add on top of the effective list: with an
	// override in place, an additive heading also passes, and with no
	// override the built-in heading still passes alongside an addition.
	report = scoreWith(t, Input{Body: "## Extra heading\n\nThe comment shows the score.\n"}, func(s *Settings) {
		s.AcceptanceHeadingsOverride = overridePtr("Ready when")
		s.AcceptanceHeadings = []string{"Extra heading"}
	})
	if got := criterionByID(t, report, CriterionAcceptance); got.Grade != GradePass {
		t.Errorf("additive-on-override acceptance = %s %q, want pass", got.Grade, got.Reason)
	}
	// Explicit empty override disables the built-in headings.
	report = scoreWith(t, Input{Body: body}, func(s *Settings) {
		s.AcceptanceHeadingsOverride = emptyOverride()
	})
	if got := criterionByID(t, report, CriterionAcceptance); got.Grade != GradeFail {
		t.Errorf("empty override acceptance = %s %q, want fail", got.Grade, got.Reason)
	}
}

func TestQuestionMarkersOverrideAndAddition(t *testing.T) {
	t.Parallel()
	// Empty override disables built-in markers: TBD no longer fails.
	report := scoreWith(t, Input{Body: "The format is TBD."}, func(s *Settings) {
		s.QuestionMarkersOverride = emptyOverride()
	})
	if got := criterionByID(t, report, CriterionQuestions); got.Grade != GradePass {
		t.Errorf("empty markers override questions = %s %q, want pass", got.Grade, got.Reason)
	}
	// Replacement markers: TBD passes, the replacement fails.
	report = scoreWith(t, Input{Body: "The format is TBD."}, func(s *Settings) {
		s.QuestionMarkersOverride = overridePtr("WIP")
	})
	if got := criterionByID(t, report, CriterionQuestions); got.Grade != GradePass {
		t.Errorf("replacement markers, TBD = %s %q, want pass", got.Grade, got.Reason)
	}
	report = scoreWith(t, Input{Body: "The name is WIP."}, func(s *Settings) {
		s.QuestionMarkersOverride = overridePtr("WIP")
	})
	if got := criterionByID(t, report, CriterionQuestions); got.Grade != GradeFail {
		t.Errorf("replacement markers, WIP = %s %q, want fail", got.Grade, got.Reason)
	}
	// Additive markers still add to the built-ins.
	report = scoreWith(t, Input{Body: "The format is TBD."}, func(s *Settings) {
		s.QuestionMarkers = []string{"WIP"}
	})
	if got := criterionByID(t, report, CriterionQuestions); got.Grade != GradeFail {
		t.Errorf("additive markers, TBD = %s %q, want fail", got.Grade, got.Reason)
	}
}

func TestFilesAndTestPlanPatternOverrides(t *testing.T) {
	t.Parallel()
	// Vague-area override empty: a general area alone no longer partials.
	report := scoreWith(t, Input{Body: "Look at the backend."}, func(s *Settings) {
		s.VagueAreaPatternsOverride = emptyOverride()
	})
	if got := criterionByID(t, report, CriterionFiles); got.Grade != GradeFail {
		t.Errorf("files with vague override empty = %s %q, want fail", got.Grade, got.Reason)
	}
	// File-extension override empty: a bare filename no longer passes.
	report = scoreWith(t, Input{Body: "Change foo.go."}, func(s *Settings) {
		s.FileExtPatternsOverride = emptyOverride()
	})
	if got := criterionByID(t, report, CriterionFiles); got.Grade != GradeFail {
		t.Errorf("files with file-ext override empty = %s %q, want fail", got.Grade, got.Reason)
	}
	// Verify-command override empty leaves only the test-word partial.
	report = scoreWith(t, Input{Body: "Verify with make test."}, func(s *Settings) {
		s.VerifyCommandPatternsOverride = emptyOverride()
	})
	if got := criterionByID(t, report, CriterionTestPlan); got.Grade != GradePartial {
		t.Errorf("test plan with verify override empty = %s %q, want partial", got.Grade, got.Reason)
	}
	// Both test-plan classifier overrides empty: the mention fails.
	report = scoreWith(t, Input{Body: "Verify with make test."}, func(s *Settings) {
		s.VerifyCommandPatternsOverride = emptyOverride()
		s.TestWordPatternsOverride = emptyOverride()
	})
	if got := criterionByID(t, report, CriterionTestPlan); got.Grade != GradeFail {
		t.Errorf("test plan with both overrides empty = %s %q, want fail", got.Grade, got.Reason)
	}
	// Test-plan headings override replaces the built-ins: the built-in
	// heading no longer passes, leaving only the test-word partial.
	report = scoreWith(t, Input{Body: "## How to verify\n\nExercise the path by hand.\n"}, func(s *Settings) {
		s.TestPlanHeadingsOverride = overridePtr("Manual check")
	})
	if got := criterionByID(t, report, CriterionTestPlan); got.Grade != GradePartial {
		t.Errorf("test plan with headings override = %s %q, want partial", got.Grade, got.Reason)
	}
}

func TestScopePatternOverrides(t *testing.T) {
	t.Parallel()
	report := scoreWith(t, Input{Body: "This is an epic rewrite."}, func(s *Settings) {
		s.EpicPatternsOverride = emptyOverride()
	})
	if got := criterionByID(t, report, CriterionScope); got.Grade != GradePass {
		t.Errorf("scope with epic override empty = %s %q, want pass", got.Grade, got.Reason)
	}
	report = scoreWith(t, Input{Title: "Fix the parser and also the logs and also the docs"}, func(s *Settings) {
		s.AndAlsoPatternsOverride = emptyOverride()
	})
	if got := criterionByID(t, report, CriterionScope); got.Grade != GradePass {
		t.Errorf("scope with and-also override empty = %s %q, want pass", got.Grade, got.Reason)
	}
	// Replacement epic pattern.
	report = scoreWith(t, Input{Body: "This is a mega rewrite."}, func(s *Settings) {
		s.EpicPatternsOverride = overridePtr(`(?i)\bmega\b`)
	})
	if got := criterionByID(t, report, CriterionScope); got.Grade != GradeFail {
		t.Errorf("scope with replacement epic pattern = %s %q, want fail", got.Grade, got.Reason)
	}
}

func TestDesignPatternOverrides(t *testing.T) {
	t.Parallel()
	in := Input{Title: "Investigate why the worker hangs", Body: settledBugBody}
	report := scoreWith(t, in, nil)
	if !report.DesignUnsettled {
		t.Fatalf("default design = settled, want unsettled")
	}
	// Empty unsettled override disables the design signal.
	report = scoreWith(t, in, func(s *Settings) {
		s.DesignUnsettledPatternsOverride = emptyOverride()
	})
	if report.DesignUnsettled {
		t.Errorf("design with unsettled override empty = unsettled, want settled")
	}
	// Empty settled-headings override: a Proposed fix heading no longer settles it.
	settled := Input{
		Title: "Investigate the lock leak",
		Body:  settledBugBody + "\n## Proposed fix\n\nRelease the lock in a deferred call inside Acquire so a panic cannot skip it.\n",
	}
	report = scoreWith(t, settled, func(s *Settings) {
		s.DesignSettledHeadingsOverride = emptyOverride()
	})
	if !report.DesignUnsettled {
		t.Errorf("design with settled-headings override empty = settled, want unsettled")
	}
	// Replacement settled-inline pattern.
	report = scoreWith(t, Input{
		Title: "Worker hangs",
		Body:  settledBugBody + "\nInvestigate the hang.\n\nPlan: wrap the shutdown wait in Manager.Stop with a deadline.\n",
	}, func(s *Settings) {
		s.DesignSettledInlinePatternsOverride = overridePtr(`(?im)^Plan:[ \t]*(\S.*)$`)
	})
	if report.DesignUnsettled {
		t.Errorf("design with replacement settled-inline = unsettled, want settled by the Plan line")
	}
}

func TestInvalidConfiguredPatternFailsScore(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(*Settings)
		field  string
	}{
		{"additive acceptance pattern", func(s *Settings) { s.AcceptancePatterns = []string{"("} }, "readiness.criteria.acceptance.patterns"},
		{"epic override", func(s *Settings) { s.EpicPatternsOverride = overridePtr("(") }, "readiness.criteria.scope.epic_patterns_override"},
		{"scope ignore", func(s *Settings) { s.ScopeIgnorePatterns = []string{"("} }, "readiness.criteria.scope.ignore_patterns"},
		{"unsettled override", func(s *Settings) { s.DesignUnsettledPatternsOverride = overridePtr("(") }, "readiness.criteria.questions.unsettled_patterns_override"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultSettings()
			tt.mutate(&cfg)
			_, err := (Heuristic{}).Score(context.Background(), Input{Body: "specified."}, cfg)
			if err == nil {
				t.Fatal("Score error = nil, want invalid pattern error")
			}
			if !strings.Contains(err.Error(), tt.field) {
				t.Errorf("Score error = %q, want it to name %q", err.Error(), tt.field)
			}
		})
	}
}
