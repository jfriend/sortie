package readiness

import (
	"errors"
	"testing"
)

func TestParseEvalFenced(t *testing.T) {
	t.Parallel()
	text := "Here is my evaluation:\n```json\n{\"verdict\":\"refine\",\"summary\":\"missing file refs\",\"gaps\":[{\"category\":\"files\",\"severity\":\"major\",\"description\":\"names a missing package\",\"files\":[\"internal/nope\"],\"symbols\":[\"Nope\"]}]}\n```\n"
	result, err := ParseEval(text)
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != "refine" || len(result.Gaps) != 1 {
		t.Fatalf("result = %+v", result)
	}
	gap := result.Gaps[0]
	if gap.Category != "files" || gap.Severity != "major" || len(gap.Files) != 1 || len(gap.Symbols) != 1 {
		t.Fatalf("gap = %+v", gap)
	}
}

func TestParseEvalPassAndBlockingDowngrade(t *testing.T) {
	t.Parallel()
	pass, err := ParseEval(`{"verdict":"pass","summary":"looks ready","gaps":[]}`)
	if err != nil || pass.Verdict != "pass" {
		t.Fatalf("pass = %+v, %v", pass, err)
	}
	downgraded, err := ParseEval(`{"verdict":"pass","summary":"mostly fine","gaps":[{"category":"security","severity":"blocking","description":"writes outside the workspace"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if downgraded.Verdict != "refine" {
		t.Fatalf("verdict = %q, want refine (blocking gap downgrades a pass)", downgraded.Verdict)
	}
}

func TestParseEvalNeedsInputReadsAsPark(t *testing.T) {
	t.Parallel()
	result, err := ParseEval(`{"verdict":"needs_input","summary":"product choice unresolved","gaps":[]}`)
	if err != nil || result.Verdict != "park" {
		t.Fatalf("result = %+v, %v", result, err)
	}
}

func TestParseEvalEmptyRefineIsFailure(t *testing.T) {
	t.Parallel()
	if _, err := ParseEval(`{"verdict":"refine","summary":"","gaps":[]}`); !errors.Is(err, ErrEvalParse) {
		t.Fatalf("err = %v, want ErrEvalParse", err)
	}
	if _, err := ParseEval(`{"verdict":"park"}`); !errors.Is(err, ErrEvalParse) {
		t.Fatalf("err = %v, want ErrEvalParse", err)
	}
}

func TestParseEvalGarbageNeverPasses(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"", "no json here", `{"verdict":"banana","summary":"x"}`, `{"summary":"x"}`} {
		if _, err := ParseEval(text); !errors.Is(err, ErrEvalParse) {
			t.Errorf("ParseEval(%q) err = %v, want ErrEvalParse", text, err)
		}
	}
}

func TestParseEvalNormalizesGapEnums(t *testing.T) {
	t.Parallel()
	result, err := ParseEval(`{"verdict":"refine","summary":"s","gaps":[{"category":"weird","severity":"huge","description":"d"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Gaps) != 1 || result.Gaps[0].Category != "other" || result.Gaps[0].Severity != "minor" {
		t.Fatalf("gaps = %+v, want other/minor normalization", result.Gaps)
	}
}
