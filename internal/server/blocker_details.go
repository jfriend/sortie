package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/redact"
	"github.com/sortie-ai/sortie/internal/sentence"
)

// blockerDetailsTTL is how long a blocker read fills the lazy blocker
// details a held issue's detail request serves. The window runs from the
// fetch that filled the entry and never slides on a later serve.
const blockerDetailsTTL = 60 * time.Second

const (
	blockerDetailsLoaded        = "loaded"
	blockerDetailsNotApplicable = "not_applicable"
	blockerDetailsUnavailable   = "unavailable"
)

// blockerReasons are the hold reasons whose blocker details a detail
// request reads on demand.
var blockerReasons = map[orchestrator.SkipReason]bool{
	orchestrator.SkipBlockedBy:          true,
	orchestrator.SkipBlockersUnresolved: true,
	orchestrator.SkipBlockersIncomplete: true,
}

// blockerCacheKey keys one cached blocker read: the issue and the open and
// total blocker counts the hold was decided from. A count the hold does not
// carry is unknown, so a hold that gains a count reads afresh.
type blockerCacheKey struct {
	issueID    string
	open       int
	openKnown  bool
	total      int
	totalKnown bool
}

func blockerCacheKeyOf(issueID string, hold *orchestrator.SnapshotHold) blockerCacheKey {
	key := blockerCacheKey{issueID: issueID}
	if hold.BlockerCount != nil {
		key.open, key.openKnown = *hold.BlockerCount, true
	}
	if hold.TotalBlockerCount != nil {
		key.total, key.totalKnown = *hold.TotalBlockerCount, true
	}
	return key
}

// blockerCacheEntry is one filled blocker read in served form.
type blockerCacheEntry struct {
	blockers  []holdBlockerResponse
	fetchedAt time.Time
}

// blockerReadCall is one in-flight blocker read concurrent requests share.
// Its fields are written before done closes and read only after.
type blockerReadCall struct {
	done      chan struct{}
	blockers  []holdBlockerResponse
	fetchedAt time.Time
	err       error
}

// blockerDetailCache serves the blocker reads lazy blocker details make:
// one read per cache key fills the entry the next requests reuse until it
// expires, and requests that arrive while a read runs share that read
// instead of starting their own. Failures fill nothing. Expired entries
// are swept opportunistically, at most once per TTL window, so entries
// for issues no longer requested do not accumulate, and filling an entry
// drops any superseded entry the same issue holds under other counts.
type blockerDetailCache struct {
	mu        sync.Mutex
	entries   map[blockerCacheKey]blockerCacheEntry
	inFlight  map[blockerCacheKey]*blockerReadCall
	now       func() time.Time
	lastSweep time.Time
}

func newBlockerDetailCache() *blockerDetailCache {
	return &blockerDetailCache{
		entries:  make(map[blockerCacheKey]blockerCacheEntry),
		inFlight: make(map[blockerCacheKey]*blockerReadCall),
		now:      time.Now,
	}
}

// read returns the blockers fetch fills for key, from the cache when a fresh
// entry holds them and from the shared in-flight read when one runs. A
// waiter whose context ends stops waiting and reports that context's error;
// the read itself belongs to the request that started it.
func (c *blockerDetailCache) read(
	ctx context.Context,
	key blockerCacheKey,
	fetch func(context.Context) ([]holdBlockerResponse, error),
) ([]holdBlockerResponse, time.Time, error) {
	c.mu.Lock()
	now := c.now()
	c.sweepLocked(now)
	if entry, ok := c.entries[key]; ok {
		if now.Before(entry.fetchedAt.Add(blockerDetailsTTL)) {
			c.mu.Unlock()
			return entry.blockers, entry.fetchedAt, nil
		}
		delete(c.entries, key)
	}
	if call, ok := c.inFlight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.blockers, call.fetchedAt, call.err
		case <-ctx.Done():
			return nil, time.Time{}, ctx.Err()
		}
	}
	call := &blockerReadCall{done: make(chan struct{})}
	c.inFlight[key] = call
	c.mu.Unlock()

	blockers, err := fetch(ctx)

	c.mu.Lock()
	if err == nil {
		now := c.now()
		c.sweepLocked(now)
		c.dropSupersededLocked(key)
		call.blockers, call.fetchedAt = blockers, now
		c.entries[key] = blockerCacheEntry{blockers: blockers, fetchedAt: call.fetchedAt}
	} else {
		call.err = err
	}
	delete(c.inFlight, key)
	close(call.done)
	c.mu.Unlock()
	return call.blockers, call.fetchedAt, call.err
}

// sweepLocked deletes every expired entry, at most once per TTL window
// so the sweep itself stays cheap on the request path. Entries whose
// issue is never requested again still leave here. The caller holds mu.
func (c *blockerDetailCache) sweepLocked(now time.Time) {
	if !c.lastSweep.IsZero() && now.Before(c.lastSweep.Add(blockerDetailsTTL)) {
		return
	}
	c.lastSweep = now
	for key, entry := range c.entries {
		if !now.Before(entry.fetchedAt.Add(blockerDetailsTTL)) {
			delete(c.entries, key)
		}
	}
}

// dropSupersededLocked deletes the entries the key's issue holds under
// other counts: a count change leaves the entry it supersedes behind
// nowhere, and returning to the old counts reads afresh. The caller
// holds mu.
func (c *blockerDetailCache) dropSupersededLocked(key blockerCacheKey) {
	for other := range c.entries {
		if other.issueID == key.issueID && other != key {
			delete(c.entries, other)
		}
	}
}

// effectiveHold returns the hold that decides the issue's blocker details:
// the listed held entry's hold when the held list holds the issue, else the
// between-stages hop's hold, with the issue ID of the entry that carried it.
func effectiveHold(snap orchestrator.RuntimeSnapshotResult, detail *issueDetailResponse) (*orchestrator.SnapshotHold, string) {
	matches := func(identifier, issueID string) bool {
		return identifier == detail.IssueIdentifier ||
			(detail.IssueID != "" && issueID == detail.IssueID)
	}
	for i := range snap.Held {
		if matches(snap.Held[i].Identifier, snap.Held[i].IssueID) {
			hold := snap.Held[i].Hold
			return &hold, snap.Held[i].IssueID
		}
	}
	for i := range snap.BetweenStages {
		e := snap.BetweenStages[i]
		if e.Hold != nil && matches(e.Identifier, e.IssueID) {
			return e.Hold, e.IssueID
		}
	}
	return nil, ""
}

// attachBlockerDetails fills the lazy blocker details of one issue detail
// response from its effective hold. An issue no hold holds carries none; a
// hold no read applies to reports not applicable; a blocker hold reads the
// issue's blockers through the cache, and a failed read still answers with
// unavailable details. It changes no hold and dispatches nothing.
func (s *Server) attachBlockerDetails(ctx context.Context, detail *issueDetailResponse, snap orchestrator.RuntimeSnapshotResult, words sentence.Context) {
	hold, issueID := effectiveHold(snap, detail)
	if hold == nil {
		return
	}
	if !blockerReasons[hold.Reason] || s.blockersFn == nil {
		detail.BlockerDetails = &blockerDetailsResponse{Status: blockerDetailsNotApplicable}
		return
	}
	terminal := terminalStateSet(words)
	key := blockerCacheKeyOf(issueID, hold)
	blockers, fetchedAt, err := s.blockerDetails.read(ctx, key, func(ctx context.Context) ([]holdBlockerResponse, error) {
		refs, err := s.blockersFn(ctx, issueID)
		if err != nil {
			return nil, err
		}
		return servedBlockers(refs, terminal), nil
	})
	if err != nil {
		detail.BlockerDetails = &blockerDetailsResponse{
			Status:    blockerDetailsUnavailable,
			ErrorKind: blockerErrorKind(err),
		}
		return
	}
	detail.BlockerDetails = &blockerDetailsResponse{
		Status:    blockerDetailsLoaded,
		Blockers:  &blockers,
		FetchedAt: new(fetchedAt.UTC()),
	}
}

// terminalStateSet returns the lowercase terminal states in force for the
// request, empty when the request serves no workflow shape.
func terminalStateSet(words sentence.Context) map[string]struct{} {
	set := make(map[string]struct{})
	if words.Shape == nil {
		return set
	}
	for _, state := range words.Shape.Tracker.TerminalStates {
		set[strings.ToLower(state)] = struct{}{}
	}
	return set
}

// servedBlockers returns, in read order, the blockers whose state is empty
// or not terminal: the list a blocked_by hold carries.
func servedBlockers(refs []domain.BlockerRef, terminal map[string]struct{}) []holdBlockerResponse {
	served := make([]holdBlockerResponse, 0, len(refs))
	for _, ref := range refs {
		if ref.State != "" {
			if _, isTerminal := terminal[strings.ToLower(ref.State)]; isTerminal {
				continue
			}
		}
		served = append(served, holdBlockerResponse{
			IssueID:           ref.ID,
			IssueIdentifier:   ref.Identifier,
			DisplayIdentifier: ref.DisplayID,
			State:             redact.Mask(ref.State),
		})
	}
	return served
}

// blockerErrorKind reports the failure a blocker read ended with: the
// domain error kind when the failure carries one, a fixed string when no
// blocker reader exists, and "unknown" otherwise, a request context ended
// included.
func blockerErrorKind(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, domain.ErrNoBlockerReader) {
		return "no_blocker_reader"
	}
	if trackerErr, ok := errors.AsType[*domain.TrackerError](err); ok {
		return string(trackerErr.Kind)
	}
	return "unknown"
}
