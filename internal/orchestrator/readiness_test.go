package orchestrator

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/readiness"
	"github.com/sortie-ai/sortie/internal/waittest"
)

type readinessTracker struct {
	mu       sync.Mutex
	comments []domain.Comment
	fetches  int
	creates  int
	updates  int
	nextID   int

	block          chan struct{}
	entered        chan struct{}
	commentErr     error
	panicOnComment bool
}

func (r *readinessTracker) FetchIssueComments(context.Context, string) ([]domain.Comment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fetches++
	out := make([]domain.Comment, len(r.comments))
	copy(out, r.comments)
	return out, nil
}

func (r *readinessTracker) CommentIssue(_ context.Context, _ string, text string) (string, error) {
	if r.entered != nil {
		select {
		case <-r.entered:
		default:
			close(r.entered)
		}
	}
	if r.block != nil {
		<-r.block
	}
	if r.panicOnComment {
		panic("comment panicked")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.creates++
	if r.commentErr != nil {
		return "", r.commentErr
	}
	r.nextID++
	id := "c" + strings.Repeat("0", 0) + itoa(r.nextID)
	r.comments = append(r.comments, domain.Comment{ID: id, Body: text})
	return id, nil
}

func (r *readinessTracker) UpdateComment(_ context.Context, commentID, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates++
	for i := range r.comments {
		if r.comments[i].ID == commentID {
			r.comments[i].Body = text
			return nil
		}
	}
	return &domain.TrackerError{Kind: domain.ErrTrackerNotFound, Message: "missing"}
}

func (r *readinessTracker) snapshot() (fetches, creates, updates int, comments []domain.Comment) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]domain.Comment, len(r.comments))
	copy(out, r.comments)
	return r.fetches, r.creates, r.updates, out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [16]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func readyDomainIssue() domain.Issue {
	in := readyIssueInput()
	return domain.Issue{ID: "iss-ready", Identifier: "RDY-1", Title: in.Title, Description: in.Body, Labels: in.Labels}
}

func readyIssueInput() readiness.Input {
	return readiness.Input{
		Title: "Edit the readiness comment in place",
		Body: "## Acceptance criteria\n\n" +
			"- [ ] A later dispatch edits the existing readiness comment instead of posting another.\n" +
			"- [ ] Dispatch still starts when the comment call fails.\n\n" +
			"## Files\n\n" +
			"Change `internal/readiness/score.go` and `internal/orchestrator/readiness.go`.\n\n" +
			"## Test plan\n\n" +
			"Run `go test ./internal/readiness/`.\n",
		Labels: []string{"area:orchestrator"},
	}
}

func TestReadinessCommentIdempotent(t *testing.T) {
	t.Parallel()

	tracker := &readinessTracker{}
	cache := newReadinessCache()
	cfg := config.DefaultReadinessConfig()
	var wg sync.WaitGroup
	log := slog.New(slog.NewTextHandler(&lockedBuf{}, nil))
	metrics := &spyMetrics{}

	note := func(issue domain.Issue) {
		noteIssueReadiness(context.Background(), readinessNote{
			Issue:   issue,
			Config:  cfg,
			Tracker: tracker,
			Logger:  log,
			Metrics: metrics,
			WG:      &wg,
			Posted:  cache,
		})
		wg.Wait()
	}

	issue := readyDomainIssue()
	note(issue)
	fetches, creates, updates, comments := tracker.snapshot()
	if fetches != 1 || creates != 1 || updates != 0 || len(comments) != 1 {
		t.Fatalf("first post fetches=%d creates=%d updates=%d comments=%d, want 1/1/0/1", fetches, creates, updates, len(comments))
	}
	if !strings.Contains(comments[0].Body, readiness.Marker) {
		t.Fatalf("comment missing marker:\n%s", comments[0].Body)
	}

	note(issue)
	fetches, creates, updates, _ = tracker.snapshot()
	if fetches != 1 || creates != 1 || updates != 0 {
		t.Fatalf("unchanged rescore fetches=%d creates=%d updates=%d, want 1/1/0", fetches, creates, updates)
	}

	issue.Description = "Please rewrite the whole service and also the docs and also the dashboard. This is an epic. TBD?"
	note(issue)
	fetches, creates, updates, comments = tracker.snapshot()
	if fetches != 2 || creates != 1 || updates != 1 || len(comments) != 1 {
		t.Fatalf("changed rescore fetches=%d creates=%d updates=%d comments=%d, want 2/1/1/1", fetches, creates, updates, len(comments))
	}

	restarted := newReadinessCache()
	noteIssueReadiness(context.Background(), readinessNote{
		Issue:   domain.Issue{ID: issue.ID, Identifier: issue.Identifier, Title: issue.Title, Description: issue.Description},
		Config:  cfg,
		Tracker: tracker,
		Logger:  log,
		Metrics: metrics,
		WG:      &wg,
		Posted:  restarted,
	})
	wg.Wait()
	fetches, creates, updates, comments = tracker.snapshot()
	if fetches != 3 || creates != 1 || updates != 1 || len(comments) != 1 {
		t.Fatalf("restart fetches=%d creates=%d updates=%d comments=%d, want 3/1/1/1", fetches, creates, updates, len(comments))
	}

	loaded := issue
	loaded.Comments = comments
	empty := newReadinessCache()
	noteIssueReadiness(context.Background(), readinessNote{
		Issue:   loaded,
		Config:  cfg,
		Tracker: tracker,
		Logger:  log,
		Metrics: metrics,
		WG:      &wg,
		Posted:  empty,
	})
	wg.Wait()
	fetches, creates, updates, _ = tracker.snapshot()
	if fetches != 3 || creates != 1 || updates != 1 {
		t.Fatalf("loaded comments fetches=%d creates=%d updates=%d, want 3/1/1", fetches, creates, updates)
	}

	if got := len(metrics.issueReadiness); got != 5 {
		t.Errorf("readiness metrics = %d, want 5", got)
	}
}

func TestReadinessCommentDisabled(t *testing.T) {
	t.Parallel()

	tracker := &readinessTracker{}
	metrics := &spyMetrics{}
	var buf lockedBuf
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := config.DefaultReadinessConfig()
	cfg.Comment = false
	noteIssueReadiness(context.Background(), readinessNote{
		Issue:   readyDomainIssue(),
		Config:  cfg,
		Tracker: tracker,
		Logger:  log,
		Metrics: metrics,
		Posted:  newReadinessCache(),
	})
	if _, creates, _, _ := tracker.snapshot(); creates != 0 {
		t.Fatalf("creates = %d, want 0 when comments are off", creates)
	}
	if len(metrics.issueReadiness) != 1 || metrics.issueReadiness[0] != "ready" {
		t.Errorf("metrics = %v, want [ready]", metrics.issueReadiness)
	}
	if !strings.Contains(buf.String(), "issue readiness") {
		t.Errorf("log missing the score: %s", buf.String())
	}
}

type errScorer struct{}

func (errScorer) Score(context.Context, readiness.Input, readiness.Settings) (readiness.Report, error) {
	return readiness.Report{}, errReadinessScore
}

type panicScorer struct{}

func (panicScorer) Score(context.Context, readiness.Input, readiness.Settings) (readiness.Report, error) {
	panic("scorer panicked")
}

var errReadinessScore = readinessTrackerError("score failed")

func TestReadinessNeverBlocksDispatch(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultReadinessConfig()

	t.Run("scoring panic", func(t *testing.T) {
		t.Parallel()
		var buf lockedBuf
		log := slog.New(slog.NewTextHandler(&buf, nil))
		noteIssueReadiness(context.Background(), readinessNote{
			Issue:   domain.Issue{ID: "p"},
			Config:  cfg,
			Logger:  log,
			Scorer:  panicScorer{},
			Metrics: &spyMetrics{},
		})
		dispatched := make(chan struct{})
		close(dispatched)
		waittest.Receive(t, dispatched, "dispatch after a panicking readiness check")
		if !strings.Contains(buf.String(), "issue readiness check panicked") {
			t.Fatalf("log = %s, want the panic warning", buf.String())
		}
	})

	t.Run("scoring error", func(t *testing.T) {
		t.Parallel()
		var buf lockedBuf
		log := slog.New(slog.NewTextHandler(&buf, nil))
		metrics := &spyMetrics{}
		noteIssueReadiness(context.Background(), readinessNote{
			Issue:   domain.Issue{ID: "e"},
			Config:  cfg,
			Logger:  log,
			Scorer:  errScorer{},
			Metrics: metrics,
		})
		dispatched := make(chan struct{})
		close(dispatched)
		waittest.Receive(t, dispatched, "dispatch after a failing readiness check")
		if !strings.Contains(buf.String(), "issue readiness check failed") {
			t.Fatalf("log = %s, want the failure warning", buf.String())
		}
		if len(metrics.issueReadiness) != 0 {
			t.Errorf("metrics = %v, want none when scoring fails", metrics.issueReadiness)
		}
	})

	t.Run("comment error", func(t *testing.T) {
		t.Parallel()
		var buf lockedBuf
		log := slog.New(slog.NewTextHandler(&buf, nil))
		tracker := &readinessTracker{commentErr: errReadinessScore}
		var wg sync.WaitGroup
		noteIssueReadiness(context.Background(), readinessNote{
			Issue:   readyDomainIssue(),
			Config:  cfg,
			Tracker: tracker,
			Logger:  log,
			Metrics: &spyMetrics{},
			WG:      &wg,
			Posted:  newReadinessCache(),
		})
		dispatched := make(chan struct{})
		close(dispatched)
		waittest.Receive(t, dispatched, "dispatch after a readiness comment error")
		wg.Wait()
		if !strings.Contains(buf.String(), "issue readiness comment failed") {
			t.Fatalf("log = %s, want the comment warning", buf.String())
		}
	})

	t.Run("comment panic", func(t *testing.T) {
		t.Parallel()
		var buf lockedBuf
		log := slog.New(slog.NewTextHandler(&buf, nil))
		tracker := &readinessTracker{panicOnComment: true}
		var wg sync.WaitGroup
		noteIssueReadiness(context.Background(), readinessNote{
			Issue:   readyDomainIssue(),
			Config:  cfg,
			Tracker: tracker,
			Logger:  log,
			Metrics: &spyMetrics{},
			WG:      &wg,
			Posted:  newReadinessCache(),
		})
		dispatched := make(chan struct{})
		close(dispatched)
		waittest.Receive(t, dispatched, "dispatch after a panicking readiness comment")
		wg.Wait()
		if !strings.Contains(buf.String(), "issue readiness comment panicked") {
			t.Fatalf("log = %s, want the comment panic warning", buf.String())
		}
	})

	t.Run("blocked comment does not delay the return", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		tracker := &readinessTracker{block: release, entered: make(chan struct{})}
		var wg sync.WaitGroup
		returned := make(chan struct{})
		go func() {
			noteIssueReadiness(context.Background(), readinessNote{
				Issue:   readyDomainIssue(),
				Config:  cfg,
				Tracker: tracker,
				Logger:  discardLogger(),
				Metrics: &spyMetrics{},
				WG:      &wg,
				Posted:  newReadinessCache(),
			})
			close(returned)
		}()
		waittest.Receive(t, tracker.entered, "readiness comment call")
		waittest.Receive(t, returned, "noteIssueReadiness return while the comment call is blocked")
		close(release)
		wg.Wait()
	})
}
