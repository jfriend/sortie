package main

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage/sqlite"
	"github.com/sortie-ai/sortie/internal/tool/ask"
	"github.com/sortie-ai/sortie/internal/tool/budget"
	"github.com/sortie-ai/sortie/internal/tool/history"
	"github.com/sortie-ai/sortie/internal/tool/notify"
	"github.com/sortie-ai/sortie/internal/tool/status"
	"github.com/sortie-ai/sortie/internal/tool/trackerapi"
	"github.com/sortie-ai/sortie/internal/workspace"
	"github.com/sortie-ai/sortie/internal/workspacekit"
)

// SessionToolParams contains the inputs that determine a session's tools.
type SessionToolParams struct {
	// TrackerAdapter is the configured tracker adapter, or nil when no
	// tracker is configured. With Project, gates tracker_api.
	TrackerAdapter domain.TrackerAdapter

	// Project is the tracker project. Empty disables tracker_api.
	Project string

	// WorkspacePath gates sortie_status. Empty disables it.
	WorkspacePath string

	// DBPath is the SQLite database path. With IssueID, gates
	// workspace_history and cost_budget.
	DBPath string

	// IssueID is the tracker-internal issue ID (domain.Issue.ID, not the
	// human-readable domain.Issue.Identifier). With DBPath, gates
	// workspace_history and cost_budget, and is the key the two
	// database-backed tools query by.
	IssueID string

	// Identifier is the human-readable issue key (domain.Issue.Identifier,
	// e.g. "ABC-123"). It gates no tool's registration; it feeds the
	// notify_operator envelope context only.
	Identifier string

	// DispatchID fences a notification's session ID to this dispatch.
	DispatchID string

	// Attempt is nil on the first run.
	Attempt *int

	// AgentKind is the agent kind frozen at dispatch time.
	AgentKind string

	// MaxTokens is the agent.max_tokens ceiling reported by cost_budget.
	MaxTokens int

	// MaxCostUSD is the agent.max_cost_usd ceiling reported by cost_budget.
	MaxCostUSD float64

	// MaxSessions is the agent.max_sessions ceiling reported by
	// cost_budget.
	MaxSessions int

	// MaxSessionsByType is agent.max_sessions_by_type. Nil leaves the
	// per-type fields out of cost_budget.
	MaxSessionsByType map[string]int

	// MaxSessionsByLabel is agent.max_sessions_by_label. Nil leaves
	// label budgets off, and cost_budget reports MaxSessions.
	MaxSessionsByLabel map[string]int

	// TokenWarningThreshold is the agent.token_warning_percent threshold,
	// in tokens, reported by cost_budget. 0 omits the warning fields.
	TokenWarningThreshold int

	// Notifications are the configured notifier backends. At least one
	// backend that resolves to a valid constructed backend gates
	// notify_operator.
	Notifications []config.NotificationBackend

	// Questions gates ask_operator. The tool is registered only when the
	// section is enabled and AgentKind is one that runs it.
	Questions config.QuestionsConfig
}

// SessionToolRegistry pairs a built tool registry with the read-only
// store opened to back its database tools. The caller owns Store and
// must call its Close method when registry consumption is complete.
// Store is nil when no database-backed tool was registered.
type SessionToolRegistry struct {
	// Registry is the gated tool set. Never nil on success; an empty
	// registry is a valid result when no gate is satisfied.
	Registry *domain.ToolRegistry

	// Store closes every connection opened for the database-backed tools, or
	// is nil when none was registered. The history and budget connection is
	// read-only. ask_operator's connection can write the questions table. The
	// caller closes Store after consuming Registry.
	Store io.Closer
}

// BuildSessionToolRegistry returns tools whose registration inputs are satisfied.
//
// An unavailable read-only database omits its tools, but notifier
// misconfiguration is fatal to avoid a partially configured notification path.
func BuildSessionToolRegistry(ctx context.Context, logger *slog.Logger, params SessionToolParams) (SessionToolRegistry, error) {
	if logger == nil {
		logger = slog.Default()
	}

	reg := domain.NewToolRegistry()
	var closers []io.Closer

	if params.TrackerAdapter != nil && params.Project != "" {
		reg.Register(trackerapi.New(params.TrackerAdapter, params.Project))
	}

	if params.WorkspacePath != "" {
		reg.Register(status.New(func(name string, maxBytes int64) ([]byte, error) {
			return workspacekit.ReadSortieFile(params.WorkspacePath, name, maxBytes)
		}))
	}

	if params.DBPath != "" && params.IssueID != "" {
		openedStore, err := openStoreReadOnly(ctx, params.DBPath)
		if err != nil {
			logger.Warn("failed to open read-only db for workspace_history and cost_budget",
				slog.String("db_path", params.DBPath),
				slog.Any("error", err))
		} else {
			closers = append(closers, openedStore)
			reg.Register(history.New(buildHistoryQuery(openedStore), params.IssueID))
			sessionBase := resolveSessionBudget(ctx, logger, params)
			costBudget := budget.New(buildBudgetQuery(openedStore), params.IssueID, params.DispatchID, params.MaxTokens, sessionBase, params.TokenWarningThreshold, params.MaxCostUSD)
			costBudget.SetSessionCaps(params.MaxSessionsByType)
			reg.Register(costBudget)
		}
	}

	sessionIDFunc := func() string {
		return workspace.ReadDispatchSessionID(params.WorkspacePath, params.DispatchID, logger)
	}
	reserveSlot := func(limit int) (notify.SlotClaim, bool, error) {
		slot, reserved, err := workspace.ReserveNotificationSlot(params.WorkspacePath, params.DispatchID, limit, logger)
		if err != nil {
			logger.Warn("notification slot directory unusable", slog.Any("error", err))
		}
		if !reserved {
			return nil, false, err
		}
		return slot, true, nil
	}
	if askStore := registerAskOperator(ctx, logger, reg, params, sessionIDFunc); askStore != nil {
		closers = append(closers, askStore)
	}
	notifyTool, err := buildNotifyTool(params.Notifications, notify.NotificationEnvelopeContext{
		IssueID:    params.IssueID,
		Identifier: params.Identifier,
		DispatchID: params.DispatchID,
		Attempt:    params.Attempt,
		Agent:      params.AgentKind,
	}, sessionIDFunc, reserveSlot, logger)
	if err != nil {
		if closer := combineClosers(closers); closer != nil {
			closer.Close() //nolint:errcheck,gosec // There is no recovery path during cleanup.
		}
		return SessionToolRegistry{}, err
	}
	if notifyTool != nil {
		reg.Register(notifyTool)
	}

	return SessionToolRegistry{Registry: reg, Store: combineClosers(closers)}, nil
}

// resolveSessionBudget is the shared session ceiling base cost_budget
// reports. A configured label map is matched against the issue's current
// labels. A failed label read falls back to MaxSessions.
func resolveSessionBudget(ctx context.Context, logger *slog.Logger, params SessionToolParams) int {
	agent := config.AgentConfig{
		MaxSessions:        params.MaxSessions,
		MaxSessionsByLabel: params.MaxSessionsByLabel,
	}
	if len(params.MaxSessionsByLabel) == 0 || params.TrackerAdapter == nil || params.IssueID == "" {
		return agent.SessionBudget(nil)
	}
	got, err := params.TrackerAdapter.FetchIssueStatesAndLabelsByIDs(ctx, []string{params.IssueID})
	if err != nil {
		logger.Warn("session budget label read failed, using agent.max_sessions",
			slog.String("issue_id", params.IssueID),
			slog.Any("error", err))
		return agent.SessionBudget(nil)
	}
	return agent.SessionBudget(got[params.IssueID].Labels)
}

// supportsAskOperator reports whether kind runs the ask_operator tool.
func supportsAskOperator(kind string) bool {
	switch kind {
	case "claude-code", "agent-client-protocol":
		return true
	default:
		return false
	}
}

// registerAskOperator registers ask_operator when the workflow enables it
// for a kind that runs it and the questions table is already present. A
// database that cannot be opened, or a table the coordinator has not
// created yet, omits the tool and leaves the rest of the registry intact.
func registerAskOperator(ctx context.Context, logger *slog.Logger, reg *domain.ToolRegistry, params SessionToolParams, sessionID func() string) io.Closer {
	if !params.Questions.Enabled || !supportsAskOperator(params.AgentKind) || params.DBPath == "" || params.IssueID == "" {
		return nil
	}
	opened, err := sqlite.Open(ctx, params.DBPath)
	if err != nil {
		logger.Warn("failed to open db for ask_operator",
			slog.String("db_path", params.DBPath),
			slog.Any("error", err))
		return nil
	}
	present, err := opened.QuestionsTablePresent(ctx)
	if err != nil || !present {
		opened.Close() //nolint:errcheck,gosec // best-effort close after a failed readiness check
		logger.Warn("ask_operator unavailable: questions table is not ready", slog.Any("error", err))
		return nil
	}
	reg.Register(ask.New(ask.Config{
		Store:     opened,
		IssueID:   params.IssueID,
		RunID:     params.DispatchID,
		SessionID: sessionID,
		Timeout:   params.Questions.Timeout(),
		Label:     params.Questions.EffectiveLabel(),
	}))
	return opened
}

type closerGroup []io.Closer

func (g closerGroup) Close() error {
	var errs []error
	for _, closer := range g {
		if closer == nil {
			continue
		}
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func combineClosers(closers []io.Closer) io.Closer {
	switch len(closers) {
	case 0:
		return nil
	case 1:
		return closers[0]
	default:
		return closerGroup(closers)
	}
}
