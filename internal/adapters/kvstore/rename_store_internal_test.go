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

	got, err := s.Rename(ctx, id, a, b)
	require.NoError(t, err)
	assert.Equal(t, b, got.Name)
	assert.Equal(t, id, got.ID)
	got, err = s.Rename(ctx, id, b, c)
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

	_, err = s.Rename(ctx, id, c, a)
	require.NoError(t, err)
	assert.Equal(t, map[string]domain.RepoID{"b": id, "c": id}, renameKeys(t, s))
	assert.Equal(t, []string{"b", "c"}, formerNamesOf(t, s, id))
	requireNoFormerName(t, s, a)
	byID, err := s.GetByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, a, byID.Name)
}

// A rename of a name already moved by another request does not apply again or
// report the stale name as the previous one.
func TestRenameRequiresTheExpectedCurrentName(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	id := newRepo(t, s, "foo")
	foo, bar, baz := mustRepoName(t, "foo"), mustRepoName(t, "bar"), mustRepoName(t, "baz")
	_, err := s.Rename(ctx, id, foo, bar)
	require.NoError(t, err)
	_, err = s.Rename(ctx, id, foo, baz)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Rename(ctx, id, foo, bar)
	require.ErrorIs(t, err, domain.ErrNotFound)
	got, err := s.GetByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, bar, got.Name)
}

// The same name is a no-op: it returns the repository and writes nothing.
func TestRenameToTheSameNameWritesNothing(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	before, ok := s.db.Get(ctx, repoKey(n))
	require.True(t, ok)
	got, err := s.Rename(ctx, id, n, n)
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

	_, err := s.Rename(ctx, id, n, other)
	require.ErrorIs(t, err, domain.ErrAlreadyExists)
	for _, missing := range []domain.RepoID{domain.NewRepoID(), "a/b", ""} {
		_, err = s.Rename(ctx, missing, n, mustRepoName(t, "free"))
		require.ErrorIs(t, err, domain.ErrNotFound, "ID %q", missing)
	}
	_, err = s.fenceRepo(ctx, n, id)
	require.NoError(t, err)
	_, err = s.Rename(ctx, id, n, mustRepoName(t, "free"))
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
			_, err := s.Rename(ctx, other, mustRepoName(t, "target"), mustRepoName(t, "elsewhere"))
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, n := pinRepo(t)
			id := scopeOfRepo(t, s, n).id()
			snap := s.db.Snapshot(ctx)
			tc.write(t, s, n, id)
			_, err := s.renameOnce(ctx, snap, id, n, mustRepoName(t, "target"))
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
	_, err := s.Rename(ctx, id, a, b)
	require.NoError(t, err)
	_, err = s.Rename(ctx, id, b, c)
	require.NoError(t, err)

	newB := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: newB, Name: b, Visibility: domain.VisibilityPrivate}))
	assert.Equal(t, id, renameKeys(t, s)["b"], "the record waits for the claim")
	require.NoError(t, s.ClaimName(ctx, newB))
	requireNoFormerName(t, s, b)
	got, err := s.Get(ctx, b)
	require.NoError(t, err)
	assert.Equal(t, newB, got.ID)
	assert.NotEqual(t, id, got.ID)
	assert.Equal(t, []string{"a"}, formerNamesOf(t, s, id))
	requireFormerName(t, s, a, id)

	third := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: third, Name: mustRepoName(t, "d"), Visibility: domain.VisibilityPrivate}))
	_, err = s.Rename(ctx, third, mustRepoName(t, "d"), a)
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
	prev := "a"
	for _, n := range []string{"b", "c", "d"} {
		_, err := s.Rename(ctx, id, mustRepoName(t, prev), mustRepoName(t, n))
		require.NoError(t, err)
		prev = n
	}
	_, err := s.Rename(ctx, other, mustRepoName(t, "x"), mustRepoName(t, "y"))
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
		_, err := s.Rename(ctx, id, name(i-1), name(i))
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

// A repository created on a former name, then removed before it claims the
// name (a failed publish), leaves the redirect to the renamed repository.
func TestCreateRolledBackKeepsTheFormerName(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	x := newRepo(t, s, "a")
	rename(t, s, x, "b")
	newID := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: newID, Name: mustRepoName(t, "a"), Visibility: domain.VisibilityPrivate}))
	require.NoError(t, s.Delete(ctx, mustRepoName(t, "a"), newID))
	requireFormerName(t, s, mustRepoName(t, "a"), x)
	assert.Equal(t, []string{"a"}, formerNamesOf(t, s, x))
}

// Between Create and ClaimName, the live name wins over its pending record. A
// rename in that window moves the record to the renamed repository and frees
// the slot of the other repository's history.
func TestRenameBeforeClaimReleasesTheOtherHistory(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	x := newRepo(t, s, "a")
	rename(t, s, x, "b")
	n := domain.NewRepoID()
	a := mustRepoName(t, "a")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: n, Name: a, Visibility: domain.VisibilityPrivate}))
	requireNoFormerName(t, s, a)

	_, err := s.Rename(ctx, n, a, mustRepoName(t, "c"))
	require.NoError(t, err)
	assert.Empty(t, formerNamesOf(t, s, x), "x no longer counts a")
	assert.Equal(t, []string{"a"}, formerNamesOf(t, s, n))
	requireFormerName(t, s, a, n)
}

// ClaimName of a missing or fenced repository is not found; with no record,
// or a record that already points to the repository, it keeps its history.
func TestClaimNameEdges(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	require.ErrorIs(t, s.ClaimName(ctx, domain.NewRepoID()), domain.ErrNotFound)

	x := newRepo(t, s, "a")
	require.NoError(t, s.ClaimName(ctx, x), "no record: nothing to do")

	var b kv.Batch
	b.Put(formerNameKey("a"), []byte(x))
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, s.ClaimName(ctx, x))
	assert.NotContains(t, renameKeys(t, s), "a", "a record on its own live name is removed")

	_, err = s.fenceRepo(ctx, mustRepoName(t, "a"), x)
	require.NoError(t, err)
	require.ErrorIs(t, s.ClaimName(ctx, x), domain.ErrNotFound)
}

func TestFirstPushCannotReclaimName(t *testing.T) {
	s := openInternal(t)
	ctx := t.Context()
	snap := s.db.Snapshot(ctx)
	id := newRepo(t, s, "foo")
	rename(t, s, id, "bar")
	repo := domain.Repo{Name: mustRepoName(t, "foo"), ID: domain.NewRepoID(), Visibility: domain.VisibilityPrivate}
	val, err := encodeRepo(repo)
	require.NoError(t, err)
	require.ErrorIs(t, s.createOnce(ctx, snap, repo, val, true), kv.ErrConflict)
	require.ErrorIs(t, s.CreateOnPush(ctx, repo), domain.ErrNotFound)
	requireFormerName(t, s, repo.Name, id)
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

// newRepo creates a private repository named name and returns its ID.
func newRepo(t *testing.T, s *Store, name string) domain.RepoID {
	t.Helper()
	id := domain.NewRepoID()
	require.NoError(t, s.Create(context.Background(), domain.Repo{ID: id, Name: mustRepoName(t, name), Visibility: domain.VisibilityPrivate}))
	require.NoError(t, s.ClaimName(context.Background(), id))
	return id
}

func rename(t *testing.T, s *Store, id domain.RepoID, name string) {
	t.Helper()
	cur, err := s.GetByID(context.Background(), id)
	require.NoError(t, err)
	_, err = s.Rename(context.Background(), id, cur.Name, mustRepoName(t, name))
	require.NoError(t, err)
}

// A ClaimName built on a snapshot that a later write has moved conflicts and
// writes nothing: the rename record of the name and the reverse index of the
// repository it points to are read in that snapshot.
func TestReclaimOnAStaleSnapshotConflicts(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, s *Store, x domain.RepoID)
	}{
		// The other repository records one more former name: its reverse index
		// moves, the record of "a" does not.
		{"the other repository renames", func(t *testing.T, s *Store, x domain.RepoID) {
			rename(t, s, x, "c")
		}},
		// The record of "a" changes in place: only its version tells.
		{"the rename record changes", func(t *testing.T, s *Store, _ domain.RepoID) {
			var b kv.Batch
			b.Put(formerNameKey("a"), []byte(domain.NewRepoID()))
			_, err := s.db.Apply(ctx, &b)
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openInternal(t)
			x := newRepo(t, s, "a")
			rename(t, s, x, "b")
			id := domain.NewRepoID()
			require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "a"), Visibility: domain.VisibilityPrivate}))
			snap := s.db.Snapshot(ctx)
			tc.write(t, s, x)
			before := formerNamesOf(t, s, x)
			require.ErrorIs(t, s.claimOnce(ctx, snap, id), kv.ErrConflict)
			assert.Equal(t, before, formerNamesOf(t, s, x), "the reverse index is not rewritten")
			_, ok := s.db.Get(ctx, formerNameKey("a"))
			assert.True(t, ok, "the rename record is kept")
		})
	}
}

// A Rename built on a snapshot, after which another repository reclaimed a
// name of its history, conflicts on the reverse index: applied, it would list
// the reclaimed name again.
func TestRenameAfterAReclaimOfItsHistoryConflicts(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	x := newRepo(t, s, "a")
	rename(t, s, x, "b")
	snap := s.db.Snapshot(ctx)
	newRepo(t, s, "a")
	require.Empty(t, formerNamesOf(t, s, x))

	_, err := s.renameOnce(ctx, snap, x, mustRepoName(t, "b"), mustRepoName(t, "c"))
	require.ErrorIs(t, err, kv.ErrConflict)
	assert.Empty(t, formerNamesOf(t, s, x))
	got, err := s.GetByID(ctx, x)
	require.NoError(t, err)
	assert.Equal(t, "b", got.Name.String())
}

// The removal that Delete stages for the rename records, built on a snapshot
// that a later write has moved, conflicts and removes nothing: a rename that
// records one more former name (it would leave that record behind), or a
// Create that reclaims one of the names (the record it would remove is
// another repository's name now). In Delete the fence keeps renames out; the
// guard does not rely on it.
func TestFormerNamesDeleteOnAStaleSnapshotConflicts(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		renames []string // the names of x after "a", before the snapshot
		write   func(t *testing.T, s *Store, x domain.RepoID)
	}{
		{"a rename records a former name", []string{"b"}, func(t *testing.T, s *Store, x domain.RepoID) { rename(t, s, x, "c") }},
		{"a created repository claims a former name", []string{"b", "c"}, func(t *testing.T, s *Store, _ domain.RepoID) { newRepo(t, s, "a") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openInternal(t)
			x := newRepo(t, s, "a")
			for _, n := range tc.renames {
				rename(t, s, x, n)
			}
			snap := s.db.Snapshot(ctx)
			tc.write(t, s, x)
			before := renameKeys(t, s)
			require.NotEmpty(t, before)

			var b kv.Batch
			sc := scopeOf(x)
			stageFormerNamesDelete(ctx, snap, &b, sc)
			b.Delete(formerNamesKey(sc))
			_, err := s.db.Apply(ctx, &b)
			require.ErrorIs(t, err, kv.ErrConflict)
			assert.Equal(t, before, renameKeys(t, s), "no rename record is removed")
			_, ok := s.db.Get(ctx, formerNamesKey(sc))
			assert.True(t, ok, "the reverse index is kept")
		})
	}
}

// Delete, and a rename past the cap, remove only the rename records that
// still point to the repository: a stale entry of its reverse index whose
// record now points to another repository leaves that record alone.
func TestDroppedFormerNamesSpareAnotherRepository(t *testing.T) {
	ctx := context.Background()
	stale := func(t *testing.T, s *Store, name string, owner domain.RepoID) {
		t.Helper()
		var b kv.Batch
		b.Put(formerNameKey(name), []byte(owner))
		_, err := s.db.Apply(ctx, &b)
		require.NoError(t, err)
	}
	t.Run("cap eviction", func(t *testing.T) {
		s := openInternal(t)
		x, y := newRepo(t, s, "n00"), newRepo(t, s, "other")
		for i := 1; i <= maxFormerNames; i++ {
			rename(t, s, x, fmt.Sprintf("n%02d", i))
		}
		require.Len(t, formerNamesOf(t, s, x), maxFormerNames)
		stale(t, s, "n00", y)
		rename(t, s, x, "last")
		assert.NotContains(t, formerNamesOf(t, s, x), "n00", "the oldest name is evicted")
		assert.Equal(t, y, renameKeys(t, s)["n00"], "the record of another repository is kept")
	})
	t.Run("delete", func(t *testing.T) {
		s := openInternal(t)
		x, y := newRepo(t, s, "a"), newRepo(t, s, "other")
		rename(t, s, x, "b")
		stale(t, s, "a", y)
		require.NoError(t, s.Delete(ctx, mustRepoName(t, "b"), x))
		assert.Equal(t, map[string]domain.RepoID{"a": y}, renameKeys(t, s))
	})
}

// A rename record whose name is not in the reverse index of the repository it
// points to (left behind by an older build) resolves to nothing.
func TestLookupFormerNameIgnoresARecordOutsideTheHistory(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	x := newRepo(t, s, "a")
	rename(t, s, x, "b")
	var b kv.Batch
	b.Put(formerNameKey("stale"), []byte(x))
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)
	requireNoFormerName(t, s, mustRepoName(t, "stale"))
	requireFormerName(t, s, mustRepoName(t, "a"), x)
}

// Create and Rename stop on a cancelled context and write nothing.
func TestCreateAndRenameStopOnACancelledContext(t *testing.T) {
	s := openInternal(t)
	x := newRepo(t, s, "a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: mustRepoName(t, "b"), Visibility: domain.VisibilityPrivate})
	require.ErrorIs(t, err, context.Canceled)
	_, err = s.Rename(ctx, x, mustRepoName(t, "a"), mustRepoName(t, "c"))
	require.ErrorIs(t, err, context.Canceled)
	for _, n := range []string{"b", "c"} {
		_, err = s.Get(context.Background(), mustRepoName(t, n))
		require.ErrorIs(t, err, domain.ErrNotFound)
	}
}
