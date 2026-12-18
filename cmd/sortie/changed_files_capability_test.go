package main

import (
	"testing"

	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/scm/github"
)

// The composition root is the one place that may name both the
// orchestrator and an SCM adapter. This keeps the GitHub file listing
// on the optional capability auto-merge type-asserts.
func TestGitHubAdapterListsChangedFiles(t *testing.T) {
	t.Parallel()
	var _ orchestrator.PRChangedFilesReader = (*github.GitHubSCMAdapter)(nil)
}
