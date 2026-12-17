package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/storage"
)

func TestPRRepairRounds_CountPersistsAndEscalatesOnce(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	migrateOrFatal(t, s)
	ctx := context.Background()
	at := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)

	if _, found, err := s.GetPRRepairRecord(ctx, "example", "repo", 42); err != nil || found {
		t.Fatalf("empty store: found=%v err=%v", found, err)
	}
	for i, head := range []string{"aaa", "bbb"} {
		rec, err := s.RecordPRRepairRound(ctx, storage.PRRepairRecord{
			Owner: "example", Repo: "repo", PRNumber: 42, IssueID: "101", Identifier: "101",
			LastTrigger: "merge_conflict", Fingerprint: "conflict:" + head, HeadSHA: head, DispatchedAt: at.Add(time.Duration(i) * time.Hour),
		})
		if err != nil {
			t.Fatalf("RecordPRRepairRound: %v", err)
		}
		if rec.Rounds != i+1 || rec.HeadSHA != head {
			t.Fatalf("round %d: record %+v", i+1, rec)
		}
	}
	rec, found, err := s.GetPRRepairRecord(ctx, "example", "repo", 42)
	if err != nil || !found || rec.Rounds != 2 || rec.Fingerprint != "conflict:bbb" || !rec.DispatchedAt.Equal(at.Add(time.Hour)) || rec.Escalated() {
		t.Fatalf("record = %+v found=%v err=%v", rec, found, err)
	}

	esc := storage.PRRepairRecord{Owner: "example", Repo: "repo", PRNumber: 42, IssueID: "101", Identifier: "101",
		EscalatedAt: at.Add(2 * time.Hour), EscalationReason: "still conflicting"}
	newly, err := s.MarkPRRepairEscalated(ctx, esc)
	if err != nil || !newly {
		t.Fatalf("first escalation: newly=%v err=%v", newly, err)
	}
	esc.EscalationReason = "again"
	if newly, err = s.MarkPRRepairEscalated(ctx, esc); err != nil || newly {
		t.Fatalf("second escalation: newly=%v err=%v, want no change", newly, err)
	}
	if err := s.MarkPRRepairEscalationApplied(ctx, "example", "repo", 42, true, false); err != nil {
		t.Fatal(err)
	}
	rec, _, _ = s.GetPRRepairRecord(ctx, "example", "repo", 42)
	if !rec.Escalated() || rec.EscalationReason != "still conflicting" || !rec.LabelApplied || rec.CommentPosted || rec.Rounds != 2 {
		t.Fatalf("escalated record = %+v", rec)
	}

	// An escalation with no round dispatched creates the record.
	if newly, err := s.MarkPRRepairEscalated(ctx, storage.PRRepairRecord{Owner: "example", Repo: "repo", PRNumber: 9, IssueID: "9", Identifier: "9", EscalationReason: "x"}); err != nil || !newly {
		t.Fatalf("escalation without rounds: newly=%v err=%v", newly, err)
	}
}
