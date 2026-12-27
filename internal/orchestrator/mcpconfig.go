package orchestrator

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sortie-ai/sortie/internal/agent/mcpconfig"
	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/redact"
	"github.com/sortie-ai/sortie/internal/workflow"
	"github.com/sortie-ai/sortie/internal/workspacekit"
)

// resolveToolServerBinary returns the absolute, symlink-free path to the
// binary the agent runtime spawns as the tool server. An explicit path
// wins; otherwise it is the running executable, which is the right
// answer whenever the runtime runs on the same host and deployment as
// the orchestrator. Naming the binary rather than relying on a PATH
// lookup is what lets the runtime spawn it from a working directory
// that is not the orchestrator's own.
func resolveToolServerBinary(explicit string) (string, error) {
	path := explicit
	if path == "" {
		running, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolve executable: %w", err)
		}
		path = running
	} else if !filepath.IsAbs(path) {
		// The runtime spawns this command from the workspace, not from
		// the orchestrator's working directory, so a relative path
		// would resolve against a directory neither of them agreed on.
		return "", fmt.Errorf("tool server binary %q is not an absolute path", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve symlinks: %w", err)
	}
	return resolved, nil
}

// MCPConfigParams holds the inputs for [GenerateMCPConfig] and
// [BuildToolServerLaunch].
type MCPConfigParams struct {
	// BinaryPath is the absolute path to the sortie binary.
	BinaryPath string

	// WorkflowPath is the absolute path to the WORKFLOW.md file.
	WorkflowPath string

	// WorkspacePath is the absolute path to the workspace directory.
	WorkspacePath string

	// IssueID is the tracker-internal issue ID.
	IssueID string

	// Identifier is the human-readable issue key.
	Identifier string

	// DBPath is the absolute path to the SQLite database.
	DBPath string

	// DispatchID is written to the tool server environment as
	// SORTIE_DISPATCH_ID.
	DispatchID string

	// Attempt is the retry attempt number for this worker session.
	// Nil on the first run; non-nil on retries and continuations.
	// When non-nil, written to the tool server environment as
	// SORTIE_ATTEMPT.
	Attempt *int

	// AgentKind is the dispatch-frozen agent kind for this session.
	// Written to the tool server environment as
	// SORTIE_SESSION_AGENT_KIND so the notify_operator envelope can
	// record the agent that actually ran the session. Empty when no
	// agent kind is resolved.
	AgentKind string

	// OperatorMCPConfigPath is the path to the operator-provided MCP
	// config file. Empty when no operator config is specified.
	OperatorMCPConfigPath string

	// ProcessEnv is the pool of environment values the tool server may
	// draw from: the orchestrator's process environment plus any .env
	// entries. Only the per-session variables,
	// [toolServerEnvOverrides], the runtime variables in
	// [toolServerRuntimeEnv], and the $VAR references the workflow
	// sections the tool server reads actually make are copied out of
	// it; every other entry stays in the orchestrator. Per-session
	// variables take precedence over same-named pool entries.
	ProcessEnv map[string]string
}

// toolServerWorkflowSections are the WORKFLOW.md front-matter sections
// the mcp-server process reads. A $VAR reference inside one of
// them names a pool entry the tool server needs in order to resolve
// the same value the orchestrator resolved.
var toolServerWorkflowSections = []string{"tracker", "notifications", "questions"}

// coreWorkflowSections are the top-level WORKFLOW.md sections that
// belong to Sortie itself rather than to a tracker adapter. An
// effective tracker kind naming one of them is hostile or mistaken
// (a SORTIE_TRACKER_KIND override can name any string), and its
// section is never scanned for $VAR references to copy into the
// tool server environment: the tracker, notifications, and
// questions sections above are the only core sections the tool
// server reads.
var coreWorkflowSections = map[string]bool{
	"tracker": true, "notifications": true, "questions": true,
	"agent": true, "hooks": true, "server": true, "polling": true,
	"workspace": true, "codex": true, "claude": true, "logging": true,
	"db": true, "budget": true, "readiness": true, "refinement": true,
	"review": true,
}

// toolServerEnvOverrides are the SORTIE_* environment overrides (see
// the config package's override registry) that set fields the
// mcp-server reads: the tracker connection and the agent budget
// ceilings cost_budget reports. The mcp-server applies the same
// overrides from its own environment, so it must receive the same
// values the orchestrator applied. SORTIE_ENV_FILE travels with them
// so the .env file the overrides came from resolves identically.
var toolServerEnvOverrides = []string{
	"SORTIE_TRACKER_KIND",
	"SORTIE_TRACKER_ENDPOINT",
	"SORTIE_TRACKER_API_KEY",
	"SORTIE_TRACKER_PROJECT",
	"SORTIE_TRACKER_ACTIVE_STATES",
	"SORTIE_TRACKER_TERMINAL_STATES",
	"SORTIE_TRACKER_QUERY_FILTER",
	"SORTIE_TRACKER_HANDOFF_STATE",
	"SORTIE_TRACKER_NO_CHANGE_STATE",
	"SORTIE_TRACKER_IN_PROGRESS_STATE",
	"SORTIE_TRACKER_COMMENTS_ON_DISPATCH",
	"SORTIE_TRACKER_COMMENTS_ON_COMPLETION",
	"SORTIE_TRACKER_COMMENTS_ON_FAILURE",
	"SORTIE_AGENT_MAX_TOKENS",
	"SORTIE_AGENT_MAX_COST_USD",
	"SORTIE_AGENT_MAX_SESSIONS",
	"SORTIE_AGENT_TOKEN_WARNING_PERCENT",
	"SORTIE_ENV_FILE",
}

// toolServerRuntimeEnv are the non-secret variables a child process
// needs to exec and to reach its files: the executable search path,
// the home and temporary directories, locale, and the CA bundle
// locations its TLS client consults. Nothing credential-bearing is
// on the list, and no other inherited variable reaches the tool
// server through it.
var toolServerRuntimeEnv = []string{
	"PATH", "HOME", "TMPDIR", "TEMP", "TMP",
	"LANG", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "TZ",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
	"SystemRoot", "PATHEXT", "USERPROFILE", "COMSPEC",
}

// BuildToolServerLaunch builds Sortie's own tool-server launch spec
// in memory: the binary, the mcp-server arguments naming the
// workflow, and the least-privilege environment described on
// [MCPConfigParams.ProcessEnv]. The spec is never serialized into the
// workspace; the shared tool delivery starts it over loopback HTTP
// and hands the runtime that endpoint. Every credential the
// environment carries is registered with [internal/redact] under its
// variable name, as the values in the written operator config are.
func BuildToolServerLaunch(params MCPConfigParams) mcpconfig.StdioLaunch {
	env := make(map[string]string)

	for _, name := range toolServerRuntimeEnv {
		if value, ok := params.ProcessEnv[name]; ok {
			env[name] = value
		}
	}
	for _, name := range toolServerEnvOverrides {
		if value, ok := params.ProcessEnv[name]; ok {
			env[name] = value
		}
	}
	for _, name := range referencedEnvNames(params.WorkflowPath, params.ProcessEnv) {
		if value, ok := params.ProcessEnv[name]; ok {
			env[name] = value
		}
	}

	// Per-session variables always win over the pool, and a stale
	// session identity from the pool never passes: the tool server
	// reads the live session identity the workspace records.
	delete(env, "SORTIE_SESSION_ID")
	delete(env, mcpconfig.BearerEnv)
	env["SORTIE_ISSUE_ID"] = params.IssueID
	env["SORTIE_ISSUE_IDENTIFIER"] = params.Identifier
	env["SORTIE_WORKSPACE"] = params.WorkspacePath
	env["SORTIE_DB_PATH"] = params.DBPath
	env["SORTIE_DISPATCH_ID"] = params.DispatchID
	env["SORTIE_SESSION_AGENT_KIND"] = params.AgentKind
	if params.Attempt != nil {
		env["SORTIE_ATTEMPT"] = strconv.Itoa(*params.Attempt)
	}

	registerToolServerNamedStrings("mcpServers."+mcpconfig.ToolServerName+".env", env)

	return mcpconfig.StdioLaunch{
		Command: params.BinaryPath,
		Args:    []string{"mcp-server", "--workflow", params.WorkflowPath},
		Env:     env,
	}
}

// referencedEnvNames returns the environment variable names the
// workflow sections the tool server reads reference with $VAR or
// ${VAR}, plus the tracker adapter's own top-level extension
// section under the effective tracker kind (see
// [effectiveTrackerKind]). An unreadable or unparseable workflow
// yields no names: the launch then carries only the per-session,
// override, and runtime variables, and the tool server reports its
// own load failure as before.
func referencedEnvNames(workflowPath string, processEnv map[string]string) []string {
	if workflowPath == "" {
		return nil
	}
	wf, err := workflow.Load(workflowPath)
	if err != nil {
		return nil
	}
	sections := slices.Clone(toolServerWorkflowSections)
	if kind := effectiveTrackerKind(wf.Config, processEnv); kind != "" && !slices.Contains(sections, kind) && !coreWorkflowSections[kind] {
		sections = append(sections, kind)
	}
	var names []string
	seen := make(map[string]bool)
	for _, section := range sections {
		value, ok := wf.Config[section]
		if !ok {
			continue
		}
		collectEnvRefs(value, seen, &names)
	}
	slices.Sort(names)
	return names
}

// effectiveTrackerKind resolves the tracker kind the tool server
// will run under, following the precedence [config.NewServiceConfig]
// applies: a non-empty SORTIE_TRACKER_KIND in the process pool wins
// over the workflow's tracker.kind outright (the override replaces
// the field before any $VAR expansion, and it is forwarded to the
// tool server, which applies the same override and merges the
// matching extension section). Without the override, the raw
// tracker.kind is used as written, expanding a $VAR or ${VAR}
// reference against the pool. The result is trimmed; "" means no
// usable kind.
func effectiveTrackerKind(raw map[string]any, processEnv map[string]string) string {
	if override := strings.TrimSpace(processEnv["SORTIE_TRACKER_KIND"]); override != "" {
		return override
	}
	tracker, ok := raw["tracker"].(map[string]any)
	if !ok {
		return ""
	}
	kind, ok := tracker["kind"].(string)
	if !ok {
		return ""
	}
	if strings.Contains(kind, "$") {
		kind = os.Expand(kind, func(name string) string {
			return processEnv[name]
		})
	}
	return strings.TrimSpace(kind)
}

// collectEnvRefs walks value at any depth, recording every variable
// name a string leaf references, following the substitution rules
// os.Expand applies.
func collectEnvRefs(value any, seen map[string]bool, names *[]string) {
	switch typed := value.(type) {
	case string:
		_ = os.Expand(typed, func(name string) string {
			if isEnvVarName(name) && !seen[name] {
				seen[name] = true
				*names = append(*names, name)
			}
			return ""
		})
	case map[string]any:
		for _, child := range typed {
			collectEnvRefs(child, seen, names)
		}
	case []any:
		for _, child := range typed {
			collectEnvRefs(child, seen, names)
		}
	}
}

// isEnvVarName reports whether name is a variable name os.Getenv
// could read back: a letter or underscore followed by letters,
// digits, or underscores.
func isEnvVarName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// GenerateMCPConfig creates the merged operator MCP config file for
// the workspace and returns the absolute path to the written file.
// Sortie's own tool server is deliberately not an entry in it: its
// launch spec travels in memory ([BuildToolServerLaunch]) so no
// credential the tool server needs ever lands in the workspace.
//
// If OperatorMCPConfigPath is non-empty, the operator's config is
// read, parsed, and merged as written. Returns an error if the
// operator's config is unreadable, contains invalid JSON, or
// contains a server named "sortie-tools" (name collision).
func GenerateMCPConfig(params MCPConfigParams) (string, error) {
	var merged map[string]any

	if params.OperatorMCPConfigPath == "" {
		merged = map[string]any{
			"mcpServers": map[string]any{},
		}
	} else {
		configRaw, err := os.ReadFile(params.OperatorMCPConfigPath)
		if err != nil {
			return "", fmt.Errorf("reading operator MCP config: %w", err)
		}

		var parsed map[string]any
		if err := json.Unmarshal(configRaw, &parsed); err != nil {
			return "", fmt.Errorf("parsing operator MCP config: %w", err)
		}

		var servers map[string]any
		raw, hasServers := parsed["mcpServers"]
		if hasServers {
			var ok bool
			servers, ok = raw.(map[string]any)
			if !ok {
				return "", fmt.Errorf("operator MCP config: 'mcpServers' is not an object")
			}
		} else {
			servers = make(map[string]any)
		}

		if _, exists := servers[mcpconfig.ToolServerName]; exists {
			return "", fmt.Errorf("operator MCP config contains reserved server name %q", mcpconfig.ToolServerName)
		}

		parsed["mcpServers"] = servers
		merged = parsed
	}

	registerToolServerCredentials(merged)

	sortieDir, err := workspacekit.OpenSortieDir(params.WorkspacePath, true)
	if err != nil {
		return "", fmt.Errorf("open .sortie directory: %w", err)
	}
	defer sortieDir.Close() //nolint:errcheck // the handle is not needed once both files are written

	// Restore this rule when an agent or hook removes it between runs.
	if err := workspacekit.ReplaceFile(sortieDir, ".gitignore", []byte("*\n")); err != nil {
		return "", fmt.Errorf("writing .sortie gitignore: %w", err)
	}

	encoded, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshalling MCP config: %w", err)
	}

	if err := workspacekit.ReplaceFile(sortieDir, "mcp.json", encoded); err != nil {
		return "", fmt.Errorf("writing MCP config file: %w", err)
	}

	return filepath.Join(params.WorkspacePath, workspacekit.SortieDir, "mcp.json"), nil
}

// registerToolServerCredentials registers every credential merged's
// "mcpServers" entries carry with [internal/redact], so a launch that
// hands a runtime this document has already made its values maskable
// before the file is written: each string member of a server's "env"
// and "headers" objects under its own name, and a server's "url"
// userinfo.
func registerToolServerCredentials(merged map[string]any) {
	servers, ok := merged["mcpServers"].(map[string]any)
	if !ok {
		return
	}
	for name, raw := range servers {
		server, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		registerToolServerNamedStrings(fmt.Sprintf("mcpServers.%s.env", name), server["env"])
		registerToolServerNamedStrings(fmt.Sprintf("mcpServers.%s.headers", name), server["headers"])
		if url, ok := server["url"].(string); ok {
			redact.AddURLCredentials(fmt.Sprintf("mcpServers.%s.url", name), url)
		}
	}
}

func registerToolServerNamedStrings(source string, raw any) {
	switch m := raw.(type) {
	case map[string]any:
		for key, v := range m {
			if s, ok := v.(string); ok {
				redact.AddNamed(source+"."+key, key, s)
			}
		}
	case map[string]string:
		for key, s := range m {
			redact.AddNamed(source+"."+key, key, s)
		}
	}
}

// CollectSortieEnv scans the process environment and returns all
// variables with the "SORTIE_" prefix as a key-value map.
func CollectSortieEnv() map[string]string {
	env := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(key, "SORTIE_") {
			env[key] = value
		}
	}
	return env
}

// CollectProcessEnv returns the pool [MCPConfigParams.ProcessEnv]
// draws the tool server's environment from: every variable in the
// process environment, with the .env file's entries overlaid so a
// credential the operator keeps there resolves the same $VAR
// reference it resolves for the orchestrator itself. The pool never
// reaches a process whole; [BuildToolServerLaunch] copies only the
// names the tool server needs out of it.
func CollectProcessEnv() map[string]string {
	env := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env[key] = value
		}
	}
	for _, entry := range config.DotEnvEntries() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env[key] = value
		}
	}
	return env
}
