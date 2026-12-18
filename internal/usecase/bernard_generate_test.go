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
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/usecase"
)

func TestBernardSetGenerateAndClear(t *testing.T) {
	r := newBernardRig(t, "0 6 * * *")
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil).Twice()
	r.store.EXPECT().List(mock.Anything).RunAndReturn(func(_ context.Context) ([]domain.RepoDeps, error) {
		return []domain.RepoDeps{r.rec}, nil
	}).Twice()
	ctx := t.Context()
	owner := domain.Owner()
	g := domain.DependencyGenerate{Command: "make generate", Paths: []string{"**/*_templ.go"}}
	r.rec.AutoOpenDisabled = true
	require.NoError(t, r.b.SetGenerate(ctx, owner, r.repo, g))
	list, err := r.b.List(ctx, owner, r.repo)
	require.NoError(t, err)
	require.Len(t, list, 1, "a configured repo is readable without pending updates")
	require.Equal(t, &g, list[0].Generate)
	require.NoError(t, r.b.SetGenerate(ctx, owner, r.repo, domain.DependencyGenerate{Paths: []string{"/ignored-on-clear"}}))
	list, err = r.b.List(ctx, owner, r.repo)
	require.NoError(t, err)
	require.Empty(t, list)
	require.Nil(t, r.rec.Generate)
	require.True(t, r.rec.AutoOpenDisabled)
	require.Equal(t, 2, r.changedCount())
}

func TestBernardSetGenerateRefusals(t *testing.T) {
	r := newBernardRig(t, "0 6 * * *")
	ctx := t.Context()
	g := domain.DependencyGenerate{Command: "make generate"}
	require.ErrorIs(t, r.b.SetGenerate(ctx, domain.Anonymous(), r.repo, g), domain.ErrNotFound)
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil).Once()
	require.ErrorIs(t, r.b.SetGenerate(ctx, domain.Owner(), r.repo, g), domain.ErrInvalid)
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{}, domain.ErrNotFound).Once()
	require.ErrorIs(t, r.b.SetGenerate(ctx, domain.Owner(), r.repo, domain.DependencyGenerate{}), domain.ErrNotFound)
	r.store.AssertNotCalled(t, "MutateForRepo", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	require.Zero(t, r.changedCount())
}

func TestBernardSettingsDoNotWriteReplacement(t *testing.T) {
	t.Run("generate", func(t *testing.T) {
		assertBernardSettingRejectsReplacement(t, func(ctx context.Context, b *usecase.Bernard, repo domain.RepoName) error {
			g := domain.DependencyGenerate{Command: "make generate", Paths: []string{"docs/*.md"}}
			return b.SetGenerate(ctx, domain.Owner(), repo, g)
		})
	})
	t.Run("auto open", func(t *testing.T) {
		assertBernardSettingRejectsReplacement(t, func(ctx context.Context, b *usecase.Bernard, repo domain.RepoName) error {
			_, err := b.SetAutoOpen(ctx, domain.Owner(), repo, false)
			return err
		})
	})
}

// The owner's writes to the record of a repository replaced under its name
// after they were authorized do not land on the replacement.
func TestBernardOwnerWritesDoNotWriteReplacement(t *testing.T) {
	t.Run("snooze", func(t *testing.T) {
		assertBernardSettingRejectsReplacement(t, func(ctx context.Context, b *usecase.Bernard, repo domain.RepoName) error {
			_, err := b.Snooze(ctx, domain.Owner(), repo)
			return err
		})
	})
	t.Run("ignore", func(t *testing.T) {
		assertBernardSettingRejectsReplacement(t, func(ctx context.Context, b *usecase.Bernard, repo domain.RepoName) error {
			_, err := b.Ignore(ctx, domain.Owner(), repo, "", nil)
			return err
		})
	})
	t.Run("split", func(t *testing.T) {
		assertBernardSettingRejectsReplacement(t, func(ctx context.Context, b *usecase.Bernard, repo domain.RepoName) error {
			_, err := b.Split(ctx, domain.Owner(), repo, domain.DepName{Ecosystem: domain.EcosystemGoMod, Name: "a/b"}, true)
			return err
		})
	})
}

func assertBernardSettingRejectsReplacement(t *testing.T, set func(context.Context, *usecase.Bernard, domain.RepoName) error) {
	t.Helper()
	r := newBernardRig(t, "0 6 * * *")
	ctx := t.Context()
	store, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	original := domain.Repo{ID: domain.NewRepoID(), Name: r.repo, Visibility: domain.VisibilityPrivate, CreatedAt: time.Now()}
	replacement := original
	replacement.ID = domain.NewRepoID()
	require.NoError(t, store.Create(ctx, original))
	r.meta.EXPECT().Get(mock.Anything, r.repo).RunAndReturn(func(ctx context.Context, repo domain.RepoName) (domain.Repo, error) {
		got, err := store.Get(ctx, repo)
		require.NoError(t, err)
		require.NoError(t, deleteNamed(ctx, store, repo))
		require.NoError(t, store.Create(ctx, replacement))
		return got, nil
	}).Once()
	b, err := usecase.NewBernard(usecase.BernardConfig{
		Store: store.Deps(), Meta: r.meta, Reader: r.reader, Bus: r.bus, Clock: r.clock,
		Registry: func() ports.DepsRegistry { return r.reg }, CheckAt: "0 6 * * *",
	})
	require.NoError(t, err)
	err = set(ctx, b, r.repo)
	require.ErrorIs(t, err, domain.ErrNotFound, "the repository authorized is gone")
	records, err := store.Deps().List(ctx)
	require.NoError(t, err)
	require.Empty(t, records, "the replacement must not receive any record")
	require.Zero(t, r.changedCount())
}
