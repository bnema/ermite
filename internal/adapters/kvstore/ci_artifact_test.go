// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// repoIDOf is the ID of the repository n.
func repoIDOf(t *testing.T, s *kvstore.Store, n domain.RepoName) domain.RepoID {
	t.Helper()
	r, err := s.Get(context.Background(), n)
	require.NoError(t, err)
	return r.ID
}

func pendingArtifact(repo domain.RepoName, run, id int64, name string) domain.CIArtifact {
	return domain.CIArtifact{
		ID: id, Repo: repo, RunID: run, Attempt: 1, JobID: "1-0-0", Assignment: domain.HashTokenSecret("ermitejob_x"),
		Name: name, MediaType: domain.CIArtifactZip, State: domain.CIArtifactPending,
		CreatedAt: created, ExpiresAt: created.Add(24 * time.Hour),
	}
}

func TestCIArtifactsRoundTripAndIndexes(t *testing.T) {
	ctx := context.Background()
	s, _, n := ciRepo(t)
	arts := s.Artifacts()
	rid := repoIDOf(t, s, n)

	used, ver, err := arts.ArtifactUsage(ctx, arts.RepoIDForTest(t, n))
	require.NoError(t, err)
	assert.Zero(t, used)
	assert.Zero(t, ver)

	id1, err := arts.NextArtifactID(ctx)
	require.NoError(t, err)
	id2, err := arts.NextArtifactID(ctx)
	require.NoError(t, err)
	assert.Greater(t, id2, id1, "ids increase")

	a := pendingArtifact(n, 7, id1, "dist")
	a.Store = domain.CIArtifactStoreBlob
	b := pendingArtifact(n, 7, id2, "logs")
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Put: []domain.CIArtifact{a, b}}))

	got, err := arts.GetArtifact(ctx, id1)
	require.NoError(t, err)
	assert.Equal(t, "dist", got.Name)
	assert.Equal(t, domain.CIArtifactStoreBlob, got.Store)
	legacy, err := arts.GetArtifact(ctx, id2)
	require.NoError(t, err)
	assert.Equal(t, domain.CIArtifactStoreLegacy, legacy.Store, "an absent proto field keeps the legacy layout")
	assert.Equal(t, a.Assignment, got.Assignment)
	assert.Equal(t, domain.CIArtifactPending, got.State)
	assert.True(t, got.ExpiresAt.Equal(a.ExpiresAt))
	assert.NotZero(t, got.Version)

	list, err := arts.RunArtifacts(ctx, arts.RepoIDForTest(t, n), 7)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, []int64{id1, id2}, []int64{list[0].ID, list[1].ID}, "by id")
	other, err := arts.RunArtifacts(ctx, arts.RepoIDForTest(t, n), 8)
	require.NoError(t, err)
	assert.Empty(t, other)

	// A second create of the same id is a conflict.
	err = arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, UsageVersion: 0, Put: []domain.CIArtifact{a}})
	assert.ErrorIs(t, err, domain.ErrConflict)

	// Blocks, and the usage precondition.
	_, ver, err = arts.ArtifactUsage(ctx, arts.RepoIDForTest(t, n))
	require.NoError(t, err)
	got.Charged = 10
	blk := ports.CIArtifactBlock{ArtifactID: id1, ID: []byte{0, 1, 0xff}, Size: 10, File: "0001ff.ab"}
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 10, UsageVersion: ver, Put: []domain.CIArtifact{got}, PutBlocks: []ports.CIArtifactBlock{blk}}))
	err = arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 99, UsageVersion: ver})
	assert.ErrorIs(t, err, domain.ErrConflict, "the usage moved since it was read")
	used, _, err = arts.ArtifactUsage(ctx, arts.RepoIDForTest(t, n))
	require.NoError(t, err)
	assert.EqualValues(t, 10, used)
	blocks, err := arts.ArtifactBlocks(ctx, id1)
	require.NoError(t, err)
	assert.Equal(t, []ports.CIArtifactBlock{blk}, blocks)
	ids, err := arts.BlockArtifactIDs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []int64{id1}, ids)

	// A stale record version is a conflict too.
	_, ver, _ = arts.ArtifactUsage(ctx, arts.RepoIDForTest(t, n))
	err = arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 10, UsageVersion: ver, Put: []domain.CIArtifact{got}})
	assert.ErrorIs(t, err, domain.ErrConflict)

	// Delete takes the record, its index and its blocks.
	cur, err := arts.GetArtifact(ctx, id1)
	require.NoError(t, err)
	_, ver, _ = arts.ArtifactUsage(ctx, arts.RepoIDForTest(t, n))
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 0, UsageVersion: ver, Delete: []domain.CIArtifact{cur}}))
	_, err = arts.GetArtifact(ctx, id1)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	blocks, err = arts.ArtifactBlocks(ctx, id1)
	require.NoError(t, err)
	assert.Empty(t, blocks)
	all, err := arts.AllArtifacts(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, id2, all[0].ID)

	_, err = arts.GetArtifact(ctx, 0)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCIArtifactIDsAreUniqueUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	s, _, _ := ciRepo(t)
	arts := s.Artifacts()
	var mu sync.Mutex
	seen := map[int64]bool{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				id, err := arts.NextArtifactID(ctx)
				assert.NoError(t, err)
				mu.Lock()
				assert.False(t, seen[id], "id %d given twice", id)
				seen[id] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	assert.Len(t, seen, 80)
}

func TestCIArtifactsGoWithTheRepository(t *testing.T) {
	ctx := context.Background()
	s, _, n := ciRepo(t)
	arts := s.Artifacts()
	rid := repoIDOf(t, s, n)
	a := pendingArtifact(n, 3, 1, "dist")
	blk := ports.CIArtifactBlock{ArtifactID: 1, ID: []byte("b"), Size: 4, File: "62.00"}
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 4, Put: []domain.CIArtifact{a}, PutBlocks: []ports.CIArtifactBlock{blk}}))

	require.NoError(t, s.DeleteNamedForTest(ctx, n))
	_, err := arts.GetArtifact(ctx, 1)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	all, err := arts.AllArtifacts(ctx)
	require.NoError(t, err)
	assert.Empty(t, all)
	ids, err := arts.BlockArtifactIDs(ctx)
	require.NoError(t, err)
	assert.Empty(t, ids)
	_, _, err = arts.ArtifactUsage(ctx, rid)
	assert.ErrorIs(t, err, domain.ErrNotFound, "the deleted ID names no usage")

	// No write recreates keys under the deleted repository.
	err = arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Put: []domain.CIArtifact{pendingArtifact(n, 3, 2, "x")}})
	assert.ErrorIs(t, err, domain.ErrNotFound)
	all, _ = arts.AllArtifacts(ctx)
	assert.Empty(t, all)
}

func TestCIArtifactDeleteBlocks(t *testing.T) {
	ctx := context.Background()
	s, _, n := ciRepo(t)
	arts := s.Artifacts()
	rid := repoIDOf(t, s, n)
	a := pendingArtifact(n, 3, 5, "dist")
	blks := []ports.CIArtifactBlock{{ArtifactID: 5, ID: []byte("a"), Size: 1, File: "61.00"}, {ArtifactID: 5, ID: []byte("b"), Size: 1, File: "62.00"}}
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 2, Put: []domain.CIArtifact{a}, PutBlocks: blks}))
	require.NoError(t, arts.DeleteBlocks(ctx, 5))
	got, err := arts.ArtifactBlocks(ctx, 5)
	require.NoError(t, err)
	assert.Empty(t, got)
	require.NoError(t, arts.DeleteBlocks(ctx, 5), "nothing left is fine")
}

// replaceArtifactRepo deletes the repository n and creates another one under
// its name, returning the new ID.
func replaceArtifactRepo(t *testing.T, s *kvstore.Store, n domain.RepoName) domain.RepoID {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.DeleteNamedForTest(ctx, n))
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	return id
}

// A write authorized on a repository replaced before it is applied is
// domain.ErrNotFound, whatever it writes, and leaves nothing under the
// repository that took the name; a write without an ID is refused too.
func TestCIArtifactWriteRefusesAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, _, n := ciRepo(t)
	arts := s.Artifacts()
	rid := repoIDOf(t, s, n)
	a := pendingArtifact(n, 3, 1, "dist")
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 4, Put: []domain.CIArtifact{a}}))
	got, err := arts.GetArtifact(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, rid, got.RepoID, "a record names the repository it is stored under")

	err = arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, Put: []domain.CIArtifact{pendingArtifact(n, 3, 9, "x")}})
	require.ErrorIs(t, err, domain.ErrNotFound, "a write bound to no repository")

	newID := replaceArtifactRepo(t, s, n)
	writes := map[string]ports.CIArtifactWrite{
		"create":       {Repo: n, RepoID: rid, Used: 4, Put: []domain.CIArtifact{pendingArtifact(n, 3, 2, "x")}},
		"update":       {Repo: n, RepoID: rid, Used: 8, UsageVersion: 1, Put: []domain.CIArtifact{got}},
		"usage only":   {Repo: n, RepoID: rid, Used: 1},
		"blocks":       {Repo: n, RepoID: rid, Used: 1, PutBlocks: []ports.CIArtifactBlock{{ArtifactID: 1, ID: []byte("b"), Size: 1, File: "62.00"}}},
		"delete":       {Repo: n, RepoID: rid, Delete: []domain.CIArtifact{got}},
		"stale record": {Repo: n, RepoID: rid, Used: 4, Put: []domain.CIArtifact{a}},
	}
	for what, w := range writes {
		// The usage version is read again, as a retry does: that of the
		// repository that took the name.
		_, w.UsageVersion, err = arts.ArtifactUsage(ctx, arts.RepoIDForTest(t, n))
		require.NoError(t, err)
		err = arts.ApplyArtifacts(ctx, w)
		require.ErrorIs(t, err, domain.ErrNotFound, what)
	}
	assert.Zero(t, s.CountKeysForTest(ctx, "artifact"), "nothing under either scope")

	// The repository that took the name writes under its own ID.
	b := pendingArtifact(n, 4, 3, "dist")
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: newID, Used: 4, Put: []domain.CIArtifact{b}}))
	err = arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: newID, Put: []domain.CIArtifact{func() domain.CIArtifact { c := pendingArtifact(n, 4, 4, "y"); c.RepoID = rid; return c }()}})
	require.ErrorIs(t, err, domain.ErrInvalid, "a record of another repository")
}

// The usecase reads the usage, fails on a conflict and tries again: a
// repository replaced between two attempts makes the retry
// domain.ErrNotFound, never a write to the new repository.
func TestCIArtifactWriteRetryRefusesAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, _, n := ciRepo(t)
	arts := s.Artifacts()
	rid := repoIDOf(t, s, n)
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 1, Put: []domain.CIArtifact{pendingArtifact(n, 3, 1, "dist")}}))

	// First attempt: the usage moved since it was read.
	_, ver, err := arts.ArtifactUsage(ctx, arts.RepoIDForTest(t, n))
	require.NoError(t, err)
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 2, UsageVersion: ver}))
	err = arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 3, UsageVersion: ver, Put: []domain.CIArtifact{pendingArtifact(n, 3, 2, "x")}})
	require.ErrorIs(t, err, domain.ErrConflict)

	// The repository is replaced; the retry reads the usage again.
	replaceArtifactRepo(t, s, n)
	_, ver, err = arts.ArtifactUsage(ctx, arts.RepoIDForTest(t, n))
	require.NoError(t, err)
	err = arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: rid, Used: 3, UsageVersion: ver, Put: []domain.CIArtifact{pendingArtifact(n, 3, 2, "x")}})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Zero(t, s.CountKeysForTest(ctx, "artifact"))
}
