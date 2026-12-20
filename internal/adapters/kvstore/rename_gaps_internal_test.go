// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// A rename X→Y followed by a new repository created at X: a write in flight
// that carries X and the old ID lands on Y, the repository of the ID, and
// leaves the new X untouched.
func TestAWriteCarryingTheOldNameLandsOnTheRenamedRepository(t *testing.T) {
	ctx := context.Background()
	s, x := pinRepo(t)
	id := scopeOfRepo(t, s, x).id()
	y := mustRepoName(t, "proj-renamed")
	simulateRename(t, s, x, y)
	newX := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: newX, Name: x, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))

	for _, w := range renameWrites(t) {
		require.NoError(t, w.write(t, s, x, id), w.name)
	}
	r, err := s.GetByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, y, r.Name)
	assert.True(t, r.PushedAt.Equal(rekeyCreated.Add(time.Hour)), "pushed_at is on Y")
	fresh, err := s.GetByID(ctx, newX)
	require.NoError(t, err)
	assert.Equal(t, x, fresh.Name)
	assert.True(t, fresh.PushedAt.IsZero(), "the new X is not touched")
	snap := s.db.Snapshot(ctx)
	keys, err := repoDataKeys(ctx, snap, x)
	require.NoError(t, err)
	assert.Empty(t, existingKeys(ctx, snap, keys), "nothing lands under the new X")
	keys, err = repoDataKeys(ctx, snap, y)
	require.NoError(t, err)
	assert.NotEmpty(t, existingKeys(ctx, snap, keys))
}

// A rename and a delete, both between the staging of a write and its batch:
// the write is domain.ErrNotFound and nothing is written, under either
// name.
func TestARenameAndADeleteBetweenStagingAndBatch(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	renamed := mustRepoName(t, "proj-renamed")
	staged := 0
	err := writePinnedRepoID(ctx, s.db, n, id, 5, "test write", func(b *kv.Batch, sc repoScope) error {
		staged++
		simulateRename(t, s, n, renamed)
		require.NoError(t, s.Delete(ctx, renamed, id))
		b.Put(sc.key("pin/"), []byte("x"))
		return nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, staged)
	assert.Zero(t, s.CountKeysForTest(ctx, "pin/"))

	s, n = pinRepo(t)
	run, job, id := pinRun(t, s, n)
	attempts := 0
	job.Phase = domain.CIPhaseReady
	_, err = s.CI().applyWith(ctx, ports.CIWrite{RepoID: id, Jobs: []domain.CIJob{job}, Runs: []domain.CIRun{{Repo: n, ID: run.ID + 1, Number: 9, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}}},
		func(ctx context.Context, b *kv.Batch) (uint64, error) {
			attempts++
			simulateRename(t, s, n, renamed)
			require.NoError(t, s.Delete(ctx, renamed, id))
			return s.db.Apply(ctx, b)
		})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, attempts)
	assert.Zero(t, ciKeysOf(ctx, s, scopeOf(id)))
	_, ok := s.db.Get(ctx, jobKey(job.RunID, job.RunAttempt, job.ID))
	assert.False(t, ok, "the job is not written back")
	_, ok = s.db.Get(ctx, repoKey(renamed))
	assert.False(t, ok)
	_, ok = s.db.Get(ctx, repoKey(n))
	assert.False(t, ok)
}
