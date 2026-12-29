package linear

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/sortie-ai/sortie/internal/registry"
)

const (
	filterAJSON = `{"labels": {"name": {"eq": "api-ready"}}}`
	filterBJSON = `{"labels": {"name": {"eq": "web-ready"}}}`
)

// filterLabelEq extracts the operator labels eq value from a recorded
// CandidateIssues call's filter variable, or "" when absent.
func filterLabelEq(t *testing.T, call recordedCall) string {
	t.Helper()
	filter, ok := call.variables["filter"].(map[string]any)
	if !ok {
		t.Fatalf("filter variable = %T, want map", call.variables["filter"])
	}
	labels, _ := filter["labels"].(map[string]any)
	name, _ := labels["name"].(map[string]any)
	eq, _ := name["eq"].(string)
	return eq
}

func TestSetQueryFilter_ChangesNextFetch(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	seedPreflight(f, t)
	adapter := newTestAdapter(t, f)

	fetch := func(step string) string {
		t.Helper()
		f.queueBody("query CandidateIssues", loadFixture(t, "issues_empty.json"))
		if _, err := adapter.FetchCandidateIssues(context.Background()); err != nil {
			t.Fatalf("%s: FetchCandidateIssues: %v", step, err)
		}
		calls := f.callsFor("query CandidateIssues")
		return filterLabelEq(t, calls[len(calls)-1])
	}

	if got := fetch("no filter"); got != "" {
		t.Errorf("no filter: labels eq = %q, want absent", got)
	}

	if err := adapter.SetQueryFilter(filterAJSON); err != nil {
		t.Fatalf("SetQueryFilter(A): %v", err)
	}
	if got := fetch("filter set"); got != "api-ready" {
		t.Errorf("filter set: labels eq = %q, want api-ready", got)
	}

	if err := adapter.SetQueryFilter(""); err != nil {
		t.Fatalf("SetQueryFilter(cleared): %v", err)
	}
	if got := fetch("filter cleared"); got != "" {
		t.Errorf("filter cleared: labels eq = %q, want absent", got)
	}
}

func TestSetQueryFilter_RejectedKeepsPrevious(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	seedPreflight(f, t)
	adapter := newTestAdapter(t, f)

	if err := adapter.SetQueryFilter(filterAJSON); err != nil {
		t.Fatalf("SetQueryFilter(A): %v", err)
	}

	for _, raw := range []string{`{not json`, `{"team": {"key": {"eq": "SOR"}}}`, `["api-ready"]`} {
		if err := adapter.SetQueryFilter(raw); err == nil {
			t.Errorf("SetQueryFilter(%q) = nil error, want rejection", raw)
		}
	}

	f.queueBody("query CandidateIssues", loadFixture(t, "issues_empty.json"))
	if _, err := adapter.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("FetchCandidateIssues: %v", err)
	}
	calls := f.callsFor("query CandidateIssues")
	if got := filterLabelEq(t, calls[len(calls)-1]); got != "api-ready" {
		t.Errorf("after rejected updates: labels eq = %q, want api-ready (previous filter kept)", got)
	}
}

func TestSetQueryFilter_MidFetchKeepsSnapshotAcrossPages(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	seedPreflight(f, t)
	adapter := newTestAdapter(t, f)
	if err := adapter.SetQueryFilter(filterAJSON); err != nil {
		t.Fatalf("SetQueryFilter(A): %v", err)
	}

	flipped := false
	f.onExecute = func(query string) {
		if flipped || !strings.Contains(query, "query CandidateIssues") {
			return
		}
		flipped = true
		if err := adapter.SetQueryFilter(filterBJSON); err != nil {
			t.Errorf("SetQueryFilter(B) mid-fetch: %v", err)
		}
	}

	f.queueBody("query CandidateIssues", loadFixture(t, "candidates_page1.json"))
	f.queueBody("query CandidateIssues", loadFixture(t, "candidates_page2.json"))
	if _, err := adapter.FetchCandidateIssues(context.Background()); err != nil {
		t.Fatalf("FetchCandidateIssues: %v", err)
	}
	if !flipped {
		t.Fatal("mid-fetch flip never ran")
	}

	calls := f.callsFor("query CandidateIssues")
	if len(calls) != 2 {
		t.Fatalf("CandidateIssues calls = %d, want 2 pages", len(calls))
	}
	for i, call := range calls {
		if got := filterLabelEq(t, call); got != "api-ready" {
			t.Errorf("page %d labels eq = %q, want api-ready (snapshot)", i+1, got)
		}
	}
}

func TestSetQueryFilter_ConcurrentFetches(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	seedPreflight(f, t)
	adapter := newTestAdapter(t, f)
	if err := adapter.SetQueryFilter(filterAJSON); err != nil {
		t.Fatalf("SetQueryFilter(A): %v", err)
	}

	const fetches = 4 * 40
	for range fetches + 40 {
		f.queueBody("query CandidateIssues", loadFixture(t, "issues_empty.json"))
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 40 {
				if _, err := adapter.FetchCandidateIssues(context.Background()); err != nil {
					t.Errorf("FetchCandidateIssues: %v", err)
				}
			}
		})
	}
	for i := range 100 {
		raw := filterBJSON
		if i%2 == 0 {
			raw = filterAJSON
		}
		if err := adapter.SetQueryFilter(raw); err != nil {
			t.Fatalf("SetQueryFilter: %v", err)
		}
	}
	wg.Wait()

	calls := f.callsFor("query CandidateIssues")
	if len(calls) != fetches {
		t.Fatalf("CandidateIssues calls = %d, want %d", len(calls), fetches)
	}
	for _, call := range calls {
		switch got := filterLabelEq(t, call); got {
		case "api-ready", "web-ready":
		default:
			t.Errorf("labels eq = %q, want exactly one filter version", got)
		}
	}
}

func TestValidateQueryFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		raw      string
		wantErrs int
	}{
		{name: "empty is valid", raw: "", wantErrs: 0},
		{name: "valid object", raw: filterAJSON, wantErrs: 0},
		{name: "malformed json", raw: `{not json`, wantErrs: 1},
		{name: "non-object", raw: `["api-ready"]`, wantErrs: 1},
		{name: "reserved team key", raw: `{"team": {"key": {"eq": "SOR"}}}`, wantErrs: 1},
		{name: "reserved state key", raw: `{"state": {"name": {"eq": "Todo"}}}`, wantErrs: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			diags := validateConfig(registry.TrackerConfigFields{
				Kind:        "linear",
				Project:     "SOR",
				APIKey:      "lin_api_test",
				QueryFilter: tt.raw,
			})
			errs := diagsWithSeverity(diags, "error")
			if len(errs) != tt.wantErrs {
				t.Fatalf("error diags = %v, want %d errors", diags, tt.wantErrs)
			}
			if tt.wantErrs == 1 && errs[0].Check != "tracker.query_filter.invalid" {
				t.Errorf("diag check = %q, want tracker.query_filter.invalid", errs[0].Check)
			}
		})
	}
}
