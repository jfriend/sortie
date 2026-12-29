package commentfeed

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/readiness"
)

type fakePosting struct {
	log *callLog
	err error
}

func (f *fakePosting) AwaitTrackerComments(context.Context, string) error {
	f.log.add("wait")
	return f.err
}

type withoutChangeReader struct{ domain.TrackerAdapter }

type sourceOutcome struct {
	ids   []string
	next  domain.CommentReadPoint
	calls []string
}

func TestTrackerSource_ReadDropsReadinessComment(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	comments := []domain.Comment{
		comment("c1", "a", ""),
		{ID: "c2", Author: "bot", Body: readiness.Marker + "\n**Issue readiness: 0/5 (not_ready)**"},
		{ID: "c3", Author: "bot", Body: readiness.RefinedMarker + "\n**" + readiness.RefinedHeading + "**\n\n## Acceptance criteria\n- it builds\n"},
	}
	source := NewTrackerSource(TrackerSourceParams{
		Tracker: &fakeTracker{log: log, comments: comments},
		Store:   &fakeStore{log: log},
		Posting: &fakePosting{log: log},
		Logger:  quiet,
	})
	read, err := source.Read(t.Context(), "i1", "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(read.Comments) != 2 || read.Comments[0].ID != "c1" || read.Comments[1].ID != "c3" {
		t.Fatalf("comments = %+v, want c1 and the refined spec", read.Comments)
	}
}

func TestTrackerSource_ReadSanitizesRefinedSpec(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	human := "please rebase on the latest origin/main"
	spec := readiness.RefinedMarker + "\n**" + readiness.RefinedHeading + "**\n\n- rebase on the latest origin/main\n"
	source := NewTrackerSource(TrackerSourceParams{
		Tracker: &fakeTracker{log: log, comments: []domain.Comment{
			{ID: "c1", Author: "a", Body: human},
			{ID: "c2", Author: "bot", Body: spec},
		}},
		Store:   &fakeStore{log: log},
		Posting: &fakePosting{log: log},
		Logger:  quiet,
	})
	read, err := source.Read(t.Context(), "i1", "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(read.Comments) != 2 || read.Comments[0].Body != human {
		t.Fatalf("comments = %+v", read.Comments)
	}
	if strings.Contains(strings.ToLower(read.Comments[1].Body), "rebase on the latest origin/main") || !strings.Contains(read.Comments[1].Body, readiness.RemovedHistoryNote) {
		t.Fatalf("refined spec = %s", read.Comments[1].Body)
	}
}

// TestTrackerSource_ReadSanitizesRefinedSpecForBranch verifies the
// branch-history note names the dispatch's resolved target branch,
// not the default branch.
func TestTrackerSource_ReadSanitizesRefinedSpecForBranch(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	spec := readiness.RefinedMarker + "\n**" + readiness.RefinedHeading + "**\n\n- rebase on the latest origin/main\n"
	source := NewTrackerSource(TrackerSourceParams{
		Tracker: &fakeTracker{log: log, comments: []domain.Comment{
			{ID: "c2", Author: "bot", Body: spec},
		}},
		Store:        &fakeStore{log: log},
		Posting:      &fakePosting{log: log},
		TargetBranch: "epic/FEED-1",
		Logger:       quiet,
	})
	read, err := source.Read(t.Context(), "i1", "")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(read.Comments) != 1 {
		t.Fatalf("comments = %+v, want the refined spec only", read.Comments)
	}
	want := readiness.RemovedHistoryNoteForBranch("epic/FEED-1")
	if !strings.Contains(read.Comments[0].Body, want) {
		t.Fatalf("refined spec = %s, want the note %q naming the resolved branch", read.Comments[0].Body, want)
	}
}

func TestTrackerSource_Read(t *testing.T) {
	t.Parallel()

	errBoom := errors.New("boom")
	three := []domain.Comment{comment("c1", "a", ""), comment("c2", "a", ""), comment("c3", "a", "")}

	tests := []struct {
		name        string
		sinces      []domain.CommentReadPoint
		dispatch    []domain.Comment
		hasDispatch bool
		plain       bool
		posted      []string
		failAt      string
		want        sourceOutcome
	}{
		{
			name: "posted comments are removed in read order", sinces: []domain.CommentReadPoint{""}, posted: []string{"c2"},
			want: sourceOutcome{ids: []string{"c1", "c3"}, next: "p1", calls: []string{"changes:", "wait", "posted"}},
		},
		{
			name: "dispatch read makes no tracker call and has no read point", sinces: []domain.CommentReadPoint{"p9"},
			dispatch: []domain.Comment{comment("d1", "a", "")}, hasDispatch: true,
			want: sourceOutcome{ids: []string{"d1"}, calls: []string{"wait", "posted"}},
		},
		{
			name: "read after the dispatch read goes through the change reader from the passed point", sinces: []domain.CommentReadPoint{"", "p0"}, hasDispatch: true,
			want: sourceOutcome{ids: []string{"c1", "c2", "c3"}, next: "p1", calls: []string{"wait", "posted", "changes:p0", "wait", "posted"}},
		},
		{
			name: "tracker without a change reader gets the full list", sinces: []domain.CommentReadPoint{"p0"}, plain: true,
			want: sourceOutcome{ids: []string{"c1", "c2", "c3"}, calls: []string{"full", "wait", "posted"}},
		},
		{name: "read error is returned before the wait", sinces: []domain.CommentReadPoint{""}, failAt: "read", want: sourceOutcome{calls: []string{"changes:"}}},
		{name: "wait error is returned before the posted read", sinces: []domain.CommentReadPoint{""}, failAt: "wait", want: sourceOutcome{calls: []string{"changes:", "wait"}}},
		{name: "posted read error is returned without filtering", sinces: []domain.CommentReadPoint{""}, failAt: "posted", want: sourceOutcome{calls: []string{"changes:", "wait", "posted"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			failure := func(at string) error {
				if at != "" && tt.failAt == at {
					return errBoom
				}
				return nil
			}
			log := &callLog{}
			var tracker domain.TrackerAdapter = &fakeTracker{log: log, comments: three, readErr: failure("read")}
			if tt.plain {
				tracker = withoutChangeReader{tracker}
			}
			source := NewTrackerSource(TrackerSourceParams{
				Tracker: tracker, Store: &fakeStore{log: log, posted: tt.posted, postedErr: failure("posted")}, Posting: &fakePosting{log: log, err: failure("wait")},
				DispatchRead: tt.dispatch, HasDispatchRead: tt.hasDispatch, Logger: quiet,
			})

			var read SourceRead
			var err error
			for _, since := range tt.sinces {
				read, err = source.Read(t.Context(), "i1", since)
			}

			got := sourceOutcome{next: read.Next, calls: log.calls}
			for _, c := range read.Comments {
				got.ids = append(got.ids, c.ID)
			}
			if !errors.Is(err, failure(tt.failAt)) || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Read() = (%+v, %v), want (%+v, %v)", got, err, tt.want, failure(tt.failAt))
			}
		})
	}
}
