// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"fmt"
	"strings"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// formerNamesOf is the reverse index of the repository of ID id.
func formerNamesOf(t *testing.T, s *Store, id domain.RepoID) []string {
	t.Helper()
	return readFormerNames(context.Background(), s.db, scopeOf(id)).names
}

// renameKeys are the rename records of the store, as name → ID.
func renameKeys(t *testing.T, s *Store) map[string]domain.RepoID {
	t.Helper()
	ctx := context.Background()
	out := map[string]domain.RepoID{}
	for k, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(formerNamePrefix)) {
		out[strings.TrimPrefix(string(k), formerNamePrefix)] = domain.RepoID(item.Value)
	}
	return out
}

func requireFormerName(t *testing.T, s *Store, name domain.RepoName, want domain.RepoID) {
	t.Helper()
	got, err := s.LookupFormerName(context.Background(), name)
	require.NoError(t, err, "former name %s", name)
	assert.Equal(t, want, got, "former name %s", name)
}

func requireNoFormerName(t *testing.T, s *Store, name domain.RepoName) {
	t.Helper()
	_, err := s.LookupFormerName(context.Background(), name)
	require.ErrorIs(t, err, domain.ErrNotFound, "former name %s", name)
}

// A→B→C leaves both former names on the current repository; renaming back
// C→A takes the record of A away and records C.
func TestRenameChainAndBack(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	a, b, c := mustRepoName(t, "a"), mustRepoName(t, "b"), mustRepoName(t, "c")
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: a, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	requireNoFormerName(t, s, a)

	got, err := s.Rename(ctx, id, b)
	require.NoError(t, err)
	assert.Equal(t, b, got.Name)
	assert.Equal(t, id, got.ID)
	got, err = s.Rename(ctx, id, c)
	require.NoError(t, err)
	assert.Equal(t, c, got.Name)

	stored, err := s.Get(ctx, c)
	require.NoError(t, err)
	assert.Equal(t, id, stored.ID)
	assert.Equal(t, c, stored.Name, "the record holds the new name")
	for _, n := range []domain.RepoName{a, b} {
		_, err := s.Get(ctx, n)
		require.ErrorIs(t, err, domain.ErrNotFound)
		requireFormerName(t, s, n, id)
	}
	requireNoFormerName(t, s, c)
	assert.Equal(t, []string{"a", "b"}, formerNamesOf(t, s, id))

	_, err = s.Rename(ctx, id, a)
	require.NoError(t, err)
	assert.Equal(t, map[string]domain.RepoID{"b": id, "c": id}, renameKeys(t, s))
	assert.Equal(t, []string{"b", "c"}, formerNamesOf(t, s, id))
	requireNoFormerName(t, s, a)
	byID, err := s.GetByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, a, byID.Name)
}

// The same name is a no-op: it returns the repository and writes nothing.
func TestRenameToTheSameNameWritesNothing(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	before, ok := s.db.Get(ctx, repoKey(n))
	require.True(t, ok)
	got, err := s.Rename(ctx, id, n)
	require.NoError(t, err)
	assert.Equal(t, n, got.Name)
	assert.Equal(t, id, got.ID)
	after, ok := s.db.Get(ctx, repoKey(n))
	require.True(t, ok)
	assert.Equal(t, before.Version, after.Version)
	assert.Empty(t, renameKeys(t, s))
	assert.Zero(t, s.CountKeysForTest(ctx, formerNamesPrefix))
}

// A name held by another repository is domain.ErrAlreadyExists; a missing
// repository, an invalid ID and a fenced one are domain.ErrNotFound; none
// writes anything.
func TestRenameRefusals(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	other := mustRepoName(t, "other")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: other, Visibility: domain.VisibilityPrivate}))

	_, err := s.Rename(ctx, id, other)
	require.ErrorIs(t, err, domain.ErrAlreadyExists)
	for _, missing := range []domain.RepoID{domain.NewRepoID(), "a/b", ""} {
		_, err = s.Rename(ctx, missing, mustRepoName(t, "free"))
		require.ErrorIs(t, err, domain.ErrNotFound, "ID %q", missing)
	}
	_, err = s.fenceRepo(ctx, n, id)
	require.NoError(t, err)
	_, err = s.Rename(ctx, id, mustRepoName(t, "free"))
	require.ErrorIs(t, err, domain.ErrNotFound, "a repository being deleted is not renamed")

	_, err = s.Get(ctx, n)
	require.NoError(t, err)
	_, err = s.Get(ctx, mustRepoName(t, "free"))
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, renameKeys(t, s))
	assert.Zero(t, s.CountKeysForTest(ctx, formerNamesPrefix))
}

// A rename built on a snapshot that a write has moved since conflicts and
// writes nothing: the fence, the record, the reservation, the new name and
// the rename records are all read in that snapshot.
func TestRenameOnAStaleSnapshotConflicts(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID)
	}{
		{"fenced", func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID) {
			_, err := s.fenceRepo(ctx, n, id)
			require.NoError(t, err)
		}},
		{"record mutated", func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID) {
			_, err := s.MutateForRepo(ctx, n, id, func(r *domain.Repo) (bool, error) {
				r.PushedAt = rekeyCreated
				return true, nil
			})
			require.NoError(t, err)
		}},
		{"new name taken", func(t *testing.T, s *Store, _ domain.RepoName, _ domain.RepoID) {
			require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: mustRepoName(t, "target"), Visibility: domain.VisibilityPrivate}))
		}},
		{"former name recorded", func(t *testing.T, s *Store, _ domain.RepoName, _ domain.RepoID) {
			other := domain.NewRepoID()
			require.NoError(t, s.Create(ctx, domain.Repo{ID: other, Name: mustRepoName(t, "target"), Visibility: domain.VisibilityPrivate}))
			_, err := s.Rename(ctx, other, mustRepoName(t, "elsewhere"))
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, n := pinRepo(t)
			id := scopeOfRepo(t, s, n).id()
			snap := s.db.Snapshot(ctx)
			tc.write(t, s, n, id)
			_, err := s.renameOnce(ctx, snap, id, mustRepoName(t, "target"))
			require.ErrorIs(t, err, kv.ErrConflict)
			got, err := s.Get(ctx, n)
			require.NoError(t, err, "the old name is kept")
			assert.Equal(t, id, got.ID)
			_, ok := s.db.Get(ctx, formerNameKey(n.String()))
			assert.False(t, ok, "no rename record of the old name")
		})
	}
}

// Another repository created under a former name reclaims it: the name leads
// to the new repository only, and the renamed one drops it from its reverse
// index. Renaming a third repository onto a former name reclaims it too.
func TestCreateReclaimsAFormerName(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	a, b, c := mustRepoName(t, "a"), mustRepoName(t, "b"), mustRepoName(t, "c")
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: a, Visibility: domain.VisibilityPrivate}))
	_, err := s.Rename(ctx, id, b)
	require.NoError(t, err)
	_, err = s.Rename(ctx, id, c)
	require.NoError(t, err)

	newB := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: newB, Name: b, Visibility: domain.VisibilityPrivate}))
	requireNoFormerName(t, s, b)
	got, err := s.Get(ctx, b)
	require.NoError(t, err)
	assert.Equal(t, newB, got.ID)
	assert.NotEqual(t, id, got.ID)
	assert.Equal(t, []string{"a"}, formerNamesOf(t, s, id))
	requireFormerName(t, s, a, id)

	third := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: third, Name: mustRepoName(t, "d"), Visibility: domain.VisibilityPrivate}))
	_, err = s.Rename(ctx, third, a)
	require.NoError(t, err)
	requireNoFormerName(t, s, a)
	assert.Empty(t, formerNamesOf(t, s, id))
	assert.Equal(t, map[string]domain.RepoID{"d": third}, renameKeys(t, s))
	_, ok := s.db.Get(ctx, formerNamesKey(scopeOf(id)))
	assert.False(t, ok, "an empty reverse index is removed")
}

// Delete removes every rename record of the repository and its reverse
// index, and none of another repository's; a former name of a repository
// being deleted leads nowhere.
func TestDeleteRemovesTheRenameRecords(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	id, other := domain.NewRepoID(), domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "a"), Visibility: domain.VisibilityPrivate}))
	require.NoError(t, s.Create(ctx, domain.Repo{ID: other, Name: mustRepoName(t, "x"), Visibility: domain.VisibilityPrivate}))
	for _, n := range []string{"b", "c", "d"} {
		_, err := s.Rename(ctx, id, mustRepoName(t, n))
		require.NoError(t, err)
	}
	_, err := s.Rename(ctx, other, mustRepoName(t, "y"))
	require.NoError(t, err)

	_, err = s.fenceRepo(ctx, mustRepoName(t, "d"), id)
	require.NoError(t, err)
	requireNoFormerName(t, s, mustRepoName(t, "a"))
	require.NoError(t, s.Delete(ctx, mustRepoName(t, "d"), id))

	assert.Equal(t, map[string]domain.RepoID{"x": other}, renameKeys(t, s))
	_, ok := s.db.Get(ctx, formerNamesKey(scopeOf(id)))
	assert.False(t, ok)
	assert.Equal(t, []string{"x"}, formerNamesOf(t, s, other))
	requireFormerName(t, s, mustRepoName(t, "x"), other)
}

// A repository keeps its maxFormerNames most recent former names: a rename
// past the cap drops the oldest one and its record.
func TestRenameKeepsABoundedNumberOfFormerNames(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	id := domain.NewRepoID()
	name := func(i int) domain.RepoName { return mustRepoName(t, fmt.Sprintf("n%02d", i)) }
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: name(0), Visibility: domain.VisibilityPrivate}))
	const renames = maxFormerNames + 2
	for i := 1; i <= renames; i++ {
		_, err := s.Rename(ctx, id, name(i))
		require.NoError(t, err)
	}
	var want []string
	for i := renames - maxFormerNames; i < renames; i++ {
		want = append(want, name(i).String())
	}
	assert.Equal(t, want, formerNamesOf(t, s, id))
	assert.Len(t, renameKeys(t, s), maxFormerNames)
	requireNoFormerName(t, s, name(0))
	requireNoFormerName(t, s, name(1))
	requireFormerName(t, s, name(2), id)
	requireFormerName(t, s, name(renames-1), id)
}

// LookupFormerName resolves no live name, even one with a stale record.
func TestLookupFormerNameIgnoresALiveName(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	var b kv.Batch
	b.Put(formerNameKey(n.String()), []byte(id))
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)
	requireNoFormerName(t, s, n)
	requireNoFormerName(t, s, mustRepoName(t, "never"))
}
