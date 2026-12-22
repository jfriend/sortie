package readiness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Eval verdicts a spec_eval stage may return.
const (
	EvalVerdictPass   = "pass"
	EvalVerdictRefine = "refine"
	EvalVerdictPark   = "park"
)

// EvalGap is one structured gap a spec evaluation reports against the
// repository checkout.
type EvalGap struct {
	Category    string   `json:"category"`
	Severity    string   `json:"severity"`
	Description string   `json:"description"`
	Files       []string `json:"files,omitempty"`
	Symbols     []string `json:"symbols,omitempty"`
}

// EvalResult is the structured result of a spec_eval stage.
type EvalResult struct {
	Verdict string    `json:"verdict"`
	Summary string    `json:"summary"`
	Gaps    []EvalGap `json:"gaps"`
}

// ErrEvalParse reports output that is not a usable evaluation. A parse
// failure must never be read as a pass.
var ErrEvalParse = errors.New("readiness: unparseable spec evaluation")

var evalGapCategories = map[string]bool{
	"acceptance": true, "files": true, "test_plan": true, "scope": true,
	"design": true, "security": true, "invariants": true, "other": true,
}

var evalGapSeverities = map[string]bool{
	"blocking": true, "major": true, "minor": true,
}

// ParseEval reads the strict JSON block a spec_eval stage returns. The
// block may be the whole output, a fenced code block, or embedded in
// surrounding prose. Verdicts are normalized ("needs_input" reads as
// "park"). A pass that carries a blocking gap is downgraded to
// "refine", and a refine or park verdict with neither gaps nor a
// summary is a parse failure: a broken evaluation never passes.
func ParseEval(text string) (EvalResult, error) {
	candidates := evalJSONCandidates(text)
	var lastErr error
	for _, cand := range candidates {
		result, err := decodeEval(cand)
		if err == nil {
			return result, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return EvalResult{}, fmt.Errorf("%w: %v", ErrEvalParse, lastErr)
	}
	return EvalResult{}, fmt.Errorf("%w: no JSON object found", ErrEvalParse)
}

func evalJSONCandidates(text string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	// Fenced blocks first: the prompt asks for a fenced block, and prose
	// around it may itself contain braces.
	rest := text
	for {
		open := strings.Index(rest, "```")
		if open < 0 {
			break
		}
		rest = rest[open+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		end := strings.Index(rest, "```")
		if end < 0 {
			break
		}
		add(rest[:end])
		rest = rest[end+3:]
	}
	add(text)
	if start, end := strings.Index(text, "{"), strings.LastIndex(text, "}"); start >= 0 && end > start {
		add(text[start : end+1])
	}
	return out
}

func decodeEval(candidate string) (EvalResult, error) {
	var raw EvalResult
	dec := json.NewDecoder(strings.NewReader(candidate))
	if err := dec.Decode(&raw); err != nil {
		return EvalResult{}, err
	}
	verdict := normalizeEvalVerdict(raw.Verdict)
	if verdict == "" {
		return EvalResult{}, fmt.Errorf("unknown verdict %q", raw.Verdict)
	}
	result := EvalResult{
		Verdict: verdict,
		Summary: strings.TrimSpace(raw.Summary),
		Gaps:    make([]EvalGap, 0, len(raw.Gaps)),
	}
	blocking := false
	for _, gap := range raw.Gaps {
		gap = normalizeEvalGap(gap)
		if gap.Severity == "blocking" {
			blocking = true
		}
		result.Gaps = append(result.Gaps, gap)
	}
	if verdict == EvalVerdictPass && blocking {
		verdict = EvalVerdictRefine
		result.Verdict = verdict
	}
	if verdict != EvalVerdictPass && len(result.Gaps) == 0 && result.Summary == "" {
		return EvalResult{}, fmt.Errorf("%s verdict with no gaps and no summary", verdict)
	}
	return result, nil
}

func normalizeEvalVerdict(verdict string) string {
	switch strings.ToLower(strings.TrimSpace(verdict)) {
	case EvalVerdictPass, "passed", "ready":
		return EvalVerdictPass
	case EvalVerdictRefine, "needs_refine", "refinement", "revise":
		return EvalVerdictRefine
	case EvalVerdictPark, "needs_input", "needs-input", "open_question", "fail", "failed":
		return EvalVerdictPark
	default:
		return ""
	}
}

func normalizeEvalGap(gap EvalGap) EvalGap {
	category := strings.ToLower(strings.TrimSpace(gap.Category))
	if !evalGapCategories[category] {
		category = "other"
	}
	severity := strings.ToLower(strings.TrimSpace(gap.Severity))
	if !evalGapSeverities[severity] {
		severity = "minor"
	}
	return EvalGap{
		Category:    category,
		Severity:    severity,
		Description: strings.TrimSpace(gap.Description),
		Files:       gap.Files,
		Symbols:     gap.Symbols,
	}
}
