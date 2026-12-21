// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"strings"
	"time"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Sweep collects stale pending reservations, published attachments unreferenced
// for more than AttachmentUnreferencedMax, and old orphan blobs under
// "attachments/". A failed metadata scan never authorizes blob deletion.
func (u *Attachments) Sweep(ctx context.Context) {
	if u.gc == nil || u.blobs == nil {
		return
	}
	u.sweepMu.Lock()
	defer u.sweepMu.Unlock()
	now := u.clock.Now().UTC()

	all, err := u.gc.AllAttachments(ctx)
	if err != nil {
		ctxLog(ctx).Error().Err(err).Msg("scan attachments")
		return
	}
	u.sweepRecords(ctx, now, all)
	u.sweepOrphanBlobs(ctx, now)
}

func (u *Attachments) sweepRecords(ctx context.Context, now time.Time, all []domain.Attachment) {
	refsByRepo := map[domain.RepoID]map[string]bool{}
	refsFailed := map[domain.RepoID]bool{}
	for _, a := range all {
		if ctx.Err() != nil {
			return
		}
		if a.Digest == "" {
			u.sweepPending(ctx, now, a)
			continue
		}
		u.sweepUnreferenced(ctx, now, a, refsByRepo, refsFailed)
	}
}

func (u *Attachments) sweepPending(ctx context.Context, now time.Time, a domain.Attachment) {
	if now.Sub(a.CreatedAt) <= domain.AttachmentPendingMax {
		return
	}
	// RefundAttachment refuses already-published records (ErrConflict), so it
	// cannot race a live upload that just completed.
	if err := u.store.RefundAttachment(ctx, a.RepoID, a.ID); err != nil {
		if !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrConflict) {
			ctxLog(ctx).Error().Err(err).Str("attachment_id", a.ID).Msg("refund stale pending attachment")
		}
		return
	}
	if err := u.blobs.Delete(ctx, a.BlobKey()); err != nil {
		ctxLog(ctx).Error().Err(err).Str("key", a.BlobKey()).Msg("delete stale pending attachment blob")
	}
}

func (u *Attachments) sweepUnreferenced(ctx context.Context, now time.Time, a domain.Attachment, refsByRepo map[domain.RepoID]map[string]bool, refsFailed map[domain.RepoID]bool) {
	if now.Sub(a.CreatedAt) <= domain.AttachmentUnreferencedMax {
		return
	}
	refs, ok := refsByRepo[a.RepoID]
	if !ok && !refsFailed[a.RepoID] {
		var err error
		refs, err = u.gc.ReferencedAttachmentIDs(ctx, a.RepoID)
		if err != nil {
			ctxLog(ctx).Error().Err(err).Str("repo_id", string(a.RepoID)).Msg("scan attachment references")
			refsFailed[a.RepoID] = true
			return
		}
		refsByRepo[a.RepoID] = refs
	}
	if refsFailed[a.RepoID] || refs[a.ID] {
		return
	}
	if err := u.gc.DeleteAttachment(ctx, a.RepoID, a.ID); err != nil {
		if !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrConflict) {
			ctxLog(ctx).Error().Err(err).Str("attachment_id", a.ID).Msg("delete unreferenced attachment")
		}
		return
	}
	if err := u.blobs.Delete(ctx, a.BlobKey()); err != nil {
		ctxLog(ctx).Error().Err(err).Str("key", a.BlobKey()).Msg("delete unreferenced attachment blob")
	}
}

func (u *Attachments) sweepOrphanBlobs(ctx context.Context, now time.Time) {
	log := ctxLog(ctx)
	err := u.blobs.List(ctx, "attachments/", func(info ports.BlobInfo) error {
		if now.Sub(info.ModTime) <= domain.AttachmentPendingMax {
			return nil
		}
		if id, ok := attachmentIDFromBlobKey(info.Key); ok {
			exists, e := u.gc.HasAttachment(ctx, id)
			if e != nil {
				log.Error().Err(e).Str("key", info.Key).Msg("check orphan attachment blob")
				return nil
			}
			if exists {
				return nil
			}
		}
		if e := u.blobs.Delete(ctx, info.Key); e != nil {
			log.Error().Err(e).Str("key", info.Key).Msg("remove orphan attachment blob")
		}
		return nil
	})
	if err != nil {
		log.Error().Err(err).Msg("list attachment blobs")
	}
}

func attachmentIDFromBlobKey(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, "attachments/")
	if !ok {
		return "", false
	}
	repoPart, idPart, ok := strings.Cut(rest, "/")
	if !ok || strings.Contains(idPart, "/") {
		return "", false
	}
	if _, err := domain.ParseRepoID(repoPart); err != nil {
		return "", false
	}
	if _, err := domain.ParseRepoID(idPart); err != nil {
		return "", false
	}
	return idPart, true
}
