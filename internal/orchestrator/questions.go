package orchestrator

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/storage"
)

// QuestionWatch is the coordinator's view of operator questions. A nil
// watch leaves stall detection and parking unchanged.
type QuestionWatch struct {
	Directory storage.QuestionDirectory
	Label     string
}

// QuestionParkParams carries the dependencies [ParkQuestionTimeouts] needs
// besides the questions themselves.
type QuestionParkParams struct {
	Label          string
	Store          ParkStore
	Directory      storage.QuestionDirectory
	TrackerAdapter domain.TrackerAdapter
	Metrics        domain.Metrics
	Logger         *slog.Logger
	Ctx            context.Context
}

// ParkQuestionTimeouts parks each expired question's issue that is not
// already parked, then records that those questions have been handled.
// An empty label uses the default needs-input label. A later release follows
// the same rules as every other park.
func ParkQuestionTimeouts(state *State, questions []storage.Question, params QuestionParkParams) {
	if state == nil || params.Store == nil {
		return
	}
	label := params.Label
	if label == "" {
		label = config.DefaultNeedsInputLabel
	}
	metrics := params.Metrics
	if metrics == nil {
		metrics = &domain.NoopMetrics{}
	}
	log := params.Logger
	if log == nil {
		log = slog.Default()
	}
	ctx := params.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	seen := make(map[string]struct{}, len(questions))
	var handled []string
	for _, q := range questions {
		if q.Status != storage.QuestionExpired || q.IssueID == "" {
			continue
		}
		if q.ID != "" {
			handled = append(handled, q.ID)
		}
		if _, ok := seen[q.IssueID]; ok {
			continue
		}
		seen[q.IssueID] = struct{}{}
		if _, parked := state.Parked[q.IssueID]; parked {
			continue
		}
		parkQuestionTimeout(state, q, label, params, metrics, log, ctx)
	}
	if params.Directory == nil || len(handled) == 0 {
		return
	}
	if err := params.Directory.MarkQuestionsParked(ctx, handled); err != nil {
		log.Error("failed to record handled question timeouts", slog.Any("error", err))
	}
}

func parkQuestionTimeout(state *State, q storage.Question, label string, params QuestionParkParams, metrics domain.Metrics, log *slog.Logger, ctx context.Context) {
	var (
		identifier string
		displayID  string
		observed   string
		identity   IssueIdentity
		run        parkedRun
	)
	if entry := state.Running[q.IssueID]; entry != nil {
		identifier = entry.Identifier
		displayID = entry.Issue.DisplayID
		observed = entry.Issue.State
		identity = issueIdentityOf(entry.Issue)
		run = parkedRun{
			RuleName:        entry.RuleName,
			StageLineage:    entry.StageLineage,
			AgentKind:       entry.AgentKind,
			ConfiguredModel: entry.ConfiguredModel,
		}
	}
	parkIssue(state, parkIssueParams{
		IssueID:        q.IssueID,
		Identifier:     identifier,
		DisplayID:      displayID,
		IssueIdentity:  identity,
		ObservedState:  observed,
		Reason:         parkReasonQuestionTimeout,
		Label:          label,
		Run:            run,
		Store:          params.Store,
		TrackerAdapter: params.TrackerAdapter,
		Metrics:        metrics,
		Logger:         log,
		Ctx:            ctx,
	})
}

func questionWatch(cfg config.ServiceConfig, store any) *QuestionWatch {
	if !cfg.Questions.Enabled || store == nil {
		return nil
	}
	dir, ok := store.(storage.QuestionDirectory)
	if !ok {
		return nil
	}
	return &QuestionWatch{Directory: dir, Label: cfg.Questions.EffectiveLabel()}
}

// applyQuestionWatch expires due questions, parks newly timed-out issues,
// and records how each running issue should measure stall time.
func applyQuestionWatch(state *State, params ReconcileParams, log *slog.Logger, ctx context.Context, now time.Time) {
	if params.Questions == nil || params.Questions.Directory == nil {
		clearQuestionStalls(state)
		return
	}
	dir := params.Questions.Directory
	expired, err := dir.ExpireDueQuestions(ctx, now)
	if err != nil {
		log.Error("failed to expire operator questions", slog.Any("error", err))
	}
	needing, err := dir.ListQuestionsNeedingPark(ctx)
	if err != nil {
		log.Error("failed to list operator questions awaiting a park", slog.Any("error", err))
		needing = expired
	}
	if parkStore, ok := params.Store.(ParkStore); ok {
		ParkQuestionTimeouts(state, mergeQuestions(expired, needing), QuestionParkParams{
			Label:          params.Questions.Label,
			Store:          parkStore,
			Directory:      dir,
			TrackerAdapter: params.TrackerAdapter,
			Metrics:        params.Metrics,
			Logger:         log,
			Ctx:            ctx,
		})
	} else if len(expired) > 0 || len(needing) > 0 {
		log.Error("question timeout park skipped: store cannot record a park")
	}
	announcePendingQuestions(state, params, dir, log, ctx)

	if params.StallTimeoutMS <= 0 {
		clearQuestionStalls(state)
		return
	}
	noteRunningQuestionStalls(state, dir, log, ctx, now, params.StallTimeoutMS)
}

// announcePendingQuestions publishes agent.question for each pending
// question this process has not yet published to a destination. The tool
// server writes the row; reconciliation in this process is what reaches
// the notifier. A question with no subscribed destination is left pending
// for a later tick. Delivery is detached and is not retried.
func announcePendingQuestions(state *State, params ReconcileParams, dir storage.QuestionDirectory, log *slog.Logger, ctx context.Context) {
	if state == nil || params.Router == nil || dir == nil {
		return
	}
	pending, err := dir.ListQuestions(ctx, storage.QuestionListFilter{Status: storage.QuestionPending})
	if err != nil {
		log.Error("failed to list pending operator questions", slog.Any("error", err))
		return
	}
	if state.QuestionAnnounced == nil {
		state.QuestionAnnounced = map[string]struct{}{}
	}
	for _, q := range pending {
		if q.ID == "" {
			continue
		}
		if _, announced := state.QuestionAnnounced[q.ID]; announced {
			continue
		}
		delivery := params.Router.Route(questionNotification(state, q))
		if delivery.Empty() {
			continue
		}
		state.QuestionAnnounced[q.ID] = struct{}{}
		deliverDetached(ctx, &state.TrackerOpsWg, delivery, log, nil)
	}
}

func questionNotification(state *State, q storage.Question) domain.Notification {
	envelope := domain.NotificationEnvelope{
		IssueID:    q.IssueID,
		DispatchID: q.RunID,
		SessionID:  q.SessionID,
	}
	var issueURL string
	if entry := state.Running[q.IssueID]; entry != nil {
		envelope.Identifier = entry.Identifier
		envelope.DisplayID = entry.Issue.DisplayID
		envelope.Agent = entry.AgentKind
		issueURL = entry.Issue.URL
	}
	choices := q.Choices
	if choices == nil {
		choices = []string{}
	}
	return orchestratorNotification(domain.EventAgentQuestion, "", envelope, domain.QuestionFacts{
		ID:         q.ID,
		IssueURL:   issueURL,
		RunID:      q.RunID,
		Question:   q.Question,
		Choices:    choices,
		Context:    q.Context,
		CreatedAt:  q.CreatedAt,
		ExpiresAt:  q.ExpiresAt,
		AnswerPath: domain.QuestionAnswerPath(q.ID),
	})
}

func noteRunningQuestionStalls(state *State, dir storage.QuestionDirectory, log *slog.Logger, ctx context.Context, now time.Time, stallTimeoutMS int) {
	if len(state.Running) == 0 {
		return
	}
	ids := slices.Collect(maps.Keys(state.Running))
	since := now.Add(-time.Duration(stallTimeoutMS) * time.Millisecond)
	rows, err := dir.ListQuestionsForStall(ctx, ids, since)
	if err != nil {
		log.Error("failed to read operator questions for stall detection", slog.Any("error", err))
		return
	}
	for issueID, entry := range state.Running {
		q, ok := questionForStall(rows, issueID, entry.SessionID)
		if !ok {
			clearQuestionStall(entry)
			continue
		}
		noteQuestionStall(entry, q, now)
	}
}

func questionForStall(rows []storage.Question, issueID, sessionID string) (storage.Question, bool) {
	var best storage.Question
	found := false
	for _, q := range rows {
		if q.IssueID != issueID {
			continue
		}
		if sessionID != "" && q.SessionID != "" && q.SessionID != sessionID {
			continue
		}
		if !found || q.CreatedAt.After(best.CreatedAt) || (q.CreatedAt.Equal(best.CreatedAt) && q.ID > best.ID) {
			best = q
			found = true
		}
	}
	return best, found
}

func noteQuestionStall(entry *RunningEntry, q storage.Question, now time.Time) {
	if q.Status == storage.QuestionPending && now.Before(q.ExpiresAt) {
		entry.questionStallUntil = q.ExpiresAt
		entry.questionStallResume = time.Time{}
		return
	}
	entry.questionStallUntil = time.Time{}
	if !q.AnsweredAt.IsZero() {
		entry.questionStallResume = q.AnsweredAt
		return
	}
	entry.questionStallResume = time.Time{}
}

func clearQuestionStalls(state *State) {
	for _, entry := range state.Running {
		clearQuestionStall(entry)
	}
}

func clearQuestionStall(entry *RunningEntry) {
	entry.questionStallUntil = time.Time{}
	entry.questionStallResume = time.Time{}
}

func mergeQuestions(parts ...[]storage.Question) []storage.Question {
	seen := map[string]struct{}{}
	var out []storage.Question
	for _, part := range parts {
		for _, q := range part {
			if q.ID != "" {
				if _, ok := seen[q.ID]; ok {
					continue
				}
				seen[q.ID] = struct{}{}
			}
			out = append(out, q)
		}
	}
	return out
}
