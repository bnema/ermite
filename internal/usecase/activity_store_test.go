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
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: at}))
	got, err := usecase.TouchPushedAt(ctx, s, n, at.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, got.PushedAt, got.ActiveAt)
	_, err = usecase.TouchActiveAt(ctx, s, n, at.Add(3*time.Hour))
	require.NoError(t, err)
	_, err = usecase.TouchPushedAt(ctx, s, n, at.Add(2*time.Hour))
	require.NoError(t, err)
	_, err = usecase.TouchPushedAt(ctx, s, n, at)
	require.NoError(t, err)
	_, err = usecase.TouchActiveAt(ctx, s, n, at)
	require.NoError(t, err)
	got, err = s.Get(ctx, n)
	require.NoError(t, err)
	require.Equal(t, at.Add(2*time.Hour), got.PushedAt)
	require.Equal(t, at.Add(3*time.Hour), got.ActiveAt)
	require.Equal(t, domain.VisibilityPrivate, got.Visibility)
	require.NoError(t, s.Delete(ctx, n))
	_, err = usecase.TouchPushedAt(ctx, s, n, at)
	require.NoError(t, err)
	_, err = usecase.TouchActiveAt(ctx, s, n, at)
	require.NoError(t, err)
}

// touchPushedAt is pinned to the repository it first observes: one replaced
// under the name between two attempts is not touched, and the ID first
// observed is still returned, as it is when the write keeps conflicting.
func TestTouchPushedAtKeepsTheFirstRepository(t *testing.T) {
	ctx := t.Context()
	n, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	first, other := domain.Repo{ID: "first", Name: n}, domain.Repo{ID: "other", Name: n}

	meta := mocks.NewRepoMetaStore(t)
	meta.EXPECT().Mutate(mock.Anything, n, mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoName, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
		a := first
		changed, err := fn(&a)
		require.NoError(t, err)
		require.True(t, changed)
		b := other
		_, err = fn(&b) // a retry, after the repository was replaced
		require.Error(t, err)
		require.Equal(t, other, b)
		return domain.Repo{}, err
	}).Once()
	got, err := usecase.TouchPushedAt(ctx, meta, n, at)
	require.NoError(t, err)
	require.Equal(t, domain.Repo{ID: "first"}, got)

	meta = mocks.NewRepoMetaStore(t)
	meta.EXPECT().Mutate(mock.Anything, n, mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoName, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
		a := first
		_, err := fn(&a)
		require.NoError(t, err)
		return domain.Repo{}, domain.ErrConflict
	}).Once()
	got, err = usecase.TouchPushedAt(ctx, meta, n, at)
	require.ErrorIs(t, err, domain.ErrConflict)
	require.Equal(t, domain.Repo{ID: "first"}, got)
}
