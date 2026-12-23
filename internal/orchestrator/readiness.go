package orchestrator

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/logging"
	"github.com/sortie-ai/sortie/internal/readiness"
)

// readinessCommentTimeout bounds the tracker calls that post or edit the
// readiness comment. It stays well under trackerOpsDrainTimeout so shutdown
// can drain the goroutine. The dispatch does not wait on it.
const readinessCommentTimeout = 3 * time.Second

// readinessCache remembers the last readiness comment body posted for an
// issue. A repeat of that body skips the tracker call. The event loop and
// the detached comment goroutine share it.
type readinessCache struct {
	mu   sync.Mutex
	body map[string]string
}

func newReadinessCache() *readinessCache {
	return &readinessCache{body: map[string]string{}}
}

func (c *readinessCache) get(issueID string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	body, ok := c.body[issueID]
	return body, ok
}

func (c *readinessCache) set(issueID, body string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.body[issueID] = body
}

// clearIf drops the remembered body only when it is still the one this
// attempt stored, so a newer score is left in place.
func (c *readinessCache) clearIf(issueID, body string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.body[issueID] == body {
		delete(c.body, issueID)
	}
}

// readinessCommenter is the tracker surface the readiness comment uses.
type readinessCommenter interface {
	FetchIssueComments(ctx context.Context, issueID string) ([]domain.Comment, error)
	CommentIssue(ctx context.Context, issueID string, text string) (string, error)
}

// readinessNote is one readiness check, run immediately before a dispatch.
type readinessNote struct {
	Issue   domain.Issue
	Config  config.ReadinessConfig
	Tracker readinessCommenter
	Logger  *slog.Logger
	Metrics domain.Metrics
	WG      *sync.WaitGroup
	Posted  *readinessCache
	Scorer  readiness.Scorer

	// Force scores even when the report-only check is off. The refinement
	// gate sets it. Gated selects the comment sentence for a gated lane.
	Force bool
	Gated bool
}

// noteIssueReadiness scores the issue and, when comments are on, posts or
// edits the single readiness comment. It returns before the tracker call
// finishes. A panic or a scoring error is logged and swallowed. ok is false
// when the issue was not scored. The report-only caller ignores ok and
// dispatches either way.
func noteIssueReadiness(ctx context.Context, n readinessNote) (report readiness.Report, ok bool) {
	defer func() {
		if rec := recover(); rec != nil {
			ok = false
			logger := n.Logger
			if logger == nil {
				logger = slog.Default()
			}
			logger.Warn("issue readiness check panicked", slog.Any("panic", rec))
		}
	}()

	if !n.Config.Enabled && !n.Force {
		return readiness.Report{}, false
	}
	log := n.Logger
	if log == nil {
		log = slog.Default()
	}
	log = logging.WithIssue(log, n.Issue.ID, n.Issue.Identifier)
	metrics := n.Metrics
	if metrics == nil {
		metrics = &domain.NoopMetrics{}
	}

	scorer := n.Scorer
	if scorer == nil {
		scorer = readiness.Heuristic{}
	}
	report, err := scorer.Score(ctx, readinessInput(n.Issue), readinessSettings(n.Config))
	if err != nil {
		log.Warn("issue readiness check failed", slog.Any("error", err))
		return readiness.Report{}, false
	}
	logReadiness(log, report)

	metrics.IncIssueReadiness(string(report.Verdict))
	if !n.Config.Comment || !n.Config.Enabled {
		return report, true
	}
	body := readiness.RenderComment(report)
	if n.Gated {
		body = readiness.RenderGatedComment(report)
	}
	if remembered, ok := n.Posted.get(n.Issue.ID); ok && remembered == body {
		log.Debug("issue readiness comment unchanged")
		return report, true
	}
	if existing, found := findReadinessComment(n.Issue.Comments); found && existing.Body == body {
		n.Posted.set(n.Issue.ID, body)
		log.Debug("issue readiness comment unchanged")
		return report, true
	}
	n.Posted.set(n.Issue.ID, body)
	comments := slices.Clone(n.Issue.Comments)
	post := func() {
		defer func() {
			if rec := recover(); rec != nil {
				n.Posted.clearIf(n.Issue.ID, body)
				log.Warn("issue readiness comment panicked", slog.Any("panic", rec))
			}
		}()
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readinessCommentTimeout)
		defer cancel()
		if err := upsertReadinessComment(cctx, n.Tracker, n.Issue.ID, comments, body); err != nil {
			n.Posted.clearIf(n.Issue.ID, body)
			log.Warn("issue readiness comment failed", slog.Any("error", err))
			return
		}
		log.Debug("issue readiness comment posted")
	}
	if n.WG == nil {
		post()
		return report, true
	}
	n.WG.Go(post)
	return report, true
}

func readinessInput(issue domain.Issue) readiness.Input {
	var comments []string
	if issue.Comments != nil {
		comments = make([]string, 0, len(issue.Comments))
		for _, c := range issue.Comments {
			comments = append(comments, c.Body)
		}
	}
	return readiness.Input{
		Title:    issue.Title,
		Body:     issue.Description,
		Labels:   issue.Labels,
		Comments: comments,
	}
}

func readinessSettings(cfg config.ReadinessConfig) readiness.Settings {
	return readiness.Settings{
		ReadyAt:                       cfg.Thresholds.Ready,
		BorderlineAt:                  cfg.Thresholds.Borderline,
		AcceptanceHeadings:            cfg.Criteria.Acceptance.Headings,
		AcceptancePatterns:            cfg.Criteria.Acceptance.Patterns,
		AcceptanceHeadingsOverride:    cfg.Criteria.Acceptance.HeadingsOverride,
		FilePatterns:                  cfg.Criteria.Files.Patterns,
		FileExtPatternsOverride:       cfg.Criteria.Files.FileExtPatternsOverride,
		NamedAreaPatternsOverride:     cfg.Criteria.Files.NamedAreaPatternsOverride,
		VagueAreaPatternsOverride:     cfg.Criteria.Files.VagueAreaPatternsOverride,
		TestPlanHeadings:              cfg.Criteria.TestPlan.Headings,
		TestPlanPatterns:              cfg.Criteria.TestPlan.Patterns,
		TestPlanHeadingsOverride:      cfg.Criteria.TestPlan.HeadingsOverride,
		VerifyCommandPatternsOverride: cfg.Criteria.TestPlan.VerifyCommandPatternsOverride,
		TestWordPatternsOverride:      cfg.Criteria.TestPlan.TestWordPatternsOverride,
		Scope: readiness.ScopeLimits{
			MaxBodyChars:      cfg.Criteria.Scope.MaxBodyChars,
			MaxChecklistItems: cfg.Criteria.Scope.MaxChecklistItems,
			MaxAreas:          cfg.Criteria.Scope.MaxAreas,
		},
		ScopePatterns:                       cfg.Criteria.Scope.Patterns,
		ScopeIgnorePatterns:                 cfg.Criteria.Scope.IgnorePatterns,
		AndAlsoPatternsOverride:             cfg.Criteria.Scope.AndAlsoPatternsOverride,
		EpicPatternsOverride:                cfg.Criteria.Scope.EpicPatternsOverride,
		QuestionMarkers:                     cfg.Criteria.Questions.Markers,
		QuestionPatterns:                    cfg.Criteria.Questions.Patterns,
		QuestionMarkersOverride:             cfg.Criteria.Questions.MarkersOverride,
		DesignUnsettledPatternsOverride:     cfg.Criteria.Questions.UnsettledPatternsOverride,
		DesignSettledHeadingsOverride:       cfg.Criteria.Questions.SettledHeadingsOverride,
		DesignSettledInlinePatternsOverride: cfg.Criteria.Questions.SettledInlinePatternsOverride,
		DesignNegatedBeforePatternsOverride: cfg.Criteria.Questions.NegatedBeforePatternsOverride,
	}
}

func logReadiness(log *slog.Logger, report readiness.Report) {
	attrs := []any{
		slog.Float64("score", report.Score),
		slog.String("verdict", string(report.Verdict)),
	}
	for _, c := range report.Criteria {
		attrs = append(attrs,
			slog.String(c.ID, string(c.Grade)),
			slog.String(c.ID+"_reason", c.Reason),
		)
	}
	log.Info("issue readiness", attrs...)
}

func findReadinessComment(comments []domain.Comment) (domain.Comment, bool) {
	for _, c := range comments {
		if strings.Contains(c.Body, readiness.Marker) {
			return c, true
		}
	}
	return domain.Comment{}, false
}

func upsertReadinessComment(ctx context.Context, tracker readinessCommenter, issueID string, loaded []domain.Comment, body string) error {
	if tracker == nil {
		return errNoReadinessTracker
	}
	comments := loaded
	if comments == nil {
		fetched, err := tracker.FetchIssueComments(ctx, issueID)
		if err != nil {
			return err
		}
		comments = fetched
	}
	if existing, ok := findReadinessComment(comments); ok {
		if existing.Body == body {
			return nil
		}
		updater, ok := tracker.(domain.CommentUpdater)
		if !ok {
			return errReadinessNotEditable
		}
		return updater.UpdateComment(ctx, existing.ID, body)
	}
	_, err := tracker.CommentIssue(ctx, issueID, body)
	return err
}

type readinessTrackerError string

func (e readinessTrackerError) Error() string { return string(e) }

const (
	errNoReadinessTracker   = readinessTrackerError("issue readiness comment skipped: no tracker")
	errReadinessNotEditable = readinessTrackerError("issue readiness comment skipped: tracker cannot edit comments")
)
