package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/storage"
	"github.com/sortie-ai/sortie/internal/storage/sqlite"
)

// settleOperatorQuestions resolves questions whose waiting call died with
// the previous process. Pending questions whose wait has already ended are
// expired; every other pending question is cancelled, because a restart
// leaves no session blocked in the tool. When questions are enabled, each
// newly expired question parks its issue.
func settleOperatorQuestions(ctx context.Context, store *sqlite.Store, state *orchestrator.State, br bootResult) {
	now := time.Now().UTC()
	settled, err := store.SettleDanglingQuestions(ctx, now, nil)
	if err != nil {
		br.logger.Warn("failed to settle operator questions", slog.Any("error", err))
		return
	}
	needing, err := store.ListQuestionsNeedingPark(ctx)
	if err != nil {
		br.logger.Warn("failed to list operator questions awaiting a park", slog.Any("error", err))
		needing = settled.Expired
	}
	if !br.cfg.Questions.Enabled {
		return
	}
	orchestrator.ParkQuestionTimeouts(state, append(append([]storage.Question{}, settled.Expired...), needing...), orchestrator.QuestionParkParams{
		Label:          br.cfg.Questions.EffectiveLabel(),
		Store:          store,
		Directory:      store,
		TrackerAdapter: br.trackerAdapter,
		Metrics:        &domain.NoopMetrics{},
		Logger:         br.logger,
		Ctx:            ctx,
	})
}
