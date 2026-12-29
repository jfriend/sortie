package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/workflow"
)

func linearBadQueryFilterWorkflow() []byte {
	return []byte(`---
polling:
  interval_ms: 30000
tracker:
  kind: linear
  api_key: lin_api_test
  project: SOR
  active_states:
    - Backlog
  terminal_states:
    - Done
  query_filter: "{not json"
agent:
  kind: mock
---
Do {{ .issue.title }}.
`)
}

func linearWorkflowWithFilter(filter string) []byte {
	return []byte(`---
polling:
  interval_ms: 30000
tracker:
  kind: linear
  api_key: lin_api_test
  project: SOR
  active_states:
    - Backlog
  terminal_states:
    - Done
  query_filter: '` + filter + `'
agent:
  kind: mock
---
Do {{ .issue.title }}.
`)
}

// TestLinearBadQueryFilterRejectsReload drives the same validation hook
// boot wires into every workflow manager: a malformed Linear filter must
// reject the reload and keep the last-good configuration (and filter).
func TestLinearBadQueryFilterRejectsReload(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	const goodFilter = `{"labels": {"name": {"eq": "api-ready"}}}`
	wfPath := writeCustomWorkflowFile(t, dir, linearWorkflowWithFilter(goodFilter))

	logger := slog.New(slog.DiscardHandler)
	mgr, err := workflow.NewManager(wfPath, logger, workflow.WithValidateFunc(workflowValidate))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Stop()

	writeCustomWorkflowFile(t, dir, linearWorkflowWithFilter("{not json"))
	reloadErr := mgr.Reload()
	if reloadErr == nil {
		t.Fatal("Reload with malformed Linear query_filter = nil error, want rejection")
	}
	// The rejection reaches runtime logs and the health payload, so it
	// must not echo the filter text back; the detailed diagnostic stays
	// on the offline validate path.
	for _, surface := range []string{reloadErr.Error(), mgr.LastLoadError().Error()} {
		if !strings.Contains(surface, "tracker.query_filter") || !strings.Contains(surface, "sortie validate") {
			t.Errorf("reload error = %q, want tracker.query_filter named with a pointer to sortie validate", surface)
		}
		if strings.Contains(surface, "{not json") {
			t.Errorf("reload error = %q, must not contain the rejected filter text", surface)
		}
	}
	if got := mgr.Config().Tracker.QueryFilter; got != goodFilter {
		t.Errorf("after rejected reload: query_filter = %q, want last-good %q", got, goodFilter)
	}

	// A later valid edit reloads normally.
	const nextFilter = `{"labels": {"name": {"eq": "web-ready"}}}`
	writeCustomWorkflowFile(t, dir, linearWorkflowWithFilter(nextFilter))
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload with valid filter: %v", err)
	}
	if got := mgr.Config().Tracker.QueryFilter; got != nextFilter {
		t.Errorf("after valid reload: query_filter = %q, want %q", got, nextFilter)
	}
}

func TestValidateLinearMalformedQueryFilter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	wfPath := writeCustomWorkflowFile(t, dir, linearBadQueryFilterWorkflow())

	var stdout, stderr bytes.Buffer
	ctx := context.Background()

	code := run(ctx, []string{"validate", wfPath}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run(validate) = %d, want 1; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "tracker.query_filter.invalid") {
		t.Errorf("stderr = %q, want tracker.query_filter.invalid diagnostic", stderr.String())
	}
}

// TestValidateQueryFilterDetailOffline pins the offline contract: the
// validate command prints the adapter's detailed query_filter
// diagnostic (once, with the check name and exit code preserved) in
// both text and JSON output, instead of the fixed runtime message the
// promotion gate puts in logs and health output.
func TestValidateQueryFilterDetailOffline(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		workflow   []byte
		wantDetail string
	}{
		{
			name:       "linear malformed json",
			workflow:   linearBadQueryFilterWorkflow(),
			wantDetail: "is not valid json",
		},
		{
			name: "gitlab unknown key",
			workflow: []byte(`---
polling:
  interval_ms: 30000
tracker:
  kind: gitlab
  endpoint: https://gitlab.example
  api_key: glpat-test
  project: group/proj
  active_states: ["opened"]
  terminal_states: ["closed"]
  query_filter: "bogusparam=1"
agent:
  kind: mock
---
Do {{ .issue.title }}.
`),
			wantDetail: `"bogusparam"`,
		},
		{
			name: "gitea reserved key",
			workflow: []byte(`---
polling:
  interval_ms: 30000
tracker:
  kind: gitea
  endpoint: https://gitea.example
  api_key: test-token
  project: owner/repo
  active_states: ["backlog"]
  terminal_states: ["done"]
  query_filter: "state=closed"
agent:
  kind: mock
---
Do {{ .issue.title }}.
`),
			wantDetail: "reserved key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" text", func(t *testing.T) {
			t.Parallel()
			wfPath := writeCustomWorkflowFile(t, t.TempDir(), tt.workflow)

			var stdout, stderr bytes.Buffer
			code := run(context.Background(), []string{"validate", wfPath}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("run(validate) = %d, want 1; stderr: %s", code, stderr.String())
			}
			out := stderr.String()
			if got := strings.Count(out, "tracker.query_filter.invalid"); got != 1 {
				t.Errorf("detail printed %d times, want exactly once:\n%s", got, out)
			}
			if !strings.Contains(out, tt.wantDetail) {
				t.Errorf("stderr = %q, want adapter detail containing %q", out, tt.wantDetail)
			}
			if strings.Contains(out, "sortie validate") {
				t.Errorf("stderr = %q, must not print the fixed runtime message inside sortie validate itself", out)
			}
		})

		t.Run(tt.name+" json", func(t *testing.T) {
			t.Parallel()
			wfPath := writeCustomWorkflowFile(t, t.TempDir(), tt.workflow)

			var stdout, stderr bytes.Buffer
			code := run(context.Background(), []string{"validate", "--format", "json", wfPath}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("run(validate --format json) = %d, want 1; stderr: %s", code, stderr.String())
			}
			var decoded validateOutput
			if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
				t.Fatalf("decode JSON output %q: %v", stdout.String(), err)
			}
			if decoded.Valid {
				t.Errorf("valid = true, want false: %s", stdout.String())
			}
			if len(decoded.Errors) != 1 {
				t.Fatalf("errors = %+v, want exactly one detailed diagnostic", decoded.Errors)
			}
			diag := decoded.Errors[0]
			if diag.Check != "tracker.query_filter.invalid" {
				t.Errorf("check = %q, want tracker.query_filter.invalid", diag.Check)
			}
			if !strings.Contains(diag.Message, tt.wantDetail) {
				t.Errorf("message = %q, want adapter detail containing %q", diag.Message, tt.wantDetail)
			}
			if strings.Contains(diag.Message, "sortie validate") {
				t.Errorf("message = %q, must not print the fixed runtime message", diag.Message)
			}
		})
	}
}
