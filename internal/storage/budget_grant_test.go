package storage

import "testing"

func TestEffectiveLimit(t *testing.T) {
	t.Parallel()

	if got := EffectiveSessions(5, 0); got != 5 {
		t.Errorf("EffectiveSessions(5, 0) = %d, want 5", got)
	}
	if got := EffectiveSessions(5, 2); got != 7 {
		t.Errorf("EffectiveSessions(5, 2) = %d, want 7", got)
	}
	if got := EffectiveSessions(0, 4); got != 0 {
		t.Errorf("EffectiveSessions(0, 4) = %d, want 0 (unlimited stays unlimited)", got)
	}
}

func TestGrantBoundsReject(t *testing.T) {
	t.Parallel()

	bounds := DefaultGrantBounds()
	if err := bounds.Reject(BudgetGrantSessions, 3, IssueGrantView{}); err != nil {
		t.Errorf("a grant of 3 sessions: %v, want nil", err)
	}
	if err := bounds.Reject(BudgetGrantSessions, 4, IssueGrantView{}); err == nil {
		t.Error("a grant of 4 sessions was accepted, want it over the per-grant bound")
	}
	if err := bounds.Reject(BudgetGrantSessions, 2, IssueGrantView{Sessions: 5}); err == nil {
		t.Error("a grant that would total 7 sessions was accepted, want it over the active bound")
	}
	if err := bounds.Reject("cost_usd", 1, IssueGrantView{}); err == nil {
		t.Error("a cost grant was accepted, want it rejected")
	}
}

func TestIssueGrantPhrase(t *testing.T) {
	t.Parallel()

	var view IssueGrantView
	view.Add(BudgetGrantSessions, GrantNote{ID: 1, Amount: 2, ApprovedBy: "alice", GrantedBy: "supervisor", Reason: "one more pass"})
	if got, want := view.SessionPhrase(), "approved by alice: one more pass"; got != want {
		t.Errorf("SessionPhrase() = %q, want %q", got, want)
	}
	view.Add(BudgetGrantSessions, GrantNote{ID: 2, Amount: 1, ApprovedBy: "ada", GrantedBy: "supervisor", Reason: "follow-up"})
	if got, want := view.Sessions, 3; got != want {
		t.Errorf("Sessions = %d, want %d", got, want)
	}
	if got, want := view.SessionPhrase(), "approved by alice: one more pass; ada: follow-up"; got != want {
		t.Errorf("SessionPhrase() = %q, want %q", got, want)
	}
}
