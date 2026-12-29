package config

import (
	"slices"
	"testing"
)

func restartOnlyTestConfig() ServiceConfig {
	cfg := ServiceConfig{
		Tracker: TrackerConfig{
			Kind:        "github",
			Endpoint:    "https://api.github.com",
			APIKey:      "startup-secret",
			Project:     "owner/repo",
			IssueTypes:  []string{"issue"},
			APIVersion:  "3",
			QueryFilter: "label:api",
		},
		Polling: PollingConfig{IntervalMS: 5000},
		CIFeedback: CIFeedbackConfig{
			Kind:          "github",
			MaxRetries:    2,
			MaxLogLines:   50,
			Escalation:    "label",
			WatchWindowMS: 1000,
		},
		Reactions: map[string]ReactionConfig{
			"review_comments": {Provider: "github", MaxRetries: 3},
		},
		DBPath: "sortie.db",
	}
	cfg.SetExtensionSection("server", map[string]any{"port": 7678, "host": "127.0.0.1"})
	cfg.SetExtensionSection("logging", map[string]any{"level": "info", "format": "text"})
	cfg.SetExtensionSection("github", map[string]any{"etag_cache_size": 1000})
	return cfg
}

func TestRestartOnlyDifferences(t *testing.T) {
	t.Parallel()

	startup := restartOnlyTestConfig().RestartOnlySnapshot()

	t.Run("identical snapshot has no differences", func(t *testing.T) {
		t.Parallel()
		if diffs := RestartOnlyDifferences(startup, restartOnlyTestConfig().RestartOnlySnapshot()); len(diffs) != 0 {
			t.Errorf("differences = %v, want none", diffs)
		}
	})

	t.Run("dynamic fields are not restart-only", func(t *testing.T) {
		t.Parallel()
		cfg := restartOnlyTestConfig()
		cfg.Polling.IntervalMS = 60000
		cfg.Tracker.QueryFilter = "label:web"
		cfg.Tracker.ActiveStates = []string{"backlog"}
		cfg.Agent.Kind = "other"
		cfg.CIFeedback.MaxRetries = 9
		cfg.CIFeedback.Escalation = "none"
		cfg.CIFeedback.WatchWindowMS = 2000
		if diffs := RestartOnlyDifferences(startup, cfg.RestartOnlySnapshot()); len(diffs) != 0 {
			t.Errorf("differences = %v, want none for dynamic-only changes", diffs)
		}
	})

	t.Run("restart-only fields are named", func(t *testing.T) {
		t.Parallel()
		cfg := restartOnlyTestConfig()
		cfg.Tracker.APIKey = "rotated-secret"
		cfg.Tracker.Project = "owner/other"
		cfg.Tracker.IssueTypes = []string{"issue", "task"}
		cfg.DBPath = "other.db"
		cfg.CIFeedback.Kind = "gitlab"
		cfg.CIFeedback.MaxLogLines = 80
		cfg.CIFeedback.Triage = ReactionTriageConfig{Script: "true", TimeoutMS: 1000}
		cfg.Reactions["review_comments"] = ReactionConfig{Provider: "github", MaxRetries: 1}
		cfg.Reactions["bot_review"] = ReactionConfig{Provider: "github"}
		cfg.SetExtensionSection("server", map[string]any{"port": 9999, "host": "127.0.0.1"})
		cfg.SetExtensionSection("logging", map[string]any{"level": "debug", "format": "text"})
		cfg.SetExtensionSection("github", map[string]any{"etag_cache_size": 0})

		diffs := RestartOnlyDifferences(startup, cfg.RestartOnlySnapshot())
		for _, want := range []string{
			"tracker.api_key",
			"tracker.project",
			"tracker.issue_types",
			"tracker.github",
			"db_path",
			"server.port",
			"logging.level",
			"reactions.ci_failure.provider",
			"reactions.ci_failure.max_log_lines",
			"reactions.ci_failure.triage",
			"reactions.review_comments",
			"reactions.bot_review",
		} {
			if !slices.Contains(diffs, want) {
				t.Errorf("differences = %v, want %q present", diffs, want)
			}
		}
		if !slices.IsSorted(diffs) {
			t.Errorf("differences = %v, want sorted", diffs)
		}
		for _, diff := range diffs {
			if diff == "tracker.query_filter" {
				t.Errorf("differences = %v, query_filter must not be restart-only", diffs)
			}
		}
	})

	t.Run("reverting to startup values clears the difference", func(t *testing.T) {
		t.Parallel()
		cfg := restartOnlyTestConfig()
		cfg.Tracker.APIKey = "rotated-secret"
		if diffs := RestartOnlyDifferences(startup, cfg.RestartOnlySnapshot()); len(diffs) != 1 {
			t.Fatalf("rotated differences = %v, want [tracker.api_key]", diffs)
		}
		cfg.Tracker.APIKey = "startup-secret"
		if diffs := RestartOnlyDifferences(startup, cfg.RestartOnlySnapshot()); len(diffs) != 0 {
			t.Errorf("reverted differences = %v, want none", diffs)
		}
	})

	t.Run("reaction and label-command provider blocks are restart-only", func(t *testing.T) {
		t.Parallel()

		base := func() ServiceConfig {
			cfg := ServiceConfig{
				Tracker: TrackerConfig{
					Kind:     "jira",
					Endpoint: "https://x.atlassian.net",
					APIKey:   "jira-key",
					Project:  "PROJ",
				},
				Reactions: map[string]ReactionConfig{
					"review_comments": {Provider: "gitea"},
				},
				LabelCommands: LabelCommandsConfig{Provider: "gitlab", ReviewLabel: "sortie:review"},
				DBPath:        "sortie.db",
			}
			cfg.SetExtensionSection("gitea", map[string]any{"endpoint": "https://gitea.example", "api_key": "gitea-secret"})
			cfg.SetExtensionSection("gitlab", map[string]any{"endpoint": "https://gitlab.example"})
			cfg.SetExtensionSection("bitbucket", map[string]any{"endpoint": "https://bitbucket.example"})
			return cfg
		}
		startup := base().RestartOnlySnapshot()

		// The SCM adapter behind review_comments is built from the gitea
		// block at startup, so changing that block needs a restart even
		// though the tracker kind is jira.
		changed := base()
		changed.SetExtensionSection("gitea", map[string]any{"endpoint": "https://other.example", "api_key": "gitea-secret"})
		if diffs := RestartOnlyDifferences(startup, changed.RestartOnlySnapshot()); len(diffs) != 1 || diffs[0] != "gitea" {
			t.Errorf("gitea block change: differences = %v, want [gitea]", diffs)
		}

		// The label-commands provider block is frozen the same way.
		changed = base()
		changed.SetExtensionSection("gitlab", map[string]any{"endpoint": "https://other.example"})
		if diffs := RestartOnlyDifferences(startup, changed.RestartOnlySnapshot()); len(diffs) != 1 || diffs[0] != "gitlab" {
			t.Errorf("gitlab block change: differences = %v, want [gitlab]", diffs)
		}

		// The CI provider block joins the same union.
		withCI := base()
		withCI.CIFeedback.Kind = "gitea"
		ciStartup := withCI.RestartOnlySnapshot()
		withCI.SetExtensionSection("gitea", map[string]any{"endpoint": "https://gitea.example", "api_key": "rotated"})
		if diffs := RestartOnlyDifferences(ciStartup, withCI.RestartOnlySnapshot()); len(diffs) != 1 || diffs[0] != "gitea" {
			t.Errorf("ci provider block change: differences = %v, want [gitea]", diffs)
		}

		// Renaming a reaction provider moves the tracked block.
		renamed := base()
		renamed.Reactions["review_comments"] = ReactionConfig{Provider: "bitbucket"}
		diffs := RestartOnlyDifferences(startup, renamed.RestartOnlySnapshot())
		for _, want := range []string{"gitea", "bitbucket", "reactions.review_comments"} {
			if !slices.Contains(diffs, want) {
				t.Errorf("provider rename: differences = %v, want %q present", diffs, want)
			}
		}

		// A block no adapter is built from is not tracked.
		changed = base()
		changed.SetExtensionSection("bitbucket", map[string]any{"endpoint": "https://other.example"})
		if diffs := RestartOnlyDifferences(startup, changed.RestartOnlySnapshot()); len(diffs) != 0 {
			t.Errorf("unused block change: differences = %v, want none", diffs)
		}
	})

	t.Run("provider equal to the tracker kind is not duplicated", func(t *testing.T) {
		t.Parallel()

		cfg := restartOnlyTestConfig()
		cfg.SetExtensionSection("github", map[string]any{"etag_cache_size": 0})
		diffs := RestartOnlyDifferences(restartOnlyTestConfig().RestartOnlySnapshot(), cfg.RestartOnlySnapshot())
		if !slices.Contains(diffs, "tracker.github") {
			t.Errorf("differences = %v, want tracker.github", diffs)
		}
		if slices.Contains(diffs, "github") {
			t.Errorf("differences = %v, bare github must not duplicate tracker.github", diffs)
		}
	})

	t.Run("removing a reaction block differs from startup", func(t *testing.T) {
		t.Parallel()
		cfg := restartOnlyTestConfig()
		delete(cfg.Reactions, "review_comments")
		diffs := RestartOnlyDifferences(startup, cfg.RestartOnlySnapshot())
		if !slices.Contains(diffs, "reactions.review_comments") {
			t.Errorf("differences = %v, want reactions.review_comments", diffs)
		}
	})
}

func TestRestartOnlySnapshotExcluding(t *testing.T) {
	t.Parallel()

	// Keys an explicit CLI flag shadows keep their CLI-resolved value
	// across reloads, so the workflow value must not participate in the
	// restart-only comparison at all.
	excluded := map[string]bool{
		"server.port":    true,
		"server.host":    true,
		"logging.level":  true,
		"logging.format": true,
	}
	startup := restartOnlyTestConfig().RestartOnlySnapshotExcluding(excluded)
	for key := range excluded {
		if _, present := startup[key]; present {
			t.Errorf("snapshot contains shadowed key %q", key)
		}
	}

	changed := restartOnlyTestConfig()
	changed.SetExtensionSection("server", map[string]any{"port": 9999, "host": "0.0.0.0"})
	changed.SetExtensionSection("logging", map[string]any{"level": "debug", "format": "json"})
	changed.Tracker.APIKey = "rotated-secret"
	diffs := RestartOnlyDifferences(startup, changed.RestartOnlySnapshotExcluding(excluded))
	if len(diffs) != 1 || diffs[0] != "tracker.api_key" {
		t.Errorf("differences = %v, want [tracker.api_key] only", diffs)
	}
}
