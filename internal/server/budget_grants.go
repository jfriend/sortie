package server

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/grantauth"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/sentence"
	"github.com/sortie-ai/sortie/internal/storage"
)

// budgetGrantNoteResponse is one active grant as the state payload names it.
type budgetGrantNoteResponse struct {
	ID         int64   `json:"id"`
	Amount     float64 `json:"amount"`
	ApprovedBy string  `json:"approved_by"`
	GrantedBy  string  `json:"granted_by"`
	Reason     string  `json:"reason"`
}

// budgetGrantResponse is one ledger row, including a revoked one.
type budgetGrantResponse struct {
	ID               int64      `json:"id"`
	IssueID          string     `json:"issue_id"`
	IssueIdentifier  string     `json:"issue_identifier"`
	Kind             string     `json:"kind"`
	Amount           float64    `json:"amount"`
	Reason           string     `json:"reason"`
	ApprovedBy       string     `json:"approved_by"`
	GrantedBy        string     `json:"granted_by"`
	CreatedAt        time.Time  `json:"created_at"`
	Source           string     `json:"source"`
	RevokedAt        *time.Time `json:"revoked_at"`
	RevokedBy        string     `json:"revoked_by,omitempty"`
	RevokeReason     string     `json:"revoke_reason,omitempty"`
	RevokeApprovedBy string     `json:"revoke_approved_by,omitempty"`
}

// budgetGrantListResponse is the body of GET /api/v1/budget-grants.
type budgetGrantListResponse struct {
	Grants []budgetGrantResponse `json:"grants"`
}

type budgetGrantCreateRequest struct {
	Issue      string   `json:"issue"`
	Sessions   *float64 `json:"sessions"`
	Reason     string   `json:"reason"`
	ApprovedBy string   `json:"approved_by"`
	Source     string   `json:"source"`
}

type budgetGrantRevokeRequest struct {
	Reason     string `json:"reason"`
	ApprovedBy string `json:"approved_by"`
}

func grantNotesOf(notes []storage.GrantNote) []budgetGrantNoteResponse {
	if len(notes) == 0 {
		return nil
	}
	out := make([]budgetGrantNoteResponse, len(notes))
	for i, note := range notes {
		out[i] = budgetGrantNoteResponse{ID: note.ID, Amount: note.Amount, ApprovedBy: note.ApprovedBy, GrantedBy: note.GrantedBy, Reason: note.Reason}
	}
	return out
}

// applyBudgetGrantFields fills the additive grant fields. A zero view leaves
// them unset, so the JSON omits them.
func applyBudgetGrantFields(baseSessions int, view storage.IssueGrantView) (
	grantedSessions, effectiveSessions *int,
	sessionGrants []budgetGrantNoteResponse,
	sessionText string,
) {
	if view.Sessions > 0 && baseSessions > 0 {
		granted := view.Sessions
		effective := storage.EffectiveSessions(baseSessions, granted)
		grantedSessions = &granted
		effectiveSessions = &effective
		sessionGrants = grantNotesOf(view.SessionNotes)
		sessionText = view.SessionPhrase()
	}
	return
}

func (row *runningEntryResponse) applyBudgetGrants(baseSessions int, view storage.IssueGrantView) {
	row.GrantedSessions, row.EffectiveSessions, row.SessionGrants, row.SessionGrantText =
		applyBudgetGrantFields(baseSessions, view)
}

func (row *budgetExhaustedResponse) applyBudgetGrants(baseSessions int, view storage.IssueGrantView) {
	row.GrantedSessions, row.EffectiveSessions, row.SessionGrants, row.SessionGrantText =
		applyBudgetGrantFields(baseSessions, view)
}

func (row *issueDetailResponse) applyBudgetGrants(baseSessions int, view storage.IssueGrantView) {
	row.GrantedSessions, row.EffectiveSessions, row.SessionGrants, row.SessionGrantText =
		applyBudgetGrantFields(baseSessions, view)
}

func spendOf(sessions int, tokens int64, cost float64, view storage.IssueGrantView) *sentence.Spend {
	return &sentence.Spend{
		Sessions:        sessions,
		Tokens:          tokens,
		CostUSD:         cost,
		GrantedSessions: view.Sessions,
	}
}

func snapshotSessionBudget(snap orchestrator.RuntimeSnapshotResult, labels []string) int {
	return config.AgentConfig{
		MaxSessions:        snap.MaxSessions,
		MaxSessionsByLabel: snap.MaxSessionsByLabel,
	}.SessionBudget(labels)
}

func detailSessionBudget(snap orchestrator.RuntimeSnapshotResult, detail *issueDetailResponse) int {
	if detail == nil {
		return snap.MaxSessions
	}
	labels := detail.Issue.Labels
	if labels == nil && detail.Running != nil {
		labels = detail.Running.IssueLabels
	}
	if labels == nil && detail.BudgetExhausted != nil {
		labels = detail.BudgetExhausted.IssueLabels
	}
	if labels == nil && detail.Retry != nil {
		labels = detail.Retry.IssueLabels
	}
	return snapshotSessionBudget(snap, labels)
}

func issueGrantView(snap orchestrator.RuntimeSnapshotResult, issueID string) storage.IssueGrantView {
	if snap.IssueGrants == nil {
		return storage.IssueGrantView{}
	}
	return snap.IssueGrants[issueID]
}

func toBudgetGrantResponse(grant storage.BudgetGrant) budgetGrantResponse {
	resp := budgetGrantResponse{
		ID:               grant.ID,
		IssueID:          grant.IssueID,
		IssueIdentifier:  grant.Identifier,
		Kind:             grant.Kind,
		Amount:           grant.Amount,
		Reason:           grant.Reason,
		ApprovedBy:       grant.ApprovedBy,
		GrantedBy:        grant.GrantedBy,
		CreatedAt:        grant.CreatedAt.UTC(),
		Source:           grant.Source,
		RevokedBy:        grant.RevokedBy,
		RevokeReason:     grant.RevokeReason,
		RevokeApprovedBy: grant.RevokeApprovedBy,
	}
	if grant.RevokedAt != nil {
		resp.RevokedAt = new(grant.RevokedAt.UTC())
	}
	return resp
}

func (s *Server) routeBudgetGrants(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleListBudgetGrants(w, r)
	case http.MethodPost:
		s.handleCreateBudgetGrant(w, r)
	default:
		s.methodNotAllowed(w, r, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) routeBudgetGrant(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		s.methodNotAllowed(w, r, http.MethodDelete)
		return
	}
	s.handleRevokeBudgetGrant(w, r)
}

func (s *Server) handleListBudgetGrants(w http.ResponseWriter, r *http.Request) {
	if s.listGrantsFn == nil {
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "grants_unavailable", "Sortie did not take the request")
		return
	}
	grants, err := s.listGrantsFn(r.Context(), r.URL.Query().Get("issue"))
	if err != nil {
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "grants_unavailable", "Sortie did not take the request")
		return
	}
	if grants == nil {
		grants = []storage.BudgetGrant{}
	}
	out := make([]budgetGrantResponse, len(grants))
	for i, grant := range grants {
		out[i] = toBudgetGrantResponse(grant)
	}
	writeJSON(w, s.logger, http.StatusOK, budgetGrantListResponse{Grants: out})
}

func (s *Server) handleCreateBudgetGrant(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.authorizeGrant(w, r)
	if !ok {
		return
	}
	if s.grantFn == nil {
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "grants_unavailable", "Sortie did not take the request; nothing changed")
		return
	}
	body, err := decodeGrantBody[budgetGrantCreateRequest](r)
	if err != nil {
		writeErrorJSON(w, s.logger, http.StatusBadRequest, "invalid_body", "the request body is not a budget grant")
		return
	}
	kind, amount, code, message := grantKindOf(body)
	if code != "" {
		writeErrorJSON(w, s.logger, http.StatusBadRequest, code, message)
		return
	}
	result := s.grantFn(r.Context(), orchestrator.GrantRequest{
		Issue:      body.Issue,
		Kind:       kind,
		Amount:     amount,
		Reason:     body.Reason,
		ApprovedBy: body.ApprovedBy,
		Source:     body.Source,
		Actor:      actor,
	})
	s.writeGrantResult(w, result, http.StatusCreated)
}

func (s *Server) handleRevokeBudgetGrant(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.authorizeGrant(w, r)
	if !ok {
		return
	}
	if s.revokeGrantFn == nil {
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "grants_unavailable", "Sortie did not take the request; nothing changed")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErrorJSON(w, s.logger, http.StatusNotFound, "grant_not_found", "no budget grant has that id")
		return
	}
	body, err := decodeGrantBody[budgetGrantRevokeRequest](r)
	if err != nil {
		writeErrorJSON(w, s.logger, http.StatusBadRequest, "invalid_body", "the request body is not a budget grant revocation")
		return
	}
	result := s.revokeGrantFn(r.Context(), orchestrator.RevokeRequest{ID: id, Reason: body.Reason, ApprovedBy: body.ApprovedBy, Actor: actor})
	s.writeGrantResult(w, result, http.StatusOK)
}

// authorizeGrant checks the client address and then the bearer. It writes
// the error response and returns false when the caller may not change a
// grant. A non-loopback client is refused before the bearer is read.
// Disabled, missing, and rejected are distinct so an operator can tell a
// daemon with no token from a request that forgot one.
func (s *Server) authorizeGrant(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.drainingFlag.Load() {
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "grants_unavailable", "Sortie is shutting down; nothing changed")
		return "", false
	}
	if !requestFromLoopback(r) {
		writeErrorJSON(w, s.logger, http.StatusForbidden, "grants_not_loopback", "this route accepts only a loopback client")
		return "", false
	}
	id, status := s.grantAuth.Authenticate(r.Header.Get("Authorization"))
	switch status {
	case grantauth.AuthOK:
		return id, true
	case grantauth.AuthDisabled:
		writeErrorJSON(w, s.logger, http.StatusForbidden, "grants_disabled", "this route is off until an admin token hash is configured")
		return "", false
	case grantauth.AuthMissing:
		writeErrorJSON(w, s.logger, http.StatusUnauthorized, "bearer_required", "this route requires Authorization: Bearer")
		return "", false
	default:
		writeErrorJSON(w, s.logger, http.StatusUnauthorized, "bearer_rejected", "the bearer token is not an admin grant token")
		return "", false
	}
}

func (s *Server) writeGrantResult(w http.ResponseWriter, result orchestrator.GrantResult, okStatus int) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.httpServer.WriteTimeout))
	switch result.Status {
	case orchestrator.GrantRecorded:
		writeJSON(w, s.logger, okStatus, toBudgetGrantResponse(result.Grant))
	case orchestrator.GrantRejected:
		writeErrorJSON(w, s.logger, http.StatusBadRequest, result.Code, result.Message)
	case orchestrator.GrantNotFound:
		writeErrorJSON(w, s.logger, http.StatusNotFound, result.Code, result.Message)
	case orchestrator.GrantRevoked:
		writeErrorJSON(w, s.logger, http.StatusConflict, result.Code, result.Message)
	case orchestrator.GrantDraining, orchestrator.GrantWithdrawn:
		writeErrorJSON(w, s.logger, http.StatusServiceUnavailable, "grants_unavailable", "Sortie did not take the request; nothing changed")
	default:
		code, message := result.Code, result.Message
		if code == "" {
			code = "grant_not_saved"
			message = "Sortie could not save the change; nothing changed"
		}
		writeErrorJSON(w, s.logger, http.StatusInternalServerError, code, message)
	}
}

func grantKindOf(body budgetGrantCreateRequest) (kind string, amount float64, code, message string) {
	if body.Sessions == nil {
		return "", 0, "invalid_kind", "set sessions"
	}
	return storage.BudgetGrantSessions, *body.Sessions, "", ""
}

// requestFromLoopback reports whether the connection that delivered r is a
// loopback address. It reads RemoteAddr only. A forwarded header cannot
// make a remote client look local, including when the daemon is bound to
// a non-loopback address.
func requestFromLoopback(r *http.Request) bool {
	host := r.RemoteAddr
	if split, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = split
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func decodeGrantBody[T any](r *http.Request) (T, error) {
	var body T
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return body, err
	}
	var extra struct{}
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return body, err
	}
	return body, nil
}
