package orchestrator

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/redact"
)

// mcpParams returns a valid MCPConfigParams with the given workspace path.
func mcpParams(workspacePath string) MCPConfigParams {
	return MCPConfigParams{
		BinaryPath:    "/usr/local/bin/sortie",
		WorkflowPath:  "/srv/workflow/WORKFLOW.md",
		WorkspacePath: workspacePath,
		IssueID:       "issue-42",
		Identifier:    "PROJ-42",
		DBPath:        "/var/db/sortie.sqlite",
	}
}

// readMCPConfig reads and parses the mcp.json from the workspace dir.
func readMCPConfig(t *testing.T, workspacePath string) map[string]any {
	t.Helper()
	path := filepath.Join(workspacePath, ".sortie", "mcp.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("Unmarshal mcp.json: %v", err)
	}
	return m
}

// mcpServers extracts the mcpServers object from a parsed mcp.json.
func mcpServers(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	servers, ok := m["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("mcpServers is not an object: %v", m["mcpServers"])
	}
	return servers
}

// assertNoToolServerEntry fails t when the workspace file holds a
// sortie-tools entry or any of the given secret values.
func assertNoToolServerEntry(t *testing.T, workspacePath string, secrets ...string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workspacePath, ".sortie", "mcp.json"))
	if err != nil {
		t.Fatalf("ReadFile(mcp.json): %v", err)
	}
	if strings.Contains(string(data), "sortie-tools") {
		t.Errorf("mcp.json holds a sortie-tools entry: %s", data)
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(string(data), secret) {
			t.Errorf("mcp.json leaks a secret value %q: %s", secret, data)
		}
	}
}

func TestGenerateMCPConfig(t *testing.T) {
	t.Parallel()

	t.Run("returns_correct_output_path", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		out, err := GenerateMCPConfig(mcpParams(dir))
		if err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}
		want := filepath.Join(dir, ".sortie", "mcp.json")
		if out != want {
			t.Errorf("GenerateMCPConfig() = %q, want %q", out, want)
		}
	})

	t.Run("no_sortie_tools_entry_without_operator_config", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if _, err := GenerateMCPConfig(mcpParams(dir)); err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}
		if got := mcpServers(t, readMCPConfig(t, dir)); len(got) != 0 {
			t.Errorf("mcpServers = %v, want empty: the tool server launch travels in memory, never in the file", got)
		}
	})

	t.Run("no_orchestrator_secrets_in_written_file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		p := mcpParams(dir)
		secrets := []string{"admin-grant-secret", "webhook-hmac-secret", "tracker-key-secret"}
		p.ProcessEnv = map[string]string{
			"SORTIE_ADMIN_GRANT_TOKENS": secrets[0],
			"SORTIE_WEBHOOK_SECRET":     secrets[1],
			"SORTIE_TRACKER_API_KEY":    secrets[2],
			"SORTIE_ISSUE_ID":           "stale-id",
		}
		if _, err := GenerateMCPConfig(p); err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}
		assertNoToolServerEntry(t, dir, secrets...)
		assertNoToolServerEntry(t, dir, "stale-id")
	})

	t.Run("file_created_at_expected_path", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		_, err := GenerateMCPConfig(mcpParams(dir))
		if err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}
		path := filepath.Join(dir, ".sortie", "mcp.json")
		if _, err := os.Stat(path); err != nil {
			t.Errorf("mcp.json not found at %q: %v", path, err)
		}
	})

	t.Run("tmp_file_removed_after_atomic_write", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		_, err := GenerateMCPConfig(mcpParams(dir))
		if err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}
		tmpPath := filepath.Join(dir, ".sortie", "mcp.json.tmp")
		if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
			t.Errorf("tmp file %q still exists after atomic write", tmpPath)
		}
	})

	t.Run("merge_with_operator_config", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		operatorConfig := map[string]any{
			"mcpServers": map[string]any{
				"operator-service": map[string]any{
					"type":    "stdio",
					"command": "/usr/bin/op-tool",
				},
			},
		}
		operatorPath := filepath.Join(dir, "operator-mcp.json")
		data, _ := json.Marshal(operatorConfig)
		if err := os.WriteFile(operatorPath, data, 0o644); err != nil {
			t.Fatalf("WriteFile operator config: %v", err)
		}

		p := mcpParams(dir)
		p.OperatorMCPConfigPath = operatorPath

		_, err := GenerateMCPConfig(p)
		if err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}

		servers := mcpServers(t, readMCPConfig(t, dir))
		if _, ok := servers["operator-service"]; !ok {
			t.Error("operator-service missing from merged config")
		}
		if _, ok := servers["sortie-tools"]; ok {
			t.Error("sortie-tools present in merged config, want it only in the in-memory launch")
		}
	})

	t.Run("merge_operator_without_mcp_servers_key", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		operatorPath := filepath.Join(dir, "op.json")
		if err := os.WriteFile(operatorPath, []byte(`{"otherKey":"value"}`), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		p := mcpParams(dir)
		p.OperatorMCPConfigPath = operatorPath

		_, err := GenerateMCPConfig(p)
		if err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}

		merged := readMCPConfig(t, dir)
		if got := mcpServers(t, merged); len(got) != 0 {
			t.Errorf("mcpServers = %v, want empty", got)
		}
		if merged["otherKey"] != "value" {
			t.Errorf("otherKey = %q, want %q", merged["otherKey"], "value")
		}
	})

	t.Run("collision_with_sortie_tools_name_returns_error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		operatorConfig := map[string]any{
			"mcpServers": map[string]any{
				"sortie-tools": map[string]any{"type": "stdio", "command": "/other"},
			},
		}
		operatorPath := filepath.Join(dir, "op.json")
		data, _ := json.Marshal(operatorConfig)
		if err := os.WriteFile(operatorPath, data, 0o644); err != nil {
			t.Fatalf("WriteFile(operator config): %v", err)
		}
		p := mcpParams(dir)
		p.OperatorMCPConfigPath = operatorPath

		_, err := GenerateMCPConfig(p)
		if err == nil {
			t.Fatal("GenerateMCPConfig() = nil, want error for sortie-tools name collision")
		}
	})

	t.Run("operator_unreadable_returns_error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		p := mcpParams(dir)
		p.OperatorMCPConfigPath = filepath.Join(dir, "nonexistent.json")

		_, err := GenerateMCPConfig(p)
		if err == nil {
			t.Fatal("GenerateMCPConfig() = nil, want error when operator config is unreadable")
		}
	})

	t.Run("operator_invalid_json_returns_error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		operatorPath := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(operatorPath, []byte(`{invalid`), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		p := mcpParams(dir)
		p.OperatorMCPConfigPath = operatorPath

		_, err := GenerateMCPConfig(p)
		if err == nil {
			t.Fatal("GenerateMCPConfig() = nil, want error when operator config is invalid JSON")
		}
	})

	t.Run("operator_mcp_servers_not_object_returns_error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		operatorPath := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(operatorPath, []byte(`{"mcpServers":"not-an-object"}`), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		p := mcpParams(dir)
		p.OperatorMCPConfigPath = operatorPath

		_, err := GenerateMCPConfig(p)
		if err == nil {
			t.Fatal("GenerateMCPConfig() = nil, want error when mcpServers is not an object")
		}
	})

	t.Run("gitignore_created_in_sortie_dir", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		_, err := GenerateMCPConfig(mcpParams(dir))
		if err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}

		path := filepath.Join(dir, ".sortie", ".gitignore")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf(".sortie/.gitignore not found: %v", err)
		}
		if got := string(data); got != "*\n" {
			t.Errorf(".gitignore content = %q, want %q", got, "*\n")
		}
	})

	t.Run("gitignore_idempotent_on_repeated_calls", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		if _, err := GenerateMCPConfig(mcpParams(dir)); err != nil {
			t.Fatalf("GenerateMCPConfig (first call): %v", err)
		}
		if _, err := GenerateMCPConfig(mcpParams(dir)); err != nil {
			t.Fatalf("GenerateMCPConfig (second call): %v", err)
		}

		data, err := os.ReadFile(filepath.Join(dir, ".sortie", ".gitignore"))
		if err != nil {
			t.Fatalf(".sortie/.gitignore not found after second call: %v", err)
		}
		if got := string(data); got != "*\n" {
			t.Errorf(".sortie/.gitignore content after second call = %q, want %q", got, "*\n")
		}
	})

	t.Run("gitignore_write_failure_propagates_error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		blockPath := filepath.Join(dir, ".sortie", ".gitignore")
		if err := os.MkdirAll(blockPath, 0o750); err != nil {
			t.Fatalf("MkdirAll (blocker): %v", err)
		}

		_, err := GenerateMCPConfig(mcpParams(dir))
		if err == nil {
			t.Fatal("GenerateMCPConfig() = nil, want error when .gitignore path is a directory")
		}
		if !strings.Contains(err.Error(), "writing .sortie gitignore") {
			t.Errorf("error = %q, want to contain %q", err.Error(), "writing .sortie gitignore")
		}
	})
}

// writeWorkflowFixture writes a WORKFLOW.md whose tracker,
// notifications, questions, and tracker-kind extension sections
// reference distinct variables, and whose agent section references
// one the tool server must not receive.
func writeWorkflowFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	content := `---
tracker:
  kind: github
  api_key: $TRACKER_PAT_CUSTOM
  endpoint: ${TRACKER_ENDPOINT_CUSTOM}
notifications:
  - kind: webhook
    config:
      url: $HOOK_URL
questions:
  enabled: true
  label: $Q_LABEL
github:
  token: $GH_EXTENSION_TOKEN
agent:
  kind: $AGENT_ONLY_TOKEN
  command: $AGENT_COMMAND_TOKEN
---
prompt
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(WORKFLOW.md): %v", err)
	}
	return path
}

// writeWorkflowContent writes a WORKFLOW.md with exactly the given
// content and returns its path.
func writeWorkflowContent(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "WORKFLOW.md")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(WORKFLOW.md): %v", err)
	}
	return path
}

func TestBuildToolServerLaunch(t *testing.T) {
	t.Parallel()

	t.Run("command_and_args", func(t *testing.T) {
		t.Parallel()
		p := mcpParams(t.TempDir())
		launch := BuildToolServerLaunch(p)
		if launch.Command != p.BinaryPath {
			t.Errorf("Command = %q, want %q", launch.Command, p.BinaryPath)
		}
		want := []string{"mcp-server", "--workflow", p.WorkflowPath}
		if len(launch.Args) != len(want) {
			t.Fatalf("Args = %v, want %v", launch.Args, want)
		}
		for i := range want {
			if launch.Args[i] != want[i] {
				t.Errorf("Args[%d] = %q, want %q", i, launch.Args[i], want[i])
			}
		}
	})

	t.Run("session_variables", func(t *testing.T) {
		t.Parallel()
		p := mcpParams(t.TempDir())
		p.DispatchID = "dispatch-abc"
		p.AgentKind = "codex"
		attempt := 2
		p.Attempt = &attempt
		launch := BuildToolServerLaunch(p)

		checks := map[string]string{
			"SORTIE_ISSUE_ID":           p.IssueID,
			"SORTIE_ISSUE_IDENTIFIER":   p.Identifier,
			"SORTIE_WORKSPACE":          p.WorkspacePath,
			"SORTIE_DB_PATH":            p.DBPath,
			"SORTIE_DISPATCH_ID":        "dispatch-abc",
			"SORTIE_SESSION_AGENT_KIND": "codex",
			"SORTIE_ATTEMPT":            "2",
		}
		for name, want := range checks {
			if got := launch.Env[name]; got != want {
				t.Errorf("Env[%q] = %q, want %q", name, got, want)
			}
		}
	})

	t.Run("attempt_absent_when_nil", func(t *testing.T) {
		t.Parallel()
		launch := BuildToolServerLaunch(mcpParams(t.TempDir()))
		if _, present := launch.Env["SORTIE_ATTEMPT"]; present {
			t.Errorf("Env holds SORTIE_ATTEMPT = %q, want absent when Attempt is nil", launch.Env["SORTIE_ATTEMPT"])
		}
	})

	t.Run("least_privilege_environment", func(t *testing.T) {
		t.Parallel()
		p := mcpParams(t.TempDir())
		p.WorkflowPath = writeWorkflowFixture(t)
		p.ProcessEnv = map[string]string{
			// Referenced by the sections the tool server reads.
			"TRACKER_PAT_CUSTOM":      "tracker-pat",
			"TRACKER_ENDPOINT_CUSTOM": "https://tracker.example",
			"HOOK_URL":                "https://hook.example/secret-path",
			"Q_LABEL":                 "needs-answer",
			"GH_EXTENSION_TOKEN":      "extension-token",
			// Referenced only by the agent section, which the tool
			// server does not read.
			"AGENT_ONLY_TOKEN":    "agent-token",
			"AGENT_COMMAND_TOKEN": "agent-command",
			// Curated env overrides for the sections it does read.
			"SORTIE_TRACKER_API_KEY":  "override-key",
			"SORTIE_AGENT_MAX_TOKENS": "12345",
			// Unrelated orchestrator secrets: never copied.
			"SORTIE_ADMIN_GRANT_TOKENS": "admin-secret",
			"SORTIE_WEBHOOK_SECRET":     "hmac-secret",
			"SORTIE_TRACKER_TOKEN":      "unreferenced-token",
			"SORTIE_SESSION_ID":         "stale-session",
			"SORTIE_TOOL_SERVER_BEARER": "stale-bearer",
			"UNRELATED_SECRET":          "unrelated",
			// Runtime variables.
			"PATH":   "/usr/bin:/bin",
			"HOME":   "/home/op",
			"TMPDIR": "/tmp",
		}
		launch := BuildToolServerLaunch(p)

		included := map[string]string{
			"TRACKER_PAT_CUSTOM":      "tracker-pat",
			"TRACKER_ENDPOINT_CUSTOM": "https://tracker.example",
			"HOOK_URL":                "https://hook.example/secret-path",
			"Q_LABEL":                 "needs-answer",
			"GH_EXTENSION_TOKEN":      "extension-token",
			"SORTIE_TRACKER_API_KEY":  "override-key",
			"SORTIE_AGENT_MAX_TOKENS": "12345",
			"PATH":                    "/usr/bin:/bin",
			"HOME":                    "/home/op",
			"TMPDIR":                  "/tmp",
		}
		for name, want := range included {
			if got := launch.Env[name]; got != want {
				t.Errorf("Env[%q] = %q, want %q", name, got, want)
			}
		}

		excluded := []string{
			"AGENT_ONLY_TOKEN", "AGENT_COMMAND_TOKEN",
			"SORTIE_ADMIN_GRANT_TOKENS", "SORTIE_WEBHOOK_SECRET",
			"SORTIE_TRACKER_TOKEN", "SORTIE_SESSION_ID",
			"SORTIE_TOOL_SERVER_BEARER", "UNRELATED_SECRET",
		}
		for _, name := range excluded {
			if _, present := launch.Env[name]; present {
				t.Errorf("Env[%q] = %q, want absent (least privilege)", name, launch.Env[name])
			}
		}
	})

	t.Run("tracker_kind_override_selects_extension_section", func(t *testing.T) {
		t.Parallel()
		// SORTIE_TRACKER_KIND replaces tracker.kind before the tool
		// server merges adapter extensions, so the referenced-$VAR
		// scan must follow the override, not the literal in the file.
		p := mcpParams(t.TempDir())
		p.WorkflowPath = writeWorkflowContent(t, `---
tracker:
  kind: file
file:
  token: $FILE_TOKEN
github:
  token: $EXT_TOKEN
---
prompt
`)
		p.ProcessEnv = map[string]string{
			"SORTIE_TRACKER_KIND": "github",
			"EXT_TOKEN":           "extension-secret",
			"FILE_TOKEN":          "file-secret",
		}
		launch := BuildToolServerLaunch(p)
		if got := launch.Env["EXT_TOKEN"]; got != "extension-secret" {
			t.Errorf("Env[EXT_TOKEN] = %q, want the github extension section's token (SORTIE_TRACKER_KIND=github)", got)
		}
		if got := launch.Env["SORTIE_TRACKER_KIND"]; got != "github" {
			t.Errorf("Env[SORTIE_TRACKER_KIND] = %q, want %q", got, "github")
		}
		if _, present := launch.Env["FILE_TOKEN"]; present {
			t.Errorf("Env[FILE_TOKEN] = %q, want absent: the override names github, so the file section is never read", launch.Env["FILE_TOKEN"])
		}
	})

	t.Run("tracker_kind_var_reference_selects_extension_section", func(t *testing.T) {
		t.Parallel()
		p := mcpParams(t.TempDir())
		p.WorkflowPath = writeWorkflowContent(t, `---
tracker:
  kind: $TRACKER_KIND_VAR
jira:
  api_token: $JIRA_EXT_TOKEN
---
prompt
`)
		p.ProcessEnv = map[string]string{
			"TRACKER_KIND_VAR": "jira",
			"JIRA_EXT_TOKEN":   "jira-secret",
		}
		launch := BuildToolServerLaunch(p)
		if got := launch.Env["JIRA_EXT_TOKEN"]; got != "jira-secret" {
			t.Errorf("Env[JIRA_EXT_TOKEN] = %q, want the jira extension section's token (tracker.kind=$TRACKER_KIND_VAR=jira)", got)
		}
		if got := launch.Env["TRACKER_KIND_VAR"]; got != "jira" {
			t.Errorf("Env[TRACKER_KIND_VAR] = %q, want %q: the tracker section itself is scanned", got, "jira")
		}
	})

	t.Run("tracker_kind_override_naming_core_section_pulls_no_secrets", func(t *testing.T) {
		t.Parallel()
		for _, hostile := range []string{"agent", "hooks"} {
			p := mcpParams(t.TempDir())
			p.WorkflowPath = writeWorkflowContent(t, `---
tracker:
  kind: file
agent:
  command: $AGENT_SECRET
hooks:
  url: $HOOK_SECRET
---
prompt
`)
			p.ProcessEnv = map[string]string{
				"SORTIE_TRACKER_KIND": hostile,
				"AGENT_SECRET":        "agent-secret",
				"HOOK_SECRET":         "hook-secret",
			}
			launch := BuildToolServerLaunch(p)
			for _, name := range []string{"AGENT_SECRET", "HOOK_SECRET"} {
				if _, present := launch.Env[name]; present {
					t.Errorf("SORTIE_TRACKER_KIND=%s: Env[%q] = %q, want absent: a core section is never scanned as a tracker extension", hostile, name, launch.Env[name])
				}
			}
		}
	})

	t.Run("session_variables_override_pool", func(t *testing.T) {
		t.Parallel()
		p := mcpParams(t.TempDir())
		p.ProcessEnv = map[string]string{
			"SORTIE_ISSUE_ID":    "stale-id",
			"SORTIE_DISPATCH_ID": "stale-dispatch",
		}
		launch := BuildToolServerLaunch(p)
		if got := launch.Env["SORTIE_ISSUE_ID"]; got != p.IssueID {
			t.Errorf("Env[SORTIE_ISSUE_ID] = %q, want %q (per-session wins)", got, p.IssueID)
		}
		if got := launch.Env["SORTIE_DISPATCH_ID"]; got != p.DispatchID {
			t.Errorf("Env[SORTIE_DISPATCH_ID] = %q, want %q (per-session wins, even when empty)", got, p.DispatchID)
		}
	})

	t.Run("unreadable_workflow_still_builds_session_environment", func(t *testing.T) {
		t.Parallel()
		p := mcpParams(t.TempDir())
		p.ProcessEnv = map[string]string{"SORTIE_ADMIN_GRANT_TOKENS": "admin-secret"}
		launch := BuildToolServerLaunch(p)
		if launch.Env["SORTIE_ISSUE_ID"] != p.IssueID {
			t.Errorf("Env[SORTIE_ISSUE_ID] = %q, want %q", launch.Env["SORTIE_ISSUE_ID"], p.IssueID)
		}
		if _, present := launch.Env["SORTIE_ADMIN_GRANT_TOKENS"]; present {
			t.Error("Env holds SORTIE_ADMIN_GRANT_TOKENS, want absent")
		}
	})

	t.Run("launch_credentials_registered_for_redaction", func(t *testing.T) {
		t.Parallel()
		p := mcpParams(t.TempDir())
		secret := mcpconfigSecret(t)
		p.ProcessEnv = map[string]string{"SORTIE_TRACKER_API_KEY": secret}
		_ = BuildToolServerLaunch(p)
		if got := redact.Mask(secret); got == secret {
			t.Errorf("launch credential stayed unmasked: %q", got)
		}
	})
}

func TestGenerateMCPConfig_RegistersToolServerCredentials(t *testing.T) {
	t.Parallel()

	t.Run("operator config: env, headers, and url userinfo registered from every server", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		envValue := mcpconfigSecret(t)
		headerValue := mcpconfigSecret(t)
		user := mcpconfigSecret(t)
		pass := mcpconfigSecret(t)
		plainValue := mcpconfigSecret(t)

		operatorConfig := map[string]any{
			"mcpServers": map[string]any{
				"operator-service": map[string]any{
					"type":    "stdio",
					"command": "/usr/bin/op-tool",
					"env": map[string]any{
						"API_TOKEN":     envValue,
						"EXAMPLE_LABEL": plainValue,
					},
					"headers": map[string]any{
						"Authorization": "Bearer " + headerValue,
					},
					"url": "https://" + user + ":" + pass + "@example.com/mcp",
				},
			},
		}
		operatorPath := filepath.Join(dir, "operator-mcp.json")
		data, _ := json.Marshal(operatorConfig)
		if err := os.WriteFile(operatorPath, data, 0o644); err != nil {
			t.Fatalf("WriteFile(operator config): %v", err)
		}

		p := mcpParams(dir)
		p.OperatorMCPConfigPath = operatorPath

		if _, err := GenerateMCPConfig(p); err != nil {
			t.Fatalf("GenerateMCPConfig: %v", err)
		}

		if got := redact.Mask(envValue); got == envValue {
			t.Errorf("env[\"API_TOKEN\"] stayed unmasked: %q", got)
		}
		if got := redact.Mask(plainValue); got != plainValue {
			t.Errorf("env[\"EXAMPLE_LABEL\"] (a non-secret-named key) was masked: %q, want unchanged", got)
		}
		if got := redact.Mask(headerValue); got == headerValue {
			t.Errorf("headers[\"Authorization\"] bare token stayed unmasked: %q", got)
		}
		if got := redact.Mask(user + ":" + pass); got == user+":"+pass {
			t.Errorf("url userinfo stayed unmasked: %q", got)
		}
	})
}

func mcpconfigSecret(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return "mcpconfig-secret-" + hex.EncodeToString(buf)
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		t.Fatalf("symlink(%q, %q): %v", target, link, err)
	}
}

func TestGenerateMCPConfig_SymlinkContainment(t *testing.T) {
	t.Parallel()

	for _, name := range []string{".gitignore", "mcp.json", "mcp.json.tmp"} {
		t.Run("symlink_at_"+name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			sortieDirPath := filepath.Join(dir, ".sortie")
			if err := os.MkdirAll(sortieDirPath, 0o750); err != nil {
				t.Fatalf("MkdirAll(.sortie): %v", err)
			}

			outsideDir := t.TempDir()
			targetPath := filepath.Join(outsideDir, "target-"+name)
			if err := os.WriteFile(targetPath, []byte("outside-content"), 0o600); err != nil {
				t.Fatalf("WriteFile(target): %v", err)
			}

			linkPath := filepath.Join(sortieDirPath, name)
			mustSymlink(t, targetPath, linkPath)

			if _, err := GenerateMCPConfig(mcpParams(dir)); err != nil {
				t.Fatalf("GenerateMCPConfig(symlink at %q) = %v, want nil", name, err)
			}

			targetData, err := os.ReadFile(targetPath)
			if err != nil {
				t.Fatalf("ReadFile(target): %v", err)
			}
			if string(targetData) != "outside-content" {
				t.Errorf("symlink target for %q content = %q, want unchanged %q", name, targetData, "outside-content")
			}

			if name == "mcp.json.tmp" {
				fi, err := os.Lstat(linkPath)
				if err != nil {
					t.Fatalf("Lstat(%q): %v", name, err)
				}
				if fi.Mode()&os.ModeSymlink == 0 {
					t.Errorf("%q is no longer a symlink, want untouched", name)
				}
				return
			}

			fi, err := os.Lstat(linkPath)
			if err != nil {
				t.Fatalf("Lstat(%q): %v", name, err)
			}
			if !fi.Mode().IsRegular() {
				t.Errorf("%q mode = %v, want a regular file", name, fi.Mode())
			}

			destData, err := os.ReadFile(linkPath)
			if err != nil {
				t.Fatalf("ReadFile(%q): %v", name, err)
			}
			if name == ".gitignore" {
				if string(destData) != "*\n" {
					t.Errorf(".gitignore content = %q, want %q", destData, "*\n")
				}
			} else {
				var m map[string]any
				if err := json.Unmarshal(destData, &m); err != nil {
					t.Fatalf("Unmarshal(mcp.json) after replacing symlink: %v", err)
				}
				if _, present := mcpServers(t, m)["sortie-tools"]; present {
					t.Error("mcp.json after replacing symlink holds a sortie-tools entry, want none")
				}
			}
		})
	}

	t.Run("sortie_dir_itself_a_symlink_to_a_directory", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		targetDir := t.TempDir()
		mustSymlink(t, targetDir, filepath.Join(dir, ".sortie"))

		if _, err := GenerateMCPConfig(mcpParams(dir)); err == nil {
			t.Fatal("GenerateMCPConfig(.sortie is a symlink to a directory) = nil, want error")
		}

		entries, err := os.ReadDir(targetDir)
		if err != nil {
			t.Fatalf("ReadDir(target directory): %v", err)
		}
		if len(entries) != 0 {
			t.Errorf(".sortie symlink target directory gained entries: %v, want none", entries)
		}
	})
}

// TestGenerateMCPConfig_AbsentWorkspaceIsAnError proves GenerateMCPConfig no
// longer recreates a missing workspace directory: it fails instead of
// producing an empty tree for the agent to run in.
func TestGenerateMCPConfig_AbsentWorkspaceIsAnError(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "does-not-exist")

	_, err := GenerateMCPConfig(mcpParams(dir))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("GenerateMCPConfig(absent workspace) = %v, want wrapping fs.ErrNotExist", err)
	}
	if _, statErr := os.Lstat(dir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("Lstat(workspace) = %v, want fs.ErrNotExist (no directory created)", statErr)
	}
}

func TestCollectSortieEnv(t *testing.T) {
	// t.Setenv cannot be used with t.Parallel.

	t.Run("collect_sortie_env_filters_prefix", func(t *testing.T) {
		t.Setenv("SORTIE_X", "x-val")
		t.Setenv("OTHER_Y", "y-val")

		got := CollectSortieEnv()

		if v, ok := got["SORTIE_X"]; !ok || v != "x-val" {
			t.Errorf("SORTIE_X = %q, want %q", got["SORTIE_X"], "x-val")
		}
		if _, present := got["OTHER_Y"]; present {
			t.Error("OTHER_Y present in CollectSortieEnv() result, want filtered out")
		}
	})
}

func TestCollectProcessEnv(t *testing.T) {
	// t.Setenv cannot be used with t.Parallel.
	t.Setenv("SORTIE_POOL_PROBE", "pool-val")
	t.Setenv("OTHER_POOL_PROBE", "other-pool-val")

	got := CollectProcessEnv()
	if got["SORTIE_POOL_PROBE"] != "pool-val" {
		t.Errorf("CollectProcessEnv()[SORTIE_POOL_PROBE] = %q, want %q", got["SORTIE_POOL_PROBE"], "pool-val")
	}
	if got["OTHER_POOL_PROBE"] != "other-pool-val" {
		t.Errorf("CollectProcessEnv()[OTHER_POOL_PROBE] = %q, want %q", got["OTHER_POOL_PROBE"], "other-pool-val")
	}
}

func TestResolveToolServerBinary(t *testing.T) {
	t.Parallel()

	t.Run("explicit_path_wins_over_the_running_executable", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		explicit := filepath.Join(dir, "sortie")
		if err := os.WriteFile(explicit, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // a fixture the test executes nothing from
			t.Fatalf("write the fixture binary: %v", err)
		}
		got, err := resolveToolServerBinary(explicit)
		if err != nil {
			t.Fatalf("resolveToolServerBinary(%q): %v", explicit, err)
		}
		want, err := filepath.EvalSymlinks(explicit)
		if err != nil {
			t.Fatalf("resolve the fixture path: %v", err)
		}
		if got != want {
			t.Errorf("resolveToolServerBinary() = %q, want %q", got, want)
		}
	})

	t.Run("explicit_symlink_resolves_to_its_target", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "sortie-real")
		if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // a fixture the test executes nothing from
			t.Fatalf("write the fixture binary: %v", err)
		}
		link := filepath.Join(dir, "sortie")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink the fixture binary: %v", err)
		}
		got, err := resolveToolServerBinary(link)
		if err != nil {
			t.Fatalf("resolveToolServerBinary(%q): %v", link, err)
		}
		want, err := filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatalf("resolve the target path: %v", err)
		}
		if got != want {
			t.Errorf("resolveToolServerBinary() = %q, want %q", got, want)
		}
	})

	t.Run("empty_falls_back_to_the_running_executable", func(t *testing.T) {
		t.Parallel()
		running, err := os.Executable()
		if err != nil {
			t.Skipf("this platform reports no running executable: %v", err)
		}
		want, err := filepath.EvalSymlinks(running)
		if err != nil {
			t.Fatalf("resolve the running executable: %v", err)
		}
		got, err := resolveToolServerBinary("")
		if err != nil {
			t.Fatalf("resolveToolServerBinary(\"\"): %v", err)
		}
		if got != want {
			t.Errorf("resolveToolServerBinary() = %q, want %q", got, want)
		}
	})

	t.Run("a_relative_explicit_path_is_refused_rather_than_resolved_against_the_cwd", func(t *testing.T) {
		t.Parallel()
		got, err := resolveToolServerBinary("sortie")
		if err == nil {
			t.Fatalf("resolveToolServerBinary(%q) = %q, nil error, want an error", "sortie", got)
		}
		if !strings.Contains(err.Error(), "absolute") {
			t.Errorf("error = %q, want it to say the path is not absolute", err)
		}
		if got != "" {
			t.Errorf("resolveToolServerBinary() = %q, want an empty path alongside the error", got)
		}
	})

	t.Run("an_absent_explicit_path_is_an_error_not_a_silent_fallback", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "not-here")
		got, err := resolveToolServerBinary(missing)
		if err == nil {
			t.Fatal("resolveToolServerBinary(missing) = nil error, want an error")
		}
		if got != "" {
			t.Errorf("resolveToolServerBinary() = %q, want an empty path alongside the error", got)
		}
	})
}
