package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/grantauth"
	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/storage"
)

func TestBudgetGrantAuth(t *testing.T) {
	t.Parallel()

	const secret = "correct-horse"
	sum := sha256.Sum256([]byte(secret))
	auth := grantauth.Config{Tokens: []grantauth.Token{{ID: "alice", Hash: sum}}}
	var got orchestrator.GrantRequest
	logger := slog.New(slog.DiscardHandler)
	body := []byte(`{"issue":"MT-1","sessions":2,"reason":"one more pass","approved_by":"alice"}`)

	newSrv := func(cfg grantauth.Config) *httptest.Server {
		t.Helper()
		srv := New(Params{
			SnapshotFn: func() orchestrator.RuntimeSnapshotResult { return orchestrator.RuntimeSnapshotResult{} },
			RefreshFn:  func() bool { return true },
			Logger:     logger,
			GrantAuth:  cfg,
			GrantFn: func(_ context.Context, req orchestrator.GrantRequest) orchestrator.GrantResult {
				got = req
				return orchestrator.GrantResult{Status: orchestrator.GrantRecorded, Grant: storage.BudgetGrant{
					ID: 4, IssueID: "ISS-1", Identifier: req.Issue, Kind: req.Kind, Amount: req.Amount,
					Reason: req.Reason, ApprovedBy: req.ApprovedBy, GrantedBy: req.Actor, Source: req.Source, CreatedAt: time.Now().UTC(),
				}}
			},
			ListGrantsFn: func(context.Context, string) ([]storage.BudgetGrant, error) {
				return []storage.BudgetGrant{}, nil
			},
		})
		ts := httptest.NewServer(srv.Mux())
		t.Cleanup(ts.Close)
		return ts
	}

	post := func(ts *httptest.Server, header string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/budget-grants", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		defer resp.Body.Close() //nolint:errcheck // best-effort close
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	if status, raw := post(newSrv(grantauth.Config{}), "Bearer "+secret); status != http.StatusForbidden || !bytes.Contains([]byte(raw), []byte("grants_disabled")) {
		t.Errorf("unconfigured = %d %s, want 403 grants_disabled", status, raw)
	}
	enabled := newSrv(auth)
	if status, raw := post(enabled, ""); status != http.StatusUnauthorized || !bytes.Contains([]byte(raw), []byte("bearer_required")) {
		t.Errorf("missing bearer = %d %s, want 401 bearer_required", status, raw)
	}
	if status, raw := post(enabled, "Bearer wrong"); status != http.StatusUnauthorized || !bytes.Contains([]byte(raw), []byte("bearer_rejected")) {
		t.Errorf("wrong bearer = %d %s, want 401 bearer_rejected", status, raw)
	}
	if status, raw := post(enabled, "Bearer "+secret); status != http.StatusCreated {
		t.Fatalf("right bearer = %d %s, want 201", status, raw)
	}
	if got.Actor != "alice" || got.Amount != 2 || got.Kind != storage.BudgetGrantSessions || got.Reason != "one more pass" || got.ApprovedBy != "alice" {
		t.Errorf("grant request = %+v, want actor alice, 2 sessions, the reason", got)
	}
	if bytes.Contains([]byte(got.Actor+got.Reason), []byte(secret)) {
		t.Error("the recorded grant contains the token")
	}
}

func TestBudgetGrantRejectsNonLoopback(t *testing.T) {
	t.Parallel()

	const secret = "correct-horse"
	sum := sha256.Sum256([]byte(secret))
	called := false
	srv := New(Params{
		SnapshotFn: func() orchestrator.RuntimeSnapshotResult { return orchestrator.RuntimeSnapshotResult{} },
		RefreshFn:  func() bool { return true },
		Logger:     slog.New(slog.DiscardHandler),
		GrantAuth:  grantauth.Config{Tokens: []grantauth.Token{{ID: "supervisor", Hash: sum}}},
		GrantFn: func(context.Context, orchestrator.GrantRequest) orchestrator.GrantResult {
			called = true
			return orchestrator.GrantResult{Status: orchestrator.GrantRecorded}
		},
		RevokeGrantFn: func(context.Context, orchestrator.RevokeRequest) orchestrator.GrantResult {
			called = true
			return orchestrator.GrantResult{Status: orchestrator.GrantRecorded}
		},
	})
	body := []byte(`{"issue":"MT-1","sessions":2,"reason":"one more pass","approved_by":"alice"}`)
	for _, tc := range []struct {
		name   string
		method string
		path   string
		remote string
	}{
		{name: "post from a public address", method: http.MethodPost, path: "/api/v1/budget-grants", remote: "203.0.113.4:1234"},
		{name: "delete from a public address", method: http.MethodDelete, path: "/api/v1/budget-grants/4", remote: "198.51.100.8:9"},
		{name: "post from the wildcard bind address", method: http.MethodPost, path: "/api/v1/budget-grants", remote: "0.0.0.0:1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(body))
			req.RemoteAddr = tc.remote
			req.Header.Set("Authorization", "Bearer "+secret)
			rec := httptest.NewRecorder()
			srv.Mux().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte("grants_not_loopback")) {
				t.Fatalf("status = %d body %s, want 403 grants_not_loopback", rec.Code, rec.Body.String())
			}
			if called {
				t.Fatal("the grant function ran for a non-loopback request")
			}
		})
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/budget-grants", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+secret)
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden && bytes.Contains(rec.Body.Bytes(), []byte("grants_not_loopback")) {
		t.Fatalf("loopback was refused: %d %s", rec.Code, rec.Body.String())
	}
}
