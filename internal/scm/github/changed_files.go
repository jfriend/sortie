package github

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/httpkit"
	"github.com/sortie-ai/sortie/internal/scm/scmcore"
)

// changedFilePageSize is the page size requested from the pull request
// files route. 100 is the largest page that route serves.
const changedFilePageSize = 100

// changedFilePages bounds the file listing at the provider's 3000-file cap.
const changedFilePages = 30

type githubPullFile struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	PreviousFilename string `json:"previous_filename"`
}

// ListChangedFiles returns every file the pull request changes, with
// per-file additions, deletions, and change type. A rename or copy also
// carries its previous path. The result is empty and non-nil when the
// pull request changes no files.
func (a *GitHubSCMAdapter) ListChangedFiles(ctx context.Context, prNumber int, owner, repo string) ([]domain.PRChangedFile, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/files", url.PathEscape(owner), url.PathEscape(repo), prNumber)
	params := url.Values{"per_page": {strconv.Itoa(changedFilePageSize)}}

	truncated := false
	paginator := httpkit.NewLinkPaginator(a.client, path, params, func(body []byte) ([]githubPullFile, error) {
		var batch []githubPullFile
		if err := json.Unmarshal(body, &batch); err != nil {
			return nil, &domain.SCMError{
				Kind:    domain.ErrSCMPayload,
				Message: "failed to parse pull request files",
				Err:     err,
			}
		}
		return batch, nil
	}, httpkit.PaginatorOptions{
		MaxPages: changedFilePages,
		OnLimitReached: func(limit int) {
			truncated = true
			slog.WarnContext(ctx, "pull request file list truncated at page limit",
				slog.String("owner", owner),
				slog.String("repo", repo),
				slog.Int("pr_number", prNumber),
				slog.Int("max_pages", limit),
			)
		},
	})

	batch, err := paginator.All(ctx)
	if err != nil {
		return nil, scmcore.AsSCMError(err)
	}
	if truncated {
		return nil, &domain.SCMError{
			Kind:    domain.ErrSCMPayload,
			Message: "pull request file list exceeded the page limit",
		}
	}

	files := make([]domain.PRChangedFile, 0, len(batch))
	for _, item := range batch {
		files = append(files, domain.PRChangedFile{
			Path:         item.Filename,
			PreviousPath: item.PreviousFilename,
			Additions:    item.Additions,
			Deletions:    item.Deletions,
			ChangeType:   strings.ToLower(item.Status),
		})
	}
	return files, nil
}
