package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
)

func TestBuildSessionToolRegistry_AskOperator(t *testing.T) {
	t.Parallel()

	enabled := config.QuestionsConfig{Enabled: true, TimeoutMS: 5000, NeedsInputLabel: "needs-input"}
	tests := []struct {
		name    string
		kind    string
		enabled bool
		want    bool
	}{
		{name: "claude-code", kind: "claude-code", enabled: true, want: true},
		{name: "agent client protocol", kind: "agent-client-protocol", enabled: true, want: true},
		{name: "codex", kind: "codex", enabled: true, want: false},
		{name: "empty kind", kind: "", enabled: true, want: false},
		{name: "disabled", kind: "claude-code", enabled: false, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()
			dbPath := filepath.Join(tmpDir, "test.db")
			seedDB(t, dbPath)
			questions := enabled
			if !tt.enabled {
				questions.Enabled = false
			}
			result, err := BuildSessionToolRegistry(context.Background(), slog.New(slog.DiscardHandler), SessionToolParams{
				DBPath:     dbPath,
				IssueID:    "issue-1",
				DispatchID: "dispatch-1",
				AgentKind:  tt.kind,
				Questions:  questions,
			})
			if err != nil {
				t.Fatalf("BuildSessionToolRegistry: %v", err)
			}
			t.Cleanup(func() { closeResult(t, result) })
			_, got := result.Registry.Get("ask_operator")
			if got != tt.want {
				t.Fatalf("ask_operator registered = %v, want %v", got, tt.want)
			}
		})
	}
}
