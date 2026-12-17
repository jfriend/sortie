package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// BudgetGrantSessions is the only grant kind. A grant adds agent sessions
// on top of agent.max_sessions. It does not raise agent.max_cost_usd.
const BudgetGrantSessions = "sessions"

// Budget grant sources. The CLI sends cli; every other caller is api.
const (
	BudgetGrantSourceAPI = "api"
	BudgetGrantSourceCLI = "cli"
)

// ErrBudgetGrantNotFound is returned when a revoke names no row.
var ErrBudgetGrantNotFound = errors.New("budget grant not found")

// ErrBudgetGrantRevoked is returned when a revoke names a row that is
// already revoked. The row is left unchanged.
var ErrBudgetGrantRevoked = errors.New("budget grant already revoked")

// BudgetGrant is one append-only grant of extra sessions for an issue.
// A revoked row stays in the table. RevokedAt is set and the row is left
// out of the active sum. GrantedBy is the admin key id. ApprovedBy is the
// person who approved the grant. CreatedAt and RevokedAt are UTC.
type BudgetGrant struct {
	ID               int64
	IssueID          string
	Identifier       string
	Kind             string
	Amount           float64
	Reason           string
	ApprovedBy       string
	GrantedBy        string
	CreatedAt        time.Time
	Source           string
	RevokedAt        *time.Time
	RevokedBy        string
	RevokeReason     string
	RevokeApprovedBy string
}

// GrantNote is one active grant as the dashboard and the attention text
// name it: who approved it, why, and how many sessions.
type GrantNote struct {
	ID         int64
	Amount     float64
	ApprovedBy string
	GrantedBy  string
	Reason     string
}

// IssueGrantView is the active session grants of one issue. Sessions is
// the sum, as a whole number.
type IssueGrantView struct {
	Sessions     int
	SessionNotes []GrantNote
}

// Empty reports whether the view holds no active grant.
func (v IssueGrantView) Empty() bool {
	return v.Sessions == 0 && len(v.SessionNotes) == 0
}

// SessionPhrase is the parenthetical the session budget shows, empty when
// the issue has no active session grant. A single grant reads
// "approved by alice: reason".
func (v IssueGrantView) SessionPhrase() string {
	return grantPhrase(v.SessionNotes)
}

func grantPhrase(notes []GrantNote) string {
	if len(notes) == 0 {
		return ""
	}
	parts := make([]string, len(notes))
	for i, note := range notes {
		who := note.ApprovedBy
		if who == "" {
			who = note.GrantedBy
		}
		parts[i] = who + ": " + note.Reason
	}
	return "approved by " + strings.Join(parts, "; ")
}

// Add folds one active session grant into the view. An amount that is not
// a whole number is ignored: the table check rejects it, and a corrupt row
// must not raise the ceiling by a fraction of a session.
func (v *IssueGrantView) Add(kind string, note GrantNote) {
	if kind != BudgetGrantSessions {
		return
	}
	whole := int(note.Amount)
	if note.Amount != float64(whole) || whole < 1 {
		return
	}
	v.Sessions += whole
	v.SessionNotes = append(v.SessionNotes, note)
}

// EffectiveSessions is the session ceiling for one issue: the configured
// base plus the active session grants. A non-positive base means unlimited
// and stays unlimited. Grants never turn an unlimited budget into a finite
// one, and never lower a finite one. They never raise agent.max_cost_usd.
func EffectiveSessions(base, granted int) int {
	if base <= 0 {
		return 0
	}
	if granted < 0 {
		granted = 0
	}
	return base + granted
}

// GrantBounds is the most one session grant may add and the most active
// session grants of one issue may add together. Both are positive.
type GrantBounds struct {
	MaxSessionsPerGrant int
	MaxSessionsActive   int
}

// DefaultGrantBounds is the bound in force when the daemon sets none:
// 3 sessions per grant and 6 active per issue.
func DefaultGrantBounds() GrantBounds {
	return GrantBounds{
		MaxSessionsPerGrant: 3,
		MaxSessionsActive:   6,
	}
}

// Reject reports why amount may not be granted on top of active, or nil
// when it is inside the bounds. amount is a positive whole number of
// sessions; the caller has already checked that.
func (b GrantBounds) Reject(kind string, amount float64, active IssueGrantView) error {
	if kind != BudgetGrantSessions {
		return fmt.Errorf("unknown budget grant kind %q", kind)
	}
	n := int(amount)
	if n > b.MaxSessionsPerGrant {
		return fmt.Errorf("a session grant of %d exceeds the per-grant limit of %d", n, b.MaxSessionsPerGrant)
	}
	if active.Sessions+n > b.MaxSessionsActive {
		return fmt.Errorf("session grants for this issue would total %d, above the active limit of %d", active.Sessions+n, b.MaxSessionsActive)
	}
	return nil
}

// BudgetGrantStore is the append-only ledger of per-issue session grants.
// Revoke marks a row; it never deletes one.
type BudgetGrantStore interface {
	InsertBudgetGrant(ctx context.Context, grant BudgetGrant) (BudgetGrant, error)
	RevokeBudgetGrant(ctx context.Context, id int64, revokedBy, revokeReason, revokeApprovedBy string, at time.Time) (BudgetGrant, error)
	ListBudgetGrants(ctx context.Context, issue string) ([]BudgetGrant, error)
	ActiveIssueGrants(ctx context.Context, issueID string) (IssueGrantView, error)
	ListActiveBudgetGrants(ctx context.Context) (map[string]IssueGrantView, error)
	ResolveBudgetIssue(ctx context.Context, key string) (issueID, identifier string, ok bool, err error)
}
