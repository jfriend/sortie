package main

import (
	"bytes"
	"context"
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
