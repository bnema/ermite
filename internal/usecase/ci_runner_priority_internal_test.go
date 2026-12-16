// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestOfferedLabelsCanonicalSubset(t *testing.T) {
	r := domain.CIRunner{Labels: []string{"Mixed", "linux", "self-hosted"}}
	got, err := offeredLabels(r, []string{"SELF-HOSTED", "mixed", "MIXED", "self-hosted"})
	require.NoError(t, err)
	require.Equal(t, []string{"Mixed", "self-hosted"}, got)
}

func TestRunnerPriorityStoreCallCounts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		priority int
		label    string
		calls    int
	}{
		{"zero", 0, "linux", 0},
		{"ineligible", 10, "other", 0},
		{"eligible", 10, "linux", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := mocks.NewCIStore(t)
			clock := mocks.NewClock(t)
			clock.EXPECT().Now().Return(time.Now()).Maybe()
			ctx := t.Context()
			c := NewCI(ctx, CIConfig{Store: store, Clock: clock, Owner: "owner"})
			t.Cleanup(func() { c.Close(ctx) })
			fast := domain.CIRunner{ID: "fast"}
			store.EXPECT().SetRunnerPriority(ctx, fast.ID, tc.priority).Return(nil).Once()
			require.NoError(t, c.SetRunnerPriority(ctx, domain.Root(), fast.ID, tc.priority))
			c.beginRunnerPoll(fast.ID, []string{tc.label}, nil)
			slow := domain.CIRunner{ID: "slow"}
			store.EXPECT().GetRunner(ctx, slow.ID).Return(slow, nil).Once()
			job := domain.CIJob{Labels: []string{"linux"}, ReadyAt: c.now()}
			store.EXPECT().ListReadyJobs(ctx, 0).Return([]domain.CIJob{job, job}, nil).Once()
			if tc.calls != 0 {
				store.EXPECT().ListActiveJobs(ctx).Return(nil, nil).Once()
			} else {
				// Both workflow candidates pass priority and reach the stored run check.
				store.EXPECT().GetRunSource(ctx, job.RunID).Return(domain.CIRunSource{}, domain.ErrNotFound).Twice()
			}
			_, retry, err := c.assignTo(ctx, slow, []string{"linux"}, nil, "")
			require.ErrorIs(t, err, errNoJob)
			require.Equal(t, tc.calls == 0, retry.at.IsZero())
			store.AssertNumberOfCalls(t, "ListRunners", 0)
			store.AssertNumberOfCalls(t, "ListActiveJobs", tc.calls)
		})
	}
}

func TestRunnerPriorityDropsPollIfRegistrationDisappeared(t *testing.T) {
	store := mocks.NewCIStore(t)
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(time.Now()).Maybe()
	ctx := t.Context()
	c := NewCI(ctx, CIConfig{Store: store, Clock: clock, Owner: "owner"})
	defer c.Close(ctx)
	token := newToken(domain.RunnerTokenPrefix)
	runner := domain.CIRunner{ID: "gone"}
	store.EXPECT().FindRunnerByToken(ctx, domain.HashTokenSecret(token)).Return(runner, nil).Once()
	store.EXPECT().GetRunner(ctx, runner.ID).RunAndReturn(func(ctx context.Context, id string) (domain.CIRunner, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		require.Contains(t, c.runnerPolls, id)
		return domain.CIRunner{}, domain.ErrNotFound
	}).Once()
	_, err := c.FetchJob(ctx, token, ports.FetchJobParams{})
	require.ErrorIs(t, err, domain.ErrUnauthenticated)
	require.Empty(t, c.runnerPolls)
}

func TestRunnerPriorityPrunesOnlyExpiredClosedPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := mocks.NewClock(t)
		clock.EXPECT().Now().RunAndReturn(time.Now).Maybe()
		c := NewCI(t.Context(), CIConfig{Clock: clock, Owner: "owner"})
		defer c.Close(t.Context())
		c.beginRunnerPoll("open", nil, nil)
		c.endRunnerPoll("closed", c.beginRunnerPoll("closed", nil, nil))
		<-time.After(c.cfg.RunnerPriorityWindow)
		c.pruneRunnerPolls(c.now())
		require.Len(t, c.runnerPolls, 2)
		<-time.After(time.Nanosecond)
		c.pruneRunnerPolls(c.now())
		require.Len(t, c.runnerPolls, 1)
		require.Contains(t, c.runnerPolls, "open")
	})
}
