// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

func TestBernardSetGenerateAndClear(t *testing.T) {
	r := newBernardRig(t, "0 6 * * *")
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo}, nil).Twice()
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
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo}, nil).Once()
	require.ErrorIs(t, r.b.SetGenerate(ctx, domain.Owner(), r.repo, g), domain.ErrInvalid)
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{}, domain.ErrNotFound).Once()
	require.ErrorIs(t, r.b.SetGenerate(ctx, domain.Owner(), r.repo, domain.DependencyGenerate{}), domain.ErrNotFound)
	r.store.AssertNotCalled(t, "Mutate", mock.Anything, mock.Anything, mock.Anything)
	require.Zero(t, r.changedCount())
}
