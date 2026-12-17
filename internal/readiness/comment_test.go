package readiness

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestRenderCommentGolden(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   Input
		file string
	}{
		{name: "ready", in: readyIssue(), file: "testdata/comment_ready.md"},
		{name: "weak", in: weakIssue(), file: "testdata/comment_weak.md"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			report, err := (Heuristic{}).Score(context.Background(), tt.in, DefaultSettings())
			if err != nil {
				t.Fatalf("Score: %v", err)
			}
			got := RenderComment(report)
			want, err := os.ReadFile(tt.file)
			if err != nil {
				t.Fatalf("read golden: %v\n--- got ---\n%s", err, got)
			}
			if got != string(want) {
				t.Errorf("comment mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
			}
			if !strings.HasPrefix(got, Marker) {
				t.Errorf("comment does not start with the marker")
			}
			if !strings.Contains(got, "Report only. This score does not block, delay, label, park, or change dispatch.") {
				t.Errorf("comment does not state that it is report-only")
			}
			if !strings.Contains(got, "### What would make this ready") {
				t.Errorf("comment has no follow-up list")
			}
		})
	}
}

func TestRenderCommentStable(t *testing.T) {
	t.Parallel()

	report, err := (Heuristic{}).Score(context.Background(), readyIssue(), DefaultSettings())
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	first := RenderComment(report)
	second := RenderComment(report)
	if first != second {
		t.Fatal("RenderComment is not stable")
	}
}
