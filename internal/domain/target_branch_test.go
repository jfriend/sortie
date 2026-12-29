package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestParseTargetBranch(t *testing.T) {
	tests := []struct {
		name        string
		description string
		want        string
		wantOK      bool
		wantErr     error
	}{
		{name: "plain", description: "Work.\n\nTarget branch: epic/PROJ-1\n", want: "epic/PROJ-1", wantOK: true},
		{name: "base label", description: "Base branch: release/2.0", want: "release/2.0", wantOK: true},
		{name: "case insensitive", description: "TARGET BRANCH: epic/x", want: "epic/x", wantOK: true},
		{name: "bullet", description: "- Target branch: epic/x", want: "epic/x", wantOK: true},
		{name: "star bullet", description: "* target branch: epic/x", want: "epic/x", wantOK: true},
		{name: "numbered", description: "1. Target branch: epic/x", want: "epic/x", wantOK: true},
		{name: "bold label colon inside", description: "**Target branch:** epic/x", want: "epic/x", wantOK: true},
		{name: "bold label colon outside", description: "**Target branch**: epic/x", want: "epic/x", wantOK: true},
		{name: "backticks", description: "Target branch: `epic/x`", want: "epic/x", wantOK: true},
		{name: "bold value", description: "Target branch: **epic/x**", want: "epic/x", wantOK: true},
		{name: "origin prefix stripped", description: "Target branch: origin/epic/x", want: "epic/x", wantOK: true},
		{name: "refs heads stripped", description: "Target branch: refs/heads/epic/x", want: "epic/x", wantOK: true},
		{name: "repeated identical", description: "Target branch: epic/x\nmore\nTarget branch: epic/x\n", want: "epic/x", wantOK: true},
		{name: "repeated identical after strip", description: "Target branch: origin/epic/x\nTarget branch: epic/x", want: "epic/x", wantOK: true},
		{name: "distinct ambiguous", description: "Target branch: epic/a\nBase branch: epic/b", wantErr: ErrTargetBranchAmbiguous},
		{name: "none", description: "No declaration here.\nTargets main eventually.", wantOK: false},
		{name: "empty body", description: "", wantOK: false},
		{name: "fenced ignored", description: "```\nTarget branch: epic/x\n```\nbody", wantOK: false},
		{name: "tilde fenced ignored", description: "~~~\nTarget branch: epic/x\n~~~\nbody", wantOK: false},
		{name: "quoted ignored", description: "> Target branch: epic/x\nbody", wantOK: false},
		{name: "trailing tokens malformed", description: "Target branch: epic/x please", wantErr: ErrTargetBranchInvalid},
		{name: "empty value malformed", description: "Target branch:", wantErr: ErrTargetBranchInvalid},
		{name: "blank value malformed", description: "Target branch:   ", wantErr: ErrTargetBranchInvalid},
		{name: "double space after colon malformed", description: "Target branch:  epic/x", wantErr: ErrTargetBranchInvalid},
		{name: "tab after colon malformed", description: "Target branch:\tepic/x", wantErr: ErrTargetBranchInvalid},
		{name: "nbsp after colon malformed", description: "Target branch:\u00a0epic/x", wantErr: ErrTargetBranchInvalid},
		{name: "bom prefix malformed", description: "\ufeffTarget branch: epic/x", wantErr: ErrTargetBranchInvalid},
		{name: "tab in label malformed", description: "Target\tbranch: epic/x", wantErr: ErrTargetBranchInvalid},
		{name: "double space in label malformed", description: "Target  branch: epic/x", wantErr: ErrTargetBranchInvalid},
		{name: "trailing space malformed", description: "Target branch: epic/x ", wantErr: ErrTargetBranchInvalid},
		{name: "four backtick fence not closed by three", description: "````\nTarget branch: epic/x\n```\nTarget branch: epic/y\n````\nTarget branch: epic/z", want: "epic/z", wantOK: true},
		{name: "closing fence with info string does not close", description: "```\nTarget branch: epic/x\n```go\nTarget branch: epic/y\n```", wantOK: false},
		{name: "longer closing fence closes", description: "```\nTarget branch: epic/x\n````\nTarget branch: epic/y", want: "epic/y", wantOK: true},
		{name: "unclosed fence runs to end", description: "body\n```\nTarget branch: epic/x", wantOK: false},
		{name: "tilde fence not closed by backticks", description: "~~~\nTarget branch: epic/x\n```\nTarget branch: epic/y\n~~~\nTarget branch: epic/z", want: "epic/z", wantOK: true},
		{name: "html comment ignored", description: "<!--\nTarget branch: epic/x\n-->\nbody", wantOK: false},
		{name: "inline html comment ignored", description: "<!-- Target branch: epic/x -->", wantOK: false},
		{name: "malformed inside html comment ignored", description: "<!-- Target branch: -->", wantOK: false},
		{name: "declaration followed by html comment", description: "Target branch: epic/x <!-- note -->", want: "epic/x", wantOK: true},
		{name: "indented declaration", description: "  Target branch: epic/x", want: "epic/x", wantOK: true},
		{name: "crlf", description: "body\r\nTarget branch: epic/x\r\n", want: "epic/x", wantOK: true},
		{name: "in prose not line anchored", description: "Please set Target branch: epic/x for this", wantOK: false},
		{name: "own work branch invalid", description: "Target branch: sortie/PROJ-1", wantErr: ErrTargetBranchInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := ParseTargetBranch(tt.description, "PROJ-1")
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if ok {
					t.Errorf("ok = true, want false on error")
				}
				if err != nil && strings.Contains(err.Error(), "epic") {
					t.Errorf("err %q carries the declared value", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if ok != tt.wantOK || got != tt.want {
				t.Errorf("got (%q, %v), want (%q, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestValidateTargetBranchInjectionCorpus(t *testing.T) {
	invalid := []string{
		"",
		"epic/x; rm -rf /",
		"epic/x;id",
		"$(id)",
		"`id`",
		"epic/x\nmain",
		"epic/x main",
		"-rf",
		"--upload-pack=touch",
		"epic/../main",
		"a..b",
		"a//b",
		"a/.b",
		"a/",
		"a.",
		"a.lock",
		"a/b.lock",
		".hidden",
		"a b",
		"a\tb",
		"a:b",
		"a?b",
		"a*b",
		"a[b",
		"a\\b",
		"a~b",
		"a^b",
		"HEAD",
		"sortie/PROJ-1",
		"épic/x",
		strings.Repeat("a", 256),
	}
	for _, value := range invalid {
		if err := ValidateTargetBranch(value, "PROJ-1"); !errors.Is(err, ErrTargetBranchInvalid) {
			t.Errorf("ValidateTargetBranch(%q) err = %v, want ErrTargetBranchInvalid", value, err)
		} else if strings.Contains(err.Error(), value) && value != "" {
			t.Errorf("err for %q carries the value", value)
		}
	}
	valid := []string{"main", "epic/PROJ-1", "release/2.0", "a", "feature/x.y-z_1", strings.Repeat("a", 255)}
	for _, value := range valid {
		if err := ValidateTargetBranch(value, "PROJ-1"); err != nil {
			t.Errorf("ValidateTargetBranch(%q) err = %v, want nil", value, err)
		}
	}
}

func TestParseTargetBranchInvalidNeverFallsBack(t *testing.T) {
	_, ok, err := ParseTargetBranch("Target branch: epic/x;id", "PROJ-1")
	if ok {
		t.Fatal("ok = true, want false")
	}
	if !errors.Is(err, ErrTargetBranchInvalid) {
		t.Fatalf("err = %v, want ErrTargetBranchInvalid", err)
	}
}

func TestEffectiveTargetBranch(t *testing.T) {
	issue := Issue{Identifier: "PROJ-1", Description: "Target branch: epic/PROJ-1"}
	if got, err := EffectiveTargetBranch(issue, "main", false); err != nil || got != "main" {
		t.Errorf("feature off: got (%q, %v), want (main, nil)", got, err)
	}
	if got, err := EffectiveTargetBranch(issue, "main", true); err != nil || got != "epic/PROJ-1" {
		t.Errorf("declared: got (%q, %v), want (epic/PROJ-1, nil)", got, err)
	}
	undeclared := Issue{Identifier: "PROJ-1", Description: "body"}
	if got, err := EffectiveTargetBranch(undeclared, "develop", true); err != nil || got != "develop" {
		t.Errorf("undeclared falls back to configured: got (%q, %v)", got, err)
	}
	if got, err := EffectiveTargetBranch(undeclared, "", true); err != nil || got != DefaultTargetBranch {
		t.Errorf("undeclared falls back to default: got (%q, %v)", got, err)
	}
	bad := Issue{Identifier: "PROJ-1", Description: "Target branch: epic/a\nTarget branch: epic/b"}
	if _, err := EffectiveTargetBranch(bad, "main", true); !errors.Is(err, ErrTargetBranchAmbiguous) {
		t.Errorf("ambiguous err = %v, want ErrTargetBranchAmbiguous", err)
	}
	if kind := TargetBranchErrorKind(ErrTargetBranchAmbiguous); kind != "ambiguous" {
		t.Errorf("kind = %q, want ambiguous", kind)
	}
	if kind := TargetBranchErrorKind(ErrTargetBranchInvalid); kind != "invalid" {
		t.Errorf("kind = %q, want invalid", kind)
	}
}

// TestParseTargetBranchSpaceBeforeColonAndCommentMarkerInFence covers
// two fail-closed edges: a space before the colon is malformed, and an
// unterminated HTML comment inside a fence does not hide a later real
// declaration.
func TestParseTargetBranchSpaceBeforeColonAndCommentMarkerInFence(t *testing.T) {
	t.Parallel()
	for _, desc := range []string{
		"Target branch : epic/x\n",
		"Target branch\t: epic/x\n",
		"body\n\nBase branch : epic/x\n",
	} {
		if _, _, err := ParseTargetBranch(desc, "PROJ-1"); !errors.Is(err, ErrTargetBranchInvalid) {
			t.Errorf("ParseTargetBranch(%q) err = %v, want ErrTargetBranchInvalid", desc, err)
		}
	}

	desc := "```text\n<!--\n```\nTarget branch: epic/REAL-1\n"
	got, ok, err := ParseTargetBranch(desc, "PROJ-1")
	if err != nil || !ok || got != "epic/REAL-1" {
		t.Errorf("comment marker inside fence hid a later declaration: got (%q, %v, %v), want (epic/REAL-1, true, nil)", got, ok, err)
	}
}
