package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/grantauth"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/server"
	"github.com/sortie-ai/sortie/internal/storage"
)

func TestGrantCLI(t *testing.T) {
	t.Parallel()

	const secret = "cli-token-value"
	sum := sha256.Sum256([]byte(secret))
	var got orchestrator.GrantRequest
	srv := server.New(server.Params{
		SnapshotFn: func() orchestrator.RuntimeSnapshotResult { return orchestrator.RuntimeSnapshotResult{} },
		RefreshFn:  func() bool { return true },
		Logger:     slog.New(slog.DiscardHandler),
		GrantAuth:  grantauth.Config{Tokens: []grantauth.Token{{ID: "alice", Hash: sum}}},
		GrantFn: func(_ context.Context, req orchestrator.GrantRequest) orchestrator.GrantResult {
			got = req
			return orchestrator.GrantResult{Status: orchestrator.GrantRecorded, Grant: storage.BudgetGrant{
				ID: 7, IssueID: "ISS-1", Identifier: req.Issue, Kind: req.Kind, Amount: req.Amount,
				Reason: req.Reason, ApprovedBy: req.ApprovedBy, GrantedBy: "alice", Source: req.Source, CreatedAt: time.Now().UTC(),
			}}
		},
		ListGrantsFn: func(_ context.Context, issue string) ([]storage.BudgetGrant, error) {
			return []storage.BudgetGrant{{
				ID: 7, IssueID: "ISS-1", Identifier: issue, Kind: storage.BudgetGrantSessions,
				Amount: 2, Reason: "one more pass", ApprovedBy: "alice", GrantedBy: "supervisor", Source: storage.BudgetGrantSourceCLI,
				CreatedAt: time.Now().UTC(),
			}}, nil
		},
		RevokeGrantFn: func(_ context.Context, req orchestrator.RevokeRequest) orchestrator.GrantResult {
			if req.Reason == "" {
				return orchestrator.GrantResult{Status: orchestrator.GrantRejected, Code: "reason_required", Message: "a reason is required"}
			}
			at := time.Now().UTC()
			return orchestrator.GrantResult{Status: orchestrator.GrantRecorded, Grant: storage.BudgetGrant{
				ID: req.ID, IssueID: "ISS-1", Identifier: "MT-1", Kind: storage.BudgetGrantSessions,
				Amount: 2, Reason: "one more pass", ApprovedBy: "alice", GrantedBy: "supervisor", RevokedBy: "supervisor", RevokeReason: req.Reason, RevokeApprovedBy: req.ApprovedBy, RevokedAt: &at,
				CreatedAt: time.Now().UTC(),
			}}
		},
	})
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)

	t.Run("empty reason is refused before a request", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"grant", "add", "--base-url", ts.URL, "--issue", "MT-1", "--sessions", "2", "--reason", "   ", "--approved-by", "alice"}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit = %d, want 1; stderr %s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "reason") {
			t.Errorf("stderr = %q, want it to name the reason", stderr.String())
		}
		if strings.Contains(stdout.String()+stderr.String(), secret) {
			t.Error("the refusal printed the token")
		}
	})

	t.Run("add list and revoke", func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(tokenPath, []byte(secret+"\n"), 0o600); err != nil {
			t.Fatalf("write token file: %v", err)
		}
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"grant", "add", "--base-url", ts.URL, "--token-file", tokenPath, "--issue", "MT-1", "--sessions", "2", "--reason", "one more pass", "--approved-by", "alice"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("add exit = %d, want 0; stderr %s", code, stderr.String())
		}
		if got.Actor != "alice" || got.Source != storage.BudgetGrantSourceCLI || got.Amount != 2 || got.ApprovedBy != "alice" {
			t.Errorf("request = %+v, want cli source, actor alice, amount 2", got)
		}
		if strings.Contains(stdout.String()+stderr.String(), secret) {
			t.Error("add printed the token")
		}

		stdout.Reset()
		stderr.Reset()
		code = run(context.Background(), []string{"grant", "list", "--base-url", ts.URL, "--issue", "MT-1"}, &stdout, &stderr)
		if code != 0 || !strings.Contains(stdout.String(), "one more pass") {
			t.Fatalf("list exit = %d stdout %s stderr %s", code, stdout.String(), stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = run(context.Background(), []string{"grant", "revoke", "--base-url", ts.URL, "--token-file", tokenPath, "7", "--reason", "landed", "--approved-by", "alice"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("revoke exit = %d, want 0; stderr %s", code, stderr.String())
		}
	})
}
