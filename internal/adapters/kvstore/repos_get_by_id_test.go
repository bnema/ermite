// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// GetByID finds a repository by its ID through the reverse index, and is
// domain.ErrNotFound for an ID no repository has.
func TestGetByID(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := domain.Repo{ID: domain.NewRepoID(), Name: mustRepoName(t, "proj"), Description: "d", Visibility: domain.VisibilityPublic}
	require.NoError(t, s.Create(ctx, repo))

	got, err := s.GetByID(ctx, repo.ID)
	require.NoError(t, err)
	assert.Equal(t, repo.ID, got.ID)
	assert.Equal(t, "proj", got.Name.String())
	assert.Equal(t, "d", got.Description)

	for _, id := range []domain.RepoID{domain.NewRepoID(), "", "a/b", "@x"} {
		_, err := s.GetByID(ctx, id)
		require.ErrorIs(t, err, domain.ErrNotFound, "ID %q", id)
	}
}

// A deleted repository is not found by its ID, even once another repository
// took its name; the new repository is found by its own ID.
func TestGetByIDDeletedAndRecreated(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	name := mustRepoName(t, "proj")
	old := domain.Repo{ID: domain.NewRepoID(), Name: name, Visibility: domain.VisibilityPrivate}
	require.NoError(t, s.Create(ctx, old))
	require.NoError(t, s.Delete(ctx, name, old.ID))

	_, err := s.GetByID(ctx, old.ID)
	require.ErrorIs(t, err, domain.ErrNotFound, "deleted")

	fresh := domain.Repo{ID: domain.NewRepoID(), Name: name, Visibility: domain.VisibilityPublic}
	require.NoError(t, s.Create(ctx, fresh))
	_, err = s.GetByID(ctx, old.ID)
	require.ErrorIs(t, err, domain.ErrNotFound, "deleted, name taken again")
	got, err := s.GetByID(ctx, fresh.ID)
	require.NoError(t, err)
	assert.Equal(t, fresh.ID, got.ID)
	assert.Equal(t, domain.VisibilityPublic, got.Visibility)
}

// A repository being deleted (fenced) is not found by its ID.
func TestGetByIDFenced(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := domain.Repo{ID: domain.NewRepoID(), Name: mustRepoName(t, "proj"), Visibility: domain.VisibilityPrivate}
	require.NoError(t, s.Create(ctx, repo))
	_, err := s.fenceRepo(ctx, repo.Name, repo.ID)
	require.NoError(t, err)

	_, err = s.GetByID(ctx, repo.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
}
