package orchestrator

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage/sqlite"
)

// prRepairFakeSource serves fixed candidates and files.
type prRepairFakeSource struct {
	mu         sync.Mutex
	candidates []domain.PRRepairCandidate
	files      map[int][]domain.PRFile
	fileReads  int
}

func (f *prRepairFakeSource) ListPRRepairCandidates(_ context.Context, _, _, prefix string) ([]domain.PRRepairCandidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.PRRepairCandidate
	for _, c := range f.candidates {
		if strings.HasPrefix(c.HeadRef, prefix) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *prRepairFakeSource) ListPullRequestFiles(_ context.Context, _, _ string, n int) ([]domain.PRFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fileReads++
	return f.files[n], nil
}

// prRepairFakeTracker records labels and comments.
type prRepairFakeTracker struct {
	mu       sync.Mutex
	issues   map[string]domain.IssueStateAndLabels
	labels   []string
	comments []string
}

func (f *prRepairFakeTracker) FetchIssueStatesAndLabelsByIDs(_ context.Context, ids []string) (map[string]domain.IssueStateAndLabels, error) {
	out := map[string]domain.IssueStateAndLabels{}
	for _, id := range ids {
		if v, ok := f.issues[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func (f *prRepairFakeTracker) AddLabel(_ context.Context, issueID, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.labels = append(f.labels, issueID+":"+label)
	return nil
}

func (f *prRepairFakeTracker) CommentIssue(_ context.Context, issueID, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = append(f.comments, issueID+":"+text)
	return "c1", nil
}

// prRepairTestStore overrides the run counts on a real store.
type prRepairTestStore struct {
	*sqlite.Store
	runs          int
	runsCompleted int
}

func (s *prRepairTestStore) CountRunHistoryByIssue(context.Context, string) (int, error) {
	return s.runs, nil
}

func (s *prRepairTestStore) CountWorkerRunsCompletedSince(context.Context, string, time.Time) (int, error) {
	return s.runsCompleted, nil
}

func openPRRepairStore(t *testing.T, path string) *prRepairTestStore {
	t.Helper()
	ctx := context.Background()
	s, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return &prRepairTestStore{Store: s}
}

var prRepairT0 = time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)

func prRepairTestConfig() PRRepairConfig {
	cfg, err := BuildPRRepairConfig(config.ReactionConfig{
		Provider:        "github",
		EscalationLabel: "needs-input",
		Extra: map[string]any{
			"owner_gated_paths":              []any{".github/", ".cursor/", "AGENTS.md", "REVIEW.md", "service/AGENTS.md", "deploy/kms/", "scripts/merge-integrity-allow.d/", "scripts/ci-changes*"},
			"allow_own_issue_added_patterns": []any{"scripts/merge-integrity-allow.d/issue-{{issue_number}}.txt"},
			"migration_dirs":                 []any{"db/migrations/"},
		},
	}, "example/repo")
	if err != nil {
		panic(err)
	}
	return cfg
}

func prRepairCandidate(n int, issue string) domain.PRRepairCandidate {
	return domain.PRRepairCandidate{
		Number: n, HeadRef: "sortie/" + issue, HeadSHA: "head-" + issue, BaseRef: "main",
		HeadCommittedAt: prRepairT0.Add(-3 * time.Hour), Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
		UpdatedAt: prRepairT0.Add(-time.Hour),
		HeadChecks: []domain.PRCheck{
			{Name: "CI passed", Conclusion: "SUCCESS", Status: "COMPLETED", StartedAt: prRepairT0.Add(-2 * time.Hour), Required: true},
			{Name: "review", Conclusion: "SUCCESS", Status: "COMPLETED", StartedAt: prRepairT0.Add(-2 * time.Hour)},
		},
	}
}

func conflicting(c domain.PRRepairCandidate) domain.PRRepairCandidate {
	c.Mergeable, c.MergeStateStatus = "CONFLICTING", "DIRTY"
	return c
}

type prRepairHarness struct {
	t       *testing.T
	state   *State
	store   *prRepairTestStore
	source  *prRepairFakeSource
	tracker *prRepairFakeTracker
	rt      *PRRepairRuntime
	now     time.Time
}

func newPRRepairHarness(t *testing.T, dbPath string, cands ...domain.PRRepairCandidate) *prRepairHarness {
	t.Helper()
	if dbPath == "" {
		dbPath = filepath.Join(t.TempDir(), "sortie.db")
	}
	h := &prRepairHarness{
		t:       t,
		state:   newTestState(),
		store:   openPRRepairStore(t, dbPath),
		source:  &prRepairFakeSource{candidates: cands, files: map[int][]domain.PRFile{}},
		tracker: &prRepairFakeTracker{issues: map[string]domain.IssueStateAndLabels{}},
		now:     prRepairT0,
	}
	h.state.MaxSessions = 12
	for _, c := range cands {
		id := strings.TrimPrefix(c.HeadRef, "sortie/")
		h.tracker.issues[id] = domain.IssueStateAndLabels{State: "sortie:review", Labels: []string{"sortie:review", "agent:default"}}
	}
	h.rt = NewPRRepairRuntime(prRepairTestConfig(), h.source, h.store)
	h.rt.Now = func() time.Time { return h.now }
	return h
}

func (h *prRepairHarness) pass() map[int]PRRepairOutcome {
	h.t.Helper()
	h.now = h.now.Add(2 * time.Minute)
	outs := runPRRepairPass(context.Background(), h.state, h.rt, h.tracker, "sortie:review", func(string) {}, nil, nil, nil)
	m := map[int]PRRepairOutcome{}
	for _, o := range outs {
		m[o.PRNumber] = o
	}
	return m
}

func (h *prRepairHarness) clearRetry(issueID string) {
	if e, ok := h.state.RetryAttempts[issueID]; ok && e.TimerHandle != nil {
		e.TimerHandle.Stop()
	}
	delete(h.state.RetryAttempts, issueID)
}

func expectAction(t *testing.T, got map[int]PRRepairOutcome, pr int, action string) PRRepairOutcome {
	t.Helper()
	o, ok := got[pr]
	if action == "" {
		if ok && o.Action != "none" {
			t.Fatalf("PR %d: action %q (%s), want no action", pr, o.Action, o.SkipReason)
		}
		return o
	}
	if !ok {
		t.Fatalf("PR %d: no outcome, want %q", pr, action)
	}
	if o.Action != action {
		t.Fatalf("PR %d: action %q (skip %q), want %q", pr, o.Action, o.SkipReason, action)
	}
	return o
}

func TestPRRepair_ConflictDispatchesRound(t *testing.T) {
	t.Parallel()
	h := newPRRepairHarness(t, "", conflicting(prRepairCandidate(42, "101")))
	o := expectAction(t, h.pass(), 42, "dispatched")
	if o.Trigger != PRRepairTriggerConflict || o.Round != 1 {
		t.Fatalf("outcome = %+v, want conflict round 1", o)
	}
	entry := h.state.RetryAttempts["101"]
	if entry == nil || entry.ReactionKind != ReactionKindPRRepair {
		t.Fatalf("retry entry = %+v, want a pr-repair continuation", entry)
	}
	ctxMap, _ := entry.ContinuationContext["pr_repair"].(map[string]any)
	if ctxMap["trigger"] != PRRepairTriggerConflict || ctxMap["branch"] != "sortie/101" || ctxMap["base"] != "main" {
		t.Fatalf("continuation context = %v", ctxMap)
	}
	h.clearRetry("101")
	rec, found, err := h.store.GetPRRepairRecord(context.Background(), "example", "repo", 42)
	if err != nil || !found || rec.Rounds != 1 || rec.Fingerprint != "conflict:head-101" {
		t.Fatalf("record = %+v found=%v err=%v", rec, found, err)
	}
	// Same head, no run finished: never dispatched twice for one stall.
	expectAction(t, h.pass(), 42, "skipped")
}

func TestPRRepair_UnknownMergeabilityIsNoStall(t *testing.T) {
	t.Parallel()
	c := prRepairCandidate(42, "101")
	c.Mergeable, c.MergeStateStatus = "UNKNOWN", "DIRTY"
	h := newPRRepairHarness(t, "", c)
	expectAction(t, h.pass(), 42, "")
}

func mergeQueueDequeued(c domain.PRRepairCandidate) domain.PRRepairCandidate {
	at := prRepairT0.Add(-90 * time.Minute)
	c.QueueEvents = []domain.PRQueueEvent{
		{Kind: domain.PRQueueEventAutoMergeEnabled, At: at.Add(-50 * time.Minute), Actor: "maintainer"},
		{Kind: domain.PRQueueEventAdded, At: at.Add(-40 * time.Minute), Actor: "maintainer"},
		{Kind: domain.PRQueueEventRemoved, At: at.Add(-30 * time.Minute), Actor: "github-merge-queue", Reason: "failed_checks"},
		{Kind: domain.PRQueueEventAdded, At: at.Add(-10 * time.Minute), Actor: "merge-bot[bot]"},
		{Kind: domain.PRQueueEventRemoved, At: at, Actor: "github-merge-queue", Reason: "failed_checks", MergeGroupSHA: "962058dd",
			MergeGroupChecks: []domain.PRCheck{
				{Name: "unit-tests", Conclusion: "FAILURE", StartedAt: at.Add(-5 * time.Minute)},
				{Name: "CI passed", Conclusion: "FAILURE", StartedAt: at.Add(-4 * time.Minute)},
				{Name: "web", Conclusion: "SUCCESS", StartedAt: at.Add(-5 * time.Minute)},
			}},
	}
	return c
}

func TestPRRepair_MergeQueueDequeueWithGreenHead(t *testing.T) {
	t.Parallel()
	h := newPRRepairHarness(t, "", mergeQueueDequeued(prRepairCandidate(43, "102")))
	o := expectAction(t, h.pass(), 43, "dispatched")
	if o.Trigger != PRRepairTriggerDequeue {
		t.Fatalf("trigger = %q, want dequeue", o.Trigger)
	}
	ctxMap := h.state.RetryAttempts["102"].ContinuationContext["pr_repair"].(map[string]any)
	checks := ctxMap["failing_checks"].([]any)
	if len(checks) != 2 || checks[0].(map[string]any)["name"] != "unit-tests" {
		t.Fatalf("failing checks = %v, want unit-tests and CI passed", checks)
	}
	if ctxMap["dequeue_reason"] != "failed_checks" {
		t.Fatalf("dequeue_reason = %v", ctxMap["dequeue_reason"])
	}
}

func TestPRRepair_DequeueNonTriggers(t *testing.T) {
	t.Parallel()
	never := prRepairCandidate(2632, "1984") // never armed or queued
	human := mergeQueueDequeued(prRepairCandidate(2700, "2700"))
	human.QueueEvents[len(human.QueueEvents)-1].Actor = "maintainer"
	stale := mergeQueueDequeued(prRepairCandidate(2701, "2701"))
	stale.HeadCommittedAt = prRepairT0.Add(-10 * time.Minute) // pushed after the removal
	rearmed := mergeQueueDequeued(prRepairCandidate(2702, "2702"))
	rearmed.AutoMergeArmed = true
	queued := mergeQueueDequeued(prRepairCandidate(2703, "2703"))
	queued.QueueEvents = append(queued.QueueEvents, domain.PRQueueEvent{Kind: domain.PRQueueEventAdded, At: prRepairT0.Add(-5 * time.Minute)})
	h := newPRRepairHarness(t, "", never, human, stale, rearmed, queued)
	got := h.pass()
	for _, n := range []int{2632, 2700, 2701, 2702, 2703} {
		expectAction(t, got, n, "")
	}
}

func TestPRRepair_RequiredHeadCheckFailure(t *testing.T) {
	t.Parallel()
	failing := prRepairCandidate(2800, "2800")
	failing.HeadChecks = append(failing.HeadChecks, domain.PRCheck{Name: "CI passed", Conclusion: "FAILURE", StartedAt: prRepairT0.Add(-time.Hour), Required: true})
	optional := prRepairCandidate(2801, "2801")
	optional.HeadChecks = append(optional.HeadChecks, domain.PRCheck{Name: "llama", Conclusion: "FAILURE", StartedAt: prRepairT0.Add(-time.Hour)})
	rerunGreen := prRepairCandidate(2802, "2802")
	rerunGreen.HeadChecks = []domain.PRCheck{
		{Name: "CI passed", Conclusion: "FAILURE", StartedAt: prRepairT0.Add(-2 * time.Hour), Required: true},
		{Name: "CI passed", Conclusion: "SUCCESS", StartedAt: prRepairT0.Add(-time.Hour), Required: true},
	}
	pending := prRepairCandidate(2803, "2803")
	pending.HeadChecks = []domain.PRCheck{{Name: "CI passed", Status: "IN_PROGRESS", StartedAt: prRepairT0, Required: true}}
	h := newPRRepairHarness(t, "", failing, optional, rerunGreen, pending)
	got := h.pass()
	if o := expectAction(t, got, 2800, "dispatched"); o.Trigger != PRRepairTriggerCheck {
		t.Fatalf("trigger = %q", o.Trigger)
	}
	expectAction(t, got, 2801, "")
	expectAction(t, got, 2802, "")
	expectAction(t, got, 2803, "")
}

func TestPRRepair_SkipRules(t *testing.T) {
	t.Parallel()
	draft := conflicting(prRepairCandidate(1, "101"))
	draft.Draft = true
	prLabel := conflicting(prRepairCandidate(2, "102"))
	prLabel.Labels = []string{"needs-human"}
	cands := []domain.PRRepairCandidate{draft, prLabel}
	for i := 3; i <= 9; i++ {
		cands = append(cands, conflicting(prRepairCandidate(i, "10"+string(rune('0'+i)))))
	}
	h := newPRRepairHarness(t, "", cands...)
	h.tracker.issues["103"] = domain.IssueStateAndLabels{State: "sortie:review", Labels: []string{"hold:release"}}
	h.tracker.issues["104"] = domain.IssueStateAndLabels{State: "sortie:review", Labels: []string{"needs-input"}}
	h.state.Running["105"] = &RunningEntry{}
	h.state.RetryAttempts["106"] = &RetryEntry{IssueID: "106"}
	h.state.Claimed["107"] = struct{}{}
	h.state.Parked["108"] = &ParkedEntry{}
	h.tracker.issues["109"] = domain.IssueStateAndLabels{State: "sortie:in-progress"}
	got := h.pass()
	want := map[int]string{1: "draft", 2: "label needs-human", 3: "label hold:release", 4: "label needs-input",
		5: "session running", 6: "session retrying", 7: "issue claimed", 8: "issue parked"}
	for n, reason := range want {
		o := expectAction(t, got, n, "skipped")
		if o.SkipReason != reason {
			t.Errorf("PR %d: skip reason %q, want %q", n, o.SkipReason, reason)
		}
	}
	if _, seen := got[9]; seen {
		t.Errorf("PR 9: issue outside the handoff state was considered")
	}
	if h.source.fileReads != 0 {
		t.Errorf("file reads = %d, want none for skipped pull requests", h.source.fileReads)
	}
}

func TestPRRepair_OwnerGatedPaths(t *testing.T) {
	t.Parallel()
	h := newPRRepairHarness(t, "",
		conflicting(prRepairCandidate(10, "1984")), conflicting(prRepairCandidate(11, "1985")),
		conflicting(prRepairCandidate(12, "1986")), conflicting(prRepairCandidate(13, "101")),
		conflicting(prRepairCandidate(14, "1988")), conflicting(prRepairCandidate(15, "1989")),
		conflicting(prRepairCandidate(16, "1990")))
	h.source.files = map[int][]domain.PRFile{
		10: {{Path: "src/x.go", Status: "modified"}, {Path: "scripts/merge-integrity-allow.d/issue-1984.txt", Status: "added"}},
		11: {{Path: "scripts/merge-integrity-allow.d/issue-1985.txt", Status: "modified"}},
		12: {{Path: "scripts/merge-integrity-allow.d/issue-9999.txt", Status: "added"}},
		13: {{Path: ".github/workflows/ci.yml", Status: "modified"}},
		14: {{Path: "docs/AGENTS.md", Status: "modified"}, {Path: "new.txt", PreviousPath: "deploy/kms/key.txt", Status: "renamed"}},
		15: {{Path: "scripts/ci-changes.sh", Status: "modified"}},
		16: {{Path: "scripts/merge-integrity-allow.d/legacy.txt", Status: "removed"}},
	}
	got := h.pass()
	expectAction(t, got, 10, "dispatched")
	want := map[int]string{
		11: "owner-gated path scripts/merge-integrity-allow.d/issue-1985.txt",
		12: "owner-gated path scripts/merge-integrity-allow.d/issue-9999.txt",
		13: "owner-gated path .github/workflows/ci.yml",
		14: "owner-gated path deploy/kms/key.txt",
		15: "owner-gated path scripts/ci-changes.sh",
		16: "owner-gated path scripts/merge-integrity-allow.d/legacy.txt",
	}
	for n, reason := range want {
		if o := expectAction(t, got, n, "skipped"); o.SkipReason != reason {
			t.Errorf("PR %d: skip reason %q, want %q", n, o.SkipReason, reason)
		}
	}
}

func TestPRRepair_CapPersistsAcrossRestartsAndEscalatesOnce(t *testing.T) {
	t.Parallel()
	db := filepath.Join(t.TempDir(), "sortie.db")
	heads := []string{"aaa", "bbb", "ccc"}
	var tracker *prRepairFakeTracker
	for i, head := range heads {
		c := conflicting(prRepairCandidate(42, "101"))
		c.HeadSHA = head
		h := newPRRepairHarness(t, db, c) // a fresh state and runtime: a restart
		if tracker != nil {
			h.tracker = tracker
		}
		tracker = h.tracker
		got := h.pass()
		if i < 2 {
			if o := expectAction(t, got, 42, "dispatched"); o.Round != i+1 {
				t.Fatalf("restart %d: round %d, want %d", i, o.Round, i+1)
			}
			h.clearRetry("101")
			continue
		}
		expectAction(t, got, 42, "escalated")
		// A further pass and a further restart neither dispatch nor repeat
		// the label or the comment.
		h.tracker.issues["101"] = domain.IssueStateAndLabels{State: "sortie:review"}
		expectAction(t, h.pass(), 42, "skipped")
		h2 := newPRRepairHarness(t, db, c)
		h2.tracker = tracker
		h2.tracker.issues["101"] = domain.IssueStateAndLabels{State: "sortie:review"}
		expectAction(t, h2.pass(), 42, "skipped")
		if len(h2.state.RetryAttempts) != 0 {
			t.Fatal("escalated pull request was dispatched")
		}
	}
	if len(tracker.labels) != 1 || tracker.labels[0] != "101:needs-input" {
		t.Fatalf("labels = %v, want one needs-input", tracker.labels)
	}
	if len(tracker.comments) != 1 || !strings.Contains(tracker.comments[0], "PR #42") || strings.Contains(tracker.comments[0], "\n") {
		t.Fatalf("comments = %v, want one single-line comment", tracker.comments)
	}
	rec, _, _ := openPRRepairStore(t, db).GetPRRepairRecord(context.Background(), "example", "repo", 42)
	if rec.Rounds != 2 || !rec.Escalated() || !rec.LabelApplied || !rec.CommentPosted {
		t.Fatalf("record = %+v", rec)
	}
}

func TestPRRepair_DequeueLoopHitsCap(t *testing.T) {
	t.Parallel()
	// A pull request dequeued again and again on a real failure. Each new removal
	// after a push is a new stall; the third escalates instead of looping.
	db := filepath.Join(t.TempDir(), "sortie.db")
	c := mergeQueueDequeued(prRepairCandidate(43, "102"))
	h := newPRRepairHarness(t, db, c)
	expectAction(t, h.pass(), 43, "dispatched")
	for round := 2; round <= 3; round++ {
		h.clearRetry("102")
		next := h.source.candidates[0]
		next.HeadSHA = next.HeadSHA + "x"
		next.HeadCommittedAt = h.now
		next.QueueEvents = append(next.QueueEvents,
			domain.PRQueueEvent{Kind: domain.PRQueueEventAdded, At: h.now.Add(time.Minute), Actor: "merge-bot"},
			domain.PRQueueEvent{Kind: domain.PRQueueEventRemoved, At: h.now.Add(time.Minute + 30*time.Second), Actor: "github-merge-queue", Reason: "failed_checks"})
		h.source.candidates[0] = next
		if round == 2 {
			expectAction(t, h.pass(), 43, "dispatched")
		} else {
			expectAction(t, h.pass(), 43, "escalated")
		}
	}
	if len(h.tracker.labels) != 1 {
		t.Fatalf("labels = %v", h.tracker.labels)
	}
}

func TestPRRepair_UnansweredRoundCountsWhenHeadDidNotMove(t *testing.T) {
	t.Parallel()
	h := newPRRepairHarness(t, "", conflicting(prRepairCandidate(42, "101")))
	expectAction(t, h.pass(), 42, "dispatched")
	h.clearRetry("101")
	expectAction(t, h.pass(), 42, "skipped") // no run finished yet
	h.store.runsCompleted = 1                // the round ran and pushed nothing
	if o := expectAction(t, h.pass(), 42, "dispatched"); o.Round != 2 {
		t.Fatalf("round = %d, want 2", o.Round)
	}
}

func TestPRRepair_SessionBudgetSpentConsumesNoRound(t *testing.T) {
	t.Parallel()
	h := newPRRepairHarness(t, "", conflicting(prRepairCandidate(42, "101")))
	h.store.runs = 12
	o := expectAction(t, h.pass(), 42, "skipped")
	if o.SkipReason != "session budget spent (12 of 12)" {
		t.Fatalf("skip reason = %q", o.SkipReason)
	}
	if _, found, _ := h.store.GetPRRepairRecord(context.Background(), "example", "repo", 42); found {
		t.Fatal("a round was recorded although no session was left")
	}
	h.store.runs = 11
	expectAction(t, h.pass(), 42, "dispatched")
}

func TestPRRepair_SiblingReactionOwnsStall(t *testing.T) {
	t.Parallel()
	c := prRepairCandidate(2800, "2800")
	c.HeadChecks = []domain.PRCheck{{Name: "CI passed", Conclusion: "FAILURE", StartedAt: prRepairT0, Required: true}}
	mc := conflicting(prRepairCandidate(2801, "2801"))
	h := newPRRepairHarness(t, "", c, mc)
	h.state.PendingReactions[ReactionKey("2800", ReactionKindCI)] = &PendingReaction{IssueID: "2800", Kind: ReactionKindCI}
	h.state.PendingReactions[ReactionKey("2801", ReactionKindMergeConflict)] = &PendingReaction{IssueID: "2801", Kind: ReactionKindMergeConflict}
	got := h.pass()
	if o := expectAction(t, got, 2800, "skipped"); o.SkipReason != "ci_failure reaction watching" {
		t.Fatalf("ci skip reason = %q", o.SkipReason)
	}
	if o := expectAction(t, got, 2801, "skipped"); o.SkipReason != "merge_conflicts reaction watching" {
		t.Fatalf("merge_conflicts skip reason = %q", o.SkipReason)
	}
}

func TestPRRepair_PollInterval(t *testing.T) {
	t.Parallel()
	h := newPRRepairHarness(t, "", conflicting(prRepairCandidate(42, "101")))
	h.pass()
	h.clearRetry("101")
	h.now = h.now.Add(-90 * time.Second) // only 30 s after the last pass
	if outs := runPRRepairPass(context.Background(), h.state, h.rt, h.tracker, "sortie:review", func(string) {}, nil, nil, nil); outs != nil {
		t.Fatalf("pass ran inside the poll interval: %v", outs)
	}
}

func TestBuildPRRepairConfig(t *testing.T) {
	t.Parallel()
	cfg, err := BuildPRRepairConfig(config.ReactionConfig{Provider: "github"}, "example/repo")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxRounds != 2 || cfg.PollIntervalMS != 60000 || cfg.WatchWindowMS != 0 || cfg.BranchPrefix != "sortie/" ||
		cfg.Owner != "example" || cfg.Repo != "repo" || len(cfg.SkipLabels) != 5 {
		t.Fatalf("defaults = %+v", cfg)
	}
	bad := []map[string]any{
		{"repository": "nope"},
		{"poll_interval_ms": 1000},
		{"max_rounds": -1},
		{"owner_gated_paths": "not-a-list"},
		{"owner_gated_paths": []any{"[bad"}},
		{"branch_prefix": ""},
	}
	for _, extra := range bad {
		if _, err := BuildPRRepairConfig(config.ReactionConfig{Provider: "github", Extra: extra}, "example/repo"); err == nil {
			t.Errorf("extra %v accepted, want an error", extra)
		}
	}
	if _, err := BuildPRRepairConfig(config.ReactionConfig{Provider: "github", Escalation: "comment"}, "a/b"); err == nil {
		t.Error("escalation comment accepted")
	}
	if !isKnownReactionKind(ReactionKindPRRepair) {
		t.Error("pr-repair is not a registered reaction kind, so its retry would not dispatch in the handoff state")
	}
}

// prRepairTrackerAdapter exposes the fake tracker through the full
// TrackerAdapter interface reconcilePRRepair requires.
type prRepairTrackerAdapter struct {
	domain.TrackerAdapter
	inner *prRepairFakeTracker
}

func (a prRepairTrackerAdapter) FetchIssueStatesAndLabelsByIDs(ctx context.Context, ids []string) (map[string]domain.IssueStateAndLabels, error) {
	return a.inner.FetchIssueStatesAndLabelsByIDs(ctx, ids)
}

func (a prRepairTrackerAdapter) AddLabel(ctx context.Context, issueID, label string) error {
	return a.inner.AddLabel(ctx, issueID, label)
}

func (a prRepairTrackerAdapter) CommentIssue(ctx context.Context, issueID, text string) (string, error) {
	return a.inner.CommentIssue(ctx, issueID, text)
}

// advancingPRRepairSource advances a test clock on every file read, so
// a pass's wall-clock consumption is visible to the tick budget.
type advancingPRRepairSource struct {
	src     *prRepairFakeSource
	onFiles func()
}

func (s advancingPRRepairSource) ListPRRepairCandidates(ctx context.Context, owner, repo, prefix string) ([]domain.PRRepairCandidate, error) {
	return s.src.ListPRRepairCandidates(ctx, owner, repo, prefix)
}

func (s advancingPRRepairSource) ListPullRequestFiles(ctx context.Context, owner, repo string, n int) ([]domain.PRFile, error) {
	if s.onFiles != nil {
		s.onFiles()
	}
	return s.src.ListPullRequestFiles(ctx, owner, repo, n)
}

// TestPRRepairPassRespectsTickBudgetAndCompletionCadence proves the
// pr-repair pass is under the tick budget: its first candidate's read
// blows the budget, so the remaining candidates wait for a later tick,
// and nextPollAt is booked from completion time, not pass start.
func TestPRRepairPassRespectsTickBudgetAndCompletionCadence(t *testing.T) {
	t.Parallel()

	h := newPRRepairHarness(t, "",
		conflicting(prRepairCandidate(101, "ISSUE-1")),
		conflicting(prRepairCandidate(102, "ISSUE-2")),
		conflicting(prRepairCandidate(103, "ISSUE-3")),
	)
	nowVal := prRepairT0
	clock := func() time.Time { return nowVal }
	h.rt.Now = clock
	h.rt.Source = advancingPRRepairSource{
		src: h.source,
		onFiles: func() {
			nowVal = nowVal.Add(10 * time.Minute)
		},
	}

	params := ReconcileParams{
		PRRepair:       h.rt,
		TrackerAdapter: prRepairTrackerAdapter{inner: h.tracker},
		HandoffState:   "sortie:review",
		OnRetryFire:    func(string) {},
		NowFunc:        clock,
		tickBudget: &reactionTickBudget{
			start:   prRepairT0,
			limit:   time.Minute,
			nowFn:   clock,
			granted: map[string]bool{},
			first:   map[string]string{},
		},
	}

	reconcilePRRepair(h.state, params, nil, context.Background())

	if h.source.fileReads != 1 {
		t.Fatalf("ListPullRequestFiles calls = %d, want 1 (budget blown after first candidate)", h.source.fileReads)
	}
	if len(h.state.RetryAttempts) != 1 {
		t.Fatalf("dispatched continuations = %d, want 1: %v", len(h.state.RetryAttempts), h.state.RetryAttempts)
	}
	if _, ok := h.state.RetryAttempts["ISSUE-1"]; !ok {
		t.Fatalf("first candidate not dispatched: %v", h.state.RetryAttempts)
	}
	for _, n := range []int{102, 103} {
		if _, found, err := h.store.GetPRRepairRecord(context.Background(), "example", "repo", n); err != nil || found {
			t.Errorf("PR %d record found=%v err=%v, want deferred without a record", n, found, err)
		}
	}

	// Completion time is base+10m (one slow read); the next poll is
	// booked one poll interval (60s) after that, not after pass start.
	wantNext := prRepairT0.Add(10*time.Minute + time.Minute)
	if !h.rt.nextPollAt.Equal(wantNext) {
		t.Errorf("nextPollAt = %v, want %v (completion-time booking)", h.rt.nextPollAt, wantNext)
	}
}
