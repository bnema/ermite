// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/mock"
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
			store.EXPECT().SetRunnerPriority(ctx, fast.ID, tc.priority).Return(fast, nil).Once()
			_, err := c.SetRunnerPriority(ctx, domain.Root(), fast.ID, tc.priority)
			require.NoError(t, err)
			c.beginRunnerPoll(fast.ID, []string{tc.label}, nil, 0)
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
		c.beginRunnerPoll("open", nil, nil, 0)
		c.endRunnerPoll("closed", c.beginRunnerPoll("closed", nil, nil, 0))
		<-time.After(c.cfg.RunnerPriorityWindow)
		c.pruneRunnerPolls(c.now())
		require.Len(t, c.runnerPolls, 2)
		<-time.After(time.Nanosecond)
		c.pruneRunnerPolls(c.now())
		require.Len(t, c.runnerPolls, 1)
		require.Contains(t, c.runnerPolls, "open")
	})
}

// TestRunnerPriorityPollChurnWakes parks a zero-priority poll behind a
// preferred runner and counts its passes through the queue (ListReadyJobs):
// only a poll change that can alter what it computed may wake it.
func TestRunnerPriorityPollChurnWakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := mocks.NewCIStore(t)
		clock := mocks.NewClock(t)
		clock.EXPECT().Now().RunAndReturn(time.Now).Maybe()
		c := NewCI(t.Context(), CIConfig{Store: store, Clock: clock, Owner: "owner", PollTimeout: time.Hour})
		defer c.Close(t.Context())
		store.EXPECT().SetRunnerPriority(mock.Anything, "fast", 10).Return(domain.CIRunner{ID: "fast", Priority: 10}, nil).Once()
		_, err := c.SetRunnerPriority(t.Context(), domain.Root(), "fast", 10)
		require.NoError(t, err)
		fast := c.beginRunnerPoll("fast", []string{"linux"}, nil, 0)

		token := newToken(domain.RunnerTokenPrefix)
		slow := domain.CIRunner{ID: "slow", Labels: []string{"linux"}}
		store.EXPECT().FindRunnerByToken(mock.Anything, domain.HashTokenSecret(token)).Return(slow, nil).Once()
		store.EXPECT().GetRunner(mock.Anything, slow.ID).Return(slow, nil)
		job := domain.CIJob{Labels: []string{"linux"}, ReadyAt: time.Now()}
		var listed atomic.Int32
		store.EXPECT().ListReadyJobs(mock.Anything, 0).RunAndReturn(func(context.Context, int) ([]domain.CIJob, error) {
			listed.Add(1)
			return []domain.CIJob{job}, nil
		})
		store.EXPECT().ListActiveJobs(mock.Anything).Return(nil, nil)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := c.FetchJob(ctx, token, ports.FetchJobParams{})
			done <- err
		}()
		synctest.Wait()
		passes := func() int32 {
			synctest.Wait()
			return listed.Load()
		}
		require.EqualValues(t, 1, passes(), "the slow poll is deferred")

		// A zero-priority runner polling again and again changes nothing.
		for range 5 {
			c.endRunnerPoll("other", c.beginRunnerPoll("other", []string{"linux"}, nil, 0))
		}
		require.EqualValues(t, 1, passes())

		// A second poll of the preferred runner, and the end of one of the two,
		// leave its offer open with no expiry.
		second := c.beginRunnerPoll("fast", []string{"linux"}, nil, 0)
		c.endRunnerPoll("fast", fast)
		require.EqualValues(t, 1, passes())

		// The end of its last poll starts the expiry: the waiter looks again.
		c.endRunnerPoll("fast", second)
		require.EqualValues(t, 2, passes())

		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

// A poll that only changes the capacity is a changed offer: it wakes deferred
// waiters. 0 and 1 are the same capacity.
func TestRunnerPriorityCapacityChangeWakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := mocks.NewCIStore(t)
		clock := mocks.NewClock(t)
		clock.EXPECT().Now().RunAndReturn(time.Now).Maybe()
		c := NewCI(t.Context(), CIConfig{Store: store, Clock: clock, Owner: "owner", PollTimeout: time.Hour})
		defer c.Close(t.Context())
		store.EXPECT().SetRunnerPriority(mock.Anything, "fast", 10).Return(domain.CIRunner{ID: "fast", Priority: 10}, nil).Once()
		_, err := c.SetRunnerPriority(t.Context(), domain.Root(), "fast", 10)
		require.NoError(t, err)

		token := newToken(domain.RunnerTokenPrefix)
		slow := domain.CIRunner{ID: "slow", Labels: []string{"linux"}}
		store.EXPECT().FindRunnerByToken(mock.Anything, domain.HashTokenSecret(token)).Return(slow, nil).Once()
		store.EXPECT().GetRunner(mock.Anything, slow.ID).Return(slow, nil)
		job := domain.CIJob{Labels: []string{"linux"}, ReadyAt: time.Now()}
		var listed atomic.Int32
		store.EXPECT().ListReadyJobs(mock.Anything, 0).RunAndReturn(func(context.Context, int) ([]domain.CIJob, error) {
			listed.Add(1)
			return []domain.CIJob{job}, nil
		})
		store.EXPECT().ListActiveJobs(mock.Anything).Return(nil, nil)
		c.beginRunnerPoll("fast", []string{"linux"}, nil, 0)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := c.FetchJob(ctx, token, ports.FetchJobParams{})
			done <- err
		}()
		passes := func() int32 {
			synctest.Wait()
			return listed.Load()
		}
		require.EqualValues(t, 1, passes(), "the slow poll is deferred")

		c.beginRunnerPoll("fast", []string{"linux"}, nil, 1)
		require.EqualValues(t, 1, passes())
		c.beginRunnerPoll("fast", []string{"linux"}, nil, 3)
		require.EqualValues(t, 2, passes())
		c.beginRunnerPoll("fast", []string{"linux"}, nil, 2)
		require.EqualValues(t, 3, passes())

		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestRunnerPriorityWatchdogRetriesLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := mocks.NewCIStore(t)
		clock := mocks.NewClock(t)
		clock.EXPECT().Now().RunAndReturn(time.Now).Maybe()
		c := NewCI(t.Context(), CIConfig{Store: store, Clock: clock, Owner: "owner", Tick: 10 * time.Second})
		defer c.Close(t.Context())
		store.EXPECT().ListRunners(mock.Anything).Return(nil, errors.New("store down")).Once()
		store.EXPECT().ListRunners(mock.Anything).Return([]domain.CIRunner{{ID: "fast", Priority: 10}, {ID: "zero"}}, nil).Once()
		store.EXPECT().ListActiveJobs(mock.Anything).Return(nil, nil)
		store.EXPECT().ListReadyJobs(mock.Anything, 0).Return(nil, nil)
		store.EXPECT().Sweep(mock.Anything, mock.Anything).Return(nil, errors.New("not under test")).Once() // first tick

		c.loadRunnerPriorities() // what Start does first
		c.mu.Lock()
		require.Empty(t, c.runnerPriorities)
		c.mu.Unlock()
		c.wg.Add(1)
		go c.watchdog()

		<-time.After(c.cfg.Tick)
		synctest.Wait()
		c.mu.Lock()
		require.Equal(t, map[string]int{"fast": 10}, c.runnerPriorities)
		c.mu.Unlock()

		// Loaded once: later ticks do not read the runners again.
		<-time.After(c.cfg.Tick)
		synctest.Wait()
		store.AssertNumberOfCalls(t, "ListRunners", 2)
	})
}
