// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestTouchActiveAt(t *testing.T) {
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	authorized := domain.Repo{ID: "id-proj", Name: name}
	now := time.Now().UTC()
	t.Run("preserves later activity", func(t *testing.T) {
		meta := mocks.NewRepoMetaStore(t)
		later := domain.Repo{ID: authorized.ID, Name: name, ActiveAt: now.Add(time.Hour)}
		meta.EXPECT().MutateForRepo(mock.Anything, name, authorized.ID, mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoName, _ domain.RepoID, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
			repo := later
			changed, err := fn(&repo)
			require.NoError(t, err)
			require.False(t, changed)
			return repo, nil
		})
		got, err := touchActiveAt(t.Context(), meta, authorized, now)
		require.NoError(t, err)
		require.Equal(t, later, got)
	})
	t.Run("deleted or replaced repository", func(t *testing.T) {
		meta := mocks.NewRepoMetaStore(t)
		meta.EXPECT().MutateForRepo(mock.Anything, name, authorized.ID, mock.Anything).Return(domain.Repo{}, domain.ErrNotFound)
		_, err := touchActiveAt(t.Context(), meta, authorized, now)
		require.NoError(t, err)
	})
	t.Run("best effort failure", func(t *testing.T) {
		meta := mocks.NewRepoMetaStore(t)
		meta.EXPECT().MutateForRepo(mock.Anything, name, authorized.ID, mock.Anything).Return(domain.Repo{}, errors.New("offline"))
		require.NotPanics(t, func() { recordActivity(t.Context(), meta, authorized, now) })
	})
}
