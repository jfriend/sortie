package orchestrator

import (
	"context"
	"errors"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
)

// canceled reports whether err stems from ctx being canceled, which only
// shutdown does; such a run says nothing about the provider or the store.
func canceled(ctx context.Context, err error) bool {
	return err != nil && errors.Is(err, context.Canceled) && ctx.Err() != nil
}

func observeRead(ctx context.Context, rec *healthRecord, err error) {
	if canceled(ctx, err) {
		return
	}
	rec.record(time.Now(), err)
}

// observeSCM wraps inner so every read it serves updates rec; writes pass
// through unrecorded because a provider words a refused write with its own
// status and a refusal that ends the reaction leaves no later read to
// clear the failure.
//
// Every method is written out and neither wrapper embeds the interface, so
// a method added to [domain.SCMAdapter] fails to compile until it is
// classified here. An optional interface the orchestrator asserts on its
// adapter MUST be forwarded by the wrapper as well; otherwise the assertion
// fails silently and the auto-merge preflight retry passes without
// checking the token.
func observeSCM(inner domain.SCMAdapter, rec *healthRecord) domain.SCMAdapter {
	base := observedSCM{inner: inner, rec: rec}
	verifier, hasVerifier := inner.(AutoMergeScopeVerifier)
	reader, hasReader := inner.(PRChangedFilesReader)
	switch {
	case hasVerifier && hasReader:
		return observedVerifyingFilesSCM{
			observedVerifyingSCM: observedVerifyingSCM{observedSCM: base, verifier: verifier},
			reader:               reader,
		}
	case hasVerifier:
		return observedVerifyingSCM{observedSCM: base, verifier: verifier}
	case hasReader:
		return observedFilesSCM{observedSCM: base, reader: reader}
	default:
		return base
	}
}

// observeCI wraps inner so every status read it serves updates rec.
func observeCI(inner domain.CIStatusProvider, rec *healthRecord) domain.CIStatusProvider {
	return observedCI{inner: inner, rec: rec}
}

type observedSCM struct {
	inner domain.SCMAdapter
	rec   *healthRecord
}

func (a observedSCM) FetchPendingReviews(ctx context.Context, prNumber int, owner, repo string) ([]domain.ReviewComment, error) {
	comments, err := a.inner.FetchPendingReviews(ctx, prNumber, owner, repo)
	observeRead(ctx, a.rec, err)
	return comments, err
}

func (a observedSCM) FetchBotReviewComments(ctx context.Context, prNumber int, owner, repo string, botUsernames []string) ([]domain.ReviewComment, error) {
	comments, err := a.inner.FetchBotReviewComments(ctx, prNumber, owner, repo, botUsernames)
	observeRead(ctx, a.rec, err)
	return comments, err
}

func (a observedSCM) GetReviewDecision(ctx context.Context, prNumber int, owner, repo string) (domain.ReviewDecision, error) {
	decision, err := a.inner.GetReviewDecision(ctx, prNumber, owner, repo)
	observeRead(ctx, a.rec, err)
	return decision, err
}

func (a observedSCM) GetCIStatus(ctx context.Context, prNumber int, owner, repo string) (string, error) {
	status, err := a.inner.GetCIStatus(ctx, prNumber, owner, repo)
	observeRead(ctx, a.rec, err)
	return status, err
}

func (a observedSCM) GetMergeability(ctx context.Context, prNumber int, owner, repo string) (domain.PRMergeStatus, error) {
	mergeability, err := a.inner.GetMergeability(ctx, prNumber, owner, repo)
	observeRead(ctx, a.rec, err)
	return mergeability, err
}

func (a observedSCM) ListLabelEvents(ctx context.Context, prNumber int, owner, repo string) ([]domain.LabelEvent, error) {
	events, err := a.inner.ListLabelEvents(ctx, prNumber, owner, repo)
	observeRead(ctx, a.rec, err)
	return events, err
}

func (a observedSCM) MergePR(ctx context.Context, prNumber int, owner, repo string, strategy domain.MergeStrategy, commitTitle, commitMessage, expectedHeadSHA string) (domain.MergeResult, error) {
	return a.inner.MergePR(ctx, prNumber, owner, repo, strategy, commitTitle, commitMessage, expectedHeadSHA)
}

func (a observedSCM) DeleteBranch(ctx context.Context, owner, repo, branch string) error {
	return a.inner.DeleteBranch(ctx, owner, repo, branch)
}

func (a observedSCM) RemoveLabel(ctx context.Context, prNumber int, owner, repo, label string) error {
	return a.inner.RemoveLabel(ctx, prNumber, owner, repo, label)
}

type observedVerifyingSCM struct {
	observedSCM
	verifier AutoMergeScopeVerifier
}

func (a observedVerifyingSCM) VerifyAutoMergeScopes(ctx context.Context, requireContents bool) ([]string, []string, error) {
	scopes, missing, err := a.verifier.VerifyAutoMergeScopes(ctx, requireContents)
	observeRead(ctx, a.rec, err)
	return scopes, missing, err
}

type observedFilesSCM struct {
	observedSCM
	reader PRChangedFilesReader
}

func (a observedFilesSCM) ListChangedFiles(ctx context.Context, prNumber int, owner, repo string) ([]domain.PRChangedFile, error) {
	files, err := a.reader.ListChangedFiles(ctx, prNumber, owner, repo)
	observeRead(ctx, a.rec, err)
	return files, err
}

// observedVerifyingFilesSCM forwards both optional auto-merge
// capabilities. Embedding both single-capability wrappers would promote
// two observedSCM fields, so this type embeds one and copies the other
// method.
type observedVerifyingFilesSCM struct {
	observedVerifyingSCM
	reader PRChangedFilesReader
}

func (a observedVerifyingFilesSCM) ListChangedFiles(ctx context.Context, prNumber int, owner, repo string) ([]domain.PRChangedFile, error) {
	files, err := a.reader.ListChangedFiles(ctx, prNumber, owner, repo)
	observeRead(ctx, a.rec, err)
	return files, err
}

type observedCI struct {
	inner domain.CIStatusProvider
	rec   *healthRecord
}

func (p observedCI) FetchCIStatus(ctx context.Context, owner, repo, ref string) (domain.CIResult, error) {
	result, err := p.inner.FetchCIStatus(ctx, owner, repo, ref)
	observeRead(ctx, p.rec, err)
	return result, err
}
