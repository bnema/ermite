// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// A repository deleted and created again under its name gets its own Bernard
// lock: the old one held does not block it (a shared lock would deadlock here).
func TestBernardLockIsNotSharedWithARepositoryRecreatedUnderTheName(t *testing.T) {
	b := &Bernard{}
	old, now := domain.NewRepoID(), domain.NewRepoID()
	releaseOld := b.repoLock(old)
	releaseNow := b.repoLock(now)
	b.lockMu.Lock()
	assert.NotSame(t, b.locks[old], b.locks[now])
	b.lockMu.Unlock()
	releaseNow()
	releaseOld()
}

// The scheduler cache of a deleted repository is not the one of the repository
// created again under its name, and a pass that lists only the new one drops it.
func TestScheduleCacheIsNotSharedWithARepositoryRecreatedUnderTheName(t *testing.T) {
	n, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	old, now := domain.Repo{Name: n, ID: domain.NewRepoID()}, domain.Repo{Name: n, ID: domain.NewRepoID()}
	c := &CI{sched: newScheduler(time.Time{})}
	c.sched.put(old.ID, &scheduleEntry{files: []scheduledWorkflow{{path: ".github/workflows/cron.yml"}}})
	c.sched.markDirty(n, old.ID)

	assert.Equal(t, 1, c.CachedSchedules(old.ID))
	assert.Equal(t, -1, c.CachedSchedules(now.ID), "the replacement has no cache")
	c.sched.markDirty(n, now.ID) // nothing cached for it: not marked
	assert.Equal(t, []domain.Repo{old}, c.sched.takeDirty(10))

	c.sched.markDirty(n, old.ID)
	c.sched.prune([]domain.Repo{now})
	assert.Equal(t, -1, c.CachedSchedules(old.ID), "the deleted repository's cache goes")
	assert.Empty(t, c.sched.takeDirty(10))
}
