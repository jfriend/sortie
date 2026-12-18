package storage

import "testing"

func TestSessionType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		reaction string
		job      string
		want     string
	}{
		{want: SessionTypeImplementation},
		{reaction: "review", want: SessionTypeReview},
		{reaction: "bot-review", want: SessionTypeReview},
		{reaction: "label-review", want: SessionTypeReview},
		{reaction: "ci", want: SessionTypeFix},
		{reaction: "merge-conflict", want: SessionTypeFix},
		{reaction: "pr-repair", want: SessionTypeFix},
		{reaction: "label-fix", want: SessionTypeFix},
		{reaction: "merge", want: ""},
		{reaction: "merge-completion", want: ""},
		{job: RefinementJobKind, want: ""},
		{reaction: "review", job: RefinementJobKind, want: ""},
		{reaction: "other", want: ""},
	}
	for _, tc := range cases {
		if got := SessionType(tc.reaction, tc.job); got != tc.want {
			t.Errorf("SessionType(%q, %q) = %q, want %q", tc.reaction, tc.job, got, tc.want)
		}
	}
}
