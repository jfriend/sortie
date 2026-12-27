package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sortie-ai/sortie/internal/scm/scmcore"
)

// TestTickMemoSharesRawReviewsAndComments proves that within one tick
// memo scope the review and bot-review reads share a single paginated
// reviews fetch and a single comments fetch, while keeping their
// different filtering semantics.
func TestTickMemoSharesRawReviewsAndComments(t *testing.T) {
	t.Parallel()

	baseHandler := reviewsAndCommentsHandler(t, loadFixture(t, "reviews_bot.json"), loadFixture(t, "comments_bot_inline.json"))
	var reviewHits, commentHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/reviews"):
			reviewHits.Add(1)
		case strings.HasSuffix(r.URL.Path, "/comments"):
			commentHits.Add(1)
		}
		baseHandler(w, r)
	}))
	defer srv.Close()

	adapter := newTestSCMAdapter(t, srv.URL)
	ctx := scmcore.WithTickMemo(context.Background())

	human, err := adapter.FetchPendingReviews(ctx, 1, "owner", "repo")
	if err != nil {
		t.Fatalf("FetchPendingReviews: %v", err)
	}
	if len(human) != 0 {
		t.Errorf("FetchPendingReviews = %d comments, want 0 (bot review excluded)", len(human))
	}

	bot, err := adapter.FetchBotReviewComments(ctx, 1, "owner", "repo", nil)
	if err != nil {
		t.Fatalf("FetchBotReviewComments: %v", err)
	}
	if len(bot) == 0 {
		t.Fatal("FetchBotReviewComments = 0 comments, want the bot review's comments")
	}
	found := false
	for _, c := range bot {
		if c.Reviewer == "github-actions[bot]" {
			found = true
		}
	}
	if !found {
		t.Error("FetchBotReviewComments missing the bot review body comment")
	}

	if n := reviewHits.Load(); n != 1 {
		t.Errorf("reviews endpoint hits = %d, want 1", n)
	}
	if n := commentHits.Load(); n != 1 {
		t.Errorf("comments endpoint hits = %d, want 1", n)
	}

	// A fresh tick scope fetches again.
	if _, err := adapter.FetchBotReviewComments(context.Background(), 1, "owner", "repo", nil); err != nil {
		t.Fatalf("FetchBotReviewComments outside a tick: %v", err)
	}
	if n := reviewHits.Load(); n != 2 {
		t.Errorf("reviews endpoint hits after an unscoped call = %d, want 2", n)
	}
}
