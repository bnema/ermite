// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// CurrentName follows a former name to the current name of its repository,
// for whoever may read that repository; to anyone else it is not found, like
// a missing repository.
func TestCurrentName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	old, kit := name(t, "tools"), name(t, "kit")
	id := testRepoID("kit")
	priv := domain.Repo{ID: id, Name: kit, Visibility: domain.VisibilityPrivate}
	pub := domain.Repo{ID: id, Name: kit, Visibility: domain.VisibilityPublic}

	tests := []struct {
		name string
		p    domain.Principal
		repo domain.Repo
		want error
	}{
		{"public, anonymous", domain.Anonymous(), pub, nil},
		{"private, root", domain.Root(), priv, nil},
		{"private, reader of all", tokenPrincipal(domain.ScopeRepoRead), priv, nil},
		{"private, reader of the current name", tokenPrincipal(domain.ScopeRepoRead, "kit"), priv, nil},
		{"private, reader of another repository", tokenPrincipal(domain.ScopeRepoRead, "other"), priv, domain.ErrNotFound},
		{"private, anonymous", domain.Anonymous(), priv, domain.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.meta.EXPECT().LookupFormerName(ctx, old).Return(id, nil).Once()
			f.meta.EXPECT().GetByID(ctx, id).Return(tt.repo, nil).Once()
			got, err := f.repos.CurrentName(ctx, tt.p, old)
			if tt.want != nil {
				require.ErrorIs(t, err, tt.want)
				assert.True(t, got.IsZero())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, kit, got)
		})
	}

	t.Run("no former name", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().LookupFormerName(ctx, old).Return("", domain.ErrNotFound).Once()
		_, err := f.repos.CurrentName(ctx, domain.Root(), old)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("repository deleted meanwhile", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().LookupFormerName(ctx, old).Return(id, nil).Once()
		f.meta.EXPECT().GetByID(ctx, id).Return(domain.Repo{}, domain.ErrNotFound).Once()
		_, err := f.repos.CurrentName(ctx, domain.Root(), old)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("store failures are returned", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("boom")
		f := newFixture(t)
		f.meta.EXPECT().LookupFormerName(ctx, old).Return("", boom).Once()
		_, err := f.repos.CurrentName(ctx, domain.Root(), old)
		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrNotFound)

		f = newFixture(t)
		f.meta.EXPECT().LookupFormerName(ctx, old).Return(id, nil).Once()
		f.meta.EXPECT().GetByID(ctx, id).Return(domain.Repo{}, boom).Once()
		_, err = f.repos.CurrentName(ctx, domain.Root(), old)
		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("the zero name is invalid", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		_, err := f.repos.CurrentName(ctx, domain.Root(), domain.RepoName{})
		assert.ErrorIs(t, err, domain.ErrInvalidName)
	})
}

// A push never creates a repository on a live former name: that name leads to
// the renamed repository. A failure to tell creates nothing either.
func TestPushesOpenDoesNotCreateOnAFormerName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	old := name(t, "tools")

	t.Run("a former name is not found", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t) // no Stage, Create or Publish expected
		f.meta.EXPECT().Get(ctx, old).Return(domain.Repo{}, domain.ErrNotFound).Once()
		f.meta.EXPECT().LookupFormerName(ctx, old).Return(testRepoID("kit"), nil).Once()
		_, err := f.pushes.Open(ctx, domain.Root(), old, true)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("a lookup failure is returned", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("boom")
		f := newPushFixture(t)
		f.meta.EXPECT().Get(ctx, old).Return(domain.Repo{}, domain.ErrNotFound).Once()
		f.meta.EXPECT().LookupFormerName(ctx, old).Return("", boom).Once()
		_, err := f.pushes.Open(ctx, domain.Root(), old, true)
		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("without create the former name is not looked up", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.meta.EXPECT().Get(ctx, old).Return(domain.Repo{}, domain.ErrNotFound).Once()
		_, err := f.pushes.Open(ctx, domain.Root(), old, false)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
}

// The REST subset follows a former name under the owner of the forge only,
// matched as GitHub does (case aside), with the read rule of CurrentName.
func TestCICurrentRepoName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	old, kit := name(t, "tools"), name(t, "kit")
	id := testRepoID("kit")
	priv := domain.Repo{ID: id, Name: kit, Visibility: domain.VisibilityPrivate}

	t.Run("a former name under the owner", func(t *testing.T) {
		t.Parallel()
		u := newCIUnit(t, nil)
		u.meta.EXPECT().LookupFormerName(ctx, old).Return(id, nil).Once()
		u.meta.EXPECT().GetByID(ctx, id).Return(priv, nil).Once()
		got, err := u.ci.CurrentRepoName(ctx, domain.Root(), "OWNER", "Tools")
		require.NoError(t, err)
		assert.Equal(t, "kit", got)
	})
	t.Run("unreadable", func(t *testing.T) {
		t.Parallel()
		u := newCIUnit(t, nil)
		u.meta.EXPECT().LookupFormerName(ctx, old).Return(id, nil).Once()
		u.meta.EXPECT().GetByID(ctx, id).Return(priv, nil).Once()
		_, err := u.ci.CurrentRepoName(ctx, domain.Anonymous(), "owner", "tools")
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("another owner or no name: nothing is looked up", func(t *testing.T) {
		t.Parallel()
		u := newCIUnit(t, nil)
		_, err := u.ci.CurrentRepoName(ctx, domain.Root(), "other", "tools")
		require.ErrorIs(t, err, domain.ErrNotFound)
		_, err = u.ci.CurrentRepoName(ctx, domain.Root(), "owner", "..")
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
}
