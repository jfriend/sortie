//go:build unix

package workspace

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertFileExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected file at %q to exist: %v", path, err)
	}
}

func assertFileNotExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("expected %q not to exist, stat err: %v", path, err)
	}
}

func mustEnsure(t *testing.T, root, identifier string) EnsureResult {
	t.Helper()
	res, err := Ensure(root, identifier)
	if err != nil {
		t.Fatalf("Ensure(%q, %q): %v", root, identifier, err)
	}
	return res
}

// captureLoggerAt returns an [slog.Logger] writing to buf, gated at the
// given minimum level. Use [captureLogger] (status_test.go) when the
// level should always be Debug.
func captureLoggerAt(buf *bytes.Buffer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level}))
}

func TestHookEnv(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		issueID     string
		identifier  string
		workspace   string
		attempt     int
		wantAttempt string
	}{
		{"positive attempt", "id-1", "PROJ-42", "/ws/PROJ-42", 3, "3"},
		{"zero attempt", "id-2", "PROJ-99", "/ws/PROJ-99", 0, "0"},
		{"negative attempt clamped", "id-3", "X-1", "/ws/X-1", -5, "0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := HookEnv(tt.issueID, tt.identifier, tt.workspace, tt.attempt)

			if got := env["SORTIE_ISSUE_ID"]; got != tt.issueID {
				t.Errorf("SORTIE_ISSUE_ID = %q, want %q", got, tt.issueID)
			}
			if got := env["SORTIE_ISSUE_IDENTIFIER"]; got != tt.identifier {
				t.Errorf("SORTIE_ISSUE_IDENTIFIER = %q, want %q", got, tt.identifier)
			}
			if got := env["SORTIE_WORKSPACE"]; got != tt.workspace {
				t.Errorf("SORTIE_WORKSPACE = %q, want %q", got, tt.workspace)
			}
			if got := env["SORTIE_ATTEMPT"]; got != tt.wantAttempt {
				t.Errorf("SORTIE_ATTEMPT = %q, want %q", got, tt.wantAttempt)
			}
			if len(env) != 4 {
				t.Errorf("env has %d keys, want 4", len(env))
			}
		})
	}
}

func TestHookEnv_SSHHost(t *testing.T) {
	t.Parallel()

	t.Run("with ssh host", func(t *testing.T) {
		t.Parallel()

		env := HookEnv("id-1", "PROJ-1", "/ws", 1, "worker-host")
		if got := env["SORTIE_SSH_HOST"]; got != "worker-host" {
			t.Errorf("SORTIE_SSH_HOST = %q, want %q", got, "worker-host")
		}
		if len(env) != 5 {
			t.Errorf("env has %d keys, want 5", len(env))
		}
	})

	t.Run("empty ssh host omitted", func(t *testing.T) {
		t.Parallel()

		env := HookEnv("id-1", "PROJ-1", "/ws", 1, "")
		if _, ok := env["SORTIE_SSH_HOST"]; ok {
			t.Error("SORTIE_SSH_HOST present with empty host, want absent")
		}
		if len(env) != 4 {
			t.Errorf("env has %d keys, want 4", len(env))
		}
	})

	t.Run("no ssh host arg", func(t *testing.T) {
		t.Parallel()

		env := HookEnv("id-1", "PROJ-1", "/ws", 1)
		if _, ok := env["SORTIE_SSH_HOST"]; ok {
			t.Error("SORTIE_SSH_HOST present without arg, want absent")
		}
		if len(env) != 4 {
			t.Errorf("env has %d keys, want 4", len(env))
		}
	})
}

func TestPrepare(t *testing.T) {
	t.Parallel()

	t.Run("new workspace no hooks", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-1",
			IssueID:       "id-1",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		if !result.CreatedNow {
			t.Errorf("Prepare().CreatedNow = false, want true")
		}
		assertFileExists(t, result.Path)
	})

	t.Run("new workspace after_create succeeds", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-2",
			IssueID:       "id-2",
			Attempt:       1,
			AfterCreate:   `touch "$SORTIE_WORKSPACE/.created"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		if !result.CreatedNow {
			t.Errorf("Prepare().CreatedNow = false, want true")
		}
		assertFileExists(t, filepath.Join(result.Path, ".created"))
	})

	t.Run("new workspace after_create fails rollback", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-3",
			IssueID:       "id-3",
			Attempt:       1,
			AfterCreate:   "exit 1",
			HookTimeoutMS: 5000,
		})
		_ = requireHookError(t, err)
		assertFileNotExists(t, filepath.Join(root, "PROJ-3"))
	})

	t.Run("new workspace after_create timeout", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-4",
			IssueID:       "id-4",
			Attempt:       1,
			AfterCreate:   "sleep 60",
			HookTimeoutMS: 100,
		})
		assertHookErrorOp(t, err, "timeout")
		assertFileNotExists(t, filepath.Join(root, "PROJ-4"))
	})

	t.Run("after_create fail then retry", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		params := PrepareParams{
			Root:          root,
			Identifier:    "PROJ-5",
			IssueID:       "id-5",
			Attempt:       1,
			AfterCreate:   "exit 1",
			HookTimeoutMS: 5000,
		}

		_, err := Prepare(context.Background(), params)
		if err == nil {
			t.Fatal("first Prepare() should fail")
		}

		// Retry with a succeeding hook.
		params.AfterCreate = `touch "$SORTIE_WORKSPACE/.created"`
		result, err := Prepare(context.Background(), params)
		if err != nil {
			t.Fatalf("second Prepare() error: %v", err)
		}
		if !result.CreatedNow {
			t.Errorf("Prepare().CreatedNow = false on retry, want true")
		}
		assertFileExists(t, filepath.Join(result.Path, ".created"))
	})

	t.Run("existing populated workspace after_create not run", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wsPath := filepath.Join(root, "PROJ-6")
		if err := os.Mkdir(wsPath, 0o750); err != nil {
			t.Fatalf("setup: %v", err)
		}
		// A file outside .sortie is a completed population from before
		// the completion marker existed. after_create must not run again.
		if err := os.WriteFile(filepath.Join(wsPath, "README"), []byte("kept"), 0o644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-6",
			IssueID:       "id-6",
			Attempt:       1,
			AfterCreate:   `touch "$SORTIE_WORKSPACE/.should_not_exist"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		if result.CreatedNow {
			t.Errorf("Prepare().CreatedNow = true, want false for existing workspace")
		}
		assertFileNotExists(t, filepath.Join(wsPath, ".should_not_exist"))
		assertFileExists(t, filepath.Join(wsPath, "README"))
		assertFileExists(t, filepath.Join(wsPath, ".sortie", "after_create"))
	})

	t.Run("empty existing workspace runs after_create", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wsPath := filepath.Join(root, "PROJ-6B")
		if err := os.Mkdir(wsPath, 0o750); err != nil {
			t.Fatalf("setup: %v", err)
		}

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-6B",
			IssueID:       "id-6b",
			Attempt:       1,
			AfterCreate:   `touch "$SORTIE_WORKSPACE/.created"`,
			BeforeRun:     `test -d "$SORTIE_WORKSPACE/.git" || test -f "$SORTIE_WORKSPACE/.created"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		if result.CreatedNow {
			t.Errorf("Prepare().CreatedNow = true, want false for a directory that already existed")
		}
		assertFileExists(t, filepath.Join(wsPath, ".created"))
		assertFileExists(t, filepath.Join(wsPath, ".sortie", "after_create"))
	})

	t.Run("sortie-only workspace is cleared then populated", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wsPath := filepath.Join(root, "PROJ-6C")
		if err := os.MkdirAll(filepath.Join(wsPath, ".sortie"), 0o750); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".sortie", "mcp.json"), []byte("{}"), 0o644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		_, err := Prepare(context.Background(), PrepareParams{
			Root:       root,
			Identifier: "PROJ-6C",
			IssueID:    "id-6c",
			Attempt:    1,
			AfterCreate: `if [ -e .sortie ]; then echo "leftover .sortie" >&2; exit 1; fi
git init -q && git config commit.gpgsign false && git config user.email test@example.com && git config user.name Test && git commit --allow-empty -m initial`,
			BeforeRun:     `git rev-parse --is-inside-work-tree`,
			HookTimeoutMS: 15000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		assertFileExists(t, filepath.Join(wsPath, ".git"))
		assertFileNotExists(t, filepath.Join(wsPath, ".sortie", "mcp.json"))
		assertFileExists(t, filepath.Join(wsPath, ".sortie", "after_create"))
	})

	t.Run("git work tree without a marker is reused", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wsPath := filepath.Join(root, "PROJ-6D")
		if err := os.MkdirAll(filepath.Join(wsPath, ".git"), 0o750); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "kept.txt"), []byte("kept"), 0o644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-6D",
			IssueID:       "id-6d",
			Attempt:       1,
			AfterCreate:   `touch "$SORTIE_WORKSPACE/.should_not_exist"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		assertFileNotExists(t, filepath.Join(wsPath, ".should_not_exist"))
		assertFileExists(t, filepath.Join(wsPath, "kept.txt"))
		assertFileExists(t, filepath.Join(wsPath, ".sortie", "after_create"))
	})

	t.Run("before_run succeeds", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-7",
			IssueID:       "id-7",
			Attempt:       1,
			BeforeRun:     `touch "$SORTIE_WORKSPACE/.before_run"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}

		assertFileExists(t, filepath.Join(result.Path, ".before_run"))
	})

	t.Run("before_run fails workspace preserved", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-8",
			IssueID:       "id-8",
			Attempt:       1,
			BeforeRun:     "exit 1",
			HookTimeoutMS: 5000,
		})
		_ = requireHookError(t, err)
		assertFileExists(t, filepath.Join(root, "PROJ-8"))
	})

	t.Run("before_run timeout", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-9",
			IssueID:       "id-9",
			Attempt:       1,
			BeforeRun:     "sleep 60",
			HookTimeoutMS: 100,
		})
		assertHookErrorOp(t, err, "timeout")
	})

	t.Run("no hooks configured", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PROJ-10",
			IssueID:       "id-10",
			Attempt:       0,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		if result.Key != "PROJ-10" {
			t.Errorf("Key = %q, want %q", result.Key, "PROJ-10")
		}
		if !result.CreatedNow {
			t.Errorf("Prepare().CreatedNow = false, want true")
		}
	})

	t.Run("hook env vars correct", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		envScript := `printf "%s\n%s\n%s\n%s" "$SORTIE_ISSUE_ID" "$SORTIE_ISSUE_IDENTIFIER" "$SORTIE_WORKSPACE" "$SORTIE_ATTEMPT" > "$SORTIE_WORKSPACE/env.txt"`
		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "ENV-1",
			IssueID:       "tracker-id-99",
			Attempt:       7,
			BeforeRun:     envScript,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}

		data, err := os.ReadFile(filepath.Join(result.Path, "env.txt"))
		if err != nil {
			t.Fatalf("ReadFile(env.txt): %v", err)
		}
		lines := strings.Split(string(data), "\n")
		if len(lines) < 4 {
			t.Fatalf("expected 4 lines, got %d: %q", len(lines), string(data))
		}
		if lines[0] != "tracker-id-99" {
			t.Errorf("SORTIE_ISSUE_ID = %q, want %q", lines[0], "tracker-id-99")
		}
		if lines[1] != "ENV-1" {
			t.Errorf("SORTIE_ISSUE_IDENTIFIER = %q, want %q", lines[1], "ENV-1")
		}
		if lines[2] != result.Path {
			t.Errorf("SORTIE_WORKSPACE = %q, want %q", lines[2], result.Path)
		}
		if lines[3] != "7" {
			t.Errorf("SORTIE_ATTEMPT = %q, want %q", lines[3], "7")
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := Prepare(ctx, PrepareParams{
			Root:          root,
			Identifier:    "PROJ-11",
			IssueID:       "id-11",
			Attempt:       1,
			BeforeRun:     "sleep 60",
			HookTimeoutMS: 30000,
		})
		if err == nil {
			t.Fatal("Prepare() with cancelled context should return error")
		}
	})
}

func TestFinish(t *testing.T) {
	t.Parallel()

	t.Run("after_run succeeds", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		marker := filepath.Join(dir, ".after_run")

		Finish(context.Background(), FinishParams{
			Path:          dir,
			Identifier:    "F-1",
			IssueID:       "id-1",
			Attempt:       1,
			AfterRun:      `touch "$SORTIE_WORKSPACE/.after_run"`,
			HookTimeoutMS: 5000,
		})

		assertFileExists(t, marker)
	})

	t.Run("after_run fails no panic", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		// Should not panic or return error; failure is logged and ignored.
		Finish(context.Background(), FinishParams{
			Path:          dir,
			Identifier:    "F-2",
			IssueID:       "id-2",
			Attempt:       1,
			AfterRun:      "exit 1",
			HookTimeoutMS: 5000,
		})
	})

	t.Run("after_run timeout no panic", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		Finish(context.Background(), FinishParams{
			Path:          dir,
			Identifier:    "F-3",
			IssueID:       "id-3",
			Attempt:       1,
			AfterRun:      "sleep 60",
			HookTimeoutMS: 100,
		})
	})

	// Finish is a log-and-ignore site: the failure branch does not return,
	// so a missing hookErr == nil guard would let a failed hook also emit
	// "hook completed". This guards that regression at a site distinct
	// from Prepare, where both hook failure branches return.
	t.Run("after_run fails logs hook_output but not hook completed", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		Finish(context.Background(), FinishParams{
			Path:          dir,
			Identifier:    "F-6",
			IssueID:       "id-6",
			Attempt:       1,
			AfterRun:      `echo "this is stdout"; exit 1`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})

		out := buf.String()
		if !strings.Contains(out, "hook_output=") {
			t.Errorf("log output = %q, want it to contain hook_output=", out)
		}
		if strings.Contains(out, "hook completed") {
			t.Errorf("log output = %q, want no %q record for a failed hook", out, "hook completed")
		}
	})

	t.Run("after_run succeeds with output logs hook completed with workspace", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		Finish(context.Background(), FinishParams{
			Path:          dir,
			Identifier:    "F-7",
			IssueID:       "id-7",
			Attempt:       1,
			AfterRun:      `echo "after_run stdout"`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})

		out := buf.String()
		if !strings.Contains(out, "hook completed") {
			t.Errorf("log output = %q, want it to contain the %q message", out, "hook completed")
		}
		if !strings.Contains(out, "hook=after_run") {
			t.Errorf("log output = %q, want it to contain %q", out, "hook=after_run")
		}
		if !strings.Contains(out, "workspace=") || !strings.Contains(out, dir) {
			t.Errorf("log output = %q, want it to contain workspace=%q", out, dir)
		}
		if !strings.Contains(out, "hook_output=") || !strings.Contains(out, "after_run stdout") {
			t.Errorf("log output = %q, want hook_output to contain %q", out, "after_run stdout")
		}
	})

	t.Run("no after_run configured", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		Finish(context.Background(), FinishParams{
			Path:          dir,
			Identifier:    "F-4",
			IssueID:       "id-4",
			Attempt:       1,
			AfterRun:      "",
			HookTimeoutMS: 5000,
		})

		assertFileNotExists(t, filepath.Join(dir, ".should_not_exist"))
	})

	// context.WithoutCancel: teardown hook runs despite cancelled parent
	t.Run("cancelled parent context hook still runs", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		marker := filepath.Join(dir, ".after_run_detached")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		Finish(ctx, FinishParams{
			Path:          dir,
			Identifier:    "F-5",
			IssueID:       "id-5",
			Attempt:       1,
			AfterRun:      `touch "` + marker + `"`,
			HookTimeoutMS: 5000,
		})

		assertFileExists(t, marker)
	})

	t.Run("SORTIE_SELF_REVIEW_STATUS defaults to disabled", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		out := filepath.Join(dir, "sr_status.txt")

		Finish(context.Background(), FinishParams{
			Path:             dir,
			Identifier:       "F-SR-1",
			IssueID:          "id-sr-1",
			Attempt:          1,
			AfterRun:         `echo -n "$SORTIE_SELF_REVIEW_STATUS" > "` + out + `"`,
			HookTimeoutMS:    5000,
			SelfReviewStatus: "", // empty -> "disabled"
		})

		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("reading %q: %v", out, err)
		}
		if string(data) != "disabled" {
			t.Errorf("SORTIE_SELF_REVIEW_STATUS = %q, want %q", string(data), "disabled")
		}
	})

	t.Run("SORTIE_SELF_REVIEW_STATUS passed when set", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		out := filepath.Join(dir, "sr_status.txt")

		Finish(context.Background(), FinishParams{
			Path:             dir,
			Identifier:       "F-SR-2",
			IssueID:          "id-sr-2",
			Attempt:          1,
			AfterRun:         `echo -n "$SORTIE_SELF_REVIEW_STATUS" > "` + out + `"`,
			HookTimeoutMS:    5000,
			SelfReviewStatus: "passed",
		})

		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("reading %q: %v", out, err)
		}
		if string(data) != "passed" {
			t.Errorf("SORTIE_SELF_REVIEW_STATUS = %q, want %q", string(data), "passed")
		}
	})

	t.Run("SORTIE_SELF_REVIEW_SUMMARY_PATH set when non-empty", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		out := filepath.Join(dir, "sr_summary.txt")
		summaryPath := "/workspace/.sortie/review_summary.md"

		Finish(context.Background(), FinishParams{
			Path:                  dir,
			Identifier:            "F-SR-3",
			IssueID:               "id-sr-3",
			Attempt:               1,
			AfterRun:              `echo -n "$SORTIE_SELF_REVIEW_SUMMARY_PATH" > "` + out + `"`,
			HookTimeoutMS:         5000,
			SelfReviewStatus:      "passed",
			SelfReviewSummaryPath: summaryPath,
		})

		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("reading %q: %v", out, err)
		}
		if string(data) != summaryPath {
			t.Errorf("SORTIE_SELF_REVIEW_SUMMARY_PATH = %q, want %q", string(data), summaryPath)
		}
	})

	t.Run("SORTIE_SELF_REVIEW_SUMMARY_PATH absent when empty", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		out := filepath.Join(dir, "sr_summary.txt")

		// Write "PRESENT" only if the env var exists and is non-empty.
		Finish(context.Background(), FinishParams{
			Path:                  dir,
			Identifier:            "F-SR-4",
			IssueID:               "id-sr-4",
			Attempt:               1,
			AfterRun:              `[ -n "$SORTIE_SELF_REVIEW_SUMMARY_PATH" ] && echo -n "PRESENT" > "` + out + `" || true`,
			HookTimeoutMS:         5000,
			SelfReviewStatus:      "disabled",
			SelfReviewSummaryPath: "",
		})

		// File should not be created (env var absent or empty).
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			data, _ := os.ReadFile(out)
			t.Errorf("SORTIE_SELF_REVIEW_SUMMARY_PATH should be absent, but hook saw it; content = %q", data)
		}
	})
}

func TestFinish_RunOutcomeBeatsParentEnvironment(t *testing.T) {
	t.Setenv("SORTIE_RUN_OUTCOME", "succeeded")
	dir := t.TempDir()

	Finish(context.Background(), FinishParams{
		Path:          dir,
		Identifier:    "F-RO-1",
		IssueID:       "id-ro-1",
		Attempt:       1,
		AfterRun:      `[ "$SORTIE_RUN_OUTCOME" = failed ] && touch "$SORTIE_WORKSPACE/.failed"`,
		HookTimeoutMS: 5000,
		RunOutcome:    "failed",
	})

	assertFileExists(t, filepath.Join(dir, ".failed"))
}

func TestCleanup(t *testing.T) {
	t.Parallel()

	t.Run("workspace exists no hook", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		res := mustEnsure(t, root, "CLN-1")

		err := Cleanup(context.Background(), CleanupParams{
			Root:          root,
			Identifier:    "CLN-1",
			IssueID:       "id-1",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Cleanup() error: %v", err)
		}
		assertFileNotExists(t, res.Path)
	})

	t.Run("workspace exists before_remove succeeds", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markerDir := t.TempDir()
		marker := filepath.Join(markerDir, "before_remove_marker")
		res := mustEnsure(t, root, "CLN-2")

		err := Cleanup(context.Background(), CleanupParams{
			Root:          root,
			Identifier:    "CLN-2",
			IssueID:       "id-2",
			Attempt:       1,
			BeforeRemove:  `touch "` + marker + `"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Cleanup() error: %v", err)
		}
		assertFileExists(t, marker)
		assertFileNotExists(t, res.Path)
	})

	t.Run("workspace exists before_remove fails removal proceeds", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		res := mustEnsure(t, root, "CLN-3")

		err := Cleanup(context.Background(), CleanupParams{
			Root:          root,
			Identifier:    "CLN-3",
			IssueID:       "id-3",
			Attempt:       1,
			BeforeRemove:  "exit 1",
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Cleanup() error: %v", err)
		}
		assertFileNotExists(t, res.Path)
	})

	t.Run("workspace does not exist idempotent", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		err := Cleanup(context.Background(), CleanupParams{
			Root:          root,
			Identifier:    "CLN-NONE",
			IssueID:       "id-4",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Cleanup() of non-existent workspace should return nil, got: %v", err)
		}
	})

	t.Run("invalid identifier", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		err := Cleanup(context.Background(), CleanupParams{
			Root:          root,
			Identifier:    "",
			IssueID:       "id-5",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err == nil {
			t.Fatal("Cleanup() with empty identifier should return error")
		}
		if _, ok := errors.AsType[*PathError](err); !ok {
			t.Fatalf("error type = %T, want *PathError", err)
		}
	})

	// context.WithoutCancel: before_remove hook runs despite cancelled parent
	t.Run("cancelled parent context hook still runs", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markerDir := t.TempDir()
		marker := filepath.Join(markerDir, "detached_marker")
		res := mustEnsure(t, root, "CLN-6")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := Cleanup(ctx, CleanupParams{
			Root:          root,
			Identifier:    "CLN-6",
			IssueID:       "id-6",
			Attempt:       1,
			BeforeRemove:  `touch "` + marker + `"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("Cleanup() error: %v", err)
		}
		assertFileExists(t, marker)
		assertFileNotExists(t, res.Path)
	})
}

// TestCleanup_HookOutputLogging covers the hook_output failure attribute
// and the hook completed success record at the before_remove site reached
// through Cleanup.
func TestCleanup_HookOutputLogging(t *testing.T) {
	t.Parallel()

	t.Run("before_remove fails with output logs hook_output", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		res := mustEnsure(t, root, "CLNLOG-1")
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		err := Cleanup(context.Background(), CleanupParams{
			Root:          root,
			Identifier:    "CLNLOG-1",
			IssueID:       "id-clnlog-1",
			Attempt:       1,
			BeforeRemove:  `echo "before_remove stdout"; exit 1`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("Cleanup() error: %v", err)
		}
		assertFileNotExists(t, res.Path)

		out := buf.String()
		if !strings.Contains(out, "hook_output=") {
			t.Errorf("log output = %q, want it to contain hook_output=", out)
		}
		if !strings.Contains(out, "before_remove stdout") {
			t.Errorf("log output = %q, want it to contain %q", out, "before_remove stdout")
		}
	})

	t.Run("before_remove succeeds with output logs hook completed with workspace", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		res := mustEnsure(t, root, "CLNLOG-2")
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		err := Cleanup(context.Background(), CleanupParams{
			Root:          root,
			Identifier:    "CLNLOG-2",
			IssueID:       "id-clnlog-2",
			Attempt:       1,
			BeforeRemove:  `echo "before_remove stdout"`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("Cleanup() error: %v", err)
		}
		assertFileNotExists(t, res.Path)

		out := buf.String()
		if !strings.Contains(out, "hook completed") {
			t.Errorf("log output = %q, want it to contain the %q message", out, "hook completed")
		}
		if !strings.Contains(out, "hook=before_remove") {
			t.Errorf("log output = %q, want it to contain %q", out, "hook=before_remove")
		}
		if !strings.Contains(out, "workspace=") || !strings.Contains(out, res.Path) {
			t.Errorf("log output = %q, want it to contain workspace=%q", out, res.Path)
		}
		if !strings.Contains(out, "hook_output=") || !strings.Contains(out, "before_remove stdout") {
			t.Errorf("log output = %q, want hook_output to contain %q", out, "before_remove stdout")
		}
	})
}

func TestCleanupByPath(t *testing.T) {
	t.Parallel()

	t.Run("workspace exists no hook", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		wsDir := filepath.Join(dir, "WS-1")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          wsDir,
			Identifier:    "WS-1",
			IssueID:       "id-1",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("CleanupByPath() error: %v", err)
		}
		assertFileNotExists(t, wsDir)
	})

	t.Run("workspace exists before_remove succeeds", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		wsDir := filepath.Join(dir, "WS-2")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		markerDir := t.TempDir()
		marker := filepath.Join(markerDir, "before_remove_marker")

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          wsDir,
			Identifier:    "WS-2",
			IssueID:       "id-2",
			Attempt:       1,
			BeforeRemove:  `touch "` + marker + `"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("CleanupByPath() error: %v", err)
		}
		assertFileExists(t, marker)
		assertFileNotExists(t, wsDir)
	})

	t.Run("workspace exists before_remove fails removal proceeds", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		wsDir := filepath.Join(dir, "WS-3")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          wsDir,
			Identifier:    "WS-3",
			IssueID:       "id-3",
			Attempt:       1,
			BeforeRemove:  "exit 1",
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("CleanupByPath() error: %v", err)
		}
		assertFileNotExists(t, wsDir)
	})

	t.Run("workspace does not exist idempotent", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		nonExistent := filepath.Join(dir, "no-such-dir")

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          nonExistent,
			Identifier:    "NONE",
			IssueID:       "id-4",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("CleanupByPath() of non-existent path should return nil, got: %v", err)
		}
	})

	t.Run("empty path returns error", func(t *testing.T) {
		t.Parallel()

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          "",
			Identifier:    "EMPTY",
			IssueID:       "id-5",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err == nil {
			t.Fatal("CleanupByPath(\"\") should return error")
		}
		if !strings.Contains(err.Error(), "workspace path must not be empty") {
			t.Errorf("CleanupByPath(\"\") error = %q, want to contain %q",
				err.Error(), "workspace path must not be empty")
		}
	})

	t.Run("relative path returns error", func(t *testing.T) {
		t.Parallel()

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          "relative/path",
			Identifier:    "REL",
			IssueID:       "id-7",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err == nil {
			t.Fatal(`CleanupByPath("relative/path") should return error`)
		}
		if !strings.Contains(err.Error(), "workspace path must be absolute") {
			t.Errorf(`CleanupByPath("relative/path") error = %q, want to contain %q`,
				err.Error(), "workspace path must be absolute")
		}
	})

	t.Run("filesystem root rejected", func(t *testing.T) {
		t.Parallel()

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          "/",
			Identifier:    "ROOT",
			IssueID:       "id-8",
			Attempt:       1,
			HookTimeoutMS: 5000,
		})
		if err == nil {
			t.Fatal(`CleanupByPath("/") should return error`)
		}
		if !strings.Contains(err.Error(), "refusing to remove filesystem root") {
			t.Errorf(`CleanupByPath("/") error = %q, want to contain %q`,
				err.Error(), "refusing to remove filesystem root")
		}
	})

	// context.WithoutCancel: before_remove hook runs despite cancelled parent.
	t.Run("cancelled parent context hook still runs", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		wsDir := filepath.Join(dir, "WS-6")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		markerDir := t.TempDir()
		marker := filepath.Join(markerDir, "detached_marker")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := CleanupByPath(ctx, CleanupByPathParams{
			Path:          wsDir,
			Identifier:    "WS-6",
			IssueID:       "id-6",
			Attempt:       1,
			BeforeRemove:  `touch "` + marker + `"`,
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("CleanupByPath() error: %v", err)
		}
		assertFileExists(t, marker)
		assertFileNotExists(t, wsDir)
	})
}

// TestCleanupByPath_HookOutputLogging covers the hook_output failure
// attribute and the hook completed success record at the before_remove
// site reached through CleanupByPath.
func TestCleanupByPath_HookOutputLogging(t *testing.T) {
	t.Parallel()

	t.Run("before_remove fails with output logs hook_output", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		wsDir := filepath.Join(dir, "WSLOG-1")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          wsDir,
			Identifier:    "WSLOG-1",
			IssueID:       "id-wslog-1",
			Attempt:       1,
			BeforeRemove:  `echo "before_remove stdout"; exit 1`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("CleanupByPath() error: %v", err)
		}
		assertFileNotExists(t, wsDir)

		out := buf.String()
		if !strings.Contains(out, "hook_output=") {
			t.Errorf("log output = %q, want it to contain hook_output=", out)
		}
		if !strings.Contains(out, "before_remove stdout") {
			t.Errorf("log output = %q, want it to contain %q", out, "before_remove stdout")
		}
	})

	t.Run("before_remove succeeds with output logs hook completed with workspace", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		wsDir := filepath.Join(dir, "WSLOG-2")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		err := CleanupByPath(context.Background(), CleanupByPathParams{
			Path:          wsDir,
			Identifier:    "WSLOG-2",
			IssueID:       "id-wslog-2",
			Attempt:       1,
			BeforeRemove:  `echo "before_remove stdout"`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("CleanupByPath() error: %v", err)
		}
		assertFileNotExists(t, wsDir)

		out := buf.String()
		if !strings.Contains(out, "hook completed") {
			t.Errorf("log output = %q, want it to contain the %q message", out, "hook completed")
		}
		if !strings.Contains(out, "hook=before_remove") {
			t.Errorf("log output = %q, want it to contain %q", out, "hook=before_remove")
		}
		if !strings.Contains(out, "workspace=") || !strings.Contains(out, wsDir) {
			t.Errorf("log output = %q, want it to contain workspace=%q", out, wsDir)
		}
		if !strings.Contains(out, "hook_output=") || !strings.Contains(out, "before_remove stdout") {
			t.Errorf("log output = %q, want hook_output to contain %q", out, "before_remove stdout")
		}
	})
}

// TestLifecycleFullSequence exercises the complete Prepare -> Finish -> Cleanup
// sequence with real hook scripts writing marker files at each stage.
func TestLifecycleFullSequence(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	markerDir := t.TempDir()

	// Prepare with after_create and before_run hooks.
	result, err := Prepare(context.Background(), PrepareParams{
		Root:          root,
		Identifier:    "LIFE-1",
		IssueID:       "lifecycle-id",
		Attempt:       2,
		AfterCreate:   `touch "$SORTIE_WORKSPACE/.after_create_marker"`,
		BeforeRun:     `touch "$SORTIE_WORKSPACE/.before_run_marker"`,
		HookTimeoutMS: 5000,
	})
	if err != nil {
		t.Fatalf("Prepare() error: %v", err)
	}
	if !result.CreatedNow {
		t.Errorf("Prepare().CreatedNow = false, want true")
	}
	assertFileExists(t, filepath.Join(result.Path, ".after_create_marker"))
	assertFileExists(t, filepath.Join(result.Path, ".before_run_marker"))

	// Finish with after_run hook.
	Finish(context.Background(), FinishParams{
		Path:          result.Path,
		Identifier:    "LIFE-1",
		IssueID:       "lifecycle-id",
		Attempt:       2,
		AfterRun:      `touch "$SORTIE_WORKSPACE/.after_run_marker"`,
		HookTimeoutMS: 5000,
	})
	assertFileExists(t, filepath.Join(result.Path, ".after_run_marker"))

	// Cleanup with before_remove hook writing outside workspace.
	beforeRemoveMarker := filepath.Join(markerDir, "before_remove_marker")
	err = Cleanup(context.Background(), CleanupParams{
		Root:          root,
		Identifier:    "LIFE-1",
		IssueID:       "lifecycle-id",
		Attempt:       2,
		BeforeRemove:  `touch "` + beforeRemoveMarker + `"`,
		HookTimeoutMS: 5000,
	})
	if err != nil {
		t.Fatalf("Cleanup() error: %v", err)
	}
	assertFileExists(t, beforeRemoveMarker)
	assertFileNotExists(t, result.Path)
}

// TestCleanupTerminal exercises the batch workspace removal function
// used during startup cleanup of terminal-state issues.
func TestCleanupTerminal(t *testing.T) {
	t.Parallel()

	t.Run("all workspaces removed no hook", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		mustEnsure(t, root, "T-1")
		mustEnsure(t, root, "T-2")

		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			Identifiers:   []string{"T-1", "T-2"},
			HookTimeoutMS: 5000,
		})
		if len(result.Errors) != 0 {
			t.Fatalf("CleanupTerminal() errors: %v", result.Errors)
		}
		if len(result.Removed) != 2 {
			t.Errorf("CleanupTerminal() removed %d, want 2", len(result.Removed))
		}
		assertFileNotExists(t, filepath.Join(root, "T-1"))
		assertFileNotExists(t, filepath.Join(root, "T-2"))
	})

	t.Run("missing workspace is idempotent", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			Identifiers:   []string{"NO-EXIST"},
			HookTimeoutMS: 5000,
		})
		if len(result.Errors) != 0 {
			t.Errorf("CleanupTerminal() errors: %v", result.Errors)
		}
		if len(result.Removed) != 1 || result.Removed[0] != "NO-EXIST" {
			t.Errorf("CleanupTerminal().Removed = %v, want [NO-EXIST]", result.Removed)
		}
	})

	t.Run("before_remove hook writes marker", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markerDir := t.TempDir()
		marker := filepath.Join(markerDir, "hook_ran")
		mustEnsure(t, root, "H-1")

		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			Identifiers:   []string{"H-1"},
			BeforeRemove:  `touch "` + marker + `"`,
			HookTimeoutMS: 5000,
		})
		if len(result.Errors) != 0 {
			t.Fatalf("CleanupTerminal() errors: %v", result.Errors)
		}
		assertFileExists(t, marker)
		assertFileNotExists(t, filepath.Join(root, "H-1"))
	})

	t.Run("empty identifier collected in errors", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			Identifiers:   []string{""},
			HookTimeoutMS: 5000,
		})
		if len(result.Errors) != 1 {
			t.Fatalf("CleanupTerminal() errors count = %d, want 1", len(result.Errors))
		}
		if _, ok := result.Errors[""]; !ok {
			t.Error("CleanupTerminal() expected error for empty identifier")
		}
		if _, ok := errors.AsType[*PathError](result.Errors[""]); !ok {
			t.Errorf("error type = %T, want *PathError", result.Errors[""])
		}
	})

	t.Run("mixed valid and invalid", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		mustEnsure(t, root, "OK-1")

		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			Identifiers:   []string{"OK-1", ""},
			HookTimeoutMS: 5000,
		})
		if len(result.Removed) != 1 || result.Removed[0] != "OK-1" {
			t.Errorf("Removed = %v, want [OK-1]", result.Removed)
		}
		if len(result.Errors) != 1 {
			t.Errorf("Errors count = %d, want 1", len(result.Errors))
		}
		assertFileNotExists(t, filepath.Join(root, "OK-1"))
	})

	t.Run("issue ID lookup from map", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markerDir := t.TempDir()
		envFile := filepath.Join(markerDir, "env.txt")
		mustEnsure(t, root, "MAP-1")

		script := `printf "%s" "$SORTIE_ISSUE_ID" > "` + envFile + `"`
		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:        root,
			Identifiers: []string{"MAP-1"},
			IssueIDsByIdentifier: map[string]string{
				"MAP-1": "tracker-id-42",
			},
			BeforeRemove:  script,
			HookTimeoutMS: 5000,
		})
		if len(result.Errors) != 0 {
			t.Fatalf("CleanupTerminal() errors: %v", result.Errors)
		}
		data, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if got := string(data); got != "tracker-id-42" {
			t.Errorf("SORTIE_ISSUE_ID = %q, want %q", got, "tracker-id-42")
		}
	})

	t.Run("issue ID fallback to identifier", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markerDir := t.TempDir()
		envFile := filepath.Join(markerDir, "env.txt")
		mustEnsure(t, root, "FALL-1")

		script := `printf "%s" "$SORTIE_ISSUE_ID" > "` + envFile + `"`
		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			Identifiers:   []string{"FALL-1"},
			BeforeRemove:  script,
			HookTimeoutMS: 5000,
		})
		if len(result.Errors) != 0 {
			t.Fatalf("CleanupTerminal() errors: %v", result.Errors)
		}
		data, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if got := string(data); got != "FALL-1" {
			t.Errorf("SORTIE_ISSUE_ID = %q, want %q (fallback to identifier)", got, "FALL-1")
		}
	})

	t.Run("empty identifiers list", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			Identifiers:   []string{},
			HookTimeoutMS: 5000,
		})
		if len(result.Removed) != 0 {
			t.Errorf("Removed = %v, want empty", result.Removed)
		}
		if len(result.Errors) != 0 {
			t.Errorf("Errors = %v, want empty", result.Errors)
		}
	})

	t.Run("nil identifiers list", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			HookTimeoutMS: 5000,
		})
		if len(result.Removed) != 0 {
			t.Errorf("Removed = %v, want empty", result.Removed)
		}
		if len(result.Errors) != 0 {
			t.Errorf("Errors = %v, want empty", result.Errors)
		}
	})

	t.Run("only terminal workspaces removed others preserved", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		mustEnsure(t, root, "ACTIVE-1")
		mustEnsure(t, root, "TERMINAL-1")
		mustEnsure(t, root, "TERMINAL-2")

		result := CleanupTerminal(context.Background(), CleanupTerminalParams{
			Root:          root,
			Identifiers:   []string{"TERMINAL-1", "TERMINAL-2"},
			HookTimeoutMS: 5000,
		})
		if len(result.Errors) != 0 {
			t.Fatalf("CleanupTerminal() errors: %v", result.Errors)
		}
		if len(result.Removed) != 2 {
			t.Errorf("CleanupTerminal() removed %d, want 2", len(result.Removed))
		}
		assertFileExists(t, filepath.Join(root, "ACTIVE-1"))
		assertFileNotExists(t, filepath.Join(root, "TERMINAL-1"))
		assertFileNotExists(t, filepath.Join(root, "TERMINAL-2"))
	})
}

// TestPrepare_PreRunFunc covers the PreRunFunc callback added to PrepareParams.
func TestPrepare_PreRunFunc(t *testing.T) {
	t.Parallel()

	t.Run("called with workspace path on new workspace", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		var capturedPath string

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PRE-1",
			IssueID:       "id-pre-1",
			Attempt:       0,
			HookTimeoutMS: 5000,
			PreRunFunc: func(wsPath string) {
				capturedPath = wsPath
			},
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}

		if capturedPath == "" {
			t.Fatal("PreRunFunc was not called")
		}
		if capturedPath != result.Path {
			t.Errorf("PreRunFunc path = %q, want %q", capturedPath, result.Path)
		}
	})

	t.Run("ordering: after after_create, before before_run", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()

		var afterCreateExistsAtPreRun bool
		var beforeRunExistsAtPreRun bool

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PRE-2",
			IssueID:       "id-pre-2",
			Attempt:       0,
			AfterCreate:   `touch "$SORTIE_WORKSPACE/.after_create_marker"`,
			BeforeRun:     `touch "$SORTIE_WORKSPACE/.before_run_marker"`,
			HookTimeoutMS: 5000,
			PreRunFunc: func(wsPath string) {
				_, err1 := os.Stat(filepath.Join(wsPath, ".after_create_marker"))
				afterCreateExistsAtPreRun = err1 == nil
				_, err2 := os.Stat(filepath.Join(wsPath, ".before_run_marker"))
				beforeRunExistsAtPreRun = err2 == nil
			},
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		if !result.CreatedNow {
			t.Fatal("expected workspace to be freshly created")
		}

		if !afterCreateExistsAtPreRun {
			t.Error("after_create marker not present when PreRunFunc ran, want present")
		}
		if beforeRunExistsAtPreRun {
			t.Error("before_run marker already present when PreRunFunc ran, want absent")
		}

		// Verify before_run ran after PreRunFunc.
		assertFileExists(t, filepath.Join(result.Path, ".before_run_marker"))
	})

	t.Run("called even when workspace already exists", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		// First call creates the workspace.
		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PRE-3",
			IssueID:       "id-pre-3",
			HookTimeoutMS: 5000,
		})
		if err != nil {
			t.Fatalf("first Prepare() error: %v", err)
		}

		var callCount int
		// Second call: workspace exists, after_create is skipped.
		_, err = Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PRE-3",
			IssueID:       "id-pre-3",
			HookTimeoutMS: 5000,
			PreRunFunc: func(_ string) {
				callCount++
			},
		})
		if err != nil {
			t.Fatalf("second Prepare() error: %v", err)
		}

		if callCount != 1 {
			t.Errorf("PreRunFunc call count = %d, want 1 on re-prepare", callCount)
		}
	})

	t.Run("nil PreRunFunc is no-op", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		// Must not panic with nil PreRunFunc.
		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "PRE-4",
			IssueID:       "id-pre-4",
			HookTimeoutMS: 5000,
			PreRunFunc:    nil,
		})
		if err != nil {
			t.Fatalf("Prepare() with nil PreRunFunc error: %v", err)
		}
	})
}

// TestPrepare_HookOutputLogging covers the hook_output attribute added to
// the after_create failure WARN record.
func TestPrepare_HookOutputLogging(t *testing.T) {
	t.Parallel()

	t.Run("failing hook logs hook_output with stdout and stderr", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKLOG-1",
			IssueID:       "id-hooklog-1",
			Attempt:       1,
			AfterCreate:   `echo "this is stdout"; echo "this is stderr" >&2; exit 1`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		_ = requireHookError(t, err)

		out := buf.String()
		before, _, found := strings.Cut(out, "hook_output=")
		if !found {
			t.Fatalf("log output = %q, want it to contain hook_output=", out)
		}
		if !strings.Contains(out, "this is stdout") {
			t.Errorf("log output = %q, want it to contain %q", out, "this is stdout")
		}
		if !strings.Contains(out, "this is stderr") {
			t.Errorf("log output = %q, want it to contain %q", out, "this is stderr")
		}
		// The diagnostic text must be attached under hook_output, never
		// under the preceding error attribute.
		if strings.Contains(before, "this is stdout") || strings.Contains(before, "this is stderr") {
			t.Errorf("hook diagnostic text found before hook_output= (leaked into error attribute): %q", before)
		}
	})

	t.Run("failing hook logs hook_output at warn level without debug", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		logger := captureLoggerAt(&buf, slog.LevelWarn)

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKLOG-2",
			IssueID:       "id-hooklog-2",
			Attempt:       1,
			AfterCreate:   `echo "this is stdout"; echo "this is stderr" >&2; exit 1`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		_ = requireHookError(t, err)

		out := buf.String()
		if !strings.Contains(out, "hook_output=") {
			t.Errorf("log output at LevelWarn = %q, want it to contain hook_output=", out)
		}
		if !strings.Contains(out, "this is stdout") {
			t.Errorf("log output at LevelWarn = %q, want it to contain %q", out, "this is stdout")
		}
	})

	t.Run("failure record inherits issue scoping from provided logger", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		// Mimics the orchestrator's logging.WithIssue-scoped logger, which
		// internal/workspace cannot construct itself (no internal/logging
		// import). The caller-provided logger already carries these fields.
		logger := captureLogger(&buf).With(
			slog.String("issue_id", "id-hooklog-3"),
			slog.String("issue_identifier", "HOOKLOG-3"),
		)

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKLOG-3",
			IssueID:       "id-hooklog-3",
			Attempt:       1,
			AfterCreate:   "exit 1",
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		_ = requireHookError(t, err)

		out := buf.String()
		if !strings.Contains(out, "issue_id=id-hooklog-3") {
			t.Errorf("log output = %q, want it to contain %q", out, "issue_id=id-hooklog-3")
		}
		if !strings.Contains(out, "issue_identifier=HOOKLOG-3") {
			t.Errorf("log output = %q, want it to contain %q", out, "issue_identifier=HOOKLOG-3")
		}
	})

	t.Run("failing hook with no output omits hook_output", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKLOG-4",
			IssueID:       "id-hooklog-4",
			Attempt:       1,
			AfterCreate:   "exit 1",
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		_ = requireHookError(t, err)

		if out := buf.String(); strings.Contains(out, "hook_output=") {
			t.Errorf("log output = %q, want no hook_output attribute for a silent failing hook", out)
		}
	})

	t.Run("failing before_run hook logs hook_output", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKLOG-5",
			IssueID:       "id-hooklog-5",
			Attempt:       1,
			BeforeRun:     `echo "before_run stdout"; exit 1`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		_ = requireHookError(t, err)

		out := buf.String()
		if !strings.Contains(out, "hook_output=") {
			t.Errorf("log output = %q, want it to contain hook_output=", out)
		}
		if !strings.Contains(out, "before_run stdout") {
			t.Errorf("log output = %q, want it to contain %q", out, "before_run stdout")
		}
	})
}

// TestPrepare_HookCompletedLogging covers the "hook completed" DEBUG
// record emitted on hook success.
func TestPrepare_HookCompletedLogging(t *testing.T) {
	t.Parallel()

	t.Run("succeeding hook logs hook completed at debug", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKDONE-1",
			IssueID:       "id-hookdone-1",
			Attempt:       1,
			AfterCreate:   `echo "created ok"`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}

		out := buf.String()
		if !strings.Contains(out, "hook completed") {
			t.Errorf("log output = %q, want it to contain the %q message", out, "hook completed")
		}
		if !strings.Contains(out, "hook=after_create") {
			t.Errorf("log output = %q, want it to contain %q", out, "hook=after_create")
		}
		if !strings.Contains(out, "hook_output=") || !strings.Contains(out, "created ok") {
			t.Errorf("log output = %q, want hook_output to contain %q", out, "created ok")
		}
	})

	t.Run("succeeding hook silent above debug", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		logger := captureLoggerAt(&buf, slog.LevelInfo)

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKDONE-2",
			IssueID:       "id-hookdone-2",
			Attempt:       1,
			AfterCreate:   `echo "created ok"`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}

		if out := buf.String(); strings.Contains(out, "hook completed") {
			t.Errorf("log output at LevelInfo = %q, want no %q record", out, "hook completed")
		}
	})

	t.Run("silent succeeding hook produces no hook completed record", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		_, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKDONE-3",
			IssueID:       "id-hookdone-3",
			Attempt:       1,
			AfterCreate:   "true",
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}

		if out := buf.String(); strings.Contains(out, "hook completed") {
			t.Errorf("log output for a silent hook = %q, want no %q record", out, "hook completed")
		}
	})

	t.Run("succeeding before_run hook logs hook completed with workspace", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		var buf bytes.Buffer
		logger := captureLogger(&buf)

		result, err := Prepare(context.Background(), PrepareParams{
			Root:          root,
			Identifier:    "HOOKDONE-4",
			IssueID:       "id-hookdone-4",
			Attempt:       1,
			BeforeRun:     `echo "before_run stdout"`,
			HookTimeoutMS: 5000,
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}

		out := buf.String()
		if !strings.Contains(out, "hook completed") {
			t.Errorf("log output = %q, want it to contain the %q message", out, "hook completed")
		}
		if !strings.Contains(out, "hook=before_run") {
			t.Errorf("log output = %q, want it to contain %q", out, "hook=before_run")
		}
		if !strings.Contains(out, "workspace=") || !strings.Contains(out, result.Path) {
			t.Errorf("log output = %q, want it to contain workspace=%q", out, result.Path)
		}
		if !strings.Contains(out, "hook_output=") || !strings.Contains(out, "before_run stdout") {
			t.Errorf("log output = %q, want hook_output to contain %q", out, "before_run stdout")
		}
	})
}

func TestHookEnv_RuleName(t *testing.T) {
	t.Parallel()

	t.Run("with rule name", func(t *testing.T) {
		t.Parallel()

		env := HookEnv("id-1", "PROJ-1", "/ws", 1, "", "implement")
		if got := env["SORTIE_RULE_NAME"]; got != "implement" {
			t.Errorf("SORTIE_RULE_NAME = %q, want %q", got, "implement")
		}
		if _, ok := env["SORTIE_SSH_HOST"]; ok {
			t.Error("SORTIE_SSH_HOST present with empty host, want absent")
		}
		if len(env) != 5 {
			t.Errorf("env has %d keys, want 5", len(env))
		}
	})

	t.Run("with ssh host and rule name", func(t *testing.T) {
		t.Parallel()

		env := HookEnv("id-1", "PROJ-1", "/ws", 1, "worker-host", "default")
		if got := env["SORTIE_SSH_HOST"]; got != "worker-host" {
			t.Errorf("SORTIE_SSH_HOST = %q, want %q", got, "worker-host")
		}
		if got := env["SORTIE_RULE_NAME"]; got != "default" {
			t.Errorf("SORTIE_RULE_NAME = %q, want %q", got, "default")
		}
		if len(env) != 6 {
			t.Errorf("env has %d keys, want 6", len(env))
		}
	})

	t.Run("empty rule name omitted", func(t *testing.T) {
		t.Parallel()

		env := HookEnv("id-1", "PROJ-1", "/ws", 1, "worker-host", "")
		if _, ok := env["SORTIE_RULE_NAME"]; ok {
			t.Error("SORTIE_RULE_NAME present with empty rule name, want absent")
		}
		if len(env) != 5 {
			t.Errorf("env has %d keys, want 5", len(env))
		}
	})

	t.Run("no rule name arg", func(t *testing.T) {
		t.Parallel()

		for _, env := range []map[string]string{
			HookEnv("id-1", "PROJ-1", "/ws", 1),
			HookEnv("id-1", "PROJ-1", "/ws", 1, "worker-host"),
		} {
			if _, ok := env["SORTIE_RULE_NAME"]; ok {
				t.Error("SORTIE_RULE_NAME present without rule name arg, want absent")
			}
		}
	})
}

// ruleNameProbe returns a hook script that records whether
// SORTIE_RULE_NAME is set and, when set, its value, into out.
func ruleNameProbe(out string) string {
	return `if [ -n "${SORTIE_RULE_NAME+x}" ]; then printf "set:%s" "$SORTIE_RULE_NAME" > "` + out + `"; else printf "unset" > "` + out + `"; fi`
}

func assertRuleNameProbe(t *testing.T, out, ruleName string) {
	t.Helper()
	want := "unset"
	if ruleName != "" {
		want = "set:" + ruleName
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", out, err)
	}
	if string(data) != want {
		t.Errorf("hook saw SORTIE_RULE_NAME %q, want %q", data, want)
	}
}

func TestLifecycleHooks_RuleName(t *testing.T) {
	t.Parallel()

	for _, ruleName := range []string{"implement", "default", ""} {
		t.Run("rule="+ruleName, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			outs := t.TempDir()
			created := filepath.Join(outs, "after_create.txt")
			before := filepath.Join(outs, "before_run.txt")
			after := filepath.Join(outs, "after_run.txt")
			remove := filepath.Join(outs, "before_remove.txt")
			removeByPath := filepath.Join(outs, "before_remove_by_path.txt")

			result, err := Prepare(context.Background(), PrepareParams{
				Root:          root,
				Identifier:    "RULE-1",
				IssueID:       "id-rule-1",
				Attempt:       1,
				AfterCreate:   ruleNameProbe(created),
				BeforeRun:     ruleNameProbe(before),
				HookTimeoutMS: 5000,
				RuleName:      ruleName,
			})
			if err != nil {
				t.Fatalf("Prepare() error: %v", err)
			}
			assertRuleNameProbe(t, created, ruleName)
			assertRuleNameProbe(t, before, ruleName)

			Finish(context.Background(), FinishParams{
				Path:          result.Path,
				Identifier:    "RULE-1",
				IssueID:       "id-rule-1",
				Attempt:       1,
				AfterRun:      ruleNameProbe(after),
				HookTimeoutMS: 5000,
				RuleName:      ruleName,
			})
			assertRuleNameProbe(t, after, ruleName)

			if err := CleanupByPath(context.Background(), CleanupByPathParams{
				Path:          result.Path,
				Identifier:    "RULE-1",
				IssueID:       "id-rule-1",
				Attempt:       1,
				BeforeRemove:  ruleNameProbe(removeByPath),
				HookTimeoutMS: 5000,
				RuleName:      ruleName,
			}); err != nil {
				t.Fatalf("CleanupByPath() error: %v", err)
			}
			assertRuleNameProbe(t, removeByPath, ruleName)

			if _, err := Prepare(context.Background(), PrepareParams{
				Root:          root,
				Identifier:    "RULE-1",
				IssueID:       "id-rule-1",
				HookTimeoutMS: 5000,
			}); err != nil {
				t.Fatalf("Prepare() error: %v", err)
			}
			if err := Cleanup(context.Background(), CleanupParams{
				Root:          root,
				Identifier:    "RULE-1",
				IssueID:       "id-rule-1",
				Attempt:       1,
				BeforeRemove:  ruleNameProbe(remove),
				HookTimeoutMS: 5000,
				RuleName:      ruleName,
			}); err != nil {
				t.Fatalf("Cleanup() error: %v", err)
			}
			assertRuleNameProbe(t, remove, ruleName)
		})
	}
}

func TestHookEnv_TargetBranch(t *testing.T) {
	t.Parallel()

	env := HookEnv("id-1", "PROJ-1", "/ws", 1, "", "", "epic/PROJ-1")
	if got := env["SORTIE_TARGET_BRANCH"]; got != "epic/PROJ-1" {
		t.Errorf("SORTIE_TARGET_BRANCH = %q, want epic/PROJ-1", got)
	}

	// A present-but-empty third argument still sets the key, so the
	// parent environment's value cannot override the resolved target.
	env = HookEnv("id-1", "PROJ-1", "/ws", 1, "", "", "")
	if got, ok := env["SORTIE_TARGET_BRANCH"]; !ok || got != "" {
		t.Errorf("SORTIE_TARGET_BRANCH = (%q, %v), want present and empty", got, ok)
	}

	// Without the third argument the key stays absent (legacy calls).
	env = HookEnv("id-1", "PROJ-1", "/ws", 1, "", "implement")
	if _, ok := env["SORTIE_TARGET_BRANCH"]; ok {
		t.Error("SORTIE_TARGET_BRANCH present without target arg, want absent")
	}
}

func TestPrepare_TargetBranchRecord(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("record written and matching target accepted", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		params := PrepareParams{
			Root: root, Identifier: "TB-1", IssueID: "id-tb-1", Attempt: 1,
			AfterCreate:   "mkdir -p src && echo x > src/file.go",
			HookTimeoutMS: 5000, TargetBranch: "epic/TB-1", EnforceTargetBranch: true, ConfiguredBaseBranch: "main",
		}
		if _, err := Prepare(ctx, params); err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		wsPath, err := ComputePath(root, "TB-1")
		if err != nil {
			t.Fatal(err)
		}
		if got := TargetBranchRecord(wsPath.Path); got != "epic/TB-1" {
			t.Errorf("record = %q, want epic/TB-1", got)
		}
		if _, err := Prepare(ctx, params); err != nil {
			t.Fatalf("matching Prepare() error: %v", err)
		}
	})

	t.Run("changed target fails before hooks and leaves files unchanged", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		params := PrepareParams{
			Root: root, Identifier: "TB-2", IssueID: "id-tb-2", Attempt: 1,
			AfterCreate:   "mkdir -p src && echo original > src/file.go",
			HookTimeoutMS: 5000, TargetBranch: "epic/TB-2", EnforceTargetBranch: true, ConfiguredBaseBranch: "main",
		}
		result, err := Prepare(ctx, params)
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		before, err := os.ReadFile(filepath.Join(result.Path, "src", "file.go"))
		if err != nil {
			t.Fatal(err)
		}
		changed := params
		changed.Attempt = 2
		changed.TargetBranch = "epic/other"
		changed.BeforeRun = "touch before_run_ran"
		if _, err := Prepare(ctx, changed); err == nil {
			t.Fatal("Prepare() with changed target error = nil, want mismatch")
		}
		assertFileNotExists(t, filepath.Join(result.Path, "before_run_ran"))
		after, err := os.ReadFile(filepath.Join(result.Path, "src", "file.go"))
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Errorf("file changed: %q -> %q", before, after)
		}
		if got := TargetBranchRecord(result.Path); got != "epic/TB-2" {
			t.Errorf("record = %q, want unchanged epic/TB-2", got)
		}
	})

	t.Run("no record and target differs from configured is refused", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		// Populate a workspace with no target record (legacy shape).
		first := PrepareParams{
			Root: root, Identifier: "TB-3", IssueID: "id-tb-3", Attempt: 1,
			AfterCreate: "mkdir -p src && echo x > src/file.go", HookTimeoutMS: 5000,
		}
		result, err := Prepare(ctx, first)
		if err != nil {
			t.Fatalf("Prepare() error: %v", err)
		}
		if TargetBranchRecord(result.Path) != "" {
			t.Fatalf("record = %q, want none", TargetBranchRecord(result.Path))
		}
		second := first
		second.TargetBranch = "epic/TB-3"
		second.EnforceTargetBranch = true
		second.ConfiguredBaseBranch = "main"
		if _, err := Prepare(ctx, second); err == nil {
			t.Fatal("Prepare() on unrecorded populated workspace error = nil, want refusal")
		}
		// The configured target itself is accepted and backfilled.
		second.TargetBranch = "main"
		if _, err := Prepare(ctx, second); err != nil {
			t.Fatalf("Prepare() with configured target error: %v", err)
		}
		if got := TargetBranchRecord(result.Path); got != "main" {
			t.Errorf("record after backfill = %q, want main", got)
		}
	})
}

func TestPrepare_TargetBranchEnvOverridesParent(t *testing.T) {
	t.Setenv("SORTIE_TARGET_BRANCH", "parent/main")
	root := t.TempDir()
	out := filepath.Join(root, "seen.txt")
	// The probe writes outside the workspace via an absolute path in
	// the script; the hook runs with the workspace as cwd.
	if _, err := Prepare(context.Background(), PrepareParams{
		Root: root, Identifier: "TB-4", IssueID: "id-tb-4", Attempt: 1,
		AfterCreate:          "mkdir src",
		BeforeRun:            `printf "%s" "$SORTIE_TARGET_BRANCH" > "` + out + `"`,
		HookTimeoutMS:        5000,
		TargetBranch:         "epic/TB-4",
		EnforceTargetBranch:  true,
		ConfiguredBaseBranch: "main",
	}); err != nil {
		t.Fatalf("Prepare() error: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "epic/TB-4" {
		t.Errorf("hook saw SORTIE_TARGET_BRANCH %q, want epic/TB-4 (parent must not override)", data)
	}
}

func TestPrepare_TargetBranchRecordWriteFailureStopsBeforeBeforeRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pathResult, err := ComputePath(root, "TB-5")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pathResult.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	// A regular file where the .sortie directory belongs makes the
	// target record unwritable. The populated src/ tree keeps Prepare
	// from clearing the workspace as incomplete.
	if err := os.WriteFile(filepath.Join(pathResult.Path, ".sortie"), []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pathResult.Path, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pathResult.Path, "src", "file.go"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Prepare(context.Background(), PrepareParams{
		Root: root, Identifier: "TB-5", IssueID: "id-tb-5", Attempt: 1,
		AfterCreate:          "mkdir -p src && echo x > src/file.go",
		BeforeRun:            "touch before_run_ran",
		HookTimeoutMS:        5000,
		TargetBranch:         "epic/TB-5",
		EnforceTargetBranch:  true,
		ConfiguredBaseBranch: "main",
	})
	if err == nil {
		t.Fatal("Prepare() error = nil, want the record write failure to stop preparation")
	}
	assertFileNotExists(t, filepath.Join(pathResult.Path, "before_run_ran"))
}

func TestCleanupByPath_ValidatesRecordedTargetBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		record string
		want   string
	}{
		{name: "valid record exported", record: "epic/OK-1", want: "epic/OK-1"},
		{name: "invalid record not exported", record: "epic/x;rm -rf /", want: ""},
		{name: "shell substitution not exported", record: "$(touch /tmp/pwned)", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ws := t.TempDir()
			sortieDir := filepath.Join(ws, ".sortie")
			if err := os.MkdirAll(sortieDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sortieDir, targetBranchMarker), []byte(tc.record), 0o600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(t.TempDir(), "seen.txt")
			err := CleanupByPath(context.Background(), CleanupByPathParams{
				Path:          ws,
				Identifier:    "TB-6",
				IssueID:       "id-tb-6",
				Attempt:       1,
				BeforeRemove:  `printf "%s" "$SORTIE_TARGET_BRANCH" > "` + out + `"`,
				HookTimeoutMS: 5000,
			})
			if err != nil {
				t.Fatalf("CleanupByPath() error: %v", err)
			}
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.want {
				t.Errorf("hook saw SORTIE_TARGET_BRANCH %q, want %q", data, tc.want)
			}
		})
	}
}
