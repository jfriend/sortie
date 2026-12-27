package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/logging"
	"github.com/sortie-ai/sortie/internal/pricing"
	"github.com/sortie-ai/sortie/internal/storage"
)

// GrantStatus is what a request to record or revoke a budget grant did.
type GrantStatus int

const (
	GrantRecorded  GrantStatus = iota + 1 // the row was written
	GrantRejected                         // the request is outside the rules; nothing changed
	GrantNotFound                         // the issue or the grant does not exist; nothing changed
	GrantRevoked                          // the grant was already revoked; nothing changed
	GrantFailed                           // the store did not write; nothing changed
	GrantDraining                         // shutdown began before the request wrote
	GrantWithdrawn                        // the caller's context ended first; kept for the wire mapping
)

// GrantRequest is one operator request to add a session grant. Actor is the
// admin key id. ApprovedBy is the person who approved the grant. Source is
// api or cli.
type GrantRequest struct {
	Issue      string
	Kind       string
	Amount     float64
	Reason     string
	ApprovedBy string
	Source     string
	Actor      string
}

// RevokeRequest is one operator request to soft-revoke a grant. Reason and
// ApprovedBy are required and are stored on the row. Actor is the admin key id.
type RevokeRequest struct {
	ID         int64
	Reason     string
	ApprovedBy string
	Actor      string
}

// GrantResult is the answer to a grant or a revoke. Grant is set when a row
// was written or was already revoked. Code and Message explain a rejection.
type GrantResult struct {
	Status  GrantStatus
	Grant   storage.BudgetGrant
	Code    string
	Message string
	View    storage.IssueGrantView
}

// GrantFunc returns a function that records a budget grant without
// waiting for the event loop. Validation, issue resolution, the bound
// check, and the ledger write run on the caller's goroutine under
// grantMu; the loop learns of the write through a coalesced refresh
// signal. It is safe for concurrent use.
func (o *Orchestrator) GrantFunc() func(ctx context.Context, req GrantRequest) GrantResult {
	return func(ctx context.Context, req GrantRequest) GrantResult {
		return o.recordGrant(ctx, req)
	}
}

// RevokeGrantFunc returns a function that soft-revokes a budget grant
// without waiting for the event loop, under the same grantMu that
// serializes grant bound checks. It is safe for concurrent use.
func (o *Orchestrator) RevokeGrantFunc() func(ctx context.Context, req RevokeRequest) GrantResult {
	return func(ctx context.Context, req RevokeRequest) GrantResult {
		return o.revokeGrant(ctx, req)
	}
}

// ListGrantsFunc returns a function that reads the grant history directly
// from the store on the caller's goroutine. issue empty returns every
// row. It is safe for concurrent use.
func (o *Orchestrator) ListGrantsFunc() func(ctx context.Context, issue string) ([]storage.BudgetGrant, error) {
	return func(ctx context.Context, issue string) ([]storage.BudgetGrant, error) {
		if o.draining.Load() {
			return nil, errors.New("sortie is shutting down")
		}
		return o.store.ListBudgetGrants(ctx, strings.TrimSpace(issue))
	}
}

// signalGrantRefresh queues issueID for the loop's next grant refresh and
// wakes the loop without blocking. Ids queued while a signal is already
// buffered ride that signal: the loop drains the whole pending set, so
// no refresh is lost when the send coalesces.
func (o *Orchestrator) signalGrantRefresh(issueID string) {
	if issueID == "" {
		return
	}
	o.grantPendingMu.Lock()
	if o.grantPending == nil {
		o.grantPending = map[string]struct{}{}
	}
	o.grantPending[issueID] = struct{}{}
	o.grantPendingMu.Unlock()
	select {
	case o.grantRefreshCh <- struct{}{}:
	default:
	}
}

// applyPendingGrantRefreshes runs on the event loop: it folds every
// queued off-loop grant write into state, then republishes the snapshot.
func (o *Orchestrator) applyPendingGrantRefreshes(ctx context.Context) {
	for {
		o.grantPendingMu.Lock()
		ids := make([]string, 0, len(o.grantPending))
		for id := range o.grantPending {
			ids = append(ids, id)
		}
		clear(o.grantPending)
		o.grantPendingMu.Unlock()
		if len(ids) == 0 {
			return
		}
		slices.Sort(ids)
		for _, issueID := range ids {
			o.refreshIssueGrants(ctx, issueID)
		}
		o.notifyObservers()
	}
}

func (o *Orchestrator) recordGrant(ctx context.Context, req GrantRequest) GrantResult {
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return GrantResult{Status: GrantRejected, Code: "reason_required", Message: "a reason is required"}
	}
	approvedBy := strings.TrimSpace(req.ApprovedBy)
	if approvedBy == "" {
		return GrantResult{Status: GrantRejected, Code: "approved_by_required", Message: "approved_by is required"}
	}
	kind := req.Kind
	if kind != storage.BudgetGrantSessions {
		return GrantResult{Status: GrantRejected, Code: "invalid_kind", Message: "kind must be sessions"}
	}
	if !validGrantAmount(req.Amount) {
		return GrantResult{Status: GrantRejected, Code: "invalid_amount", Message: "sessions must be a positive whole number"}
	}
	source := req.Source
	if source == "" {
		source = storage.BudgetGrantSourceAPI
	}
	if source != storage.BudgetGrantSourceAPI && source != storage.BudgetGrantSourceCLI {
		return GrantResult{Status: GrantRejected, Code: "invalid_source", Message: "source must be api or cli"}
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		return GrantResult{Status: GrantRejected, Code: "invalid_actor", Message: "the grant has no admin key id"}
	}

	issueID, identifier, ok, err := o.resolveGrantIssue(ctx, req.Issue)
	if err != nil {
		o.logger.Error("budget grant issue lookup failed", slog.Any("error", err))
		return GrantResult{Status: GrantFailed, Code: "grant_not_saved", Message: "Sortie could not look up the issue; nothing changed"}
	}
	if !ok {
		return GrantResult{Status: GrantNotFound, Code: "issue_not_found", Message: "no known issue has that id or identifier"}
	}

	// grantMu makes the bound check and the insert atomic against
	// concurrent grants and revokes: without it two callers could both
	// read the same active sum, both pass, and overshoot the bound. The
	// lock covers only these store calls, so a slow write stalls other
	// grant calls but never the event loop.
	o.grantMu.Lock()
	defer o.grantMu.Unlock()
	if o.draining.Load() {
		return GrantResult{Status: GrantDraining}
	}

	active, err := o.store.ActiveIssueGrants(ctx, issueID)
	if err != nil {
		o.logger.Error("budget grant read failed", slog.String("issue_id", issueID), slog.Any("error", err))
		return GrantResult{Status: GrantFailed, Code: "grant_not_saved", Message: "Sortie could not read the issue's grants; nothing changed"}
	}
	if err := o.effectiveGrantBounds().Reject(kind, req.Amount, active); err != nil {
		return GrantResult{Status: GrantRejected, Code: "grant_over_bound", Message: err.Error()}
	}

	now := time.Now().UTC()
	written, err := o.store.InsertBudgetGrant(ctx, storage.BudgetGrant{
		IssueID:    issueID,
		Identifier: identifier,
		Kind:       kind,
		Amount:     req.Amount,
		Reason:     reason,
		ApprovedBy: approvedBy,
		GrantedBy:  actor,
		CreatedAt:  now,
		Source:     source,
	})
	if err != nil {
		logging.WithIssue(o.logger, issueID, identifier).Error("failed to persist budget grant", slog.Any("error", err))
		return GrantResult{Status: GrantFailed, Code: "grant_not_saved", Message: "Sortie could not save the grant; nothing changed"}
	}

	view, viewErr := o.store.ActiveIssueGrants(ctx, issueID)
	if viewErr != nil {
		view = storage.IssueGrantView{}
	}
	o.signalGrantRefresh(issueID)
	logging.WithIssue(o.logger, issueID, identifier).Info("budget grant recorded",
		slog.Int64("grant_id", written.ID),
		slog.String("kind", written.Kind),
		slog.Float64("amount", written.Amount),
		slog.String("reason", written.Reason),
		slog.String("approved_by", written.ApprovedBy),
		slog.String("granted_by", written.GrantedBy),
		slog.Time("created_at", written.CreatedAt),
		slog.String("source", written.Source),
	)
	return GrantResult{Status: GrantRecorded, Grant: written, View: view}
}

func (o *Orchestrator) revokeGrant(ctx context.Context, req RevokeRequest) GrantResult {
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return GrantResult{Status: GrantRejected, Code: "reason_required", Message: "a reason is required"}
	}
	approvedBy := strings.TrimSpace(req.ApprovedBy)
	if approvedBy == "" {
		return GrantResult{Status: GrantRejected, Code: "approved_by_required", Message: "approved_by is required"}
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		return GrantResult{Status: GrantRejected, Code: "invalid_actor", Message: "the revoke has no admin key id"}
	}
	if req.ID <= 0 {
		return GrantResult{Status: GrantNotFound, Code: "grant_not_found", Message: "no budget grant has that id"}
	}

	o.grantMu.Lock()
	defer o.grantMu.Unlock()
	if o.draining.Load() {
		return GrantResult{Status: GrantDraining}
	}

	now := time.Now().UTC()
	written, err := o.store.RevokeBudgetGrant(ctx, req.ID, actor, reason, approvedBy, now)
	if errors.Is(err, storage.ErrBudgetGrantNotFound) {
		return GrantResult{Status: GrantNotFound, Code: "grant_not_found", Message: "no budget grant has that id"}
	}
	if errors.Is(err, storage.ErrBudgetGrantRevoked) {
		return GrantResult{Status: GrantRevoked, Grant: written, Code: "grant_already_revoked", Message: "the grant is already revoked"}
	}
	if err != nil {
		o.logger.Error("failed to revoke budget grant", slog.Int64("grant_id", req.ID), slog.Any("error", err))
		return GrantResult{Status: GrantFailed, Code: "grant_not_revoked", Message: "Sortie could not revoke the grant; nothing changed"}
	}

	view, viewErr := o.store.ActiveIssueGrants(ctx, written.IssueID)
	if viewErr != nil {
		view = storage.IssueGrantView{}
	}
	o.signalGrantRefresh(written.IssueID)
	logging.WithIssue(o.logger, written.IssueID, written.Identifier).Info("budget grant revoked",
		slog.Int64("grant_id", written.ID),
		slog.String("kind", written.Kind),
		slog.Float64("amount", written.Amount),
		slog.String("reason", written.Reason),
		slog.String("revoke_reason", reason),
		slog.String("approved_by", written.ApprovedBy),
		slog.String("revoke_approved_by", approvedBy),
		slog.String("granted_by", written.GrantedBy),
		slog.String("revoked_by", actor),
		slog.Time("created_at", written.CreatedAt),
		slog.Time("revoked_at", now),
	)
	return GrantResult{Status: GrantRecorded, Grant: written, View: view}
}

func validGrantAmount(amount float64) bool {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
		return false
	}
	whole := math.Trunc(amount)
	return amount == whole && whole <= math.MaxInt
}

func (o *Orchestrator) effectiveGrantBounds() storage.GrantBounds {
	if o.grantBounds.MaxSessionsPerGrant < 1 || o.grantBounds.MaxSessionsActive < 1 {
		return storage.DefaultGrantBounds()
	}
	return o.grantBounds
}

// resolveGrantIssue maps an operator-supplied issue key onto the pair
// stored in the ledger. It reads only the immutable published snapshot,
// never loop-owned state, so it is safe off the event loop; a key the
// snapshot never carried falls back to the persisted run history.
func (o *Orchestrator) resolveGrantIssue(ctx context.Context, key string) (issueID, identifier string, ok bool, err error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", "", false, nil
	}
	if id, ident, found := o.issueKeyInPublished(key); found {
		if ident == "" {
			ident = id
		}
		return id, ident, true, nil
	}
	return o.store.ResolveBudgetIssue(ctx, key)
}

func (o *Orchestrator) issueKeyInPublished(key string) (issueID, identifier string, ok bool) {
	capture := o.published.Load()
	if capture == nil {
		return "", "", false
	}
	snap := capture.result
	for _, entry := range snap.Running {
		if entry.IssueID == key || entry.Identifier == key || entry.DisplayID == key {
			return entry.IssueID, firstNonEmpty(entry.Identifier, entry.DisplayID), true
		}
	}
	for _, entry := range snap.Retrying {
		if entry.IssueID == key || entry.Identifier == key || entry.DisplayID == key {
			return entry.IssueID, firstNonEmpty(entry.Identifier, entry.DisplayID), true
		}
	}
	for _, entry := range snap.BudgetExhausted {
		if entry.IssueID == key || entry.Identifier == key || entry.DisplayID == key {
			return entry.IssueID, firstNonEmpty(entry.Identifier, entry.DisplayID), true
		}
	}
	for _, entry := range snap.Parked {
		if entry.IssueID == key || entry.Identifier == key || entry.DisplayID == key {
			return entry.IssueID, firstNonEmpty(entry.Identifier, entry.DisplayID), true
		}
	}
	for _, entry := range snap.PendingReactions {
		if entry.IssueID == key || entry.Identifier == key || entry.DisplayID == key {
			return entry.IssueID, firstNonEmpty(entry.Identifier, entry.DisplayID), true
		}
	}
	return "", "", false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// refreshIssueGrants reloads one issue's active grants into state and
// onto a running session, then drops a hold the new ceiling no longer
// supports. It returns the view it stored, or the zero view when the
// read fails.
func (o *Orchestrator) refreshIssueGrants(ctx context.Context, issueID string) storage.IssueGrantView {
	view, err := o.store.ActiveIssueGrants(ctx, issueID)
	if err != nil {
		logging.WithIssue(o.logger, issueID, "").Warn("budget grant refresh failed", slog.Any("error", err))
		return storage.IssueGrantView{}
	}
	if o.state.IssueGrants == nil {
		o.state.IssueGrants = map[string]storage.IssueGrantView{}
	}
	if view.Empty() {
		delete(o.state.IssueGrants, issueID)
	} else {
		o.state.IssueGrants[issueID] = view
	}
	o.recheckIssueBudget(ctx, issueID, view)
	return view
}

func (o *Orchestrator) recheckIssueBudget(ctx context.Context, issueID string, view storage.IssueGrantView) {
	cfg := o.workflowManager.Config()
	if held, ok := o.state.BudgetExhausted[issueID]; ok {
		applyGrantFields(held, view)
		if holdStillApplies(cfg, held) {
			return
		}
		delete(o.state.BudgetExhausted, issueID)
		delete(o.state.BudgetAnnounced, issueID)
		releaseBudgetHoldNotice(ctx, o.state, o.store, issueID, logging.WithIssue(o.logger, issueID, held.Identifier))
		return
	}
	o.maybeHoldAfterRevoke(ctx, issueID, cfg, view)
}

func holdStillApplies(cfg config.ServiceConfig, held *BudgetExhaustedEntry) bool {
	switch held.Reason {
	case budgetReasonSession:
		limit := storage.EffectiveSessions(cfg.Agent.SessionBudget(held.IssueIdentity.Labels), held.GrantedSessions)
		return limit > 0 && held.UsedSessions >= limit
	case budgetReasonMoney:
		return held.UsedUSD != nil && cfg.Agent.MaxCostUSD > 0 && pricing.CeilingReached(*held.UsedUSD, cfg.Agent.MaxCostUSD)
	default:
		return true
	}
}

// maybeHoldAfterRevoke holds an issue whose spend now meets the lowered
// ceiling, so a revoke takes effect before the next poll. Money outranks
// sessions, matching the per-tick rebuild.
func (o *Orchestrator) maybeHoldAfterRevoke(ctx context.Context, issueID string, cfg config.ServiceConfig, view storage.IssueGrantView) {
	if cfg.Agent.MaxCostUSD > 0 {
		usage, err := o.store.TokenUsageByIssue(ctx, issueID)
		if err != nil {
			o.logger.Warn("budget grant revoke could not read spend", slog.String("issue_id", issueID), slog.Any("error", err))
			return
		}
		used, _ := pricing.IssueCost(recordedOf(usage), pricing.SessionCost{}, !usage.SpendIncomplete())
		if pricing.CeilingReached(used, cfg.Agent.MaxCostUSD) {
			entry := &BudgetExhaustedEntry{
				Reason:         budgetReasonMoney,
				UsedSessions:   usage.Sessions,
				BudgetSessions: cfg.Agent.SessionBudget(labelsOfIssue(o.state, issueID)),
				BudgetTokens:   int64(cfg.Agent.MaxTokens),
				BudgetUSD:      cfg.Agent.MaxCostUSD,
				ExhaustedAt:    time.Now().UTC(),
			}
			entry.setMoneyUsage(usage)
			applyGrantFields(entry, view)
			o.installGrantHold(issueID, entry)
			return
		}
	}
	sessionBase := cfg.Agent.SessionBudget(labelsOfIssue(o.state, issueID))
	if sessionBase > 0 {
		count, err := o.store.CountRunHistoryByIssue(ctx, issueID)
		if err != nil {
			o.logger.Warn("budget grant revoke could not count sessions", slog.String("issue_id", issueID), slog.Any("error", err))
			return
		}
		limit := storage.EffectiveSessions(sessionBase, view.Sessions)
		if count >= limit {
			entry := &BudgetExhaustedEntry{
				Reason:         budgetReasonSession,
				UsedSessions:   count,
				BudgetSessions: sessionBase,
				BudgetTokens:   int64(cfg.Agent.MaxTokens),
				BudgetUSD:      cfg.Agent.MaxCostUSD,
				ExhaustedAt:    time.Now().UTC(),
			}
			applyGrantFields(entry, view)
			o.installGrantHold(issueID, entry)
		}
	}
}

func (o *Orchestrator) installGrantHold(issueID string, entry *BudgetExhaustedEntry) {
	if running, ok := o.state.Running[issueID]; ok {
		entry.Identifier = firstNonEmpty(entry.Identifier, running.Identifier)
	}
	if entry.Identifier == "" {
		if prior, ok := o.state.BudgetExhausted[issueID]; ok {
			entry.Identifier = prior.Identifier
		}
	}
	o.state.BudgetExhausted[issueID] = entry
	o.state.BudgetAnnounced[issueID] = BudgetAnnouncement{Reason: entry.Reason, At: entry.ExhaustedAt}
	o.metrics.IncBudgetExhaustions(entry.Reason)
}

func applyGrantFields(entry *BudgetExhaustedEntry, view storage.IssueGrantView) {
	entry.GrantedSessions = view.Sessions
	entry.SessionGrantPhrase = view.SessionPhrase()
}

// loadIssueGrants replaces the active-grant map. A failed read keeps the
// previous map and reports the error so the caller can avoid treating a
// missing grant as zero.
func (o *Orchestrator) loadIssueGrants(ctx context.Context) (map[string]storage.IssueGrantView, error) {
	views, err := o.store.ListActiveBudgetGrants(ctx)
	if err != nil {
		return o.state.IssueGrants, err
	}
	if views == nil {
		views = map[string]storage.IssueGrantView{}
	}
	o.state.IssueGrants = views
	return views, nil
}

// PopulateIssueGrants loads active grants into state.IssueGrants before the
// event loop starts. A nil or empty map leaves the state map empty.
func PopulateIssueGrants(state *State, views map[string]storage.IssueGrantView) {
	if state.IssueGrants == nil {
		state.IssueGrants = map[string]storage.IssueGrantView{}
	}
	for id, view := range views {
		if !view.Empty() {
			state.IssueGrants[id] = view
		}
	}
}
