package orchestrator

import (
	"strings"
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/scm/github"
)

func TestGitHubAdapterListsChangedFiles(t *testing.T) {
	t.Parallel()
	var _ PRChangedFilesReader = (*github.GitHubSCMAdapter)(nil)
}

func TestBuildAutoMergeReactionConfig_DiffGates(t *testing.T) {
	t.Parallel()

	got, err := BuildAutoMergeReactionConfig(config.ReactionConfig{Extra: map[string]any{
		"require_approval_for_paths": []any{".github/**", "internal/storage/sqlite/sql/**"},
		"block_paths":                []any{"secrets/**"},
		"max_changed_lines":          float64(800),
		"max_changed_files":          40,
	}})
	if err != nil {
		t.Fatalf("BuildAutoMergeReactionConfig: %v", err)
	}
	if len(got.RequireApprovalForPaths) != 2 || got.RequireApprovalForPaths[0] != ".github/**" {
		t.Errorf("RequireApprovalForPaths = %v", got.RequireApprovalForPaths)
	}
	if len(got.BlockPaths) != 1 || got.BlockPaths[0] != "secrets/**" {
		t.Errorf("BlockPaths = %v", got.BlockPaths)
	}
	if got.MaxChangedLines != 800 || got.MaxChangedFiles != 40 {
		t.Errorf("limits = %d files, %d lines", got.MaxChangedFiles, got.MaxChangedLines)
	}

	plain, err := BuildAutoMergeReactionConfig(config.ReactionConfig{})
	if err != nil {
		t.Fatalf("BuildAutoMergeReactionConfig with no gates: %v", err)
	}
	if plain.diffGatesConfigured() || plain.MaxChangedLines != 0 || plain.MaxChangedFiles != 0 || plain.BlockPaths != nil {
		t.Errorf("omitted gates = %+v, want them off", plain)
	}

	zero, err := BuildAutoMergeReactionConfig(config.ReactionConfig{Extra: map[string]any{
		"max_changed_lines": 0,
		"max_changed_files": 0,
	}})
	if err != nil {
		t.Fatalf("BuildAutoMergeReactionConfig zeros: %v", err)
	}
	if zero.diffGatesConfigured() {
		t.Error("zero limits configured a gate, want them disabled")
	}
}

func TestBuildAutoMergeReactionConfig_DiffGateErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		extra map[string]any
		want  string
	}{
		{name: "negative lines", extra: map[string]any{"max_changed_lines": -1}, want: "reactions.auto_merge.max_changed_lines: must be >= 0"},
		{name: "negative files", extra: map[string]any{"max_changed_files": -5}, want: "reactions.auto_merge.max_changed_files: must be >= 0"},
		{name: "fractional lines", extra: map[string]any{"max_changed_lines": 1.5}, want: "reactions.auto_merge.max_changed_lines:"},
		{name: "lines not a number", extra: map[string]any{"max_changed_files": "many"}, want: "reactions.auto_merge.max_changed_files:"},
		{name: "paths not a list", extra: map[string]any{"block_paths": "secrets/**"}, want: "reactions.auto_merge.block_paths: expected a list"},
		{name: "path element not a string", extra: map[string]any{"require_approval_for_paths": []any{1}}, want: "reactions.auto_merge.require_approval_for_paths[0]:"},
		{name: "absolute glob", extra: map[string]any{"block_paths": []any{"/etc/passwd"}}, want: "reactions.auto_merge.block_paths[0]:"},
		{name: "parent glob", extra: map[string]any{"block_paths": []any{"../secret"}}, want: "reactions.auto_merge.block_paths[0]:"},
		{name: "empty glob", extra: map[string]any{"require_approval_for_paths": []any{"  "}}, want: "reactions.auto_merge.require_approval_for_paths[0]:"},
		{name: "star star not a segment", extra: map[string]any{"block_paths": []any{"foo/**bar"}}, want: "reactions.auto_merge.block_paths[0]:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := BuildAutoMergeReactionConfig(config.ReactionConfig{Extra: tt.extra})
			if err == nil {
				t.Fatal("error = nil, want a config error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestValidateReactionConfigs_DiffGateFieldPath(t *testing.T) {
	t.Parallel()

	diags := ValidateReactionConfigs(config.ServiceConfig{
		Reactions: map[string]config.ReactionConfig{
			"auto_merge": {Provider: "github", Extra: map[string]any{"block_paths": []any{"../secret"}}},
		},
	})
	if len(diags) != 1 || diags[0].Check != "reactions.auto_merge" {
		t.Fatalf("diags = %+v, want one reactions.auto_merge error", diags)
	}
	if !strings.Contains(diags[0].Message, "reactions.auto_merge.block_paths[0]") {
		t.Errorf("Message = %q, want the field path", diags[0].Message)
	}
}

func TestJudgeAutoMergeDiffGates(t *testing.T) {
	t.Parallel()

	files := []domain.PRChangedFile{
		{Path: "src/main.go", Additions: 10, Deletions: 2, ChangeType: "modified"},
		{Path: ".github/workflows/ci.yml", Additions: 4, Deletions: 0, ChangeType: "added"},
		{Path: "src/renamed.go", PreviousPath: "secrets/token", Additions: 1, Deletions: 1, ChangeType: "renamed"},
	}
	cfg := AutoMergeReactionConfig{
		RequireApprovalForPaths: []string{".github/**", "internal/*.go"},
		BlockPaths:              []string{"secrets/**"},
		MaxChangedLines:         800,
		MaxChangedFiles:         40,
	}

	hold, blocked := judgeAutoMergeDiffGates(cfg, files, domain.ReviewDecisionApproved)
	if !blocked {
		t.Fatal("rename from secrets/token did not trip block_paths")
	}
	if hold.gateLabel() != autoMergeGateBlockPaths {
		t.Errorf("gate = %q, want %q", hold.gateLabel(), autoMergeGateBlockPaths)
	}
	if len(hold.Paths) != 1 || hold.Paths[0] != "secrets/token" {
		t.Errorf("paths = %v, want the previous path", hold.Paths)
	}
	if hold.ChangedLines != 18 || hold.ChangedFiles != 3 {
		t.Errorf("counts = %d lines, %d files, want 18, 3", hold.ChangedLines, hold.ChangedFiles)
	}

	withoutBlock := cfg
	withoutBlock.BlockPaths = nil
	filesNoSecret := []domain.PRChangedFile{
		{Path: "src/main.go", Additions: 10, Deletions: 2},
		{Path: ".github/workflows/ci.yml", Additions: 4},
		{Path: "internal/a.go", Additions: 1},
		{Path: "internal/b/a.go", Additions: 100},
	}
	hold, blocked = judgeAutoMergeDiffGates(withoutBlock, filesNoSecret, domain.ReviewDecisionNotRequired)
	if !blocked || hold.gateLabel() != autoMergeGateRequireApproval {
		t.Fatalf("gate = %q blocked=%v, want require_approval", hold.gateLabel(), blocked)
	}
	if strings.Join(hold.Paths, ",") != ".github/workflows/ci.yml,internal/a.go" {
		t.Errorf("paths = %v, want .github and internal/a.go only", hold.Paths)
	}
	if _, blocked := judgeAutoMergeDiffGates(withoutBlock, filesNoSecret, domain.ReviewDecisionApproved); blocked {
		t.Error("an approving review still blocked require_approval_for_paths")
	}

	wide := AutoMergeReactionConfig{MaxChangedLines: 18, MaxChangedFiles: 3}
	if _, blocked := judgeAutoMergeDiffGates(wide, files, domain.ReviewDecisionApproved); blocked {
		t.Error("counts equal to the limits blocked the merge")
	}
	wide.MaxChangedLines = 17
	hold, blocked = judgeAutoMergeDiffGates(wide, files, domain.ReviewDecisionApproved)
	if !blocked || hold.gateLabel() != autoMergeGateMaxLines {
		t.Errorf("gate = %q blocked=%v, want max_changed_lines", hold.gateLabel(), blocked)
	}
	wide = AutoMergeReactionConfig{MaxChangedFiles: 2}
	hold, blocked = judgeAutoMergeDiffGates(wide, files, domain.ReviewDecisionApproved)
	if !blocked || hold.gateLabel() != autoMergeGateMaxFiles {
		t.Errorf("gate = %q blocked=%v, want max_changed_files", hold.gateLabel(), blocked)
	}

	both := AutoMergeReactionConfig{
		BlockPaths:              []string{"secrets/**"},
		RequireApprovalForPaths: []string{".github/**"},
		MaxChangedLines:         1,
		MaxChangedFiles:         1,
	}
	hold, blocked = judgeAutoMergeDiffGates(both, files, domain.ReviewDecisionNotRequired)
	if !blocked {
		t.Fatal("combined gates did not block")
	}
	want := strings.Join([]string{autoMergeGateBlockPaths, autoMergeGateMaxLines, autoMergeGateMaxFiles, autoMergeGateRequireApproval}, ",")
	if hold.gateLabel() != want {
		t.Errorf("gate = %q, want %q", hold.gateLabel(), want)
	}

	if _, blocked := judgeAutoMergeDiffGates(AutoMergeReactionConfig{}, files, domain.ReviewDecisionNotRequired); blocked {
		t.Error("no configured gate blocked the merge")
	}
	if _, blocked := judgeAutoMergeDiffGates(AutoMergeReactionConfig{MaxChangedLines: 0, MaxChangedFiles: 0}, files, domain.ReviewDecisionApproved); blocked {
		t.Error("zero limits blocked the merge")
	}
}
