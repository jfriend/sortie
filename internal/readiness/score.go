// Package readiness scores an issue before dispatch. The score is a
// report. On a lane the refinement gate does not hold, Sortie only
// reports it. The gate, outside this package, may hold a named lane.
//
// [Heuristic] is the only scorer. It uses deterministic text checks and
// calls no model and no network. [Scorer] is the seam a later
// model-backed implementation would fill; this package does not provide one.
package readiness

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Marker is the hidden HTML comment that identifies the one readiness
// comment on an issue. A later dispatch finds that comment and edits it.
const Marker = "<!-- sortie:readiness -->"

// Grade is one criterion's result.
type Grade string

const (
	GradePass    Grade = "pass"
	GradePartial Grade = "partial"
	GradeFail    Grade = "fail"
)

// Verdict is the overall reading of a score.
type Verdict string

const (
	VerdictReady      Verdict = "ready"
	VerdictBorderline Verdict = "borderline"
	VerdictNotReady   Verdict = "not_ready"
)

// Criterion IDs, in the order [Report.Criteria] always uses.
const (
	CriterionAcceptance = "acceptance"
	CriterionFiles      = "files"
	CriterionTestPlan   = "test_plan"
	CriterionScope      = "scope"
	CriterionQuestions  = "questions"
)

// Input is the text the scorer reads. Comments are optional: a nil slice
// means they were not loaded, and an empty slice means there are none.
// Comments that carry [Marker] or [ParkMarker] are ignored so the check
// does not score its own report or the park comment. A refined-spec
// comment is scored with the body.
type Input struct {
	Title    string
	Body     string
	Labels   []string
	Comments []string
}

// ScopeLimits are the oversized-scope cutoffs. A non-positive field
// selects the built-in default.
type ScopeLimits struct {
	MaxBodyChars      int
	MaxChecklistItems int
	MaxAreas          int
}

// Settings is the scoring policy. [DefaultSettings] fills every field.
// Extra headings, patterns, and markers are added to the built-in
// checks; they do not replace them. An Override field, when non-nil,
// replaces the corresponding built-in list instead; an override pointing
// at an empty slice disables that built-in list. A nil Override keeps
// the built-in default.
//
// Patterns are regular expressions. A pattern under acceptance, files,
// or test plan is another way to pass that criterion. A pattern under
// questions or scope is another way to fail it. ScopeIgnorePatterns are
// removed from the title and body before the scope classifiers run.
type Settings struct {
	ReadyAt      float64
	BorderlineAt float64

	AcceptanceHeadings         []string
	AcceptancePatterns         []string
	AcceptanceHeadingsOverride *[]string

	FilePatterns              []string
	FileExtPatternsOverride   *[]string
	NamedAreaPatternsOverride *[]string
	VagueAreaPatternsOverride *[]string

	TestPlanHeadings              []string
	TestPlanPatterns              []string
	TestPlanHeadingsOverride      *[]string
	VerifyCommandPatternsOverride *[]string
	TestWordPatternsOverride      *[]string

	Scope                   ScopeLimits
	ScopePatterns           []string
	ScopeIgnorePatterns     []string
	AndAlsoPatternsOverride *[]string
	EpicPatternsOverride    *[]string

	QuestionMarkers                     []string
	QuestionPatterns                    []string
	QuestionMarkersOverride             *[]string
	DesignUnsettledPatternsOverride     *[]string
	DesignSettledHeadingsOverride       *[]string
	DesignSettledInlinePatternsOverride *[]string
	DesignNegatedBeforePatternsOverride *[]string
}

// DefaultSettings is the policy used when a workflow omits the knobs.
func DefaultSettings() Settings {
	return Settings{
		ReadyAt:      4,
		BorderlineAt: 2.5,
		Scope: ScopeLimits{
			MaxBodyChars:      8000,
			MaxChecklistItems: 15,
			MaxAreas:          6,
		},
	}
}

// Criterion is one row of the report.
type Criterion struct {
	ID     string
	Name   string
	Grade  Grade
	Reason string
	// Gap is the one line "What would make this ready" uses when Grade
	// is not pass. Empty when the criterion passed.
	Gap string
}

// Report is the score of one issue.
type Report struct {
	Criteria []Criterion
	Score    float64
	Verdict  Verdict
	// DesignUnsettled is true when the issue asks for an open-ended
	// investigation and nothing settles the fix approach. A ready
	// verdict is then held at borderline. See design.go.
	DesignUnsettled bool
}

// Scorer scores one issue from text already in hand.
//
// An implementation must not change the issue, the dispatch, or the
// prompt. [Heuristic] does no I/O. A later model-backed scorer can
// implement Scorer and use ctx for its own deadline; nothing in this
// package calls a model.
type Scorer interface {
	Score(ctx context.Context, in Input, cfg Settings) (Report, error)
}

// Heuristic is the deterministic scorer.
type Heuristic struct{}

var _ Scorer = Heuristic{}

// Score applies the five built-in checks. It ignores ctx.
func (Heuristic) Score(_ context.Context, in Input, cfg Settings) (Report, error) {
	resolved, err := resolveSettings(cfg)
	if err != nil {
		return Report{}, err
	}
	text := corpus(in)
	prose := stripFences(text)
	criteria := []Criterion{
		scoreAcceptance(prose, resolved),
		scoreFiles(text, resolved),
		scoreTestPlan(text, resolved),
		scoreScope(in, text, resolved),
		scoreQuestions(stripCode(prose), resolved),
	}
	signal := designSignal(in, resolved)
	if signal != "" {
		criteria[4] = applyDesign(criteria[4], signal)
	}
	halves := 0
	for _, c := range criteria {
		switch c.Grade {
		case GradePass:
			halves += 2
		case GradePartial:
			halves += 1
		}
	}
	score := float64(halves) / 2
	verdict := verdictOf(score, resolved)
	if signal != "" && verdict == VerdictReady {
		verdict = VerdictBorderline
	}
	return Report{
		Criteria:        criteria,
		Score:           score,
		Verdict:         verdict,
		DesignUnsettled: signal != "",
	}, nil
}

// resolvedSettings is Settings with overrides applied and every pattern
// compiled. Compilation happens once per Score call so a bad configured
// pattern is an error, never a skipped pattern that mis-scores.
type resolvedSettings struct {
	readyAt      float64
	borderlineAt float64
	scope        ScopeLimits

	acceptanceHeadings    []string
	acceptancePatterns    []*regexp.Regexp
	filePatterns          []*regexp.Regexp
	fileExtPatterns       []*regexp.Regexp
	namedAreaPatterns     []*regexp.Regexp
	vagueAreaPatterns     []*regexp.Regexp
	testPlanHeadings      []string
	testPlanPatterns      []*regexp.Regexp
	verifyCommandPatterns []*regexp.Regexp
	testWordPatterns      []*regexp.Regexp
	scopePatterns         []*regexp.Regexp
	scopeIgnorePatterns   []*regexp.Regexp
	andAlsoPatterns       []*regexp.Regexp
	epicPatterns          []*regexp.Regexp
	questionMarkers       []string
	questionPatterns      []*regexp.Regexp

	designUnsettledPatterns     []*regexp.Regexp
	designSettledHeadings       []string
	designSettledInlinePatterns []*regexp.Regexp
	designNegatedBeforePatterns []*regexp.Regexp
}

func effectiveList(override *[]string, def []string) []string {
	if override != nil {
		return append([]string{}, (*override)...)
	}
	return append([]string{}, def...)
}

func compilePatterns(patterns []string, field string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("readiness: invalid pattern %q in %s: %w", p, field, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func compileGroup(patterns []string, field string) ([]*regexp.Regexp, error) {
	return compilePatterns(patterns, field)
}

func resolveSettings(cfg Settings) (resolvedSettings, error) {
	def := DefaultSettings()
	// Thresholds are taken as given, including zero. The config layer
	// fills the defaults; a zero ready threshold means every score is ready.
	if cfg.Scope.MaxBodyChars <= 0 {
		cfg.Scope.MaxBodyChars = def.Scope.MaxBodyChars
	}
	if cfg.Scope.MaxChecklistItems <= 0 {
		cfg.Scope.MaxChecklistItems = def.Scope.MaxChecklistItems
	}
	if cfg.Scope.MaxAreas <= 0 {
		cfg.Scope.MaxAreas = def.Scope.MaxAreas
	}
	r := resolvedSettings{
		readyAt:      cfg.ReadyAt,
		borderlineAt: cfg.BorderlineAt,
		scope:        cfg.Scope,
		// Effective headings and markers: override (or default) plus additive.
		acceptanceHeadings:    append(effectiveList(cfg.AcceptanceHeadingsOverride, defaultAcceptanceHeadings), cfg.AcceptanceHeadings...),
		testPlanHeadings:      append(effectiveList(cfg.TestPlanHeadingsOverride, defaultTestHeadings), cfg.TestPlanHeadings...),
		designSettledHeadings: effectiveList(cfg.DesignSettledHeadingsOverride, defaultSettledHeadings),
	}
	// Question markers: effective list plus additive, de-duplicated fold-wise.
	r.questionMarkers = effectiveList(cfg.QuestionMarkersOverride, defaultQuestionMarkers)
	for _, m := range cfg.QuestionMarkers {
		if !containsFold(r.questionMarkers, m) {
			r.questionMarkers = append(r.questionMarkers, m)
		}
	}
	groups := []struct {
		dst      *[]*regexp.Regexp
		patterns []string
		field    string
	}{
		{&r.acceptancePatterns, cfg.AcceptancePatterns, "readiness.criteria.acceptance.patterns"},
		{&r.filePatterns, cfg.FilePatterns, "readiness.criteria.files.patterns"},
		{&r.fileExtPatterns, effectiveList(cfg.FileExtPatternsOverride, defaultFileExtPatterns), "readiness.criteria.files.file_ext_patterns_override"},
		{&r.namedAreaPatterns, effectiveList(cfg.NamedAreaPatternsOverride, defaultNamedAreaPatterns), "readiness.criteria.files.named_area_patterns_override"},
		{&r.vagueAreaPatterns, effectiveList(cfg.VagueAreaPatternsOverride, defaultVagueAreaPatterns), "readiness.criteria.files.vague_area_patterns_override"},
		{&r.testPlanPatterns, cfg.TestPlanPatterns, "readiness.criteria.test_plan.patterns"},
		{&r.verifyCommandPatterns, effectiveList(cfg.VerifyCommandPatternsOverride, defaultVerifyCommandPatterns), "readiness.criteria.test_plan.verify_command_patterns_override"},
		{&r.testWordPatterns, effectiveList(cfg.TestWordPatternsOverride, defaultTestWordPatterns), "readiness.criteria.test_plan.test_word_patterns_override"},
		{&r.scopePatterns, cfg.ScopePatterns, "readiness.criteria.scope.patterns"},
		{&r.scopeIgnorePatterns, cfg.ScopeIgnorePatterns, "readiness.criteria.scope.ignore_patterns"},
		{&r.andAlsoPatterns, effectiveList(cfg.AndAlsoPatternsOverride, defaultAndAlsoPatterns), "readiness.criteria.scope.and_also_patterns_override"},
		{&r.epicPatterns, effectiveList(cfg.EpicPatternsOverride, defaultEpicPatterns), "readiness.criteria.scope.epic_patterns_override"},
		{&r.questionPatterns, cfg.QuestionPatterns, "readiness.criteria.questions.patterns"},
		{&r.designUnsettledPatterns, effectiveList(cfg.DesignUnsettledPatternsOverride, defaultUnsettledPatterns), "readiness.criteria.questions.unsettled_patterns_override"},
		{&r.designSettledInlinePatterns, effectiveList(cfg.DesignSettledInlinePatternsOverride, defaultSettledInlinePatterns), "readiness.criteria.questions.settled_inline_patterns_override"},
		{&r.designNegatedBeforePatterns, effectiveList(cfg.DesignNegatedBeforePatternsOverride, defaultNegatedBeforePatterns), "readiness.criteria.questions.negated_before_patterns_override"},
	}
	for _, g := range groups {
		compiled, err := compileGroup(g.patterns, g.field)
		if err != nil {
			return resolvedSettings{}, err
		}
		*g.dst = compiled
	}
	return r, nil
}

func verdictOf(score float64, cfg resolvedSettings) Verdict {
	if score >= cfg.readyAt {
		return VerdictReady
	}
	if score >= cfg.borderlineAt {
		return VerdictBorderline
	}
	return VerdictNotReady
}

// FormatScore renders score the way the comment and the log show it.
func FormatScore(score float64) string {
	if math.IsNaN(score) || math.IsInf(score, 0) {
		return "0"
	}
	if score == math.Trunc(score) {
		return strconv.Itoa(int(score))
	}
	return strconv.FormatFloat(score, 'f', 1, 64)
}

func corpus(in Input) string {
	var b strings.Builder
	b.WriteString(in.Title)
	b.WriteString("\n")
	b.WriteString(in.Body)
	for _, label := range in.Labels {
		b.WriteString("\n")
		b.WriteString(label)
	}
	for _, comment := range in.Comments {
		if strings.Contains(comment, Marker) || strings.Contains(comment, ParkMarker) {
			continue
		}
		b.WriteString("\n")
		b.WriteString(comment)
	}
	return b.String()
}

func stripFences(s string) string {
	var b strings.Builder
	fence := false
	for line := range strings.SplitSeq(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fence = !fence
			continue
		}
		if fence {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func stripCode(s string) string {
	s = inlineCode.ReplaceAllString(s, " ")
	s = urlPattern.ReplaceAllString(s, " ")
	return s
}

var (
	inlineCode = regexp.MustCompile("`[^`]*`")
	urlPattern = regexp.MustCompile(`https?://\S+`)

	atxHeading = regexp.MustCompile(`(?m)^(#{1,6})[ \t]+(.+?)\s*$`)
	checkbox   = regexp.MustCompile(`(?m)^\s*[-*+][ \t]+\[[ xX]\][ \t]+\S`)

	pathLike = regexp.MustCompile(`(?:^|[\s` + "`" + `:'"(])([\w.@+-]+(?:/[\w.@+-]+)+)`)

	questionMark = regexp.MustCompile(`\?`)
)

// Built-in classifier patterns. These remain the defaults when no
// override is configured; an override replaces the whole group.
var (
	defaultFileExtPatterns       = []string{`(?i)\b[\w.-]+\.(?:go|ts|tsx|js|jsx|py|rb|java|kt|rs|md|sql|yml|yaml|json|toml|mod)\b`}
	defaultNamedAreaPatterns     = []string{`(?i)\b(?:package|module|component|directory|folder|service)[ \t]+[\w./-]+`}
	defaultVagueAreaPatterns     = []string{`(?i)\b(?:backend|frontend|api|server|dashboard|orchestrator|database|cli|ui|web)\b`}
	defaultVerifyCommandPatterns = []string{`(?i)\b(?:go[ \t]+test|make[ \t]+\w+|npm[ \t]+test|npm[ \t]+run[ \t]+test|pnpm[ \t]+test|yarn[ \t]+test|pytest|cargo[ \t]+test|mvn[ \t]+test|gradle[ \t]+test)\b`}
	defaultTestWordPatterns      = []string{`(?i)\b(?:tests?|verify|verification)\b`}
	defaultAndAlsoPatterns       = []string{`(?i)\band also\b`}
	defaultEpicPatterns          = []string{`(?i)\bepic\b`}
)

var defaultAcceptanceHeadings = []string{
	"acceptance criteria",
	"acceptance criterion",
	"done when",
	"definition of done",
}

var defaultTestHeadings = []string{
	"test plan",
	"testing",
	"tests",
	"how to verify",
	"verification",
	"how to test",
}

// defaultQuestionMarkers are unresolved-question phrases. Each matches
// as a whole word or phrase, ignoring case: "decide" matches "decide"
// and "Decide:" and does not match "decided" or "decision".
var defaultQuestionMarkers = []string{
	"TBD",
	"TODO",
	"FIXME",
	"open question",
	"unclear",
	"to be decided",
	"to be determined",
	"decide",
}

type mdSection struct {
	title string
	body  string
}

func sections(text string) []mdSection {
	indexes := atxHeading.FindAllStringSubmatchIndex(text, -1)
	if len(indexes) == 0 {
		return nil
	}
	out := make([]mdSection, 0, len(indexes))
	for i, loc := range indexes {
		title := strings.TrimSpace(text[loc[4]:loc[5]])
		end := len(text)
		if i+1 < len(indexes) {
			end = indexes[i+1][0]
		}
		body := ""
		if loc[1] < end {
			body = text[loc[1]:end]
		}
		out = append(out, mdSection{title: title, body: body})
	}
	return out
}

func normHeading(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimRight(s, ".: ")
	return s
}

func headingMatch(title string, names []string) bool {
	n := normHeading(title)
	for _, name := range names {
		if n == normHeading(name) {
			return true
		}
	}
	return false
}

func sectionByNames(text string, names []string) (mdSection, bool) {
	for _, sec := range sections(text) {
		if headingMatch(sec.title, names) {
			return sec, true
		}
	}
	return mdSection{}, false
}

func contentLen(s string) int {
	return utf8.RuneCountInString(strings.TrimSpace(s))
}

func anyPattern(text string, patterns []*regexp.Regexp) bool {
	for _, re := range patterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

func countPatterns(text string, patterns []*regexp.Regexp) int {
	n := 0
	for _, re := range patterns {
		n += len(re.FindAllString(text, -1))
	}
	return n
}

func firstPatternMatch(text string, patterns []*regexp.Regexp) string {
	for _, re := range patterns {
		if m := re.FindString(text); m != "" {
			return m
		}
	}
	return ""
}

func scoreAcceptance(text string, cfg resolvedSettings) Criterion {
	c := Criterion{ID: CriterionAcceptance, Name: "Acceptance criteria"}
	names := cfg.acceptanceHeadings
	if anyPattern(text, cfg.acceptancePatterns) {
		c.Grade = GradePass
		c.Reason = "Matches a configured acceptance pattern."
		return c
	}
	boxes := len(checkbox.FindAllString(text, -1))
	sec, ok := sectionByNames(text, names)
	switch {
	case ok && contentLen(sec.body) >= 12:
		c.Grade = GradePass
		c.Reason = `Heading "` + strings.TrimSpace(sec.title) + `" lists verifiable outcomes.`
	case boxes >= 2:
		c.Grade = GradePass
		c.Reason = "A checklist of verifiable outcomes is present."
	case ok:
		c.Grade = GradePartial
		c.Reason = `Heading "` + strings.TrimSpace(sec.title) + `" has no outcomes under it.`
		c.Gap = "Fill in the acceptance criteria with verifiable outcomes."
	case boxes == 1:
		c.Grade = GradePartial
		c.Reason = "Only one checklist item, so the outcomes are thin."
		c.Gap = "Add the rest of the verifiable outcomes, under an Acceptance criteria or Done when heading."
	default:
		c.Grade = GradeFail
		c.Reason = "No acceptance heading or outcome checklist."
		c.Gap = "Add an Acceptance criteria or Done when heading, or a checklist of verifiable outcomes."
	}
	return c
}

func scoreFiles(text string, cfg resolvedSettings) Criterion {
	c := Criterion{ID: CriterionFiles, Name: "Files or areas"}
	if anyPattern(text, cfg.filePatterns) {
		c.Grade = GradePass
		c.Reason = "Matches a configured file or area pattern."
		return c
	}
	if name, ok := firstNamed(text, cfg); ok {
		c.Grade = GradePass
		c.Reason = "Names " + name + "."
		return c
	}
	if anyPattern(text, cfg.vagueAreaPatterns) {
		c.Grade = GradePartial
		c.Reason = "Names a general area and no specific path, package, or component."
		c.Gap = "Name a specific path, package, or component instead of only a general area."
		return c
	}
	c.Grade = GradeFail
	c.Reason = "No path, package, module, or component is named."
	c.Gap = "Name the files, packages, modules, or components this change touches."
	return c
}

func firstNamed(text string, cfg resolvedSettings) (string, bool) {
	if m := pathLike.FindStringSubmatch(text); len(m) > 1 {
		return trimTrail(m[1]), true
	}
	if m := firstPatternMatch(text, cfg.namedAreaPatterns); m != "" {
		return strings.Join(strings.Fields(m), " "), true
	}
	if m := firstPatternMatch(text, cfg.fileExtPatterns); m != "" {
		return m, true
	}
	return "", false
}

func trimTrail(s string) string {
	return strings.TrimRight(s, ".,;:")
}

func distinctPaths(text string) int {
	seen := map[string]struct{}{}
	for _, m := range pathLike.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		seen[strings.ToLower(trimTrail(m[1]))] = struct{}{}
	}
	return len(seen)
}

func scoreTestPlan(text string, cfg resolvedSettings) Criterion {
	c := Criterion{ID: CriterionTestPlan, Name: "Test plan"}
	if anyPattern(text, cfg.testPlanPatterns) {
		c.Grade = GradePass
		c.Reason = "Matches a configured test-plan pattern."
		return c
	}
	names := cfg.testPlanHeadings
	sec, ok := sectionByNames(text, names)
	command := anyPattern(text, cfg.verifyCommandPatterns)
	switch {
	case command && ok:
		c.Grade = GradePass
		c.Reason = "Test plan names a verification command."
	case command:
		c.Grade = GradePass
		c.Reason = "Names a verification command."
	case ok && contentLen(sec.body) >= 8:
		c.Grade = GradePass
		c.Reason = `Heading "` + strings.TrimSpace(sec.title) + `" describes how to verify.`
	case ok || anyPattern(text, cfg.testWordPatterns):
		c.Grade = GradePartial
		c.Reason = "Mentions testing and names no command to run."
		c.Gap = "Name the command or test that verifies the change."
	default:
		c.Grade = GradeFail
		c.Reason = "No test plan or verification command."
		c.Gap = "Add a test plan with the tests to add or run, or the commands that verify the change."
	}
	return c
}

func scoreScope(in Input, text string, cfg resolvedSettings) Criterion {
	c := Criterion{ID: CriterionScope, Name: "Scope size"}
	limits := cfg.scope
	bodyLen := utf8.RuneCountInString(in.Body)
	items := len(checkbox.FindAllString(in.Body, -1))
	areas := distinctPaths(text)
	classifierText := in.Title + "\n" + in.Body
	for _, re := range cfg.scopeIgnorePatterns {
		classifierText = re.ReplaceAllString(classifierText, " ")
	}
	also := countPatterns(classifierText, cfg.andAlsoPatterns)
	hasEpic := anyPattern(classifierText, cfg.epicPatterns)
	patternHit := anyPattern(classifierText, cfg.scopePatterns)

	hard := bodyLen > limits.MaxBodyChars ||
		items > limits.MaxChecklistItems ||
		areas > limits.MaxAreas ||
		also >= 2 ||
		hasEpic ||
		patternHit
	mild := !hard && (bodyLen > limits.MaxBodyChars/2 ||
		items > limits.MaxChecklistItems/2 ||
		(areas >= 3 && areas > limits.MaxAreas/2) ||
		also == 1)

	switch {
	case hard:
		c.Grade = GradeFail
		c.Reason = oversizedReason(bodyLen, limits, items, areas, also, hasEpic, patternHit)
		c.Gap = "Narrow this to one change. It reads as several unrelated asks."
	case mild:
		c.Grade = GradePartial
		c.Reason = "Broader than a single change, and not clearly an epic."
		c.Gap = "Tighten the scope so it is one change."
	default:
		c.Grade = GradePass
		c.Reason = "One change: the body is short and names few areas."
	}
	return c
}

func oversizedReason(bodyLen int, limits ScopeLimits, items, areas, also int, hasEpic, patternHit bool) string {
	var parts []string
	if also >= 2 {
		parts = append(parts, `says "and also" `+strconv.Itoa(also)+` times`)
	}
	if hasEpic {
		parts = append(parts, `says "epic"`)
	}
	if patternHit {
		parts = append(parts, "matches a configured oversized-scope pattern")
	}
	if bodyLen > limits.MaxBodyChars {
		parts = append(parts, "body is "+strconv.Itoa(bodyLen)+" characters")
	}
	if items > limits.MaxChecklistItems {
		parts = append(parts, strconv.Itoa(items)+" checklist items")
	}
	if areas > limits.MaxAreas {
		parts = append(parts, strconv.Itoa(areas)+" distinct areas")
	}
	if len(parts) == 0 {
		return "Oversized."
	}
	return "Oversized: " + strings.Join(parts, " and ") + "."
}

func scoreQuestions(text string, cfg resolvedSettings) Criterion {
	c := Criterion{ID: CriterionQuestions, Name: "No open questions"}
	var hits []string
	for _, marker := range cfg.questionMarkers {
		if markerPresent(text, marker) {
			hits = append(hits, marker)
		}
	}
	if anyPattern(text, cfg.questionPatterns) {
		hits = append(hits, "a configured pattern")
	}
	questions := len(questionMark.FindAllString(text, -1))
	switch {
	case len(hits) > 0:
		c.Grade = GradeFail
		c.Reason = "Unresolved: " + joinMarkers(hits, questions) + "."
		c.Gap = "Resolve the open questions and remove TBD, TODO, decide, and unclear notes."
	case questions >= 2:
		c.Grade = GradeFail
		c.Reason = strconv.Itoa(questions) + " unresolved questions."
		c.Gap = "Resolve the open questions and remove TBD, TODO, decide, and unclear notes."
	case questions == 1:
		c.Grade = GradePartial
		c.Reason = "One question mark and no TBD, TODO, or similar marker."
		c.Gap = "Resolve the open question."
	default:
		c.Grade = GradePass
		c.Reason = "No open questions."
	}
	return c
}

// markerPresent reports whether marker occurs in text as its own word
// or phrase, ignoring case. A marker inside a longer word does not
// count, so "decided" and "decision" are not the marker "decide".
func markerPresent(text, marker string) bool {
	marker = strings.TrimSpace(marker)
	if marker == "" {
		return false
	}
	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(marker) + `\b`)
	return re.MatchString(text)
}

func containsFold(list []string, s string) bool {
	for _, item := range list {
		if strings.EqualFold(item, s) {
			return true
		}
	}
	return false
}

func joinMarkers(hits []string, questions int) string {
	shown := hits
	if len(shown) > 3 {
		shown = shown[:3]
	}
	out := strings.Join(shown, ", ")
	if questions > 0 {
		if questions == 1 {
			out += ", and a question"
		} else {
			out += ", and " + strconv.Itoa(questions) + " questions"
		}
	}
	return out
}
