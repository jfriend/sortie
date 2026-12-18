package orchestrator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/workspace"
)

func protectedPathGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func protectedPathRepo(t *testing.T) (dir, base string) {
	t.Helper()
	dir = t.TempDir()
	protectedPathGit(t, dir, "init", "-b", "main")
	protectedPathGit(t, dir, "config", "user.name", "Sortie Test")
	protectedPathGit(t, dir, "config", "user.email", "sortie@example.test")
	if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: ci\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedPathGit(t, dir, "add", ".")
	protectedPathGit(t, dir, "commit", "-m", "base")
	base = protectedPathGit(t, dir, "rev-parse", "HEAD")
	protectedPathGit(t, dir, "checkout", "-b", "work")
	return dir, base
}

func TestHandleWorkerExit_ProtectedPathBlocksHandoffAndAutoMerge(t *testing.T) {
	dir, base := protectedPathRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedPathGit(t, dir, "add", ".")
	protectedPathGit(t, dir, "commit", "-m", "touch workflow")
	writePRSCMMetadata(t, dir, 7, "example", "repo", "work", "abc")

	store := &mockExitStore{}
	tracker := &mockTrackerAdapter{}
	state := exitStateWithIssue(t, "PP-1", "In Progress")
	params := defaultExitParams(t, store)
	params.TrackerAdapter = tracker
	params.HandoffState = "Human Review"
	params.ActiveStates = []string{"In Progress"}
	params.SCMAdapter = &scmAdapterStubExit{}
	params.AutoMergeReactionConfigured = true

	HandleWorkerExit(state, WorkerResult{
		IssueID:       "PP-1",
		Identifier:    "PP-1-ident",
		ExitKind:      WorkerExitNormal,
		AgentAdapter:  "mock",
		WorkspacePath: dir,
		ProtectedPaths: config.GuardrailsConfig{
			ProtectedPaths: []string{".github/**"},
		},
		HandoffEvidenceBaseline: &workspace.HandoffEvidenceBaseline{Commit: base},
	}, params)
	state.TrackerOpsWg.Wait()

	if len(tracker.transitionCalls) != 0 {
		t.Fatalf("TransitionIssue calls = %+v, want none", tracker.transitionCalls)
	}
	if _, ok := state.PendingReactions[ReactionKey("PP-1", ReactionKindAutoMerge)]; ok {
		t.Fatal("auto-merge was seeded after a protected path violation")
	}
	entry, ok := state.Parked["PP-1"]
	if !ok || entry.Reason != parkReasonProtectedPath {
		t.Fatalf("park = %+v, want reason %s", entry, parkReasonProtectedPath)
	}
	if _, ok := state.Claimed["PP-1"]; ok {
		t.Fatal("claim remains after a protected path park")
	}
	if _, ok := state.RetryAttempts["PP-1"]; ok {
		t.Fatal("retry remains after a protected path park")
	}
	calls := tracker.labelCalls
	if len(calls) != 1 || calls[0].Label != "needs-human" || calls[0].IssueID != "PP-1" {
		t.Fatalf("AddLabel calls = %+v, want one needs-human call", calls)
	}
	if len(store.runHistories) != 1 || store.runHistories[0].Status != "failed" {
		t.Fatalf("run history = %+v, want one failed row", store.runHistories)
	}
	if store.runHistories[0].Error == nil || !strings.Contains(*store.runHistories[0].Error, ".github/workflows/ci.yml") {
		t.Fatalf("run error = %v, want the violated path", store.runHistories[0].Error)
	}
}

func TestHandleWorkerExit_ProtectedPathCustomLabel(t *testing.T) {
	dir, _ := protectedPathRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store := &mockExitStore{}
	tracker := &mockTrackerAdapter{}
	state := exitStateWithIssue(t, "PP-2", "In Progress")
	params := defaultExitParams(t, store)
	params.TrackerAdapter = tracker
	params.HandoffState = "Human Review"
	params.ActiveStates = []string{"In Progress"}

	HandleWorkerExit(state, WorkerResult{
		IssueID:       "PP-2",
		Identifier:    "PP-2-ident",
		ExitKind:      WorkerExitNormal,
		AgentAdapter:  "mock",
		WorkspacePath: dir,
		ProtectedPaths: config.GuardrailsConfig{
			ProtectedPaths:  []string{".github/workflows/**"},
			EscalationLabel: "security-review",
		},
	}, params)
	state.TrackerOpsWg.Wait()

	if len(tracker.labelCalls) != 1 || tracker.labelCalls[0].Label != "security-review" {
		t.Fatalf("AddLabel calls = %+v, want security-review", tracker.labelCalls)
	}
	if len(tracker.transitionCalls) != 0 {
		t.Fatalf("TransitionIssue calls = %d, want 0", len(tracker.transitionCalls))
	}
}

func TestHandleWorkerExit_UnprotectedChangeStillHandsOff(t *testing.T) {
	dir, _ := protectedPathRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectedPathGit(t, dir, "add", "README.md")
	protectedPathGit(t, dir, "commit", "-m", "docs")
	writePRSCMMetadata(t, dir, 8, "example", "repo", "work", "abc")

	store := &mockExitStore{}
	tracker := &mockTrackerAdapter{}
	state := exitStateWithIssue(t, "PP-3", "In Progress")
	params := defaultExitParams(t, store)
	params.TrackerAdapter = tracker
	params.HandoffState = "Human Review"
	params.ActiveStates = []string{"In Progress"}
	params.SCMAdapter = &scmAdapterStubExit{}
	params.AutoMergeReactionConfigured = true

	HandleWorkerExit(state, WorkerResult{
		IssueID:       "PP-3",
		Identifier:    "PP-3-ident",
		ExitKind:      WorkerExitNormal,
		AgentAdapter:  "mock",
		WorkspacePath: dir,
		ProtectedPaths: config.GuardrailsConfig{
			ProtectedPaths: []string{".github/**"},
		},
	}, params)
	state.TrackerOpsWg.Wait()

	if len(tracker.transitionCalls) != 1 || tracker.transitionCalls[0].TargetState != "Human Review" {
		t.Fatalf("TransitionIssue calls = %+v, want one handoff", tracker.transitionCalls)
	}
	if _, ok := state.PendingReactions[ReactionKey("PP-3", ReactionKindAutoMerge)]; !ok {
		t.Fatal("auto-merge was not seeded for an unprotected change")
	}
	if len(tracker.labelCalls) != 0 {
		t.Fatalf("AddLabel calls = %+v, want none", tracker.labelCalls)
	}
}

func TestHandleWorkerExit_ProtectedPathInspectionFailureParks(t *testing.T) {
	dir := t.TempDir()
	store := &mockExitStore{}
	tracker := &mockTrackerAdapter{}
	state := exitStateWithIssue(t, "PP-4", "In Progress")
	params := defaultExitParams(t, store)
	params.TrackerAdapter = tracker
	params.HandoffState = "Human Review"
	params.ActiveStates = []string{"In Progress"}

	HandleWorkerExit(state, WorkerResult{
		IssueID:       "PP-4",
		Identifier:    "PP-4-ident",
		ExitKind:      WorkerExitNormal,
		AgentAdapter:  "mock",
		WorkspacePath: dir,
		ProtectedPaths: config.GuardrailsConfig{
			ProtectedPaths: []string{"*.yml"},
		},
	}, params)
	state.TrackerOpsWg.Wait()

	entry, ok := state.Parked["PP-4"]
	if !ok || entry.Reason != parkReasonProtectedPath {
		t.Fatalf("park = %+v, want a protected-path park", entry)
	}
	if len(tracker.transitionCalls) != 0 {
		t.Fatal("handoff ran after an inspection failure")
	}
	if store.runHistories[0].Error == nil || !strings.Contains(*store.runHistories[0].Error, "protected path check failed") {
		t.Fatalf("run error = %v, want an inspection failure", store.runHistories[0].Error)
	}
}
