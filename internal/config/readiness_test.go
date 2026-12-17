package config

import "testing"

func TestBuildReadinessConfig(t *testing.T) {
	t.Parallel()

	t.Run("absent key is on with comments", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if cfg.Readiness.Enabled != true || cfg.Readiness.Comment != true {
			t.Errorf("Readiness = %+v, want enabled with comments", cfg.Readiness)
		}
		if cfg.Readiness.Thresholds != (ReadinessThresholds{Ready: 4, Borderline: 2.5}) {
			t.Errorf("thresholds = %+v", cfg.Readiness.Thresholds)
		}
		if cfg.Readiness.Criteria.Scope.MaxBodyChars != 8000 ||
			cfg.Readiness.Criteria.Scope.MaxChecklistItems != 15 ||
			cfg.Readiness.Criteria.Scope.MaxAreas != 6 {
			t.Errorf("scope = %+v", cfg.Readiness.Criteria.Scope)
		}
		if _, ok := cfg.extensions["readiness"]; ok {
			t.Error("readiness leaked into extensions")
		}
	})

	t.Run("empty block keeps the defaults", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{"readiness": map[string]any{}})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if !cfg.Readiness.Enabled || !cfg.Readiness.Comment || cfg.Readiness.Thresholds.Ready != 4 {
			t.Errorf("Readiness = %+v, want defaults", cfg.Readiness)
		}
	})

	t.Run("enabled false still validates the rest", func(t *testing.T) {
		t.Parallel()
		_, err := NewServiceConfig(map[string]any{
			"readiness": map[string]any{
				"enabled": false,
				"thresholds": map[string]any{
					"ready":      1,
					"borderline": 4,
				},
			},
		})
		assertConfigErrorField(t, err, "readiness.thresholds.ready")
	})

	t.Run("comment false leaves scoring on", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"readiness": map[string]any{"comment": false},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if !cfg.Readiness.Enabled || cfg.Readiness.Comment {
			t.Errorf("Readiness = %+v, want enabled with comments off", cfg.Readiness)
		}
	})

	t.Run("thresholds and extra patterns", func(t *testing.T) {
		t.Parallel()
		cfg, err := NewServiceConfig(map[string]any{
			"readiness": map[string]any{
				"thresholds": map[string]any{"ready": 5, "borderline": 0},
				"criteria": map[string]any{
					"acceptance": map[string]any{"headings": []any{"Ready when"}},
					"files":      map[string]any{"patterns": []any{"WORKFLOW"}},
					"scope":      map[string]any{"max_body_chars": float64(100)},
					"questions":  map[string]any{"markers": []any{"WIP"}},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewServiceConfig: %v", err)
		}
		if cfg.Readiness.Thresholds.Ready != 5 || cfg.Readiness.Thresholds.Borderline != 0 {
			t.Errorf("thresholds = %+v", cfg.Readiness.Thresholds)
		}
		if len(cfg.Readiness.Criteria.Acceptance.Headings) != 1 || cfg.Readiness.Criteria.Acceptance.Headings[0] != "Ready when" {
			t.Errorf("headings = %v", cfg.Readiness.Criteria.Acceptance.Headings)
		}
		if cfg.Readiness.Criteria.Scope.MaxBodyChars != 100 {
			t.Errorf("max body = %d, want 100", cfg.Readiness.Criteria.Scope.MaxBodyChars)
		}
	})

	t.Run("zero value stays off", func(t *testing.T) {
		t.Parallel()
		var cfg ServiceConfig
		if cfg.Readiness.Enabled || cfg.Readiness.Comment {
			t.Errorf("zero Readiness = %+v, want off", cfg.Readiness)
		}
	})
}

func TestBuildReadinessConfigErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		raw       map[string]any
		wantField string
	}{
		{name: "not a map", raw: map[string]any{"readiness": "yes"}, wantField: "readiness"},
		{name: "unknown key", raw: map[string]any{"readiness": map[string]any{"score": true}}, wantField: "readiness.score"},
		{name: "enabled not a bool", raw: map[string]any{"readiness": map[string]any{"enabled": "yes"}}, wantField: "readiness.enabled"},
		{name: "ready below borderline", raw: map[string]any{"readiness": map[string]any{"thresholds": map[string]any{"ready": 1, "borderline": 2}}}, wantField: "readiness.thresholds.ready"},
		{name: "ready above 5", raw: map[string]any{"readiness": map[string]any{"thresholds": map[string]any{"ready": 6}}}, wantField: "readiness.thresholds.ready"},
		{name: "bad pattern", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"files": map[string]any{"patterns": []any{"("}}}}}, wantField: "readiness.criteria.files.patterns[0]"},
		{name: "blank marker", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"questions": map[string]any{"markers": []any{"  "}}}}}, wantField: "readiness.criteria.questions.markers[0]"},
		{name: "marker not a string", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"questions": map[string]any{"markers": []any{1}}}}}, wantField: "readiness.criteria.questions.markers[0]"},
		{name: "files headings rejected", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"files": map[string]any{"headings": []any{"Files"}}}}}, wantField: "readiness.criteria.files.headings"},
		{name: "scope not positive", raw: map[string]any{"readiness": map[string]any{"criteria": map[string]any{"scope": map[string]any{"max_areas": 0}}}}, wantField: "readiness.criteria.scope.max_areas"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewServiceConfig(tt.raw)
			assertConfigErrorField(t, err, tt.wantField)
		})
	}
}
