// SPDX-License-Identifier: AGPL-3.0-or-later

package ports

import (
	"context"
	"io"

	"bnema.dev/ermite/internal/domain"
)

// AttachmentStore accounts for both pending and published uploads. Reserve
// must succeed before the caller reads the body or writes a blob. The caller
// publishes after writing, or deletes the blob and refunds on failure.
type AttachmentStore interface {
	ReserveAttachment(ctx context.Context, a domain.Attachment, quota int64) error
	PublishAttachment(ctx context.Context, a domain.Attachment) error
	RefundAttachment(ctx context.Context, repoID domain.RepoID, id string) error
	GetAttachment(ctx context.Context, id string) (domain.Attachment, error)
}

// AttachmentUploader accepts an authenticated, size-declared image stream.
type AttachmentUploader interface {
	Upload(ctx context.Context, p domain.Principal, repo domain.RepoName, name string, size int64, body io.Reader) (domain.Attachment, error)
}

// AttachmentReader resolves published images under current repository visibility.
type AttachmentReader interface {
	GetWithVisibility(ctx context.Context, p domain.Principal, id string) (domain.Attachment, domain.Visibility, error)
}

// AttachmentGCStore provides the inventory and cleanup operations used by the
// attachment sweeper.
type AttachmentGCStore interface {
	AllAttachments(ctx context.Context) ([]domain.Attachment, error)
	HasAttachment(ctx context.Context, id string) (bool, error)
	ReferencedAttachmentIDs(ctx context.Context, repoID domain.RepoID) (map[string]bool, error)
	DeleteAttachment(ctx context.Context, repoID domain.RepoID, id string) error
}

// AttachmentSweeper removes stale pending uploads, unreferenced attachments and
// orphaned attachment blobs; *usecase.Attachments implements it.
type AttachmentSweeper interface{ Sweep(ctx context.Context) }
