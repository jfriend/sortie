package prompt

import "testing"

func TestTemplateUsesBlockedBy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want bool
	}{
		// Direct references.
		{name: "field chain", body: `{{ .issue.blocked_by }}`, want: true},
		{name: "dollar field chain", body: `{{ $.issue.blocked_by }}`, want: true},
		{name: "range over blockers", body: `{{ range .issue.blocked_by }}{{ .identifier }}{{ end }}`, want: true},
		{name: "if over blockers", body: `{{ if .issue.blocked_by }}yes{{ end }}`, want: true},
		{name: "other issue field", body: `{{ .issue.title }}`, want: false},
		{name: "plain text mentions blocked_by", body: `the blocked_by list is empty`, want: false},
		{name: "comment mentions blocked_by", body: `{{/* .issue.blocked_by */}}work`, want: false},
		{name: "string literal mentions blocked_by", body: `{{ "blocked_by" }}`, want: false},

		// Whole root or issue values.
		{name: "prints whole issue", body: `{{ .issue }}`, want: true},
		{name: "prints whole root", body: `{{ . }}`, want: true},
		{name: "prints dollar", body: `{{ $ }}`, want: true},
		{name: "serializes whole issue", body: `{{ .issue | toJSON }}`, want: true},
		{name: "passes whole issue to a function", body: `{{ toJSON .issue }}`, want: true},
		{name: "serializes one field", body: `{{ .issue.title | toJSON }}`, want: false},
		{name: "if over whole issue", body: `{{ if .issue }}yes{{ end }}`, want: true},
		{name: "range over whole issue", body: `{{ range .issue }}x{{ end }}`, want: true},
		{name: "range over labels", body: `{{ range .issue.labels }}{{ . }}{{ end }}`, want: false},

		// With blocks bind dot without using the value.
		{name: "with issue then blockers", body: `{{ with .issue }}{{ .blocked_by }}{{ end }}`, want: true},
		{name: "with issue unused", body: `{{ with .issue }}nothing{{ end }}`, want: false},
		{name: "with root then blockers", body: `{{ with . }}{{ .issue.blocked_by }}{{ end }}`, want: true},
		{name: "with title then text", body: `{{ with .issue.title }}{{ . }}{{ end }}`, want: false},
		{name: "else branch keeps outer dot", body: `{{ with .issue.title }}x{{ else }}{{ .issue.blocked_by }}{{ end }}`, want: true},
		{name: "else branch outer dot other field", body: `{{ with .issue }}{{ .title }}{{ else }}{{ .issue.title }}{{ end }}`, want: false},

		// Variables alias, reassign and bind unknown.
		{name: "issue alias field", body: `{{ $i := .issue }}{{ $i.blocked_by }}`, want: true},
		{name: "issue alias other field", body: `{{ $i := .issue }}{{ $i.title }}`, want: false},
		{name: "issue alias printed", body: `{{ $i := .issue }}{{ $i }}`, want: true},
		{name: "root alias field", body: `{{ $r := . }}{{ $r.issue.blocked_by }}`, want: true},
		{name: "dollar alias in range", body: `{{ range .issue.labels }}{{ $.issue.blocked_by }}{{ end }}`, want: true},
		{name: "declared from blockers", body: `{{ $b := .issue.blocked_by }}done`, want: true},
		{name: "reassignment to issue", body: `{{ $x := .issue.title }}{{ $x = .issue }}{{ $x.blocked_by }}`, want: true},
		{name: "reassignment away from issue", body: `{{ $x := .issue }}{{ $x = .issue.title }}{{ $x }}`, want: false},
		{name: "field access on unknown binding", body: `{{ $x := .issue.title }}{{ $x.blocked_by }}`, want: true},
		{name: "binding alone is not a use", body: `{{ $i := .issue }}done`, want: false},

		// Reassignment to a pre-existing variable inside a branch
		// persists after the branch, so its provenance merges out.
		{name: "reassignment in if body printed after", body: `{{ $x := .issue.title }}{{ if .issue.title }}{{ $x = .issue }}{{ end }}{{ $x }}`, want: true},
		{name: "reassignment in if body serialized after", body: `{{ $x := .issue.title }}{{ if .issue.title }}{{ $x = .issue }}{{ end }}{{ $x | toJSON }}`, want: true},
		{name: "reassignment in if body as function argument after", body: `{{ $x := .issue.title }}{{ if .issue.title }}{{ $x = .issue }}{{ end }}{{ toJSON $x }}`, want: true},
		{name: "reassignment in if else body printed after", body: `{{ $x := .issue.title }}{{ if .attempt }}x{{ else }}{{ $x = .issue }}{{ end }}{{ $x }}`, want: true},
		{name: "reassignment in with body printed after", body: `{{ $x := .issue.title }}{{ with .issue.title }}{{ $x = $.issue }}{{ end }}{{ $x }}`, want: true},
		{name: "reassignment in with else body printed after", body: `{{ $x := .issue.title }}{{ with .attempt }}x{{ else }}{{ $x = .issue }}{{ end }}{{ $x }}`, want: true},
		{name: "reassignment in range body printed after loop", body: `{{ $x := .issue.title }}{{ range .issue.labels }}{{ $x = $.issue }}{{ end }}{{ $x }}`, want: true},
		{name: "reassignment in range else body printed after loop", body: `{{ $x := .issue.title }}{{ range .issue.labels }}{{ . }}{{ else }}{{ $x = .issue }}{{ end }}{{ $x }}`, want: true},
		{name: "reassignment flows to later range iterations", body: `{{ $x := .issue.title }}{{ range .issue.labels }}{{ $x }}{{ $x = $.issue }}{{ end }}`, want: true},
		{name: "nested branch reassignment printed after", body: `{{ $x := .issue.title }}{{ if .attempt }}{{ with .issue.title }}{{ $x = $.issue }}{{ end }}{{ end }}{{ $x }}`, want: true},
		{name: "branch reassignment of root field access after", body: `{{ $x := .issue.title }}{{ if .attempt }}{{ $x = . }}{{ end }}{{ $x.issue.blocked_by }}`, want: true},
		{name: "branch reassignment to a title stays unused", body: `{{ $x := .issue.title }}{{ if .attempt }}{{ $x = .issue.title }}{{ end }}{{ $x }}`, want: false},

		// Chain nodes.
		{name: "chain to blockers", body: `{{ (.issue).blocked_by }}`, want: true},
		{name: "chain to title", body: `{{ (.issue).title }}`, want: false},
		{name: "chain on alias", body: `{{ $i := .issue }}{{ ($i).blocked_by }}`, want: true},

		// Index forms.
		{name: "index root issue blockers", body: `{{ index . "issue" "blocked_by" }}`, want: true},
		{name: "index root issue whole", body: `{{ index . "issue" }}`, want: true},
		{name: "index root issue title", body: `{{ index . "issue" "title" }}`, want: false},
		{name: "index issue title", body: `{{ index .issue "title" }}`, want: false},
		{name: "index issue blockers", body: `{{ index .issue "blocked_by" }}`, want: true},
		{name: "variable bound from index whole issue", body: `{{ $i := index . "issue" }}{{ $i.blocked_by }}`, want: true},
		{name: "index labels by position", body: `{{ index .issue.labels 0 }}`, want: false},

		// Template calls and blocks.
		{name: "template with issue argument", body: `{{ define "p" }}{{ .blocked_by }}{{ end }}{{ template "p" .issue }}`, want: true},
		{name: "template with root argument", body: `{{ define "p" }}{{ .issue.blocked_by }}{{ end }}{{ template "p" . }}`, want: true},
		{name: "template with other argument", body: `{{ define "p" }}{{ .blocked_by }}{{ end }}{{ template "p" .issue.title }}`, want: false},
		{name: "template without argument", body: `{{ define "p" }}{{ .blocked_by }}{{ end }}{{ template "p" }}`, want: true},
		{name: "template argument alone does not use", body: `{{ define "p" }}{{ . }}{{ end }}{{ template "p" .issue.title }}`, want: false},
		{name: "same partial at two provenances", body: `{{ define "p" }}{{ .blocked_by }}{{ end }}{{ template "p" .issue.title }}{{ template "p" .issue }}`, want: true},
		{name: "same partial only at other provenance", body: `{{ define "p" }}{{ .blocked_by }}{{ end }}{{ template "p" .issue.title }}`, want: false},
		{name: "recursive partial", body: `{{ define "p" }}{{ if .blocked_by }}x{{ end }}{{ template "p" . }}{{ end }}{{ template "p" .issue }}`, want: true},
		{name: "block with issue argument", body: `{{ block "b" .issue }}{{ .blocked_by }}{{ end }}`, want: true},
		{name: "partial reached through partial", body: `{{ define "p" }}{{ template "q" . }}{{ end }}{{ define "q" }}{{ .issue.blocked_by }}{{ end }}{{ template "p" . }}`, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmpl, err := Parse(tt.body, "WORKFLOW.md", 0)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got := tmpl.UsesBlockedBy(); got != tt.want {
				t.Errorf("UsesBlockedBy() = %t, want %t (body %q)", got, tt.want, tt.body)
			}
		})
	}
}

func TestTemplateUsesBlockedBy_Partials(t *testing.T) {
	t.Parallel()

	partials, err := ParsePartials([]PartialFile{{
		Path: "shared.md",
		Name: "shared.md",
		Body: `{{ define "blockers" }}{{ range .blocked_by }}{{ .identifier }}{{ end }}{{ end }}
{{ define "plain" }}{{ .title }}{{ end }}`,
	}})
	if err != nil {
		t.Fatalf("ParsePartials: %v", err)
	}

	tests := []struct {
		name string
		body string
		want bool
	}{
		{name: "partial called with issue", body: `{{ template "blockers" .issue }}`, want: true},
		{name: "partial called with title", body: `{{ template "blockers" .issue.title }}`, want: false},
		{name: "plain partial called with issue", body: `{{ template "plain" .issue }}`, want: false},
		{name: "no partial call", body: `work on {{ .issue.title }}`, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmpl, err := ParseWithPartials(tt.body, "WORKFLOW.md", 0, partials)
			if err != nil {
				t.Fatalf("ParseWithPartials: %v", err)
			}
			if got := tmpl.UsesBlockedBy(); got != tt.want {
				t.Errorf("UsesBlockedBy() = %t, want %t (body %q)", got, tt.want, tt.body)
			}
		})
	}
}

func TestBuiltinTemplatesDoNotUseBlockedBy(t *testing.T) {
	t.Parallel()

	for _, k := range continuationKeys {
		tmpl := builtinTemplates[k.name]
		if tmpl == nil {
			t.Errorf("built-in template for %q is nil", k.name)
			continue
		}
		if tmpl.UsesBlockedBy() {
			t.Errorf("built-in template for %q uses issue.blocked_by", k.name)
		}
	}
}
