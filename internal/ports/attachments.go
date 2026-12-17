// SPDX-License-Identifier: AGPL-3.0-or-later

package ports

import (
	"context"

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
