package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
)

// countingSCM is a domain.SCMAdapter fake with per-method call counters
// and an optional mergeability hook, for the tick-memoization tests.
type countingSCM struct {
	mergeStatus  domain.PRMergeStatus
	mergeErr     error
	failMerge    int
	onMerge      func()
	pending      []domain.ReviewComment
	bot          []domain.ReviewComment
	mergeCalls   int
	mergePRCalls int
	pendingCalls int
	botCalls     int
	decisionCall int
	ciStatCalls  int
	labelCalls   int
}

var _ domain.SCMAdapter = (*countingSCM)(nil)

func (s *countingSCM) FetchPendingReviews(context.Context, int, string, string) ([]domain.ReviewComment, error) {
	s.pendingCalls++
	return s.pending, nil
}

func (s *countingSCM) FetchBotReviewComments(context.Context, int, string, string, []string) ([]domain.ReviewComment, error) {
	s.botCalls++
	return s.bot, nil
}

func (s *countingSCM) GetReviewDecision(context.Context, int, string, string) (domain.ReviewDecision, error) {
	s.decisionCall++
	return domain.ReviewDecisionApproved, nil
}

func (s *countingSCM) GetCIStatus(context.Context, int, string, string) (string, error) {
	s.ciStatCalls++
	return "success", nil
}

func (s *countingSCM) GetMergeability(context.Context, int, string, string) (domain.PRMergeStatus, error) {
	s.mergeCalls++
	if s.onMerge != nil {
		s.onMerge()
	}
	if s.failMerge > 0 {
		s.failMerge--
		return domain.PRMergeStatus{}, errors.New("transient mergeability failure")
	}
	return s.mergeStatus, s.mergeErr
}

func (s *countingSCM) MergePR(context.Context, int, string, string, domain.MergeStrategy, string, string, string) (domain.MergeResult, error) {
	s.mergePRCalls++
	return domain.MergeResult{Merged: true}, nil
}

func (s *countingSCM) DeleteBranch(context.Context, string, string, string) error { return nil }

func (s *countingSCM) ListLabelEvents(context.Context, int, string, string) ([]domain.LabelEvent, error) {
	s.labelCalls++
	return []domain.LabelEvent{}, nil
}

func (s *countingSCM) RemoveLabel(context.Context, int, string, string, string) error {
	return nil
}

type countingCI struct {
	result domain.CIResult
	err    error
	calls  int
}

var _ domain.CIStatusProvider = (*countingCI)(nil)

func (c *countingCI) FetchCIStatus(context.Context, string, string, string) (domain.CIResult, error) {
	c.calls++
	return c.result, c.err
}

func TestMemoSCMAdapterDeduplicatesReadsPerTick(t *testing.T) {
	t.Parallel()

	inner := &countingSCM{
		mergeStatus: domain.PRMergeStatus{HeadSHA: "abc", Mergeability: domain.MergeabilityClean},
		pending:     []domain.ReviewComment{{ID: "1"}},
		bot:         []domain.ReviewComment{{ID: "2"}},
	}
	scm := memoizeSCM(inner)
	ctx := context.Background()

	for i := range 3 {
		status, err := scm.GetMergeability(ctx, 7, "acme", "widgets")
		if err != nil || status.HeadSHA != "abc" {
			t.Fatalf("GetMergeability call %d = %+v, %v", i, status, err)
		}
		if _, err := scm.FetchPendingReviews(ctx, 7, "acme", "widgets"); err != nil {
			t.Fatalf("FetchPendingReviews: %v", err)
		}
		if _, err := scm.FetchBotReviewComments(ctx, 7, "acme", "widgets", []string{"bot"}); err != nil {
			t.Fatalf("FetchBotReviewComments: %v", err)
		}
		if _, err := scm.GetReviewDecision(ctx, 7, "acme", "widgets"); err != nil {
			t.Fatalf("GetReviewDecision: %v", err)
		}
		if _, err := scm.GetCIStatus(ctx, 7, "acme", "widgets"); err != nil {
			t.Fatalf("GetCIStatus: %v", err)
		}
	}
	// A different PR is a different tick read.
	if _, err := scm.GetMergeability(ctx, 8, "acme", "widgets"); err != nil {
		t.Fatalf("GetMergeability other PR: %v", err)
	}

	if inner.mergeCalls != 2 {
		t.Errorf("inner GetMergeability calls = %d, want 2 (one per PR)", inner.mergeCalls)
	}
	if inner.pendingCalls != 1 {
		t.Errorf("inner FetchPendingReviews calls = %d, want 1", inner.pendingCalls)
	}
	if inner.botCalls != 1 {
		t.Errorf("inner FetchBotReviewComments calls = %d, want 1", inner.botCalls)
	}
	if inner.decisionCall != 1 {
		t.Errorf("inner GetReviewDecision calls = %d, want 1", inner.decisionCall)
	}
	if inner.ciStatCalls != 1 {
		t.Errorf("inner GetCIStatus calls = %d, want 1", inner.ciStatCalls)
	}
}

func TestMemoSCMAdapterDoesNotCacheErrors(t *testing.T) {
	t.Parallel()

	inner := &countingSCM{
		mergeStatus: domain.PRMergeStatus{HeadSHA: "abc"},
		failMerge:   1,
	}
	scm := memoizeSCM(inner)
	ctx := context.Background()

	if _, err := scm.GetMergeability(ctx, 7, "acme", "widgets"); err == nil {
		t.Fatal("first GetMergeability = nil error, want the transient failure")
	}
	status, err := scm.GetMergeability(ctx, 7, "acme", "widgets")
	if err != nil || status.HeadSHA != "abc" {
		t.Fatalf("second GetMergeability = %+v, %v; want the retried success", status, err)
	}
	if _, err := scm.GetMergeability(ctx, 7, "acme", "widgets"); err != nil {
		t.Fatalf("third GetMergeability: %v", err)
	}
	if inner.mergeCalls != 2 {
		t.Errorf("inner GetMergeability calls = %d, want 2 (failure retried, success cached)", inner.mergeCalls)
	}
}

func TestMemoCIProviderDeduplicatesPerTick(t *testing.T) {
	t.Parallel()

	inner := &countingCI{result: domain.CIResult{Status: domain.CIStatusPassing}}
	ci := memoizeCI(inner)
	ctx := context.Background()
	for i := range 3 {
		result, err := ci.FetchCIStatus(ctx, "acme", "widgets", "sha-1")
		if err != nil || result.Status != domain.CIStatusPassing {
			t.Fatalf("FetchCIStatus call %d = %+v, %v", i, result, err)
		}
	}
	if _, err := ci.FetchCIStatus(ctx, "acme", "widgets", "sha-2"); err != nil {
		t.Fatalf("FetchCIStatus other ref: %v", err)
	}
	if inner.calls != 2 {
		t.Errorf("inner FetchCIStatus calls = %d, want 2 (one per ref)", inner.calls)
	}
}

// TestTickMemoizationAcrossPasses runs one reconcile tick whose CI,
// review, bot-review, and merge-conflict entries all name the same pull
// request, and proves the shared reads happen once.
func TestTickMemoizationAcrossPasses(t *testing.T) {
	t.Parallel()

	base := retrySlotBaseTime()
	const issueID = "TICK-1"
	state := NewState(5000, 4, 0, nil, AgentTotals{})

	seed := func(kind string, data any) {
		key := ReactionKey(issueID, kind)
		state.PendingReactions[key] = &PendingReaction{
			IssueID: issueID, Identifier: issueID + "-ident", DisplayID: issueID + "-ident",
			Attempt: 1, Kind: kind, CreatedAt: base, KindData: data,
		}
	}
	seed(ReactionKindCI, &CIReactionData{PRNumber: 77, Owner: "acme", Repo: "widgets", Branch: "feature/t"})
	seed(ReactionKindReview, &ReviewReactionData{PRNumber: 77, Owner: "acme", Repo: "widgets", Branch: "feature/t"})
	seed(ReactionKindBotReview, &BotReviewReactionData{PRNumber: 77, Owner: "acme", Repo: "widgets", Branch: "feature/t"})
	seed(ReactionKindMergeConflict, &MergeConflictReactionData{PRNumber: 77, Owner: "acme", Repo: "widgets", Branch: "feature/t"})

	scm := &countingSCM{mergeStatus: domain.PRMergeStatus{
		HeadSHA: "sha-1", Mergeability: domain.MergeabilityClean, BranchName: "feature/t",
	}}
	ci := &countingCI{result: domain.CIResult{Status: domain.CIStatusPassing}}
	params := retrySlotParams(newRetrySlotStore(), ci, scm, nil, func() time.Time { return base })
	params.BotReviewConfigured = true
	params.BotReviewConfig = BotReviewReactionConfig{PollIntervalMS: 60000, MaxContinuationTurns: 3}

	ReconcileRunningIssues(state, params)

	if scm.mergeCalls != 1 {
		t.Errorf("GetMergeability calls across passes = %d, want 1", scm.mergeCalls)
	}
	if scm.pendingCalls != 1 {
		t.Errorf("FetchPendingReviews calls = %d, want 1", scm.pendingCalls)
	}
	if scm.botCalls != 1 {
		t.Errorf("FetchBotReviewComments calls = %d, want 1", scm.botCalls)
	}
	if ci.calls != 1 {
		t.Errorf("FetchCIStatus calls = %d, want 1", ci.calls)
	}
}

func TestSortedPendingKeysOrdersByRetryAtThenKey(t *testing.T) {
	t.Parallel()

	base := retrySlotBaseTime()
	state := NewState(5000, 4, 0, nil, AgentTotals{})
	for key, retryAt := range map[string]time.Time{
		"b:ci": base.Add(2 * time.Minute),
		"a:ci": base.Add(2 * time.Minute),
		"c:ci": base,
		"d:ci": {},
	} {
		issueID := key[:1]
		state.PendingReactions[key] = &PendingReaction{
			IssueID: issueID, Kind: ReactionKindCI, PendingRetryAt: retryAt,
		}
	}
	state.PendingReactions["z:review"] = &PendingReaction{IssueID: "z", Kind: ReactionKindReview}

	got := sortedPendingKeys(state, ReactionKindCI)
	want := []string{"d:ci", "c:ci", "a:ci", "b:ci"}
	if len(got) != len(want) {
		t.Fatalf("sortedPendingKeys = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sortedPendingKeys = %v, want %v", got, want)
		}
	}
}

// TestReactionBudgetAndCompletionTimeRequeue seeds three due
// merge-conflict entries against a provider whose every read advances
// the clock past the tick budget. The first tick serves exactly the
// earliest due entry and books its retry from completion time; the
// next tick serves the next entry in due order.
func TestReactionBudgetAndCompletionTimeRequeue(t *testing.T) {
	t.Parallel()

	base := retrySlotBaseTime()
	nowVal := base
	nowFn := func() time.Time { return nowVal }

	state := NewState(5000, 4, 0, nil, AgentTotals{})
	for _, issueID := range []string{"BUD-1", "BUD-2", "BUD-3"} {
		key := ReactionKey(issueID, ReactionKindMergeConflict)
		state.PendingReactions[key] = &PendingReaction{
			IssueID: issueID, Identifier: issueID + "-ident", DisplayID: issueID + "-ident",
			Attempt: 1, Kind: ReactionKindMergeConflict, CreatedAt: base,
			KindData: &MergeConflictReactionData{PRNumber: 90, Owner: "acme", Repo: "widgets", Branch: "feature/b"},
		}
	}

	scm := &countingSCM{mergeStatus: domain.PRMergeStatus{
		HeadSHA: "sha-x", Mergeability: domain.MergeabilityClean, BranchName: "feature/b",
	}}
	scm.onMerge = func() { nowVal = nowVal.Add(10 * time.Minute) }

	params := retrySlotParams(newRetrySlotStore(), &countingCI{}, scm, nil, nowFn)
	params.ReactionTickBudget = time.Minute

	key1 := ReactionKey("BUD-1", ReactionKindMergeConflict)
	key2 := ReactionKey("BUD-2", ReactionKindMergeConflict)
	key3 := ReactionKey("BUD-3", ReactionKindMergeConflict)

	ReconcileRunningIssues(state, params)

	if scm.mergeCalls != 1 {
		t.Fatalf("tick 1 GetMergeability calls = %d, want 1 (budget serves one due entry)", scm.mergeCalls)
	}
	first := state.PendingReactions[key1]
	if first == nil {
		t.Fatal("tick 1: first entry missing after requeue")
	}
	wantRetry := base.Add(10*time.Minute + time.Minute)
	if !first.PendingRetryAt.Equal(wantRetry) {
		t.Errorf("tick 1: first PendingRetryAt = %v, want %v (completion time + poll interval)", first.PendingRetryAt, wantRetry)
	}
	for _, key := range []string{key2, key3} {
		entry := state.PendingReactions[key]
		if entry == nil {
			t.Fatalf("tick 1: entry %q missing; want left pending for the next tick", key)
		}
		if !entry.PendingRetryAt.IsZero() {
			t.Errorf("tick 1: entry %q PendingRetryAt = %v, want untouched (zero)", key, entry.PendingRetryAt)
		}
	}

	// Tick 2 at the first entry's due time: the still-due entries are
	// earliest, so BUD-2 is served and BUD-3 waits again.
	nowVal = wantRetry
	ReconcileRunningIssues(state, params)

	if scm.mergeCalls != 2 {
		t.Fatalf("tick 2 GetMergeability calls = %d, want 2 (one more served)", scm.mergeCalls)
	}
	second := state.PendingReactions[key2]
	if second == nil {
		t.Fatal("tick 2: second entry missing after requeue")
	}
	wantSecond := wantRetry.Add(10*time.Minute + time.Minute)
	if !second.PendingRetryAt.Equal(wantSecond) {
		t.Errorf("tick 2: second PendingRetryAt = %v, want %v", second.PendingRetryAt, wantSecond)
	}
	if third := state.PendingReactions[key3]; third == nil || !third.PendingRetryAt.IsZero() {
		t.Errorf("tick 2: third entry = %+v, want still pending and untouched", third)
	}
}

// capabilitySCM adds the two optional auto-merge capabilities to
// countingSCM; the tick wrapper must forward both or the auto-merge
// preflight and diff gate would silently stop applying.
type capabilitySCM struct {
	*countingSCM
	filesCalls   int
	verifyCalls  int
	changedFiles []domain.PRChangedFile
}

var (
	_ PRChangedFilesReader   = (*capabilitySCM)(nil)
	_ AutoMergeScopeVerifier = (*capabilitySCM)(nil)
)

func (s *capabilitySCM) ListChangedFiles(context.Context, int, string, string) ([]domain.PRChangedFile, error) {
	s.filesCalls++
	return s.changedFiles, nil
}

func (s *capabilitySCM) VerifyAutoMergeScopes(context.Context, bool) ([]string, []string, error) {
	s.verifyCalls++
	return []string{"contents:read"}, nil, nil
}

func TestMemoSCMForwardsOptionalCapabilities(t *testing.T) {
	t.Parallel()

	inner := &capabilitySCM{
		countingSCM:  &countingSCM{mergeStatus: domain.PRMergeStatus{HeadSHA: "abc"}},
		changedFiles: []domain.PRChangedFile{{Path: "a.go"}},
	}
	scm := memoizeSCM(inner)
	ctx := context.Background()

	reader, ok := scm.(PRChangedFilesReader)
	if !ok {
		t.Fatal("wrapped adapter does not satisfy PRChangedFilesReader")
	}
	verifier, ok := scm.(AutoMergeScopeVerifier)
	if !ok {
		t.Fatal("wrapped adapter does not satisfy AutoMergeScopeVerifier")
	}
	for i := range 2 {
		files, err := reader.ListChangedFiles(ctx, 7, "acme", "widgets")
		if err != nil || len(files) != 1 || files[0].Path != "a.go" {
			t.Fatalf("ListChangedFiles call %d = %+v, %v", i, files, err)
		}
	}
	if inner.filesCalls != 1 {
		t.Errorf("inner ListChangedFiles calls = %d, want 1 (memoized)", inner.filesCalls)
	}
	if _, _, err := verifier.VerifyAutoMergeScopes(ctx, true); err != nil {
		t.Fatalf("VerifyAutoMergeScopes: %v", err)
	}
	if inner.verifyCalls != 1 {
		t.Errorf("inner VerifyAutoMergeScopes calls = %d, want 1", inner.verifyCalls)
	}

	plain := memoizeSCM(&countingSCM{})
	if _, ok := plain.(PRChangedFilesReader); ok {
		t.Error("wrapper around a plain adapter satisfies PRChangedFilesReader, want neither capability")
	}
	if _, ok := plain.(AutoMergeScopeVerifier); ok {
		t.Error("wrapper around a plain adapter satisfies AutoMergeScopeVerifier, want neither capability")
	}
}

// TestMemoSCMAdapterMergeForgetsMergeability proves a successful merge
// invalidates the tick's cached mergeability read, so the
// merge-completion pass later in the same tick re-reads the PR.
func TestMemoSCMAdapterMergeForgetsMergeability(t *testing.T) {
	t.Parallel()

	inner := &countingSCM{mergeStatus: domain.PRMergeStatus{HeadSHA: "abc"}}
	scm := memoizeSCM(inner)
	ctx := context.Background()

	for i := range 2 {
		if _, err := scm.GetMergeability(ctx, 7, "acme", "widgets"); err != nil {
			t.Fatalf("GetMergeability call %d: %v", i, err)
		}
	}
	if inner.mergeCalls != 1 {
		t.Fatalf("inner GetMergeability calls before merge = %d, want 1", inner.mergeCalls)
	}
	if _, err := scm.MergePR(ctx, 7, "acme", "widgets", domain.StrategyMerge, "", "", "abc"); err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if _, err := scm.GetMergeability(ctx, 7, "acme", "widgets"); err != nil {
		t.Fatalf("GetMergeability after merge: %v", err)
	}
	if inner.mergeCalls != 2 {
		t.Errorf("inner GetMergeability calls after merge = %d, want 2 (cached read forgotten)", inner.mergeCalls)
	}
	if inner.mergePRCalls != 1 {
		t.Errorf("inner MergePR calls = %d, want 1", inner.mergePRCalls)
	}
}

// TestReactionBudgetPerPassGuarantee proves the tick budget cannot
// starve a later pass: the CI pass runs first and its provider read
// blows the whole-tick wall-clock budget, yet the merge-conflict pass
// still serves its first due entry on the same tick, and its second
// entry on the next tick.
func TestReactionBudgetPerPassGuarantee(t *testing.T) {
	t.Parallel()

	base := retrySlotBaseTime()
	nowVal := base
	nowFn := func() time.Time { return nowVal }

	state := NewState(5000, 4, 0, nil, AgentTotals{})
	seed := func(issueID, kind string, data any) {
		key := ReactionKey(issueID, kind)
		state.PendingReactions[key] = &PendingReaction{
			IssueID: issueID, Identifier: issueID + "-ident", DisplayID: issueID + "-ident",
			Attempt: 1, Kind: kind, CreatedAt: base, KindData: data,
		}
	}
	seed("BUD-CI", ReactionKindCI, &CIReactionData{PRNumber: 76, Owner: "acme", Repo: "widgets", Branch: "feature/b"})
	seed("BUD-MC1", ReactionKindMergeConflict, &MergeConflictReactionData{PRNumber: 77, Owner: "acme", Repo: "widgets", Branch: "feature/b"})
	seed("BUD-MC2", ReactionKindMergeConflict, &MergeConflictReactionData{PRNumber: 78, Owner: "acme", Repo: "widgets", Branch: "feature/b"})

	scm := &countingSCM{mergeStatus: domain.PRMergeStatus{
		HeadSHA: "sha-x", Mergeability: domain.MergeabilityClean, BranchName: "feature/b",
	}}
	// Every provider read is slow: it eats ten minutes of wall clock.
	scm.onMerge = func() { nowVal = nowVal.Add(10 * time.Minute) }
	ci := &countingCI{result: domain.CIResult{Status: domain.CIStatusPassing}}

	params := retrySlotParams(newRetrySlotStore(), ci, scm, nil, nowFn)
	params.ReactionTickBudget = time.Minute
	params.MergeConflictReactionConfigured = true
	params.MergeConflictPendingTTL = 2 * time.Hour

	mc1Key := ReactionKey("BUD-MC1", ReactionKindMergeConflict)
	mc2Key := ReactionKey("BUD-MC2", ReactionKindMergeConflict)

	ReconcileRunningIssues(state, params)

	// CI consumed its read (advancing the clock past the budget), then
	// merge-conflict still served its first due entry on this tick.
	if scm.mergeCalls != 2 {
		t.Fatalf("tick 1 GetMergeability calls = %d, want 2 (ci + first merge-conflict)", scm.mergeCalls)
	}
	mc1 := state.PendingReactions[mc1Key]
	if mc1 == nil {
		t.Fatal("tick 1: first merge-conflict entry missing after requeue")
	}
	wantMC1 := base.Add(20*time.Minute + time.Minute)
	if !mc1.PendingRetryAt.Equal(wantMC1) {
		t.Errorf("tick 1: first merge-conflict PendingRetryAt = %v, want %v", mc1.PendingRetryAt, wantMC1)
	}
	mc2 := state.PendingReactions[mc2Key]
	if mc2 == nil {
		t.Fatal("tick 1: second merge-conflict entry missing; want left pending untouched")
	}
	if !mc2.PendingRetryAt.IsZero() {
		t.Errorf("tick 1: second merge-conflict PendingRetryAt = %v, want untouched (zero)", mc2.PendingRetryAt)
	}

	// Tick 2 at MC1's due time: MC2 is earliest due and is served; MC1
	// waits again behind the blown budget rather than starving MC2.
	nowVal = wantMC1
	ReconcileRunningIssues(state, params)

	if scm.mergeCalls != 4 {
		t.Fatalf("tick 2 GetMergeability calls = %d, want 4 (CI recheck + MC2 served)", scm.mergeCalls)
	}
	mc2 = state.PendingReactions[mc2Key]
	if mc2 == nil {
		t.Fatal("tick 2: second merge-conflict entry missing after requeue")
	}
	// Tick 2 reads again in pass order: the CI watch (call 3, clock to
	// base+31m) runs before merge-conflict serves MC2 (call 4, clock
	// to base+41m), which requeues one poll interval later.
	wantMC2 := base.Add(42 * time.Minute)
	if !mc2.PendingRetryAt.Equal(wantMC2) {
		t.Errorf("tick 2: second merge-conflict PendingRetryAt = %v, want %v", mc2.PendingRetryAt, wantMC2)
	}
	if again := state.PendingReactions[mc1Key]; again == nil || !again.PendingRetryAt.Equal(wantMC1) {
		t.Errorf("tick 2: first merge-conflict entry = %+v, want untouched at %v", again, wantMC1)
	}
}
