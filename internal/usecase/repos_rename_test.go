// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

// renameFixture is newFixture with the startup passes a rename needs
// completed (ready) or not.
func renameFixture(t *testing.T, ready bool) *fixture {
	t.Helper()
	f := newFixture(t)
	readiness := mocks.NewRenameReadiness(t)
	readiness.EXPECT().SecretsBoundToID(mock.Anything).Return(ready, nil).Maybe()
	readiness.EXPECT().JournalIDsFilled(mock.Anything).Return(ready, nil).Maybe()
	f.repos.WithRenameReadiness(readiness)
	return f
}

func TestUpdateRenames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	old, newName := name(t, "tools"), name(t, "kit")
	repo := domain.Repo{ID: testRepoID("tools"), Name: old, Visibility: domain.VisibilityPublic, CreatedAt: now.Add(-1)}
	renamed := repo
	renamed.Name = newName
	admin := tokenPrincipal(domain.ScopeRepoAdmin) // no repository or branch limit
	event := domain.RepoRenamed{RepoID: repo.ID, OldName: old, Repo: newName, At: now, Visibility: repo.Visibility, Previous: repo.Visibility, CreatedAt: repo.CreatedAt}

	t.Run("stale form cannot rename a replacement", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{ExpectedID: domain.NewRepoID(), NewName: &newName})
		require.ErrorIs(t, err, domain.ErrConflict)
	})

	t.Run("a free valid name renames by ID and publishes RepoRenamed", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		f.meta.EXPECT().Get(ctx, newName).Return(domain.Repo{}, domain.ErrNotFound).Once()
		f.meta.EXPECT().Rename(ctx, repo.ID, old, newName).Return(renamed, nil).Once()
		f.bus.EXPECT().Publish(ctx, event).Return().Once()
		got, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName})
		require.NoError(t, err)
		assert.Equal(t, renamed, got)
	})

	t.Run("root and the owner may rename", func(t *testing.T) {
		t.Parallel()
		for _, p := range []domain.Principal{domain.Root(), domain.Owner()} {
			f := renameFixture(t, true)
			f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
			f.meta.EXPECT().Get(ctx, newName).Return(domain.Repo{}, domain.ErrNotFound).Once()
			f.meta.EXPECT().Rename(ctx, repo.ID, old, newName).Return(renamed, nil).Once()
			f.bus.EXPECT().Publish(ctx, event).Return().Once()
			_, err := f.repos.Update(ctx, p, old, ports.UpdateRepoParams{NewName: &newName})
			require.NoError(t, err, p.Label())
		}
	})

	t.Run("the current name is a no-op", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t) // no secrets binding: never asked; no Rename, no Publish
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		got, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &old})
		require.NoError(t, err)
		assert.Equal(t, repo, got)
	})

	t.Run("the current name with another field updates that field only", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		want := repo
		want.Description = "x"
		want.Settings = domain.DefaultRepoSettings()
		expectRepoMutation(t, f.meta, repo, want)
		f.bus.EXPECT().Publish(ctx, mock.AnythingOfType("domain.RepoUpdated")).Return().Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &old, Description: ptr("x")})
		require.NoError(t, err)
	})

	refused := []struct {
		name string
		p    domain.Principal
		want error
	}{
		{"an admin token limited to the repository is forbidden", tokenPrincipal(domain.ScopeRepoAdmin, "tools"), domain.ErrForbidden},
		{"an admin token limited to branches is forbidden", branchLimited(domain.ScopeRepoAdmin), domain.ErrForbidden},
		{"a writer is forbidden", tokenPrincipal(domain.ScopeRepoWrite), domain.ErrForbidden},
		{"anonymous must log in", domain.Anonymous(), domain.ErrUnauthenticated},
		{"Bernard is forbidden", domain.Bot(old), domain.ErrForbidden},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := renameFixture(t, true) // no Rename, no Publish
			f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
			_, err := f.repos.Update(ctx, tt.p, old, ports.UpdateRepoParams{NewName: &newName})
			assert.ErrorIs(t, err, tt.want)
		})
	}

	t.Run("secrets not bound to IDs refuse the rename", func(t *testing.T) {
		t.Parallel()
		for _, f := range []*fixture{renameFixture(t, false), newFixture(t)} {
			f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
			_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName, Description: ptr("x")})
			assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
		}
	})

	t.Run("a failed read of the secrets marker refuses the rename", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		readiness := mocks.NewRenameReadiness(t)
		boom := errors.New("boom")
		readiness.EXPECT().SecretsBoundToID(ctx).Return(false, boom).Once()
		f.repos.WithRenameReadiness(readiness)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName})
		assert.ErrorIs(t, err, boom)
	})

	t.Run("journal entries not yet filled with repository IDs refuse the rename", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("boom")
		for _, tc := range []struct {
			filled bool
			err    error
			want   error
		}{{false, nil, domain.ErrPreconditionFailed}, {false, boom, boom}} {
			f := newFixture(t)
			readiness := mocks.NewRenameReadiness(t)
			readiness.EXPECT().SecretsBoundToID(ctx).Return(true, nil).Once()
			readiness.EXPECT().JournalIDsFilled(ctx).Return(tc.filled, tc.err).Once()
			f.repos.WithRenameReadiness(readiness)
			f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
			_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName})
			assert.ErrorIs(t, err, tc.want)
		}
	})

	t.Run("an archived repository is not renamed", func(t *testing.T) {
		t.Parallel()
		archived := repo
		archived.Archived = true
		for _, params := range []ports.UpdateRepoParams{
			{NewName: &newName},
			{NewName: &newName, Archived: ptr(true)},
		} {
			f := renameFixture(t, true)
			f.meta.EXPECT().Get(ctx, old).Return(archived, nil).Once()
			_, err := f.repos.Update(ctx, admin, old, params)
			assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
		}
	})

	t.Run("archiving and renaming at once is refused before any write", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName, Archived: ptr(true)})
		assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
	})

	t.Run("unarchiving and renaming at once unarchives, then renames", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		archived := repo
		archived.Archived = true
		var order []string
		f.meta.EXPECT().Get(ctx, old).Return(archived, nil).Once()
		f.meta.EXPECT().Get(ctx, newName).Return(domain.Repo{}, domain.ErrNotFound).Once()
		f.meta.EXPECT().MutateForRepo(ctx, old, repo.ID, mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoName, _ domain.RepoID, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
			order = append(order, "unarchive")
			got := archived
			_, err := fn(&got)
			assert.False(t, got.Archived)
			return got, err
		}).Once()
		f.meta.EXPECT().Rename(ctx, repo.ID, old, newName).RunAndReturn(func(context.Context, domain.RepoID, domain.RepoName, domain.RepoName) (domain.Repo, error) {
			order = append(order, "rename")
			return renamed, nil
		}).Once()
		f.bus.EXPECT().Publish(ctx, mock.Anything).Run(func(_ context.Context, ev domain.Event) {
			order = append(order, ev.EventKind())
		}).Return().Times(2)
		got, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName, Archived: ptr(false)})
		require.NoError(t, err)
		assert.Equal(t, newName, got.Name)
		assert.Equal(t, []string{"unarchive", "rename", "repo.updated", "repo.renamed"}, order)
	})

	t.Run("a rename with a visibility change carries the visibility before it", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		private := repo
		private.Visibility = domain.VisibilityPrivate
		public := renamed // the store answers the rename with the stored visibility
		f.meta.EXPECT().Get(ctx, old).Return(private, nil).Once()
		f.meta.EXPECT().Get(ctx, newName).Return(domain.Repo{}, domain.ErrNotFound).Once()
		expectRepoMutation(t, f.meta, private, mock.Anything)
		f.meta.EXPECT().Rename(ctx, repo.ID, old, newName).Return(public, nil).Once()
		f.bus.EXPECT().Publish(ctx, mock.AnythingOfType("domain.RepoUpdated")).Return().Once()
		f.bus.EXPECT().Publish(ctx, domain.RepoRenamed{
			RepoID: repo.ID, OldName: old, Repo: newName, At: now,
			Visibility: domain.VisibilityPublic, Previous: domain.VisibilityPrivate, CreatedAt: repo.CreatedAt,
		}).Return().Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName, Visibility: ptr(domain.VisibilityPublic)})
		require.NoError(t, err)
	})

	t.Run("an invalid name is refused", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &domain.RepoName{}})
		assert.ErrorIs(t, err, domain.ErrInvalidName)
	})

	t.Run("a name another repository has is taken, and nothing is written", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		f.meta.EXPECT().Get(ctx, newName).Return(domain.Repo{ID: "other", Name: newName}, nil).Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName, Description: ptr("x")})
		assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	})

	t.Run("a name taken between the check and the rename is taken", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		f.meta.EXPECT().Get(ctx, newName).Return(domain.Repo{}, domain.ErrNotFound).Once()
		f.meta.EXPECT().Rename(ctx, repo.ID, old, newName).Return(domain.Repo{}, domain.ErrAlreadyExists).Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName})
		assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	})

	t.Run("another invalid field writes nothing", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		f.meta.EXPECT().Get(ctx, newName).Return(domain.Repo{}, domain.ErrNotFound).Maybe()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName, Description: ptr("a\nb")})
		assert.ErrorIs(t, err, domain.ErrInvalid)
	})

	t.Run("a rename that fails after the metadata was stored publishes the update and fails", func(t *testing.T) {
		t.Parallel()
		f := renameFixture(t, true)
		boom := errors.New("boom")
		f.meta.EXPECT().Get(ctx, old).Return(repo, nil).Once()
		f.meta.EXPECT().Get(ctx, newName).Return(domain.Repo{}, domain.ErrNotFound).Once()
		expectRepoMutation(t, f.meta, repo, mock.Anything)
		f.meta.EXPECT().Rename(ctx, repo.ID, old, newName).Return(domain.Repo{}, boom).Once()
		f.bus.EXPECT().Publish(ctx, mock.AnythingOfType("domain.RepoUpdated")).Return().Once()
		_, err := f.repos.Update(ctx, admin, old, ports.UpdateRepoParams{NewName: &newName, Description: ptr("x")})
		assert.ErrorIs(t, err, boom)
	})
}

// The rename readiness is optional: a Repos built without it refuses every
// rename, never panics.
func TestReposWithoutRenameReadinessRefusesRenames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	meta := mocks.NewRepoMetaStore(t)
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(now).Maybe()
	repos := usecase.NewRepos(meta, mocks.NewGitRepos(t), mocks.NewEventBus(t), clock)
	old, newName := name(t, "tools"), name(t, "kit")
	meta.EXPECT().Get(ctx, old).Return(domain.Repo{ID: testRepoID("tools"), Name: old}, nil).Once()
	_, err := repos.Update(ctx, domain.Root(), old, ports.UpdateRepoParams{NewName: &newName})
	assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
}
