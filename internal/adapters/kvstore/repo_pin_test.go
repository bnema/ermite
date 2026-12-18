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

// pinRef is the dependency the pinned writes ignore.
var pinRef = domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.0"}

// repoIDOf returns the ID of the repository named n.
func repoIDOf(t *testing.T, s *kvstore.Store, n domain.RepoName) domain.RepoID {
	t.Helper()
	r, err := s.Get(context.Background(), n)
	require.NoError(t, err)
	return r.ID
}

func pinStore(t *testing.T) (*kvstore.Store, domain.RepoName) {
	t.Helper()
	s := openStore(t, t.TempDir())
	n := name(t, "proj")
	require.NoError(t, s.Create(context.Background(), domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	return s, n
}

// A dependency write authorized on a repository replaced under its name
// before it runs is domain.ErrNotFound: fn never sees the replacement's
// record, and nothing lands on it.
func TestDepsMutateForRepoRefusesAReplacementBeforeTheFirstAttempt(t *testing.T) {
	ctx := context.Background()
	s, n := pinStore(t)
	d := s.Deps()
	id := repoIDOf(t, s, n)
	replaceRepo(t, s, n)
	_, err := d.MutateForRepo(ctx, n, id, func(r *domain.RepoDeps) (bool, error) {
		t.Error("ran for the replacement")
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = d.MutateForRepo(ctx, n, "", func(*domain.RepoDeps) (bool, error) {
		t.Error("ran without an ID")
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.ErrorIs(t, d.IgnoreForRepo(ctx, n, id, []domain.DepRef{pinRef}), domain.ErrNotFound)
	list, err := d.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, list, "the replacement has no dependency record")
	ok, err := d.IsIgnored(ctx, n, pinRef)
	require.NoError(t, err)
	assert.False(t, ok, "the replacement ignores nothing")
}

// A dependency write whose repository is replaced between its first attempt
// and its retry is domain.ErrNotFound: the retry does not land on the
// replacement. A metadata write in between is retried.
func TestDepsMutateForRepoDoesNotMoveToAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinStore(t)
	d := s.Deps()
	id := repoIDOf(t, s, n)
	calls := 0
	got, err := d.MutateForRepo(ctx, n, id, func(r *domain.RepoDeps) (bool, error) {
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
	assert.Equal(t, id, got.RepoID)

	calls = 0
	_, err = d.MutateForRepo(ctx, n, id, func(r *domain.RepoDeps) (bool, error) {
		calls++
		if calls == 1 {
			replaceRepo(t, s, n)
		}
		r.Base().MR = 10
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, calls, "not run again for the replacement")
	list, err := d.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, list, "the replacement has no dependency record")
}

// The mirror records of a repository replaced under its name after the
// write was authorized are not written for the replacement: every write is
// domain.ErrNotFound, and the replacement's own config stays.
func TestMirrorWritesRefuseAReplacementBeforeTheFirstAttempt(t *testing.T) {
	ctx := context.Background()
	s, n := pinStore(t)
	id := repoIDOf(t, s, n)
	replaceRepo(t, s, n)
	newID := repoIDOf(t, s, n)
	kept := domain.MirrorRepoConfig{Repo: n, URL: "git@example.org:new", UpdatedAt: created}
	require.NoError(t, s.PutRepoConfig(ctx, n, newID, kept))

	require.ErrorIs(t, s.PutRepoConfig(ctx, n, id, domain.MirrorRepoConfig{Repo: n, URL: "git@example.org:old"}), domain.ErrNotFound)
	require.ErrorIs(t, s.PutStatus(ctx, n, id, domain.MirrorStatus{Repo: n, State: domain.MirrorFailing}), domain.ErrNotFound)
	require.ErrorIs(t, s.PutSnapshot(ctx, n, id, domain.MirrorSnapshot{URL: "git@example.org:old"}), domain.ErrNotFound)
	require.ErrorIs(t, s.DeleteRepoConfig(ctx, n, id), domain.ErrNotFound)
	require.ErrorIs(t, s.PutStatus(ctx, n, "", domain.MirrorStatus{Repo: n, State: domain.MirrorFailing}), domain.ErrNotFound)

	got, err := s.GetRepoConfig(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, kept, got, "the replacement's config is neither overwritten nor deleted")
	_, err = s.GetStatus(ctx, n)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.GetSnapshot(ctx, n)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// The repository records of the mirror refuse a zero name, which names no
// repository, before building a key; the global records do not take one.
func TestMirrorRepoRecordsRefuseAZeroName(t *testing.T) {
	ctx := context.Background()
	s, _ := pinStore(t)
	var zero domain.RepoName
	id := domain.NewRepoID()
	require.ErrorIs(t, s.PutRepoConfig(ctx, zero, id, domain.MirrorRepoConfig{URL: "git@example.org:x"}), domain.ErrInvalidName)
	require.ErrorIs(t, s.PutStatus(ctx, zero, id, domain.MirrorStatus{State: domain.MirrorFailing}), domain.ErrInvalidName)
	require.ErrorIs(t, s.PutSnapshot(ctx, zero, id, domain.MirrorSnapshot{URL: "git@example.org:x"}), domain.ErrInvalidName)
	_, err := s.GetRepoConfig(ctx, zero)
	require.ErrorIs(t, err, domain.ErrInvalidName)
	_, err = s.GetStatus(ctx, zero)
	require.ErrorIs(t, err, domain.ErrInvalidName)
	_, err = s.GetSnapshot(ctx, zero)
	require.ErrorIs(t, err, domain.ErrInvalidName)
	require.ErrorIs(t, s.DeleteRepoConfig(ctx, zero, id), domain.ErrInvalidName)
	assert.Zero(t, s.CountKeysForTest(ctx, "mirror/"))

	require.NoError(t, s.PutGlobal(ctx, domain.MirrorGlobalConfig{Enabled: true, URLTemplate: "git@example.org:{repo}", UpdatedAt: created}))
	g, err := s.GetGlobal(ctx)
	require.NoError(t, err)
	assert.True(t, g.Enabled)
	assert.Equal(t, 1, s.CountKeysForTest(ctx, "mirror/"))
}
