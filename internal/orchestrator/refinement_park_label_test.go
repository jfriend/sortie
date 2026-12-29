package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"strings"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/readiness"
	"github.com/sortie-ai/sortie/internal/storage"
)

// parkCommentCount counts only park comments, not the gated-lane
// readiness note each planning pass posts.
func parkCommentCount(env *gateEnv) int {
	n := 0
	for _, c := range env.comments() {
		if strings.HasPrefix(c, readiness.ParkMarker) {
			n++
		}
	}
	return n
}

// labelGate installs an AddLabel behaviour on the env's tracker fake.
func labelGate(env *gateEnv, fn func(issueID, label string) error) {
	env.tracker.addLabelFn = func(_ context.Context, issueID, label string) error {
		return fn(issueID, label)
	}
}

func mirrorParkLabel(issue *domain.Issue, label string) {
	if !hasLabel(issue.Labels, label) {
		issue.Labels = append(slices.Clone(issue.Labels), label)
	}
}

func removeParkLabel(issue *domain.Issue, label string) {
	issue.Labels = slices.DeleteFunc(slices.Clone(issue.Labels), func(l string) bool {
		return l == label
	})
}

// TestParkLabelFailureDoesNotRepeatCheckoutOrComment is the regression
// test for the loop where a tracker refusing the park label made the
// next poll read the missing label as a person removing it: the
// checkout reran and another park comment posted on every poll. While
// the label call keeps failing, the hook must not rerun and exactly
// one park comment stands; the label alone is retried once per poll.
// Once it succeeds, ordinary label-removal behaviour applies.
func TestParkLabelFailureDoesNotRepeatCheckoutOrComment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	counter := filepath.Join(t.TempDir(), "clone-attempts")
	env := newGateEnvWith(t, gateWithCheckout(true),
		&scriptScorer{verdicts: scriptVerdicts("not_ready", "not_ready", "ready")},
		config.HooksConfig{AfterCreate: "printf x >> " + counter + "; exit 1\n", TimeoutMS: 10000}, "")
	setFastCheckoutBackoff(t, env)
	probe := &refineProbe{}
	env.refine.startSessionFn = func(_ context.Context, params domain.StartSessionParams) (domain.Session, error) {
		probe.capture(params)
		return domain.Session{ID: "sess-refine"}, nil
	}
	var failLabels atomic.Bool
	failLabels.Store(true)
	labelGate(env, func(issueID, label string) error {
		if failLabels.Load() {
			return errors.New("tracker refuses the label")
		}
		mirrorParkLabel(env.issue, label)
		return nil
	})

	env.tick(t)
	env.finish(t)
	wantPending := storage.WithLabelPending(storage.RefinementCheckoutFailed)
	if rec, ok := env.record(); !ok || rec.Status != wantPending {
		t.Fatalf("record = %+v ok=%v, want %q (label never applied)", rec, ok, wantPending)
	}
	if n := parkCommentCount(env); n != 1 {
		t.Fatalf("park comments = %d, want exactly 1", n)
	}
	if n := len(env.labels()); n != 1 {
		t.Fatalf("label attempts = %d, want 1", n)
	}

	// While the label keeps failing: no hook rerun, no second comment,
	// one label retry per poll, and no session of any kind.
	for poll := 2; poll <= 4; poll++ {
		env.tick(t)
		if entry := env.running(); entry != nil {
			t.Fatalf("poll %d: running = %+v, want a hold while the label is unapplied", poll, entry)
		}
		if data, err := os.ReadFile(counter); err != nil || len(data) != refineCheckoutMaxTries {
			t.Fatalf("poll %d: hook tries = %q err=%v, want %d (no rerun)", poll, data, err, refineCheckoutMaxTries)
		}
		if n := parkCommentCount(env); n != 1 {
			t.Fatalf("poll %d: park comments = %d, want exactly 1", poll, n)
		}
		if got, want := len(env.labels()), poll; got != want {
			t.Fatalf("poll %d: label attempts = %d, want %d (one retry per poll)", poll, got, want)
		}
		probe.mu.Lock()
		started := probe.started
		probe.mu.Unlock()
		if started != 0 {
			t.Fatalf("poll %d: sessions started = %d, want 0", poll, started)
		}
	}

	// The label finally succeeds: the marker confirms away and the
	// issue holds under the plain parked status.
	failLabels.Store(false)
	env.tick(t)
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementCheckoutFailed {
		t.Fatalf("record = %+v ok=%v, want confirmed %q", rec, ok, storage.RefinementCheckoutFailed)
	}
	if entry := env.running(); entry != nil {
		t.Fatalf("running = %+v, want a hold with the label applied", entry)
	}
	attemptsAfterConfirm := len(env.labels())
	env.tick(t)
	if got := len(env.labels()); got != attemptsAfterConfirm {
		t.Fatalf("label attempts after confirmation = %d, want %d (no further retries)", got, attemptsAfterConfirm)
	}
	if data, err := os.ReadFile(counter); err != nil || len(data) != refineCheckoutMaxTries {
		t.Fatalf("hook tries = %q err=%v, want %d (still no rerun)", data, err, refineCheckoutMaxTries)
	}

	// A person removing the now-applied label retries the same stage.
	removeParkLabel(env.issue, config.DefaultParkLabel)
	setCheckoutHook(t, env, "echo ok > f.txt\n", 10000)
	env.tick(t)
	entry := env.running()
	if entry == nil || entry.JobKind == "" {
		t.Fatalf("running = %+v, want the same refinement stage after label removal", entry)
	}
	env.finish(t)
	probe.mu.Lock()
	started := probe.started
	probe.mu.Unlock()
	if started != 1 {
		t.Errorf("sessions started = %d, want 1", started)
	}
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementRefined {
		t.Errorf("record = %+v ok=%v, want refined", rec, ok)
	}
}

// TestParkLabelPendingAfterRestart proves the label-pending state
// survives a restart: a fresh orchestrator over the same store keeps
// retrying only the label, with no hook rerun and no new comment.
func TestParkLabelPendingAfterRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	counter := filepath.Join(t.TempDir(), "clone-attempts")
	hooks := config.HooksConfig{AfterCreate: "printf x >> " + counter + "; exit 1\n", TimeoutMS: 10000}
	env := newGateEnvWith(t, gateWithCheckout(true),
		&scriptScorer{verdicts: scriptVerdicts("not_ready", "not_ready")}, hooks, "")
	setFastCheckoutBackoff(t, env)
	labelGate(env, func(_, _ string) error { return errors.New("tracker refuses the label") })
	env.tick(t)
	env.finish(t)
	wantPending := storage.WithLabelPending(storage.RefinementCheckoutFailed)
	if rec, ok := env.record(); !ok || rec.Status != wantPending {
		t.Fatalf("record = %+v ok=%v, want %q", rec, ok, wantPending)
	}

	// Restart: a new orchestrator and tracker over the same store.
	env2 := newGateEnvWith(t, gateWithCheckout(true),
		&scriptScorer{verdicts: scriptVerdicts("not_ready", "not_ready")}, hooks, "")
	setFastCheckoutBackoff(t, env2)
	env2.store = env.store
	env2.o.store = env.store
	var failLabels atomic.Bool
	failLabels.Store(true)
	labelGate(env2, func(issueID, label string) error {
		if failLabels.Load() {
			return errors.New("tracker still refuses the label")
		}
		mirrorParkLabel(env2.issue, label)
		return nil
	})
	env2.tick(t)
	if entry := env2.running(); entry != nil {
		t.Fatalf("running = %+v, want a hold after restart while the label is unapplied", entry)
	}
	if data, err := os.ReadFile(counter); err != nil || len(data) != refineCheckoutMaxTries {
		t.Fatalf("hook tries after restart = %q err=%v, want %d (no rerun)", data, err, refineCheckoutMaxTries)
	}
	if n := parkCommentCount(env2); n != 0 {
		t.Fatalf("park comments after restart = %d, want 0 (at most one per park)", n)
	}
	if n := len(env2.labels()); n != 1 {
		t.Fatalf("label attempts after restart = %d, want 1 retry", n)
	}
	if rec, ok := env2.record(); !ok || rec.Status != wantPending {
		t.Fatalf("record after restart = %+v ok=%v, want %q", rec, ok, wantPending)
	}

	// Once the label succeeds on the restarted orchestrator, the
	// marker confirms away.
	failLabels.Store(false)
	env2.tick(t)
	if rec, ok := env2.record(); !ok || rec.Status != storage.RefinementCheckoutFailed {
		t.Fatalf("record = %+v ok=%v, want confirmed %q", rec, ok, storage.RefinementCheckoutFailed)
	}
}

// TestParkLabelAppliedDespiteError proves a label call that errors
// but actually applied neither sticks nor repeats the park: the next
// poll reads the label back, confirms the marker away, and a later
// human removal still releases the stage.
func TestParkLabelAppliedDespiteError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout hook is a POSIX shell script")
	}
	t.Parallel()

	counter := filepath.Join(t.TempDir(), "clone-attempts")
	env := newGateEnvWith(t, gateWithCheckout(true),
		&scriptScorer{verdicts: scriptVerdicts("not_ready", "not_ready", "ready")},
		config.HooksConfig{AfterCreate: "printf x >> " + counter + "; exit 1\n", TimeoutMS: 10000}, "")
	setFastCheckoutBackoff(t, env)
	labelGate(env, func(issueID, label string) error {
		mirrorParkLabel(env.issue, label)
		return errors.New("response lost after applying")
	})
	env.tick(t)
	env.finish(t)
	if rec, ok := env.record(); !ok || rec.Status != storage.WithLabelPending(storage.RefinementCheckoutFailed) {
		t.Fatalf("record = %+v ok=%v, want the label-pending marker (error not yet read back)", rec, ok)
	}
	if !hasLabel(env.issue.Labels, config.DefaultParkLabel) {
		t.Fatal("test setup: the label call must have applied the label despite its error")
	}

	env.tick(t)
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementCheckoutFailed {
		t.Fatalf("record = %+v ok=%v, want confirmed %q after read-back", rec, ok, storage.RefinementCheckoutFailed)
	}
	if entry := env.running(); entry != nil {
		t.Fatalf("running = %+v, want a hold", entry)
	}
	if n := len(env.labels()); n != 1 {
		t.Errorf("label attempts = %d, want 1 (read-back confirms without a retry)", n)
	}
	if n := parkCommentCount(env); n != 1 {
		t.Errorf("park comments = %d, want exactly 1", n)
	}
	if data, err := os.ReadFile(counter); err != nil || len(data) != refineCheckoutMaxTries {
		t.Errorf("hook tries = %q err=%v, want %d (no rerun)", data, err, refineCheckoutMaxTries)
	}

	removeParkLabel(env.issue, config.DefaultParkLabel)
	setCheckoutHook(t, env, "echo ok > f.txt\n", 10000)
	env.tick(t)
	if entry := env.running(); entry == nil || entry.JobKind == "" {
		t.Fatalf("running = %+v, want the retried stage after human label removal", entry)
	}
	env.finish(t)
}

// TestParkLabelFailureSharedAcrossReasons proves the older park
// reasons share the protection: an open-question park whose label
// cannot be applied must not release the issue to the coding lane
// unrefined on the next poll.
func TestParkLabelFailureSharedAcrossReasons(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: scriptVerdicts("not_ready", "not_ready", "not_ready", "not_ready")})
	var refineRuns, laneRuns atomic.Int64
	env.refine.runTurnFn = func(_ context.Context, _ domain.Session, _ domain.RunTurnParams) (domain.TurnResult, error) {
		refineRuns.Add(1)
		return domain.TurnResult{SessionID: "sess-refine", ExitReason: domain.EventTurnCompleted, Output: openQuestion}, nil
	}
	env.lane.runTurnFn = func(_ context.Context, _ domain.Session, _ domain.RunTurnParams) (domain.TurnResult, error) {
		laneRuns.Add(1)
		return domain.TurnResult{SessionID: "sess-lane", ExitReason: domain.EventTurnCompleted}, nil
	}
	var failLabels atomic.Bool
	failLabels.Store(true)
	labelGate(env, func(issueID, label string) error {
		if failLabels.Load() {
			return errors.New("tracker refuses the label")
		}
		mirrorParkLabel(env.issue, label)
		return nil
	})

	env.tick(t)
	env.finish(t)
	if rec, ok := env.record(); !ok || rec.Status != storage.WithLabelPending(storage.RefinementOpenQuestion) {
		t.Fatalf("record = %+v ok=%v, want the open-question label-pending marker", rec, ok)
	}
	if n := parkCommentCount(env); n != 1 {
		t.Fatalf("park comments = %d, want exactly 1", n)
	}

	for poll := 2; poll <= 3; poll++ {
		env.tick(t)
		if entry := env.running(); entry != nil {
			t.Fatalf("poll %d: running = %+v, want a hold (no release to coding unrefined)", poll, entry)
		}
		if n := parkCommentCount(env); n != 1 {
			t.Fatalf("poll %d: park comments = %d, want exactly 1", poll, n)
		}
		if got, want := len(env.labels()), poll; got != want {
			t.Fatalf("poll %d: label attempts = %d, want %d", poll, got, want)
		}
	}
	if got := refineRuns.Load(); got != 1 {
		t.Fatalf("refinement sessions = %d, want 1", got)
	}
	if got := laneRuns.Load(); got != 0 {
		t.Fatalf("lane sessions = %d, want 0 while the label is unapplied", got)
	}

	// Label succeeds and is later removed by a person: the gate
	// releases and the lane runs, as before.
	failLabels.Store(false)
	env.tick(t)
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementOpenQuestion {
		t.Fatalf("record = %+v ok=%v, want confirmed %q", rec, ok, storage.RefinementOpenQuestion)
	}
	removeParkLabel(env.issue, config.DefaultParkLabel)
	env.tick(t)
	entry := env.running()
	if entry == nil || entry.JobKind != "" {
		t.Fatalf("running = %+v, want the lane agent after label removal", entry)
	}
	env.finish(t)
	if got := laneRuns.Load(); got != 1 {
		t.Errorf("lane sessions = %d, want 1 after release", got)
	}
}

// TestTargetBranchDeclaredCheckoutTimeoutAndEmptyHoldWithoutSession
// covers the declared-branch hold for the non-error checkout failure
// shapes: a hook timeout and a successful hook that leaves the
// scratch directory empty. Both hold with one try and no session.
func TestTargetBranchDeclaredCheckoutTimeoutAndEmptyHoldWithoutSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hooks use a POSIX shell")
	}
	t.Parallel()

	cases := []struct {
		name      string
		script    string
		timeoutMS int
	}{
		{name: "hook times out", script: "printf x >> %s && sleep 30\n", timeoutMS: 300},
		{name: "hook leaves empty directory", script: "printf x >> %s\n", timeoutMS: 10000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gate := armedGate()
			gate.TargetBranchFromIssueBody = true
			gate.BaseBranch = "main"
			gate.RefineCheckout = true
			env := newGateEnv(t, gate, &scriptScorer{verdicts: scriptVerdicts("not_ready", "not_ready")})
			env.issue.Description = originalBody + "\n\nTarget branch: epic/DSH-1\n"
			counter := filepath.Join(t.TempDir(), "clone-attempts")
			setCheckoutHook(t, env, fmt.Sprintf(tc.script, counter), tc.timeoutMS)

			env.tick(t)
			result := env.finish(t)
			if len(env.prompts) != 0 {
				t.Fatalf("prompts = %q, want no session after the declared-branch checkout failed", env.prompts)
			}
			if result.ExitKind != WorkerExitHold || !result.RefinementCheckoutFailed {
				t.Fatalf("exit = %+v, want a typed declared-branch checkout hold", result)
			}
			if rec, found := env.record(); found && rec.Status == storage.RefinementStarted {
				t.Fatalf("record = %+v, want the pre-dispatch state restored (no started pass)", rec)
			}
			if data, err := os.ReadFile(counter); err != nil || len(data) != 1 {
				t.Fatalf("hook tries = %q err=%v, want exactly 1 try for the declared branch", data, err)
			}

			env.tick(t)
			if entry := env.running(); entry != nil {
				t.Fatalf("running = %+v, want a backoff hold on the next tick", entry)
			}
			if data, err := os.ReadFile(counter); err != nil || len(data) != 1 {
				t.Fatalf("hook tries after held tick = %q err=%v, want 1", data, err)
			}
		})
	}
}

// ctxStrictStore refuses record writes on a cancelled context, the
// way a real store backed by a cancelled connection would.
type ctxStrictStore struct {
	*stubStore
}

func (s ctxStrictStore) PutRefinement(ctx context.Context, rec storage.RefinementRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.stubStore.PutRefinement(ctx, rec)
}

func (s ctxStrictStore) DeleteRefinement(ctx context.Context, issueID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.stubStore.DeleteRefinement(ctx, issueID)
}

// TestRefinementCheckoutWritesIgnoreCancelledContext proves the
// checkout-failure dispositions land their record writes even when
// the exit context was cancelled, so no record is left in started
// for the next poll to misread as a crashed pass.
func TestRefinementCheckoutWritesIgnoreCancelledContext(t *testing.T) {
	t.Parallel()

	env := newGateEnv(t, armedGate(), &scriptScorer{verdicts: scriptVerdicts("not_ready")})
	env.o.store = ctxStrictStore{env.store}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	snapshot := &storage.RefinementRecord{
		IssueID:   env.issue.ID,
		Status:    storage.RefinementInProgress,
		Spec:      "earlier spec",
		UpdatedAt: "2026-01-01T00:00:00Z",
	}
	started := *snapshot
	started.Status = storage.RefinementStarted
	if err := env.store.PutRefinement(context.Background(), started); err != nil {
		t.Fatal(err)
	}
	entry := &RunningEntry{
		Issue:                   *env.issue,
		RefinementSnapshot:      snapshot,
		RefinementSnapshotFound: true,
	}

	env.o.holdRefinementCheckout(ctx, entry)
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementInProgress {
		t.Fatalf("after hold with cancelled ctx: record = %+v ok=%v, want the restored snapshot", rec, ok)
	}

	env.o.parkRefinementCheckoutFailure(ctx, entry, "failed", refineCheckoutMaxTries)
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementCheckoutFailed {
		t.Fatalf("after park with cancelled ctx: record = %+v ok=%v, want %q", rec, ok, storage.RefinementCheckoutFailed)
	}

	env.o.parkRefinement(ctx, *env.issue, started, "failed", []string{"The refinement pass did not finish."}, nil)
	if rec, ok := env.record(); !ok || rec.Status != storage.RefinementFailed {
		t.Fatalf("after generic park with cancelled ctx: record = %+v ok=%v, want %q", rec, ok, storage.RefinementFailed)
	}
}
