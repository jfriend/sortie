package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/sentence"
	"github.com/sortie-ai/sortie/internal/waittest"
)

var heldSince = time.Date(2026, 3, 24, 12, 0, 0, 0, time.UTC)

func heldHold(reason orchestrator.SkipReason, open, total *int) orchestrator.SnapshotHold {
	hold := orchestrator.SnapshotHold{Reason: reason, Since: heldSince}
	if reason == orchestrator.SkipBlockedBy {
		hold.Blockers = []orchestrator.SnapshotBlocker{}
	}
	hold.BlockerCount = open
	hold.TotalBlockerCount = total
	return hold
}

func heldEntry(reason orchestrator.SkipReason, open, total *int) orchestrator.SnapshotHeldEntry {
	const identifier = "MT-900"
	return orchestrator.SnapshotHeldEntry{
		IssueID:     "id-9",
		Identifier:  identifier,
		DisplayID:   identifier,
		IssueTitle:  "Held title",
		IssueURL:    "https://tracker.example.com/browse/" + identifier,
		IssueType:   "Bug",
		IssueLabels: []string{"backend"},
		State:       "To Do",
		Hold:        heldHold(reason, open, total),
	}
}

type snapHolder struct {
	mu    sync.Mutex
	snap  orchestrator.RuntimeSnapshotResult
	calls chan struct{}
}

func (h *snapHolder) fn() SnapshotFunc {
	return func() orchestrator.RuntimeSnapshotResult {
		if h.calls != nil {
			select {
			case h.calls <- struct{}{}:
			default:
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.snap
	}
}

func (h *snapHolder) set(snap orchestrator.RuntimeSnapshotResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.snap = snap
}

type clockHolder struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clockHolder) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clockHolder) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeBlockerRead struct {
	mu      sync.Mutex
	calls   int
	refs    []domain.BlockerRef
	err     error
	entered chan struct{}
	release chan struct{}
}

func (f *fakeBlockerRead) fn() BlockersFunc {
	return func(ctx context.Context, _ string) ([]domain.BlockerRef, error) {
		f.mu.Lock()
		f.calls++
		refs, err := f.refs, f.err
		f.mu.Unlock()
		if f.entered != nil {
			f.entered <- struct{}{}
		}
		if f.release != nil {
			select {
			case <-f.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return refs, err
	}
}

func (f *fakeBlockerRead) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeBlockerRead) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func blockerShape() func() orchestrator.WorkflowShape {
	return func() orchestrator.WorkflowShape {
		return orchestrator.WorkflowShape{Tracker: orchestrator.ShapeTracker{
			TerminalStates: []string{"Done", "Cancelled"},
		}}
	}
}

func blockerServer(t *testing.T, holder *snapHolder, history RunHistoryReader, fn BlockersFunc, clock *clockHolder) (*Server, *httptest.Server) {
	t.Helper()
	srv := New(Params{
		SnapshotFn:      holder.fn(),
		RefreshFn:       acceptingRefresh(),
		Logger:          slog.New(slog.DiscardHandler),
		WorkflowShapeFn: blockerShape(),
		RunHistory:      history,
		BlockersFn:      fn,
	})
	if clock != nil {
		srv.blockerDetails.now = clock.Now
	}
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)
	return srv, ts
}

func getRawDetail(t *testing.T, ts *httptest.Server, path string) (int, issueDetailResponse, map[string]any) {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("remarshal: %v", err)
	}
	var detail issueDetailResponse
	if err := json.Unmarshal(data, &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	return resp.StatusCode, detail, raw
}

func TestBuildIssueDetail_Held(t *testing.T) {
	t.Parallel()

	words := sentence.Context{Now: heldSince}
	open, total := 2, 3
	held := heldEntry(orchestrator.SkipBlockedBy, &open, &total)
	heldSnap := orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince, Held: []orchestrator.SnapshotHeldEntry{held}}
	hopHold := heldHold(orchestrator.SkipBlockedBy, &open, &total)
	hop := orchestrator.SnapshotStageHop{
		IssueID: "id-9", Identifier: "MT-900", SourceRule: "specify", TargetRule: "implement",
		TargetLabel: "stage:implement", Hold: &hopHold,
	}

	t.Run("held only decides held with the held entry's facts", func(t *testing.T) {
		t.Parallel()
		got := buildIssueDetail("MT-900", "", heldSnap, words)
		if got == nil {
			t.Fatal("buildIssueDetail = nil, want held detail")
		}
		if got.Status != statusHeld {
			t.Errorf("Status = %q, want %q", got.Status, statusHeld)
		}
		wantText, wantFull := sentencesOf(sentence.Entry{Held: &held}, words)
		if got.StatusText != wantText || got.StatusTextFull != wantFull {
			t.Errorf("status pair = %q, %q, want held entry pair %q, %q", got.StatusText, got.StatusTextFull, wantText, wantFull)
		}
		if got.Hold == nil || got.Hold.Reason != string(orchestrator.SkipBlockedBy) {
			t.Errorf("Hold = %+v, want blocked_by hold", got.Hold)
		}
		if got.Hold.BlockerCount == nil || *got.Hold.BlockerCount != 2 {
			t.Errorf("Hold.BlockerCount = %v, want 2", got.Hold.BlockerCount)
		}
		wantIssue := issueResponse{Title: "Held title", URL: held.IssueURL, IssueType: "Bug", Labels: []string{"backend"}, State: "To Do"}
		if !reflect.DeepEqual(got.Issue, wantIssue) {
			t.Errorf("Issue = %+v, want %+v", got.Issue, wantIssue)
		}
		if got.BlockerDetails != nil {
			t.Errorf("BlockerDetails = %+v, want nil from buildIssueDetail", got.BlockerDetails)
		}
	})

	t.Run("between stages outranks held and the listed hold wins the top level", func(t *testing.T) {
		t.Parallel()
		snap := heldSnap
		snap.BetweenStages = []orchestrator.SnapshotStageHop{hop}
		got := buildIssueDetail("MT-900", "", snap, words)
		if got == nil || got.Status != statusBetweenStages {
			t.Fatalf("detail = %+v, want between_stages", got)
		}
		if got.Hold == nil || got.Hold.Reason != string(held.Hold.Reason) {
			t.Errorf("top Hold = %+v, want the listed held entry's hold", got.Hold)
		}
		if got.BetweenStages == nil || got.BetweenStages.Hold == nil {
			t.Fatal("BetweenStages.Hold = nil, want the hop entry's own hold unchanged")
		}
	})

	t.Run("pending reactions outrank held", func(t *testing.T) {
		t.Parallel()
		snap := heldSnap
		snap.PendingReactions = []orchestrator.SnapshotPendingReaction{{
			IssueID: "id-9", Identifier: "MT-900", Kind: "ci", ConfigKey: "ci_failure",
		}}
		got := buildIssueDetail("MT-900", "", snap, words)
		if got == nil || got.Status != statusPendingReactions {
			t.Fatalf("detail = %+v, want pending_reactions", got)
		}
	})

	t.Run("between stages hold is the top level hold without a held entry", func(t *testing.T) {
		t.Parallel()
		snap := orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince, BetweenStages: []orchestrator.SnapshotStageHop{hop}}
		got := buildIssueDetail("MT-900", "", snap, words)
		if got == nil {
			t.Fatal("buildIssueDetail = nil")
		}
		if got.Hold == nil || got.Hold.Reason != string(orchestrator.SkipBlockedBy) {
			t.Errorf("Hold = %+v, want the hop hold", got.Hold)
		}
	})

	t.Run("no hold anywhere leaves the top level hold absent", func(t *testing.T) {
		t.Parallel()
		noHold := hop
		noHold.Hold = nil
		snap := orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince, BetweenStages: []orchestrator.SnapshotStageHop{noHold}}
		got := buildIssueDetail("MT-900", "", snap, words)
		if got == nil {
			t.Fatal("buildIssueDetail = nil")
		}
		if got.Hold != nil {
			t.Errorf("Hold = %+v, want nil", got.Hold)
		}
	})
}

func TestIssueDetail_HeldBlockerDetails(t *testing.T) {
	t.Parallel()

	open, total := 2, 3
	holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{
		GeneratedAt: heldSince,
		Held:        []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &open, &total)},
	}}
	clock := &clockHolder{now: heldSince}
	reader := &fakeBlockerRead{refs: []domain.BlockerRef{
		{ID: "b-1", Identifier: "MT-901", DisplayID: "MT-901", State: "To Do"},
		{ID: "b-2", Identifier: "MT-902", State: "Done"},
		{ID: "b-3", Identifier: "MT-903"},
	}}
	_, ts := blockerServer(t, holder, nil, reader.fn(), clock)

	status, detail, raw := getRawDetail(t, ts, "/api/v1/MT-900")
	if status != http.StatusOK {
		t.Fatalf("GET held = %d, want 200", status)
	}
	if detail.Status != statusHeld {
		t.Errorf("Status = %q, want %q", detail.Status, statusHeld)
	}
	if len(detail.NextOutcomes) != 0 {
		t.Errorf("NextOutcomes = %+v, want empty for a held-only issue", detail.NextOutcomes)
	}
	if _, present := raw["next_outcomes"]; !present {
		t.Error("next_outcomes absent, want a present empty array")
	}
	bd := detail.BlockerDetails
	if bd == nil {
		t.Fatal("BlockerDetails = nil, want loaded")
	}
	if bd.Status != blockerDetailsLoaded {
		t.Fatalf("BlockerDetails.Status = %q, want loaded", bd.Status)
	}
	if bd.Blockers == nil {
		t.Fatal("Blockers = nil, want the filtered list")
	}
	got := *bd.Blockers
	if len(got) != 2 || got[0].IssueIdentifier != "MT-901" || got[1].IssueIdentifier != "MT-903" {
		t.Errorf("Blockers = %+v, want MT-901 and the stateless MT-903, terminal MT-902 dropped", got)
	}
	if bd.FetchedAt == nil || !bd.FetchedAt.Equal(heldSince) {
		t.Errorf("FetchedAt = %v, want the fetch time", bd.FetchedAt)
	}
	if bd.ErrorKind != "" {
		t.Errorf("ErrorKind = %q, want empty when loaded", bd.ErrorKind)
	}

	// A second request inside the window serves the cached read untouched.
	_, cached, _ := getRawDetail(t, ts, "/api/v1/MT-900")
	if reader.count() != 1 {
		t.Fatalf("reader calls = %d, want 1 on a cache hit", reader.count())
	}
	if cached.BlockerDetails == nil || cached.BlockerDetails.FetchedAt == nil || !cached.BlockerDetails.FetchedAt.Equal(heldSince) {
		t.Errorf("cached FetchedAt = %+v, want the original fetch time", cached.BlockerDetails)
	}

	// Past the window the next request reads again.
	clock.Add(61 * time.Second)
	_, refreshed, _ := getRawDetail(t, ts, "/api/v1/MT-900")
	if reader.count() != 2 {
		t.Fatalf("reader calls = %d, want 2 after the 60s window", reader.count())
	}
	if refreshed.BlockerDetails.FetchedAt == nil || !refreshed.BlockerDetails.FetchedAt.Equal(heldSince.Add(61*time.Second)) {
		t.Errorf("refreshed FetchedAt = %v, want the new fetch time", refreshed.BlockerDetails.FetchedAt)
	}
}

func TestIssueDetail_BlockerDetailsCountChangeRefetches(t *testing.T) {
	t.Parallel()

	open, total := 2, 3
	entry := heldEntry(orchestrator.SkipBlockedBy, &open, &total)
	holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince, Held: []orchestrator.SnapshotHeldEntry{entry}}}
	reader := &fakeBlockerRead{refs: []domain.BlockerRef{{ID: "b-1", Identifier: "MT-901", State: "To Do"}}}
	_, ts := blockerServer(t, holder, nil, reader.fn(), nil)

	_, first, _ := getRawDetail(t, ts, "/api/v1/MT-900")
	if first.BlockerDetails == nil || first.BlockerDetails.Status != blockerDetailsLoaded {
		t.Fatalf("first details = %+v, want loaded", first.BlockerDetails)
	}

	changedOpen := 4
	holder.set(orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &changedOpen, &total)}})
	getRawDetail(t, ts, "/api/v1/MT-900")
	if reader.count() != 2 {
		t.Fatalf("reader calls = %d, want 2 after the open count changed", reader.count())
	}

	changedTotal := 9
	holder.set(orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &changedOpen, &changedTotal)}})
	getRawDetail(t, ts, "/api/v1/MT-900")
	if reader.count() != 3 {
		t.Fatalf("reader calls = %d, want 3 after the total count changed", reader.count())
	}

	// A hold that gains counts after carrying none refetches too.
	holder.set(orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, nil, nil)}})
	getRawDetail(t, ts, "/api/v1/MT-900")
	getRawDetail(t, ts, "/api/v1/MT-900")
	if reader.count() != 4 {
		t.Fatalf("reader calls = %d, want 4: nil counts cache once, then refetch when counts appear", reader.count())
	}
	// Filling under other counts dropped the superseded entry, so
	// returning to the earlier counts reads afresh instead of serving it.
	holder.set(orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &changedOpen, &changedTotal)}})
	getRawDetail(t, ts, "/api/v1/MT-900")
	if reader.count() != 5 {
		t.Fatalf("reader calls = %d, want 5: the superseded entry was dropped when the counts changed", reader.count())
	}
	newOpen := 7
	holder.set(orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &newOpen, &changedTotal)}})
	getRawDetail(t, ts, "/api/v1/MT-900")
	if reader.count() != 6 {
		t.Fatalf("reader calls = %d, want 6 after counts change to new values", reader.count())
	}
}

func TestBlockerDetailCache_SweepsExpiredEntries(t *testing.T) {
	t.Parallel()

	clock := &clockHolder{now: heldSince}
	cache := newBlockerDetailCache()
	cache.now = clock.Now
	calls := 0
	fetch := func(context.Context) ([]holdBlockerResponse, error) {
		calls++
		return []holdBlockerResponse{{IssueID: "b-1", IssueIdentifier: "MT-901"}}, nil
	}
	keyA := blockerCacheKey{issueID: "id-a", open: 1, openKnown: true, total: 1, totalKnown: true}
	keyB := blockerCacheKey{issueID: "id-b", open: 1, openKnown: true, total: 1, totalKnown: true}
	ctx := context.Background()

	if _, _, err := cache.read(ctx, keyA, fetch); err != nil {
		t.Fatalf("read A: %v", err)
	}
	// Inside the TTL window another read does not sweep A: it is fresh.
	clock.Add(30 * time.Second)
	if _, _, err := cache.read(ctx, keyB, fetch); err != nil {
		t.Fatalf("read B: %v", err)
	}
	cache.mu.Lock()
	_, aHeld := cache.entries[keyA]
	_, bHeld := cache.entries[keyB]
	cache.mu.Unlock()
	if !bHeld {
		t.Fatal("entry B missing inside its TTL window, want retained")
	}
	if !aHeld {
		t.Fatal("entry A swept inside its TTL window, want retained")
	}

	// Past A's TTL, a read for B alone sweeps A even though A is never
	// requested again, while B's fresher entry survives and serves.
	clock.Add(31 * time.Second)
	if _, _, err := cache.read(ctx, keyB, fetch); err != nil {
		t.Fatalf("read B after TTL: %v", err)
	}
	if calls != 2 {
		t.Fatalf("fetch calls = %d, want 2: B served from its fresh entry", calls)
	}
	cache.mu.Lock()
	_, aLeft := cache.entries[keyA]
	_, bLeft := cache.entries[keyB]
	cache.mu.Unlock()
	if aLeft {
		t.Error("entry A still cached after its TTL, want swept without being requested")
	}
	if !bLeft {
		t.Error("entry B missing after its own TTL window started, want retained")
	}
}

func TestBlockerDetailCache_CountChangeDropsSupersededEntry(t *testing.T) {
	t.Parallel()

	clock := &clockHolder{now: heldSince}
	cache := newBlockerDetailCache()
	cache.now = clock.Now
	calls := 0
	fetch := func(context.Context) ([]holdBlockerResponse, error) {
		calls++
		return []holdBlockerResponse{{IssueID: "b-1", IssueIdentifier: "MT-901"}}, nil
	}
	keyFirst := blockerCacheKey{issueID: "id-a", open: 1, openKnown: true, total: 2, totalKnown: true}
	keySecond := blockerCacheKey{issueID: "id-a", open: 2, openKnown: true, total: 2, totalKnown: true}
	keyOther := blockerCacheKey{issueID: "id-b", open: 1, openKnown: true, total: 1, totalKnown: true}
	ctx := context.Background()

	for _, key := range []blockerCacheKey{keyFirst, keyOther, keySecond} {
		if _, _, err := cache.read(ctx, key, fetch); err != nil {
			t.Fatalf("read %v: %v", key.issueID, err)
		}
	}
	cache.mu.Lock()
	_, firstLeft := cache.entries[keyFirst]
	_, secondLeft := cache.entries[keySecond]
	_, otherLeft := cache.entries[keyOther]
	cache.mu.Unlock()
	if firstLeft {
		t.Error("superseded entry for id-a still cached after the counts changed, want dropped")
	}
	if !secondLeft {
		t.Error("entry under the new counts missing, want retained")
	}
	if !otherLeft {
		t.Error("entry for another issue dropped alongside, want retained")
	}

	// Returning to the old counts reads afresh: nothing stale serves.
	if _, _, err := cache.read(ctx, keyFirst, fetch); err != nil {
		t.Fatalf("read first counts again: %v", err)
	}
	if calls != 4 {
		t.Fatalf("fetch calls = %d, want 4: the old-count entry did not survive the count change", calls)
	}
}

func TestIssueDetail_BlockerDetailsUnavailableNotCached(t *testing.T) {
	t.Parallel()

	open, total := 1, 1
	holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &open, &total)}}}
	reader := &fakeBlockerRead{err: &domain.TrackerError{Kind: domain.ErrTrackerAPI, Status: 500, Message: "boom"}}
	_, ts := blockerServer(t, holder, nil, reader.fn(), nil)

	status, detail, raw := getRawDetail(t, ts, "/api/v1/MT-900")
	if status != http.StatusOK {
		t.Fatalf("GET held on reader error = %d, want 200", status)
	}
	bd := detail.BlockerDetails
	if bd == nil || bd.Status != blockerDetailsUnavailable {
		t.Fatalf("BlockerDetails = %+v, want unavailable", bd)
	}
	if bd.ErrorKind != string(domain.ErrTrackerAPI) {
		t.Errorf("ErrorKind = %q, want %q", bd.ErrorKind, domain.ErrTrackerAPI)
	}
	detailsRaw, _ := raw["blocker_details"].(map[string]any)
	if _, present := detailsRaw["blockers"]; present {
		t.Error("blockers present on unavailable, want absent")
	}
	if _, present := detailsRaw["fetched_at"]; present {
		t.Error("fetched_at present on unavailable, want absent")
	}

	// The failure is not cached: the next request reads again and loads.
	reader.setErr(nil)
	reader.mu.Lock()
	reader.refs = []domain.BlockerRef{{ID: "b-1", Identifier: "MT-901", State: "To Do"}}
	reader.mu.Unlock()
	_, retry, _ := getRawDetail(t, ts, "/api/v1/MT-900")
	if reader.count() != 2 {
		t.Fatalf("reader calls = %d, want 2: a failed read is not cached", reader.count())
	}
	if retry.BlockerDetails == nil || retry.BlockerDetails.Status != blockerDetailsLoaded {
		t.Errorf("retry details = %+v, want loaded", retry.BlockerDetails)
	}
}

func TestIssueDetail_BlockerDetailsNotApplicable(t *testing.T) {
	t.Parallel()

	open, total := 1, 1
	tests := []struct {
		name   string
		entry  orchestrator.SnapshotHeldEntry
		reader *fakeBlockerRead
		fn     BlockersFunc
	}{
		{
			name:   "no blocker reader",
			entry:  heldEntry(orchestrator.SkipBlockedBy, &open, &total),
			reader: &fakeBlockerRead{},
			fn:     nil,
		},
		{
			name:   "non-blocker hold",
			entry:  heldEntry(orchestrator.SkipWIPLimit, nil, nil),
			reader: &fakeBlockerRead{},
			fn:     nil, // replaced below
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fn := tt.fn
			if tt.name == "non-blocker hold" {
				fn = tt.reader.fn()
			}
			holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince, Held: []orchestrator.SnapshotHeldEntry{tt.entry}}}
			_, ts := blockerServer(t, holder, nil, fn, nil)
			status, detail, _ := getRawDetail(t, ts, "/api/v1/MT-900")
			if status != http.StatusOK {
				t.Fatalf("GET = %d, want 200", status)
			}
			if detail.BlockerDetails == nil || detail.BlockerDetails.Status != blockerDetailsNotApplicable {
				t.Errorf("BlockerDetails = %+v, want not_applicable", detail.BlockerDetails)
			}
			if tt.reader.count() != 0 {
				t.Errorf("reader calls = %d, want 0", tt.reader.count())
			}
		})
	}
}

func TestIssueDetail_RunningCarriesNoBlockerDetails(t *testing.T) {
	t.Parallel()

	open, total := 1, 1
	holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{
		GeneratedAt: heldSince,
		Running: []orchestrator.SnapshotRunningEntry{{
			IssueID: "id-1", Identifier: "MT-100", StartedAt: heldSince, UsageMeasured: true,
		}},
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &open, &total)},
	}}
	reader := &fakeBlockerRead{}
	_, ts := blockerServer(t, holder, nil, reader.fn(), nil)

	status, detail, raw := getRawDetail(t, ts, "/api/v1/MT-100")
	if status != http.StatusOK || detail.Status != statusRunning {
		t.Fatalf("GET running = %d %q, want 200 running", status, detail.Status)
	}
	if _, present := raw["blocker_details"]; present {
		t.Error("blocker_details present on a running issue, want absent")
	}
	if _, present := raw["hold"]; present {
		t.Error("hold present on a running issue with no hold, want absent")
	}
	if reader.count() != 0 {
		t.Errorf("reader calls = %d, want 0", reader.count())
	}
}

func TestIssueDetail_BetweenStagesHoldReadsBlockers(t *testing.T) {
	t.Parallel()

	open, total := 1, 2
	hold := heldHold(orchestrator.SkipBlockedBy, &open, &total)
	holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{
		GeneratedAt: heldSince,
		BetweenStages: []orchestrator.SnapshotStageHop{{
			IssueID: "id-9", Identifier: "MT-900", SourceRule: "specify", TargetRule: "implement",
			TargetLabel: "stage:implement", Hold: &hold,
		}},
	}}
	reader := &fakeBlockerRead{refs: []domain.BlockerRef{{ID: "b-1", Identifier: "MT-901", State: "To Do"}}}
	_, ts := blockerServer(t, holder, nil, reader.fn(), nil)

	status, detail, _ := getRawDetail(t, ts, "/api/v1/MT-900")
	if status != http.StatusOK || detail.Status != statusBetweenStages {
		t.Fatalf("GET = %d %q, want 200 between_stages", status, detail.Status)
	}
	if detail.BlockerDetails == nil || detail.BlockerDetails.Status != blockerDetailsLoaded {
		t.Errorf("BlockerDetails = %+v, want loaded from the hop hold", detail.BlockerDetails)
	}
	if reader.count() != 1 {
		t.Errorf("reader calls = %d, want 1", reader.count())
	}
	if detail.Hold == nil {
		t.Error("top-level Hold = nil, want the hop hold")
	}
}

func TestIssueDetail_HeldWithHistoryStaysHeld(t *testing.T) {
	t.Parallel()

	open, total := 1, 1
	holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &open, &total)}}}
	history := &fakeRunHistory{rows: []RunHistoryEntry{{
		ID: 7, IssueID: "id-9", Identifier: "MT-900", Status: "succeeded", CompletedAt: heldSince.Format(time.RFC3339),
	}}}
	reader := &fakeBlockerRead{refs: []domain.BlockerRef{{ID: "b-1", Identifier: "MT-901", State: "To Do"}}}
	_, ts := blockerServer(t, holder, history, reader.fn(), nil)

	status, detail, _ := getRawDetail(t, ts, "/api/v1/MT-900")
	if status != http.StatusOK {
		t.Fatalf("GET held with history = %d, want 200", status)
	}
	if detail.Status != statusHeld {
		t.Errorf("Status = %q, want held over history", detail.Status)
	}
	if detail.History == nil || len(detail.History.Runs) == 0 {
		t.Errorf("History = %+v, want the run history attached", detail.History)
	}
	if detail.BlockerDetails == nil || detail.BlockerDetails.Status != blockerDetailsLoaded {
		t.Errorf("BlockerDetails = %+v, want loaded", detail.BlockerDetails)
	}
}

func TestStateAndIssueGroupsNeverReadBlockers(t *testing.T) {
	t.Parallel()

	open, total := 2, 2
	holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &open, &total)}}}
	history := groupsHistory{
		keys: []IssueGroupKey{{IssueID: "id-9", NewestRunID: 7}},
		runs: []RunHistoryEntry{{ID: 7, IssueID: "id-9", Identifier: "MT-900", Status: "succeeded"}},
	}
	reader := &fakeBlockerRead{}
	_, ts := blockerServer(t, holder, history, reader.fn(), nil)

	status, state := getJSON[stateResponse](t, ts, "/api/v1/state")
	if status != http.StatusOK {
		t.Fatalf("GET state = %d, want 200", status)
	}
	if len(state.Held) != 1 || state.Held[0].Hold.BlockerCount == nil || *state.Held[0].Hold.BlockerCount != 2 {
		t.Errorf("held rows = %+v, want one row with blocker_count 2", state.Held)
	}
	if reader.count() != 0 {
		t.Fatalf("reader calls = %d after GET state, want 0", reader.count())
	}

	status, groups := getJSON[issueGroupsResponse](t, ts, "/api/v1/runs/issues")
	if status != http.StatusOK || len(groups.Groups) != 1 {
		t.Fatalf("GET issue groups = %d with %d groups, want 200 with 1", status, len(groups.Groups))
	}
	if groups.Groups[0].Status != statusHeld {
		t.Errorf("group Status = %q, want held", groups.Groups[0].Status)
	}
	if reader.count() != 0 {
		t.Errorf("reader calls = %d after issue groups, want 0", reader.count())
	}
}

func TestIssueDetail_ConcurrentRequestsShareOneRead(t *testing.T) {
	t.Parallel()

	open, total := 1, 1
	holder := &snapHolder{
		snap: orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
			Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &open, &total)}},
		calls: make(chan struct{}, 4),
	}
	reader := &fakeBlockerRead{
		refs:    []domain.BlockerRef{{ID: "b-1", Identifier: "MT-901", State: "To Do"}},
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	_, ts := blockerServer(t, holder, nil, reader.fn(), nil)

	get := func() (issueDetailResponse, error) {
		resp, err := http.Get(ts.URL + "/api/v1/MT-900")
		if err != nil {
			return issueDetailResponse{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		var detail issueDetailResponse
		err = json.NewDecoder(resp.Body).Decode(&detail)
		return detail, err
	}
	type result struct {
		detail issueDetailResponse
		err    error
	}
	results := make(chan result, 2)
	go func() {
		d, err := get()
		results <- result{d, err}
	}()
	waittest.Receive(t, reader.entered, "the first blocker read to start")
	go func() {
		d, err := get()
		results <- result{d, err}
	}()
	// The second request has read its snapshot, so it reaches the shared
	// read while the first is still blocked in the tracker.
	waittest.Receive(t, holder.calls, "the first request snapshot")
	waittest.Receive(t, holder.calls, "the second request snapshot")
	close(reader.release)

	for range 2 {
		got := waittest.Receive(t, results, "a concurrent detail response")
		if got.err != nil {
			t.Fatalf("GET: %v", got.err)
		}
		if got.detail.BlockerDetails == nil || got.detail.BlockerDetails.Status != blockerDetailsLoaded {
			t.Errorf("BlockerDetails = %+v, want loaded for both requests", got.detail.BlockerDetails)
		}
	}
	if reader.count() != 1 {
		t.Errorf("reader calls = %d, want 1 shared read", reader.count())
	}
}

func TestIssueDetail_CancelledReadIsUnavailableUnknown(t *testing.T) {
	t.Parallel()

	open, total := 1, 1
	holder := &snapHolder{snap: orchestrator.RuntimeSnapshotResult{GeneratedAt: heldSince,
		Held: []orchestrator.SnapshotHeldEntry{heldEntry(orchestrator.SkipBlockedBy, &open, &total)}}}
	reader := &fakeBlockerRead{entered: make(chan struct{}, 1), release: make(chan struct{})}
	srv, _ := blockerServer(t, holder, nil, reader.fn(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/MT-900", nil)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.Mux().ServeHTTP(rec, req)
		close(done)
	}()
	waittest.Receive(t, reader.entered, "the blocker read to start")
	cancel()
	waittest.Receive(t, done, "the detail handler to answer")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 despite the cancelled read", rec.Code)
	}
	var detail issueDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if detail.BlockerDetails == nil || detail.BlockerDetails.Status != blockerDetailsUnavailable {
		t.Fatalf("BlockerDetails = %+v, want unavailable", detail.BlockerDetails)
	}
	if detail.BlockerDetails.ErrorKind != "unknown" {
		t.Errorf("ErrorKind = %q, want unknown for a cancelled read", detail.BlockerDetails.ErrorKind)
	}
	if reader.count() != 1 {
		t.Errorf("reader calls = %d, want 1", reader.count())
	}
}
