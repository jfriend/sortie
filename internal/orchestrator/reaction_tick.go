package orchestrator

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
)

// prKey identifies one pull request across the read caches of a tick.
type prKey struct {
	owner  string
	repo   string
	number int
}

type botReviewsKey struct {
	prKey
	usernames string
}

// memoSCMAdapter deduplicates read-only SCM lookups for the duration of
// one reconcile tick. A successful result is shared by every later pass
// of the tick; a failure is not cached, so a transient error cannot
// poison an unrelated pass and the next caller retries the read.
// Writes delegate directly and are never memoized.
type memoSCMAdapter struct {
	inner          domain.SCMAdapter
	mergeability   map[prKey]domain.PRMergeStatus
	pendingReviews map[prKey][]domain.ReviewComment
	botReviews     map[botReviewsKey][]domain.ReviewComment
	reviewDecision map[prKey]domain.ReviewDecision
	ciStatus       map[prKey]string
	labelEvents    map[prKey][]domain.LabelEvent
	changedFiles   map[prKey][]domain.PRChangedFile
}

var _ domain.SCMAdapter = (*memoSCMAdapter)(nil)

// memoizeSCM wraps inner for one tick. Optional capabilities the
// passes assert on their adapter are forwarded by dedicated wrappers;
// a plain memoSCMAdapter satisfies neither, exactly like an inner
// adapter that offers neither, so no assertion changes meaning.
func memoizeSCM(inner domain.SCMAdapter) domain.SCMAdapter {
	base := &memoSCMAdapter{
		inner:          inner,
		mergeability:   map[prKey]domain.PRMergeStatus{},
		pendingReviews: map[prKey][]domain.ReviewComment{},
		botReviews:     map[botReviewsKey][]domain.ReviewComment{},
		reviewDecision: map[prKey]domain.ReviewDecision{},
		ciStatus:       map[prKey]string{},
		labelEvents:    map[prKey][]domain.LabelEvent{},
		changedFiles:   map[prKey][]domain.PRChangedFile{},
	}
	verifier, hasVerifier := inner.(AutoMergeScopeVerifier)
	reader, hasReader := inner.(PRChangedFilesReader)
	switch {
	case hasVerifier && hasReader:
		return memoVerifyingFilesSCM{
			memoVerifyingSCM: memoVerifyingSCM{memoSCMAdapter: base, verifier: verifier},
			reader:           reader,
		}
	case hasVerifier:
		return memoVerifyingSCM{memoSCMAdapter: base, verifier: verifier}
	case hasReader:
		return memoFilesSCM{memoSCMAdapter: base, reader: reader}
	default:
		return base
	}
}

func (m *memoSCMAdapter) listChangedFiles(ctx context.Context, reader PRChangedFilesReader, prNumber int, owner, repo string) ([]domain.PRChangedFile, error) {
	key := prKey{owner, repo, prNumber}
	if cached, ok := m.changedFiles[key]; ok {
		return cached, nil
	}
	files, err := reader.ListChangedFiles(ctx, prNumber, owner, repo)
	if err != nil {
		return nil, err
	}
	m.changedFiles[key] = files
	return files, nil
}

type memoFilesSCM struct {
	*memoSCMAdapter
	reader PRChangedFilesReader
}

func (m memoFilesSCM) ListChangedFiles(ctx context.Context, prNumber int, owner, repo string) ([]domain.PRChangedFile, error) {
	return m.listChangedFiles(ctx, m.reader, prNumber, owner, repo)
}

type memoVerifyingSCM struct {
	*memoSCMAdapter
	verifier AutoMergeScopeVerifier
}

func (m memoVerifyingSCM) VerifyAutoMergeScopes(ctx context.Context, requireContents bool) ([]string, []string, error) {
	return m.verifier.VerifyAutoMergeScopes(ctx, requireContents)
}

type memoVerifyingFilesSCM struct {
	memoVerifyingSCM
	reader PRChangedFilesReader
}

func (m memoVerifyingFilesSCM) ListChangedFiles(ctx context.Context, prNumber int, owner, repo string) ([]domain.PRChangedFile, error) {
	return m.listChangedFiles(ctx, m.reader, prNumber, owner, repo)
}

func (m *memoSCMAdapter) FetchPendingReviews(ctx context.Context, prNumber int, owner, repo string) ([]domain.ReviewComment, error) {
	key := prKey{owner, repo, prNumber}
	if cached, ok := m.pendingReviews[key]; ok {
		return cached, nil
	}
	reviews, err := m.inner.FetchPendingReviews(ctx, prNumber, owner, repo)
	if err != nil {
		return nil, err
	}
	m.pendingReviews[key] = reviews
	return reviews, nil
}

func (m *memoSCMAdapter) FetchBotReviewComments(ctx context.Context, prNumber int, owner, repo string, botUsernames []string) ([]domain.ReviewComment, error) {
	key := botReviewsKey{prKey{owner, repo, prNumber}, strings.Join(botUsernames, "\x00")}
	if cached, ok := m.botReviews[key]; ok {
		return cached, nil
	}
	comments, err := m.inner.FetchBotReviewComments(ctx, prNumber, owner, repo, botUsernames)
	if err != nil {
		return nil, err
	}
	m.botReviews[key] = comments
	return comments, nil
}

func (m *memoSCMAdapter) GetReviewDecision(ctx context.Context, prNumber int, owner, repo string) (domain.ReviewDecision, error) {
	key := prKey{owner, repo, prNumber}
	if cached, ok := m.reviewDecision[key]; ok {
		return cached, nil
	}
	decision, err := m.inner.GetReviewDecision(ctx, prNumber, owner, repo)
	if err != nil {
		return decision, err
	}
	m.reviewDecision[key] = decision
	return decision, nil
}

func (m *memoSCMAdapter) GetCIStatus(ctx context.Context, prNumber int, owner, repo string) (string, error) {
	key := prKey{owner, repo, prNumber}
	if cached, ok := m.ciStatus[key]; ok {
		return cached, nil
	}
	status, err := m.inner.GetCIStatus(ctx, prNumber, owner, repo)
	if err != nil {
		return "", err
	}
	m.ciStatus[key] = status
	return status, nil
}

func (m *memoSCMAdapter) GetMergeability(ctx context.Context, prNumber int, owner, repo string) (domain.PRMergeStatus, error) {
	key := prKey{owner, repo, prNumber}
	if cached, ok := m.mergeability[key]; ok {
		return cached, nil
	}
	status, err := m.inner.GetMergeability(ctx, prNumber, owner, repo)
	if err != nil {
		return status, err
	}
	m.mergeability[key] = status
	return status, nil
}

func (m *memoSCMAdapter) MergePR(ctx context.Context, prNumber int, owner, repo string, strategy domain.MergeStrategy, commitTitle, commitMessage, expectedHeadSHA string) (domain.MergeResult, error) {
	result, err := m.inner.MergePR(ctx, prNumber, owner, repo, strategy, commitTitle, commitMessage, expectedHeadSHA)
	if err == nil {
		// The merge changed the pull request: a later pass in this tick
		// (merge-completion runs last) must re-read its state instead of
		// reusing the pre-merge snapshot.
		delete(m.mergeability, prKey{owner, repo, prNumber})
	}
	return result, err
}

func (m *memoSCMAdapter) DeleteBranch(ctx context.Context, owner, repo, branch string) error {
	return m.inner.DeleteBranch(ctx, owner, repo, branch)
}

func (m *memoSCMAdapter) ListLabelEvents(ctx context.Context, prNumber int, owner, repo string) ([]domain.LabelEvent, error) {
	key := prKey{owner, repo, prNumber}
	if cached, ok := m.labelEvents[key]; ok {
		return cached, nil
	}
	events, err := m.inner.ListLabelEvents(ctx, prNumber, owner, repo)
	if err != nil {
		return nil, err
	}
	m.labelEvents[key] = events
	return events, nil
}

func (m *memoSCMAdapter) RemoveLabel(ctx context.Context, prNumber int, owner, repo, label string) error {
	return m.inner.RemoveLabel(ctx, prNumber, owner, repo, label)
}

type ciMemoKey struct {
	owner string
	repo  string
	ref   string
}

// memoCIProvider deduplicates CI status reads for one tick, keyed by
// repository and ref (the head SHA the CI pass resolved). Failures are
// not cached.
type memoCIProvider struct {
	inner domain.CIStatusProvider
	cache map[ciMemoKey]domain.CIResult
}

var _ domain.CIStatusProvider = (*memoCIProvider)(nil)

func memoizeCI(inner domain.CIStatusProvider) *memoCIProvider {
	return &memoCIProvider{inner: inner, cache: map[ciMemoKey]domain.CIResult{}}
}

func (m *memoCIProvider) FetchCIStatus(ctx context.Context, owner, repo, ref string) (domain.CIResult, error) {
	key := ciMemoKey{owner, repo, ref}
	if cached, ok := m.cache[key]; ok {
		return cached, nil
	}
	result, err := m.inner.FetchCIStatus(ctx, owner, repo, ref)
	if err != nil {
		return result, err
	}
	m.cache[key] = result
	return result, nil
}

// sortedPendingKeys returns the keys of one reaction kind ordered by
// PendingRetryAt ascending, tie-broken by key, so the earliest due
// entries are served first on every tick instead of in map order.
func sortedPendingKeys(state *State, kind string) []string {
	keys := make([]string, 0, len(state.PendingReactions))
	for key, entry := range state.PendingReactions {
		if entry.Kind == kind {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(
			state.PendingReactions[a].PendingRetryAt.Compare(state.PendingReactions[b].PendingRetryAt),
			cmp.Compare(a, b),
		)
	})
	return keys
}

// reactionTickBudget bounds the wall clock one tick spends reconciling
// due reaction entries. It is shared by every pass of the tick, but the
// guarantee is per pass, keyed by reaction kind: the first due entry a
// pass presents always runs, so a pass earlier in the fixed tick order
// cannot starve a later one. Every later due entry runs only while the
// shared wall-clock budget remains. Re-checking an entry already
// admitted in this tick is stable: the pass's first entry always
// proceeds, later admitted entries proceed only while budget remains,
// so a pass with a batched read between collection and processing can
// defer its tail without losing its guaranteed slot.
type reactionTickBudget struct {
	start   time.Time
	limit   time.Duration
	nowFn   func() time.Time
	granted map[string]bool
	first   map[string]string
}

func (b *reactionTickBudget) allowKey(kind, key string, due bool) bool {
	if b == nil || b.limit <= 0 || !due {
		return true
	}
	if b.granted == nil {
		b.granted = map[string]bool{}
	}
	if b.first == nil {
		b.first = map[string]string{}
	}
	id := kind + "\x00" + key
	if b.granted[id] {
		return b.first[kind] == id || b.nowFn().Before(b.start.Add(b.limit))
	}
	if _, seen := b.first[kind]; !seen {
		b.first[kind] = id
		b.granted[id] = true
		return true
	}
	if b.nowFn().Before(b.start.Add(b.limit)) {
		b.granted[id] = true
		return true
	}
	return false
}

func (b *reactionTickBudget) allow(entry *PendingReaction, now time.Time) bool {
	due := entry.PendingRetryAt.IsZero() || !entry.PendingRetryAt.After(now)
	return b.allowKey(entry.Kind, entry.IssueID, due)
}

// allowPass gates one unit of pass work that has no pending-reaction
// entry of its own (pr-repair candidates). The key identifies the unit
// within the pass so re-checks follow the same rule as entries.
func (b *reactionTickBudget) allowPass(kind, key string) bool {
	return b.allowKey(kind, key, true)
}

func (p ReconcileParams) allowReaction(entry *PendingReaction, now time.Time) bool {
	return p.tickBudget.allow(entry, now)
}

// freshNow reads the reconcile clock at the moment a pass requeues an
// entry, so a long pass cannot leave PendingRetryAt already due.
func freshNow(params ReconcileParams) time.Time {
	if params.NowFunc != nil {
		return params.NowFunc().UTC()
	}
	return time.Now().UTC()
}
