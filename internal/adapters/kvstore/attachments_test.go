// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"testing"

	"bnema.dev/ermite/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func attachmentTestRepo(t *testing.T, s *Store, name string) domain.Repo {
	t.Helper()
	r := domain.Repo{ID: domain.NewRepoID(), Name: mustRepoName(t, name), Visibility: domain.VisibilityPrivate}
	require.NoError(t, s.Create(t.Context(), r))
	return r
}

func testAttachment(r domain.Repo) domain.Attachment {
	return domain.Attachment{ID: string(domain.NewRepoID()), RepoID: r.ID, Repo: r.Name, Name: "shot.gif", Size: 6, CreatedAt: rekeyCreated, Uploader: "alice"}
}

func TestAttachmentQuota(t *testing.T) {
	ctx := t.Context()
	s := openInternal(t)
	repo := attachmentTestRepo(t, s, "project")
	a, b := testAttachment(repo), testAttachment(repo)
	store := s.Attachments()
	type result struct {
		a   domain.Attachment
		err error
	}
	results := make(chan result, 2)
	for _, candidate := range []domain.Attachment{a, b} {
		go func() { results <- result{candidate, store.ReserveAttachment(ctx, candidate, 6)} }()
	}
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	require.NoError(t, first.err)
	require.ErrorIs(t, second.err, domain.ErrResourceExhausted)
	_, err := store.GetAttachment(ctx, first.a.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.NoError(t, store.RefundAttachment(ctx, repo.ID, first.a.ID))
	require.ErrorIs(t, store.RefundAttachment(ctx, repo.ID, first.a.ID), domain.ErrNotFound)
	for _, key := range [][]byte{attachmentIDKey(first.a.ID), attachmentKey(scopeOf(repo.ID), first.a.ID)} {
		_, ok := s.db.Get(ctx, key)
		assert.False(t, ok)
	}
	require.NoError(t, store.ReserveAttachment(ctx, second.a, 6))
}

func TestAttachmentIndexSurvivesRenameAndDeleteCleansInventory(t *testing.T) {
	ctx := t.Context()
	s := openInternal(t)
	repo := attachmentTestRepo(t, s, "project")
	a, pending := testAttachment(repo), testAttachment(repo)
	store := s.Attachments()
	const quota = 12
	require.NoError(t, store.ReserveAttachment(ctx, a, quota))
	require.NoError(t, store.ReserveAttachment(ctx, pending, quota))
	foreign := attachmentTestRepo(t, s, "other")
	foreignAttachment := testAttachment(foreign)
	require.NoError(t, store.ReserveAttachment(ctx, foreignAttachment, quota))
	duplicate := a
	duplicate.RepoID = foreign.ID
	require.ErrorIs(t, store.ReserveAttachment(ctx, duplicate, quota), domain.ErrAlreadyExists)

	sc := scopeOf(repo.ID)
	index, ok := s.db.Get(ctx, attachmentIDKey(a.ID))
	require.True(t, ok)
	assert.Equal(t, string(sc), string(index.Value))
	renamed := mustRepoName(t, "renamed")
	simulateRename(t, s, repo.Name, renamed)
	attachmentTestRepo(t, s, repo.Name.String())
	a.ContentType, a.Digest = "image/gif", "sha256:test"
	require.NoError(t, store.PublishAttachment(ctx, a))
	require.ErrorIs(t, store.RefundAttachment(ctx, repo.ID, a.ID), domain.ErrConflict)
	got, err := store.GetAttachment(ctx, a.ID)
	require.NoError(t, err)
	a.Repo = renamed
	assert.Equal(t, a, got)
	assert.Equal(t, "attachments/"+string(repo.ID)+"/"+a.ID, got.BlobKey())

	require.NoError(t, s.DeleteNamedForTest(ctx, renamed))
	for _, key := range [][]byte{attachmentIDKey(a.ID), attachmentKey(sc, a.ID), attachmentIDKey(pending.ID), attachmentKey(sc, pending.ID), sc.key(attachmentUsagePrefix)} {
		_, ok := s.db.Get(ctx, key)
		assert.False(t, ok, "key survived delete: %s", key)
	}
	_, err = store.GetAttachment(ctx, a.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.ErrorIs(t, store.PublishAttachment(ctx, a), domain.ErrNotFound)
	require.NoError(t, store.RefundAttachment(ctx, foreign.ID, foreignAttachment.ID))
}
