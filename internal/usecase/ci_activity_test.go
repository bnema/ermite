// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

func TestSettledCountsQueuedPushesAndPullEvents(t *testing.T) {
	trigger := mocks.NewAutoMergeTrigger(t)
	u := newCIUnit(t, func(cfg *usecase.CIConfig) { cfg.TriggerQueue = 1; cfg.AutoMerge = trigger })
	repo, id := name(t, "proj"), domain.NewRepoID()
	trigger.EXPECT().OnRepoChanged(mock.Anything, repo).Return().Times(3)
	u.store.EXPECT().ListRunners(mock.Anything).Return(nil, nil).Once()
	ctx := context.Background()
	settled := func(n int64) bool { return u.ci.Settled(ctx, id, n) }
	assert.True(t, settled(1))
	u.ci.QueuePush(ctx, repo, id)
	u.ci.QueuePush(ctx, repo, id) // dropped: queue capacity is one
	assert.False(t, settled(1))
	assert.False(t, settled(2)) // pushes conservatively cover the whole repo
	u.ci.QueuePull(repo, id, 1)
	u.ci.QueuePull(repo, id, 1) // dropped: no counter leak
	u.ci.PlanQueuedPush()
	assert.False(t, settled(1))
	assert.True(t, settled(2))
	u.ci.FinishQueuedPull()
	assert.True(t, settled(1))
}

func TestSettledWaitsForPushDiscoveryAndReleasesOnError(t *testing.T) {
	mrs := mocks.NewMergeRequestStore(t)
	entered, release := make(chan struct{}), make(chan struct{})
	u := newCIUnit(t, func(cfg *usecase.CIConfig) {
		cfg.MRs = mrs
		cfg.Pull = mocks.NewPullGit(t)
		cfg.PullStage = func(string) { close(entered); <-release }
	})
	repo, id := name(t, "proj"), domain.NewRepoID()
	mrs.EXPECT().OpenByTarget(mock.Anything, repo, mock.Anything, mock.Anything).Return(nil, false, nil)
	mrs.EXPECT().OpenBySource(mock.Anything, repo, mock.Anything, mock.Anything).Return(nil, false, domain.ErrUnavailable)
	u.store.EXPECT().ListRunners(mock.Anything).Return(nil, nil).Once()
	done := make(chan struct{})
	go func() {
		u.ci.OnPush(context.Background(), repo, id, []domain.RefUpdate{{Ref: "refs/heads/feat", New: "1111111111111111111111111111111111111111"}}, domain.Root())
		close(done)
	}()
	<-entered
	u.ci.PlanQueuedPush()
	assert.False(t, u.ci.Settled(context.Background(), id, 1))
	close(release)
	<-done
	assert.True(t, u.ci.Settled(context.Background(), id, 1))
}

func TestSettledReleasesQueuedPushOnShutdown(t *testing.T) {
	u := newCIUnit(t, nil)
	repo, id := name(t, "proj"), domain.NewRepoID()
	u.ci.QueuePush(context.Background(), repo, id)
	u.ci.Close(context.Background())
	assert.True(t, u.ci.Settled(context.Background(), id, 1))
	u.ci.QueuePush(context.Background(), repo, id)
	assert.True(t, u.ci.Settled(context.Background(), id, 1))
}

// The activities of a deleted repository do not hold back the one created
// again under its name: Settled counts by repository ID.
func TestSettledIsNotSharedWithARepositoryRecreatedUnderTheName(t *testing.T) {
	u := newCIUnit(t, func(cfg *usecase.CIConfig) { cfg.TriggerQueue = 2 })
	repo, old, now := name(t, "proj"), domain.NewRepoID(), domain.NewRepoID()
	ctx := context.Background()
	u.ci.QueuePush(ctx, repo, old)
	u.ci.QueuePull(repo, old, 1)
	assert.False(t, u.ci.Settled(ctx, old, 1))
	assert.True(t, u.ci.Settled(ctx, now, 1), "the replacement has no activity")
	u.ci.QueuePush(ctx, repo, now)
	assert.False(t, u.ci.Settled(ctx, now, 1))
}
