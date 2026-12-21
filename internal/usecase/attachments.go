// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/zerowrap"
)

// Attachments uploads images and resolves them under current repository visibility.
type Attachments struct {
	store      ports.AttachmentStore
	gc         ports.AttachmentGCStore
	blobs      ports.BlobStore
	repos      ports.RepoMetaStore
	clock      ports.Clock
	max, quota int64
	sweepMu    sync.Mutex
}

var _ ports.AttachmentSweeper = (*Attachments)(nil)

func NewAttachments(store ports.AttachmentStore, blobs ports.BlobStore, repos ports.RepoMetaStore, clock ports.Clock, max, quota int64) *Attachments {
	if max == 0 {
		max = domain.DefaultAttachmentMax
	}
	if quota == 0 {
		quota = domain.DefaultAttachmentQuota
	}
	gc, _ := store.(ports.AttachmentGCStore)
	return &Attachments{store: store, gc: gc, blobs: blobs, repos: repos, clock: clock, max: max, quota: quota}
}

// Upload reserves before reading any image bytes and publishes only a complete blob.
func (u *Attachments) Upload(ctx context.Context, p domain.Principal, name domain.RepoName, filename string, size int64, body io.Reader) (domain.Attachment, error) {
	repo, err := u.uploadRepo(ctx, p, name)
	if err != nil {
		return domain.Attachment{}, err
	}
	if err := domain.ValidateAttachmentName(filename); err != nil {
		return domain.Attachment{}, err
	}
	if err := domain.ValidateAttachmentSize(size, u.max); err != nil {
		return domain.Attachment{}, err
	}
	a := domain.Attachment{ID: string(domain.NewRepoID()), RepoID: repo.ID, Repo: repo.Name, Name: filename, Size: size, Uploader: domain.AuthorName(p), CreatedAt: u.clock.Now().UTC()}
	if err := u.store.ReserveAttachment(ctx, a, u.quota); err != nil {
		return domain.Attachment{}, err
	}
	if err := u.writeAndPublish(ctx, &a, body); err != nil {
		u.abortUpload(context.WithoutCancel(ctx), a)
		return domain.Attachment{}, err
	}
	return a, nil
}

func (u *Attachments) uploadRepo(ctx context.Context, p domain.Principal, name domain.RepoName) (domain.Repo, error) {
	if p.IsAnonymous() {
		return domain.Repo{}, domain.ErrUnauthenticated
	}
	repo, err := lookupRepo(ctx, u.repos, name)
	if err != nil {
		return domain.Repo{}, err
	}
	if !canRead(p, repo) {
		return domain.Repo{}, domain.ErrNotFound
	}
	if !canUploadAttachment(p, repo) {
		return domain.Repo{}, domain.ErrForbidden
	}
	return repo, nil
}

func canUploadAttachment(p domain.Principal, repo domain.Repo) bool {
	return p.Allows(domain.ScopeRepoWrite, repo.Name, repo.ID) ||
		p.Allows(domain.ScopeMRWrite, repo.Name, repo.ID) ||
		p.Allows(domain.ScopeIssueWrite, repo.Name, repo.ID)
}

func (u *Attachments) writeAndPublish(ctx context.Context, a *domain.Attachment, body io.Reader) error {
	stream := &attachmentStream{Reader: releaseContextReader{ctx: ctx, reader: body}}
	limited := &io.LimitedReader{R: stream, N: a.Size}
	head := make([]byte, min(a.Size, 512))
	if _, err := io.ReadFull(limited, head); err != nil {
		return attachmentReadError(err)
	}
	if stream.err != nil {
		return attachmentReadError(stream.err)
	}
	var err error
	if a.ContentType, err = domain.SniffAttachmentImage(head); err != nil {
		return err
	}
	info, err := u.blobs.Put(ctx, a.BlobKey(), io.MultiReader(bytes.NewReader(head), limited), a.Size)
	if stream.err != nil {
		return attachmentReadError(stream.err)
	}
	if err != nil {
		return attachmentReadError(err)
	}
	if limited.N != 0 {
		return fmt.Errorf("%w: attachment body shorter than declared size", domain.ErrInvalid)
	}
	if err := releaseBodyEnd(stream); err != nil {
		return err
	}
	if stream.err != nil {
		return attachmentReadError(stream.err)
	}
	if !validReleaseDigest(info.Digest) {
		return fmt.Errorf("%w: blob store returned no SHA-256 digest", domain.ErrInvalid)
	}
	a.Digest = info.Digest
	if err := ctx.Err(); err != nil {
		return err
	}
	return u.store.PublishAttachment(ctx, *a)
}

// attachmentStream preserves errors returned with data even when a consumer
// uses io.ReadFull, which drops the error once it has enough bytes.
type attachmentStream struct {
	io.Reader
	err error
}

func (r *attachmentStream) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if r.err == nil && err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func attachmentReadError(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF { //nolint:errorlint // a wrapped or joined EOF carries a real stream error
		return fmt.Errorf("%w: attachment body shorter than declared size", domain.ErrInvalid)
	}
	return err
}

// abortUpload releases a failed upload. Its failures are logged, never
// returned: they must not replace the upload error the client sees.
func (u *Attachments) abortUpload(ctx context.Context, a domain.Attachment) {
	log := zerowrap.FromCtx(ctx).WithFields(map[string]any{"attachment_id": a.ID, "repo_id": string(a.RepoID)})
	if err := u.blobs.Delete(ctx, a.BlobKey()); err != nil {
		log.Error().Err(err).Msg("delete aborted attachment blob")
	}
	// A missing reservation means repository deletion already removed it.
	if err := u.store.RefundAttachment(ctx, a.RepoID, a.ID); err != nil && !errors.Is(err, domain.ErrNotFound) {
		log.Error().Err(err).Msg("refund aborted attachment")
	}
}

// Get resolves a published attachment and checks access to its repository's
// current name and identity, never to a replacement with the same name.
func (u *Attachments) Get(ctx context.Context, p domain.Principal, id string) (domain.Attachment, error) {
	a, _, err := u.GetWithVisibility(ctx, p, id)
	return a, err
}

// GetWithVisibility returns the authorized attachment and the visibility checked.
func (u *Attachments) GetWithVisibility(ctx context.Context, p domain.Principal, id string) (domain.Attachment, domain.Visibility, error) {
	a, err := u.store.GetAttachment(ctx, id)
	if err != nil {
		return domain.Attachment{}, "", err
	}
	repo, err := lookupRepo(ctx, u.repos, a.Repo)
	if err != nil {
		return domain.Attachment{}, "", err
	}
	if repo.ID != a.RepoID || !canRead(p, repo) {
		return domain.Attachment{}, "", domain.ErrNotFound
	}
	return a, repo.Visibility, nil
}
