// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
)

// replaceRepo deletes the repository and creates another one under its name.
func replaceRepo(t *testing.T, s *kvstore.Store, n domain.RepoName) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.Delete(ctx, n))
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
}

// bumpRepo writes the repository's metadata: a new version, the same ID.
func bumpRepo(t *testing.T, s *kvstore.Store, n domain.RepoName) {
	t.Helper()
	_, err := s.Mutate(context.Background(), n, func(r *domain.Repo) (bool, error) {
		r.ActiveAt = r.ActiveAt.Add(time.Minute)
		return true, nil
	})
	require.NoError(t, err)
}

func pinStore(t *testing.T) (*kvstore.Store, domain.RepoName) {
	t.Helper()
	s := openStore(t, t.TempDir())
	n := name(t, "proj")
	require.NoError(t, s.Create(context.Background(), domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	return s, n
}

// A dependency write for a repository replaced under its name while it runs
// is domain.ErrConflict: its retry does not land on the replacement, which
// has no record. A metadata write in between is retried.
func TestDepsMutateDoesNotMoveToAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinStore(t)
	d := s.Deps()
	calls := 0
	_, err := d.Mutate(ctx, n, func(r *domain.RepoDeps) (bool, error) {
		calls++
		if calls == 1 {
			replaceRepo(t, s, n)
		}
		r.Base().MR = 9
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	assert.Equal(t, 1, calls, "not run again for the replacement")
	got, err := d.Get(ctx, n)
	require.NoError(t, err)
	assert.Zero(t, got.Base().MR)
	list, err := d.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, list, "the replacement has no dependency record")

	calls = 0
	got, err = d.Mutate(ctx, n, func(r *domain.RepoDeps) (bool, error) {
		calls++
		if calls == 1 {
			bumpRepo(t, s, n)
		}
		r.Base().MR = 9
		return true, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "a metadata write is retried")
	assert.EqualValues(t, 9, got.Base().MR)
}

func TestDepsIgnoreDoesNotMoveToAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinStore(t)
	d := s.Deps()
	ref := domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.0"}
	once := false
	restore := kvstore.SetAfterScopeResolved(func() {
		if !once {
			once = true
			replaceRepo(t, s, n)
		}
	})
	defer restore()
	require.ErrorIs(t, d.Ignore(ctx, n, []domain.DepRef{ref}), domain.ErrConflict)
	restore()
	ok, err := d.IsIgnored(ctx, n, ref)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Zero(t, s.CountKeysForTest(ctx, "dign/"))

	once = false
	restore = kvstore.SetAfterScopeResolved(func() {
		if !once {
			once = true
			bumpRepo(t, s, n)
		}
	})
	defer restore()
	require.NoError(t, d.Ignore(ctx, n, []domain.DepRef{ref}), "a metadata write is retried")
	ok, err = d.IsIgnored(ctx, n, ref)
	require.NoError(t, err)
	assert.True(t, ok)
}

// A mirror config written for a repository replaced under its name while the
// write runs is domain.ErrConflict, and the replacement has no config; a
// metadata write in between is retried.
func TestMirrorWriteDoesNotMoveToAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinStore(t)
	once := false
	restore := kvstore.SetAfterScopeResolved(func() {
		if !once {
			once = true
			replaceRepo(t, s, n)
		}
	})
	defer restore()
	cfg := domain.MirrorRepoConfig{Repo: n, URL: "git@example.org:old", UpdatedAt: created}
	require.ErrorIs(t, s.PutRepoConfig(ctx, cfg), domain.ErrConflict)
	restore()
	_, err := s.GetRepoConfig(ctx, n)
	require.ErrorIs(t, err, domain.ErrNotFound)
	configs, err := s.ListRepoConfigs(ctx)
	require.NoError(t, err)
	assert.Empty(t, configs)

	once = false
	restore = kvstore.SetAfterScopeResolved(func() {
		if !once {
			once = true
			bumpRepo(t, s, n)
		}
	})
	defer restore()
	require.NoError(t, s.PutRepoConfig(ctx, cfg), "a metadata write is retried")
	got, err := s.GetRepoConfig(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, cfg.URL, got.URL)
}

// The repository records of the mirror refuse a zero name, which names no
// repository, before building a key; the global records do not take one.
func TestMirrorRepoRecordsRefuseAZeroName(t *testing.T) {
	ctx := context.Background()
	s, _ := pinStore(t)
	var zero domain.RepoName
	require.ErrorIs(t, s.PutRepoConfig(ctx, domain.MirrorRepoConfig{URL: "git@example.org:x"}), domain.ErrInvalidName)
	require.ErrorIs(t, s.PutStatus(ctx, domain.MirrorStatus{State: domain.MirrorFailing}), domain.ErrInvalidName)
	require.ErrorIs(t, s.PutSnapshot(ctx, zero, domain.MirrorSnapshot{URL: "git@example.org:x"}), domain.ErrInvalidName)
	_, err := s.GetRepoConfig(ctx, zero)
	require.ErrorIs(t, err, domain.ErrInvalidName)
	_, err = s.GetStatus(ctx, zero)
	require.ErrorIs(t, err, domain.ErrInvalidName)
	_, err = s.GetSnapshot(ctx, zero)
	require.ErrorIs(t, err, domain.ErrInvalidName)
	require.ErrorIs(t, s.DeleteRepoConfig(ctx, zero), domain.ErrInvalidName)
	assert.Zero(t, s.CountKeysForTest(ctx, "mirror/"))

	require.NoError(t, s.PutGlobal(ctx, domain.MirrorGlobalConfig{Enabled: true, URLTemplate: "git@example.org:{repo}", UpdatedAt: created}))
	g, err := s.GetGlobal(ctx)
	require.NoError(t, err)
	assert.True(t, g.Enabled)
	assert.Equal(t, 1, s.CountKeysForTest(ctx, "mirror/"))
}
