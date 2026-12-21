// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"bnema.dev/ermite/internal/adapters/blobdisk"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAttachmentsSweep(t *testing.T) {
	ctx := t.Context()
	store, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })

	blobDir := t.TempDir()
	blobs := blobdisk.New(blobDir)

	base := time.Now().UTC().Truncate(time.Second)
	repo := domain.Repo{ID: domain.NewRepoID(), Name: name(t, "demo"), Visibility: domain.VisibilityPublic, CreatedAt: base}
	require.NoError(t, store.Create(ctx, repo))

	curTime := base
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().RunAndReturn(func() time.Time { return curTime }).Maybe()

	// Tight quota of 30 bytes (5 * 6 bytes) so sweeping stalePending + oldUnref
	// must refund quota before another 6-byte upload can succeed.
	u := usecase.NewAttachments(store.Attachments(), blobs, store, clock, 1024, 30)
	attStore := store.Attachments()

	// 1. Stale pending reservation (>24h at sweepTime) + blob on disk.
	sweepTime := base.Add(domain.AttachmentUnreferencedMax + 2*time.Hour)
	stalePending := domain.Attachment{
		ID: string(domain.NewRepoID()), RepoID: repo.ID, Repo: repo.Name,
		Name: "stale-pending.gif", Size: 6, Uploader: "owner",
		CreatedAt: sweepTime.Add(-domain.AttachmentPendingMax - time.Hour),
	}
	require.NoError(t, attStore.ReserveAttachment(ctx, stalePending, 30))
	_, err = blobs.Put(ctx, stalePending.BlobKey(), bytes.NewReader([]byte("GIF89a")), 6)
	require.NoError(t, err)

	// 2. Fresh pending reservation (<24h at sweepTime) + blob on disk -> must survive.
	freshPending := domain.Attachment{
		ID: string(domain.NewRepoID()), RepoID: repo.ID, Repo: repo.Name,
		Name: "fresh-pending.gif", Size: 6, Uploader: "owner",
		CreatedAt: sweepTime.Add(-time.Hour),
	}
	require.NoError(t, attStore.ReserveAttachment(ctx, freshPending, 30))
	_, err = blobs.Put(ctx, freshPending.BlobKey(), bytes.NewReader([]byte("GIF89a")), 6)
	require.NoError(t, err)

	// 3. Old published unreferenced attachment (>7d at sweepTime) -> must be swept.
	curTime = base
	oldUnref, err := u.Upload(ctx, domain.Owner(), repo.Name, "old-unref.gif", 6, bytes.NewReader([]byte("GIF89a")))
	require.NoError(t, err)

	// 4. Old published referenced attachment (>7d at sweepTime, referenced in an issue body) -> must survive.
	oldRef, err := u.Upload(ctx, domain.Owner(), repo.Name, "old-ref.gif", 6, bytes.NewReader([]byte("GIF89a")))
	require.NoError(t, err)
	title, err := domain.ParseIssueTitle("bug report")
	require.NoError(t, err)
	body, err := domain.ParseIssueBody("See " + oldRef.MarkdownLink(""))
	require.NoError(t, err)
	_, err = store.Issues().Create(ctx, repo.ID, domain.Issue{
		Repo: repo.Name, Title: title, Body: body, Author: "owner", State: domain.IssueStateOpen, CreatedAt: base, UpdatedAt: base,
	})
	require.NoError(t, err)

	// 5. Fresh published unreferenced attachment (<7d at sweepTime) -> must survive.
	curTime = sweepTime.Add(-24 * time.Hour)
	freshUnref, err := u.Upload(ctx, domain.Owner(), repo.Name, "fresh-unref.gif", 6, bytes.NewReader([]byte("GIF89a")))
	require.NoError(t, err)

	// 6. Old orphan blob (>24h at sweepTime, no kvstore record) -> must be swept.
	orphanKey := "attachments/" + string(repo.ID) + "/" + string(domain.NewRepoID())
	_, err = blobs.Put(ctx, orphanKey, bytes.NewReader([]byte("GIF89a")), 6)
	require.NoError(t, err)

	// Quota is full (5 * 6 = 30 bytes) before sweep.
	_, err = u.Upload(ctx, domain.Owner(), repo.Name, "over.gif", 6, bytes.NewReader([]byte("GIF89a")))
	require.ErrorIs(t, err, domain.ErrResourceExhausted)

	// Run sweep at sweepTime (7d+2h after blob writes).
	curTime = sweepTime
	u.Sweep(ctx)

	// Stale pending: refunded + blob removed.
	has, err := attStore.HasAttachment(ctx, stalePending.ID)
	require.NoError(t, err)
	assert.False(t, has, "stale pending should be removed")
	_, err = blobs.Stat(ctx, stalePending.BlobKey())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// Fresh pending: kept.
	has, err = attStore.HasAttachment(ctx, freshPending.ID)
	require.NoError(t, err)
	assert.True(t, has, "fresh pending must survive")
	_, err = blobs.Stat(ctx, freshPending.BlobKey())
	assert.NoError(t, err)

	// Old unreferenced: deleted + blob removed.
	_, err = attStore.GetAttachment(ctx, oldUnref.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = blobs.Stat(ctx, oldUnref.BlobKey())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// Old referenced: kept.
	_, err = attStore.GetAttachment(ctx, oldRef.ID)
	assert.NoError(t, err)
	_, err = blobs.Stat(ctx, oldRef.BlobKey())
	assert.NoError(t, err)

	// Fresh unreferenced: kept.
	_, err = attStore.GetAttachment(ctx, freshUnref.ID)
	assert.NoError(t, err)
	_, err = blobs.Stat(ctx, freshUnref.BlobKey())
	assert.NoError(t, err)

	// Old orphan blob: deleted.
	_, err = blobs.Stat(ctx, orphanKey)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// Quota was refunded (12 bytes freed): a new 6-byte upload now succeeds.
	_, err = u.Upload(ctx, domain.Owner(), repo.Name, "after-sweep.gif", 6, bytes.NewReader([]byte("GIF89a")))
	require.NoError(t, err)
}
