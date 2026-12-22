package domain

import "testing"

func TestNormalizeStageKind(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"implement", "implement"},
		{"spec_eval", "spec_eval"},
		{"spec_refine", "spec_refine"},
		{"review", "review"},
		{"repair", "repair"},
		{"other", "other"},
		{"SPEC_EVAL", "spec_eval"},
		{"", "implement"},
		{"bogus", "other"},
		{"issue-123", "other"},
	}
	for _, tt := range tests {
		if got := NormalizeStageKind(tt.in); got != tt.want {
			t.Errorf("NormalizeStageKind(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestNormalizeStageName(t *testing.T) {
	t.Parallel()
	if got := NormalizeStageName("Refine_Primary", "spec_refine"); got != "refine_primary" {
		t.Errorf("valid slug = %q, want refine_primary", got)
	}
	if got := NormalizeStageName("", "spec_refine"); got != "spec_refine" {
		t.Errorf("empty falls back to stage kind = %q, want spec_refine", got)
	}
	if got := NormalizeStageName("PROJ-123 the issue", "implement"); got != "implement" {
		t.Errorf("unbounded value falls back = %q, want implement", got)
	}
	long := make([]byte, 49)
	for i := range long {
		long[i] = 'a'
	}
	if got := NormalizeStageName(string(long), "review"); got != "review" {
		t.Errorf("overlong value falls back = %q, want review", got)
	}
}

func TestNormalizeProvider(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"OpenRouter", "openrouter"},
		{"anthropic", "anthropic"},
		{"", "unknown"},
		{"not a provider!", "unknown"},
		{"acp", "acp"},
	}
	for _, tt := range tests {
		if got := NormalizeProvider(tt.in); got != tt.want {
			t.Errorf("NormalizeProvider(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if got := ProviderForAgentKind("claude-code"); got != "anthropic" {
		t.Errorf("ProviderForAgentKind(claude-code) = %q, want anthropic", got)
	}
	if got := ProviderForAgentKind("codex"); got != "openai" {
		t.Errorf("ProviderForAgentKind(codex) = %q, want openai", got)
	}
	if got := ProviderForAgentKind("agent-client-protocol"); got != "acp" {
		t.Errorf("ProviderForAgentKind(agent-client-protocol) = %q, want acp", got)
	}
	if got := ProviderForAgentKind(""); got != "unknown" {
		t.Errorf("ProviderForAgentKind(empty) = %q, want unknown", got)
	}
}

func TestResolveBillingMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		configured string
		kind       string
		source     string
		want       string
	}{
		{"explicit wins over agent source", "estimated", "claude-code", "agent", "estimated"},
		{"explicit cash", "cash", "claude-code", "agent", "cash"},
		{"claude-code agent amount is subscription equivalent", "", "claude-code", "agent", "subscription_equivalent"},
		{"acp agent amount is cash", "", "agent-client-protocol", "agent", "cash"},
		{"other agent amount is cash", "", "codex", "agent", "cash"},
		{"operator rate is estimated", "", "agent-client-protocol", "operator", "estimated"},
		{"fetched rate is estimated", "", "mock", "fetched", "estimated"},
		{"embedded rate is estimated", "", "mock", "embedded", "estimated"},
		{"unpriced is unknown", "", "mock", "unpriced", "unknown"},
		{"no source is unknown", "", "mock", "", "unknown"},
		{"invalid configured mode is ignored", "bogus", "codex", "agent", "cash"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ResolveBillingMode(tt.configured, tt.kind, tt.source); got != tt.want {
				t.Errorf("ResolveBillingMode(%q, %q, %q) = %q, want %q", tt.configured, tt.kind, tt.source, got, tt.want)
			}
		})
	}
}

func TestBillingModeForAgentKind(t *testing.T) {
	t.Parallel()
	if got := BillingModeForAgentKind("claude-code"); got != BillingModeSubscriptionEquivalent {
		t.Errorf("claude-code = %q, want subscription_equivalent", got)
	}
	if got := BillingModeForAgentKind("agent-client-protocol"); got != BillingModeCash {
		t.Errorf("agent-client-protocol = %q, want cash", got)
	}
	if got := BillingModeForAgentKind("mock"); got != BillingModeUnknown {
		t.Errorf("mock = %q, want unknown", got)
	}
}

func TestNormalizeCostAndExitLabels(t *testing.T) {
	t.Parallel()
	if got := NormalizeCostSource("agent"); got != "agent" {
		t.Errorf("agent = %q", got)
	}
	if got := NormalizeCostSource(""); got != "" {
		t.Errorf("empty = %q, want empty", got)
	}
	if got := NormalizeCostSource("bogus"); got != "unpriced" {
		t.Errorf("bogus = %q, want unpriced", got)
	}
	if got := NormalizeCostStatus("unpriced"); got != "unpriced" {
		t.Errorf("unpriced = %q", got)
	}
	if got := NormalizeCostStatus(""); got != "unmeasured" {
		t.Errorf("empty status = %q, want unmeasured", got)
	}
	if got := NormalizeExitType("soft_stop"); got != "soft_stop" {
		t.Errorf("soft_stop = %q", got)
	}
	if got := NormalizeExitType("bogus"); got != "error" {
		t.Errorf("bogus exit = %q, want error", got)
	}
}

func TestStageKindForRun(t *testing.T) {
	t.Parallel()
	review := []string{"review", "label-review"}
	fix := []string{"ci", "label-fix"}
	tests := []struct{ job, reaction, want string }{
		{"refinement", "", "spec_refine"},
		{"", "review", "review"},
		{"", "ci", "repair"},
		{"", "", "implement"},
		{"", "merge", "other"},
	}
	for _, tt := range tests {
		if got := StageKindForRun(tt.job, tt.reaction, review, fix); got != tt.want {
			t.Errorf("StageKindForRun(%q, %q) = %q, want %q", tt.job, tt.reaction, got, tt.want)
		}
	}
}

func TestValidBillingMode(t *testing.T) {
	t.Parallel()
	if !ValidBillingMode("cash") || !ValidBillingMode("subscription_equivalent") || !ValidBillingMode("estimated") {
		t.Error("configurable modes rejected")
	}
	if ValidBillingMode("unknown") || ValidBillingMode("") || ValidBillingMode("bogus") {
		t.Error("non-configurable modes accepted")
	}
}
