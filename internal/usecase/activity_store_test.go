// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

func TestActivityTimestampsOverStore(t *testing.T) {
	ctx := t.Context()
	s, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close(ctx)) })
	n, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	repo := domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: at}
	require.NoError(t, s.Create(ctx, repo))
	got, err := usecase.TouchPushedAt(ctx, s, n, repo.ID, at.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, got.PushedAt, got.ActiveAt)
	_, err = usecase.TouchActiveAt(ctx, s, repo, at.Add(3*time.Hour))
	require.NoError(t, err)
	_, err = usecase.TouchPushedAt(ctx, s, n, repo.ID, at.Add(2*time.Hour))
	require.NoError(t, err)
	_, err = usecase.TouchPushedAt(ctx, s, n, repo.ID, at)
	require.NoError(t, err)
	_, err = usecase.TouchActiveAt(ctx, s, repo, at)
	require.NoError(t, err)
	got, err = s.Get(ctx, n)
	require.NoError(t, err)
	require.Equal(t, at.Add(2*time.Hour), got.PushedAt)
	require.Equal(t, at.Add(3*time.Hour), got.ActiveAt)
	require.Equal(t, domain.VisibilityPrivate, got.Visibility)
	require.NoError(t, s.Delete(ctx, n, repo.ID))
	_, err = usecase.TouchPushedAt(ctx, s, n, repo.ID, at)
	require.NoError(t, err)
	_, err = usecase.TouchActiveAt(ctx, s, repo, at)
	require.NoError(t, err)
}

// The activity timestamps are pinned to the repository authorized: one
// deleted and created again under the name before the write is not touched,
// and touchPushedAt still returns the ID pushed to.
func TestActivityTimestampsSkipAReplacedRepository(t *testing.T) {
	ctx := t.Context()
	s, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close(ctx)) })
	n, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	old := domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: at}
	require.NoError(t, s.Create(ctx, old))
	require.NoError(t, s.Delete(ctx, n, old.ID))
	cur := domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: at}
	require.NoError(t, s.Create(ctx, cur))

	got, err := usecase.TouchPushedAt(ctx, s, n, old.ID, at.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, domain.Repo{ID: old.ID}, got)
	_, err = usecase.TouchActiveAt(ctx, s, old, at.Add(time.Hour))
	require.NoError(t, err)
	stored, err := s.Get(ctx, n)
	require.NoError(t, err)
	require.Equal(t, cur.ID, stored.ID)
	require.True(t, stored.PushedAt.IsZero())
	require.True(t, stored.ActiveAt.IsZero())
}

// touchPushedAt pins every attempt to the ID pushed to, and returns that ID
// when the write keeps conflicting so that the hooks pinned to it still run.
func TestTouchPushedAtIsPinnedToTheRepositoryPushed(t *testing.T) {
	ctx := t.Context()
	n, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

	meta := mocks.NewRepoMetaStore(t)
	meta.EXPECT().MutateForRepo(mock.Anything, n, domain.RepoID("first"), mock.Anything).Return(domain.Repo{}, domain.ErrNotFound).Once()
	got, err := usecase.TouchPushedAt(ctx, meta, n, "first", at)
	require.NoError(t, err)
	require.Equal(t, domain.Repo{ID: "first"}, got)

	meta = mocks.NewRepoMetaStore(t)
	meta.EXPECT().MutateForRepo(mock.Anything, n, domain.RepoID("first"), mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoName, _ domain.RepoID, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
		a := domain.Repo{ID: "first", Name: n}
		_, err := fn(&a)
		require.NoError(t, err)
		return domain.Repo{}, domain.ErrConflict
	}).Once()
	got, err = usecase.TouchPushedAt(ctx, meta, n, "first", at)
	require.ErrorIs(t, err, domain.ErrConflict)
	require.Equal(t, domain.Repo{ID: "first"}, got)
}
