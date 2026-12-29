package workflow

import (
	"bytes"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

const restartOnlyWarnText = "workflow reload changed restart-only settings"

// restartOnlyWorkflow renders a workflow whose restart-only surface the
// test can move one field at a time.
func restartOnlyWorkflow(project, apiKey, queryFilter string, intervalMS int) []byte {
	return fmt.Appendf(nil, `---
polling:
  interval_ms: %d
tracker:
  kind: jira
  endpoint: https://x.atlassian.net
  api_key: %s
  project: %s
  active_states: ["To Do"]
  query_filter: %q
---
Do the task for {{ .issue.title }}.
`, intervalMS, apiKey, project, queryFilter)
}

func countRestartOnlyWarns(out string) int {
	return strings.Count(out, restartOnlyWarnText)
}

func TestManager_RestartOnlyWarnAgainstStartupValues(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	mustWriteFile(t, path, restartOnlyWorkflow("PROJ", "STARTUP_SENTINEL_SECRET", "", 5000))

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr, err := NewManager(path, logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Stop()

	reload := func(step string, content []byte) {
		t.Helper()
		mustWriteFile(t, path, content)
		if err := mgr.Reload(); err != nil {
			t.Fatalf("%s: Reload: %v", step, err)
		}
	}

	// The initial load takes the baseline; it never warns.
	if got := countRestartOnlyWarns(buf.String()); got != 0 {
		t.Fatalf("after initial load: %d restart-only WARNs, want 0", got)
	}

	// A dynamic-only change (polling interval) does not warn.
	reload("polling change", restartOnlyWorkflow("PROJ", "STARTUP_SENTINEL_SECRET", "", 9000))
	if got := countRestartOnlyWarns(buf.String()); got != 0 {
		t.Fatalf("after polling-only change: %d WARNs, want 0", got)
	}

	// query_filter applies on the next poll now, so changing it is not a
	// restart-only difference either.
	reload("query_filter change", restartOnlyWorkflow("PROJ", "STARTUP_SENTINEL_SECRET", "labels = 'api'", 9000))
	if got := countRestartOnlyWarns(buf.String()); got != 0 {
		t.Fatalf("after query_filter change: %d WARNs, want 0", got)
	}

	// A restart-only change warns once, naming the setting and no values.
	reload("project change", restartOnlyWorkflow("PROJ2", "STARTUP_SENTINEL_SECRET", "labels = 'api'", 9000))
	out := buf.String()
	if got := countRestartOnlyWarns(out); got != 1 {
		t.Fatalf("after project change: %d WARNs, want 1\n%s", got, out)
	}
	if !strings.Contains(out, "tracker.project") {
		t.Errorf("WARN does not name tracker.project:\n%s", out)
	}
	for _, leaked := range []string{"STARTUP_SENTINEL_SECRET", "PROJ2"} {
		if strings.Contains(out, leaked) {
			t.Errorf("WARN output contains value %q:\n%s", leaked, out)
		}
	}

	// An unchanged reload against the same startup difference does not
	// repeat the WARN.
	reload("same project again", restartOnlyWorkflow("PROJ2", "STARTUP_SENTINEL_SECRET", "labels = 'api'", 9000))
	if got := countRestartOnlyWarns(buf.String()); got != 1 {
		t.Fatalf("after unchanged reload: %d WARNs, want still 1", got)
	}

	// Changing the set of differing settings warns again with the new set.
	reload("api_key change", restartOnlyWorkflow("PROJ2", "ROTATED_SENTINEL_SECRET", "labels = 'api'", 9000))
	out = buf.String()
	if got := countRestartOnlyWarns(out); got != 2 {
		t.Fatalf("after api_key change: %d WARNs, want 2\n%s", got, out)
	}
	if strings.Contains(out, "ROTATED_SENTINEL_SECRET") {
		t.Errorf("WARN output contains the rotated api_key value:\n%s", out)
	}

	// Reverting every differing setting to its startup value clears the
	// difference silently.
	reload("reverted", restartOnlyWorkflow("PROJ", "STARTUP_SENTINEL_SECRET", "labels = 'api'", 9000))
	if got := countRestartOnlyWarns(buf.String()); got != 2 {
		t.Fatalf("after revert to startup values: %d WARNs, want still 2 (cleared silently)", got)
	}

	// A later change warns anew against the same startup baseline.
	reload("project change again", restartOnlyWorkflow("PROJ3", "STARTUP_SENTINEL_SECRET", "labels = 'api'", 9000))
	if got := countRestartOnlyWarns(buf.String()); got != 3 {
		t.Fatalf("after second project change: %d WARNs, want 3", got)
	}
}

func TestManager_RestartOnlyWarnCoversFrozenBlocks(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	base := []byte(`---
polling:
  interval_ms: 5000
db_path: sortie.db
server:
  port: 7678
logging:
  level: info
reactions:
  ci_failure:
    provider: github-actions
    max_retries: 2
    max_log_lines: 50
  review_comments:
    provider: github
    poll_interval_ms: 120000
---
Do the task for {{ .issue.title }}.
`)
	mustWriteFile(t, path, base)

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr, err := NewManager(path, logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Stop()

	// ci_failure.max_retries re-reads every tick, so changing it alone
	// must not warn.
	changed := strings.Replace(string(base), "max_retries: 2", "max_retries: 5", 1)
	mustWriteFile(t, path, []byte(changed))
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload (max_retries): %v", err)
	}
	if got := countRestartOnlyWarns(buf.String()); got != 0 {
		t.Fatalf("after ci_failure.max_retries change: %d WARNs, want 0", got)
	}

	// Frozen fields across blocks warn once, naming each changed setting.
	changed = strings.ReplaceAll(changed, "max_log_lines: 50", "max_log_lines: 80")
	changed = strings.ReplaceAll(changed, "poll_interval_ms: 120000", "poll_interval_ms: 60000")
	changed = strings.ReplaceAll(changed, "db_path: sortie.db", "db_path: other.db")
	changed = strings.ReplaceAll(changed, "port: 7678", "port: 9999")
	changed = strings.ReplaceAll(changed, "level: info", "level: debug")
	mustWriteFile(t, path, []byte(changed))
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload (frozen fields): %v", err)
	}

	out := buf.String()
	if got := countRestartOnlyWarns(out); got != 1 {
		t.Fatalf("after frozen-field changes: %d WARNs, want 1\n%s", got, out)
	}
	for _, name := range []string{
		"reactions.ci_failure.max_log_lines",
		"reactions.review_comments",
		"db_path",
		"server.port",
		"logging.level",
	} {
		if !strings.Contains(out, name) {
			t.Errorf("WARN does not name %s:\n%s", name, out)
		}
	}
	for _, leaked := range []string{"other.db", "9999"} {
		if strings.Contains(out, leaked) {
			t.Errorf("WARN output contains value %q:\n%s", leaked, out)
		}
	}
}

func TestManager_InvalidReloadKeepsStartupBaselineWarnState(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	mustWriteFile(t, path, restartOnlyWorkflow("PROJ", "key", "", 5000))

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr, err := NewManager(path, logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Stop()

	// A reload that fails to load retains the last-good config, so the
	// startup comparison must not move.
	mustWriteFile(t, path, []byte("---\n[invalid yaml\n"))
	if err := mgr.Reload(); err == nil {
		t.Fatal("Reload of invalid workflow = nil error, want failure")
	}
	if got := mgr.Config().Tracker.Project; got != "PROJ" {
		t.Fatalf("after invalid reload: project = %q, want PROJ (last good)", got)
	}
	if got := countRestartOnlyWarns(buf.String()); got != 0 {
		t.Fatalf("after invalid reload: %d WARNs, want 0", got)
	}

	// And a valid restart-only change after the failure still warns
	// against the startup baseline.
	mustWriteFile(t, path, restartOnlyWorkflow("PROJ2", "key", "", 5000))
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload after recovery: %v", err)
	}
	if got := countRestartOnlyWarns(buf.String()); got != 1 {
		t.Fatalf("after recovery change: %d WARNs, want 1", got)
	}
}

func TestManager_RestartOnlyWarnCoversProviderBlocks(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	base := []byte(`---
polling:
  interval_ms: 5000
tracker:
  kind: jira
  endpoint: https://x.atlassian.net
  api_key: jira-key
  project: PROJ
  active_states: ["To Do"]
gitea:
  endpoint: https://gitea-v1.example
  api_key: GITEA_SECRET_1
reactions:
  review_comments:
    provider: gitea
    poll_interval_ms: 120000
---
Do the task for {{ .issue.title }}.
`)
	mustWriteFile(t, path, base)

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr, err := NewManager(path, logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Stop()

	// The SCM adapter behind review_comments is built once from the
	// gitea block, so changing that block warns even though the tracker
	// kind is jira.
	changed := strings.Replace(string(base), "https://gitea-v1.example", "https://gitea-v2.example", 1)
	mustWriteFile(t, path, []byte(changed))
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload (gitea endpoint): %v", err)
	}
	out := buf.String()
	if got := countRestartOnlyWarns(out); got != 1 {
		t.Fatalf("after gitea block change: %d WARNs, want 1\n%s", got, out)
	}
	if !strings.Contains(out, "gitea") {
		t.Errorf("WARN does not name the gitea block:\n%s", out)
	}
	for _, leaked := range []string{"gitea-v2", "GITEA_SECRET_1"} {
		if strings.Contains(out, leaked) {
			t.Errorf("WARN output contains value %q:\n%s", leaked, out)
		}
	}

	// Renaming the reaction provider to gitlab moves the tracked block
	// and warns again with the new set.
	renamed := strings.Replace(changed, "provider: gitea", "provider: gitlab", 1)
	renamed = strings.Replace(renamed, "gitea:\n  endpoint: https://gitea-v2.example\n  api_key: GITEA_SECRET_1\n",
		"gitlab:\n  endpoint: https://gitlab.example\n", 1)
	mustWriteFile(t, path, []byte(renamed))
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload (provider rename): %v", err)
	}
	out = buf.String()
	if got := countRestartOnlyWarns(out); got != 2 {
		t.Fatalf("after provider rename: %d WARNs, want 2\n%s", got, out)
	}
	if !strings.Contains(out, "gitlab") {
		t.Errorf("second WARN does not name the gitlab block:\n%s", out)
	}
}

func TestManager_RestartOnlyShadowedKeysDoNotWarn(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	base := []byte(`---
polling:
  interval_ms: 5000
db_path: sortie.db
server:
  port: 7678
---
Do the task for {{ .issue.title }}.
`)
	mustWriteFile(t, path, base)

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr, err := NewManager(path, logger, WithRestartOnlyShadowed("server.port"))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Stop()

	// An explicit CLI flag wins over the workflow value, so changing
	// server.port in the workflow changes nothing at runtime and must
	// not warn.
	changed := strings.Replace(string(base), "port: 7678", "port: 9999", 1)
	mustWriteFile(t, path, []byte(changed))
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload (shadowed port): %v", err)
	}
	if got := countRestartOnlyWarns(buf.String()); got != 0 {
		t.Fatalf("after shadowed server.port change: %d WARNs, want 0", got)
	}

	// A non-shadowed restart-only change still warns, naming only
	// itself.
	changed = strings.Replace(changed, "db_path: sortie.db", "db_path: other.db", 1)
	mustWriteFile(t, path, []byte(changed))
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload (db_path): %v", err)
	}
	out := buf.String()
	if got := countRestartOnlyWarns(out); got != 1 {
		t.Fatalf("after db_path change: %d WARNs, want 1\n%s", got, out)
	}
	if !strings.Contains(out, "db_path") {
		t.Errorf("WARN does not name db_path:\n%s", out)
	}
	if strings.Contains(out, "server.port") {
		t.Errorf("WARN names shadowed server.port:\n%s", out)
	}
}

// TestManager_RestartOnlyBaselineFromBootConfig pins the boot-window
// reseed: a reload landing between manager construction and adapter
// construction warns against the startup baseline at load time, but
// once boot reseeds the baseline from the config the adapters were
// actually built from, later reloads compare against that config and
// do not re-name the settings already in effect.
func TestManager_RestartOnlyBaselineFromBootConfig(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	mustWriteFile(t, path, restartOnlyWorkflow("PROJ", "key-one", "", 5000))

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr, err := NewManager(path, logger)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Stop()

	reload := func(step string, content []byte) {
		t.Helper()
		mustWriteFile(t, path, content)
		if err := mgr.Reload(); err != nil {
			t.Fatalf("%s: Reload: %v", step, err)
		}
	}

	// The boot-window reload: warns against the initial-load baseline.
	reload("boot-window reload", restartOnlyWorkflow("PROJ2", "key-one", "", 5000))
	if got := countRestartOnlyWarns(buf.String()); got != 1 {
		t.Fatalf("after boot-window reload: %d WARNs, want 1", got)
	}

	// Boot reseeds the baseline from the config adapters are built from.
	mgr.SetRestartOnlyBaseline(mgr.Config())

	// A later restart-only change warns once, naming only the new
	// difference; tracker.project is already in effect and must not be
	// named again.
	reload("api_key change", restartOnlyWorkflow("PROJ2", "key-two", "", 5000))
	out := buf.String()
	if got := countRestartOnlyWarns(out); got != 2 {
		t.Fatalf("after api_key change: %d WARNs, want 2\n%s", got, out)
	}
	if got := strings.Count(out, "tracker.project"); got != 1 {
		t.Errorf("tracker.project named %d times, want 1 (only the boot-window WARN):\n%s", got, out)
	}
	if !strings.Contains(out, "tracker.api_key") {
		t.Errorf("second WARN does not name tracker.api_key:\n%s", out)
	}
}
