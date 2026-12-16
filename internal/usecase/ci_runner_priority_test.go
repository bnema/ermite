// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

func priorityRig(t *testing.T, priority int, fn func(*testing.T, *depsRig, string)) {
	t.Helper()
	priorityRigWithWindow(t, priority, 90*time.Second, fn)
}

func priorityRigWithWindow(t *testing.T, priority int, window time.Duration, fn func(*testing.T, *depsRig, string)) {
	t.Helper()
	inBubble(t, []string{depsLabel, "other"}, func(c *usecase.CIConfig) {
		c.PollTimeout = 50 * time.Second
		c.RunnerPriorityWindow = window
	}, func(t *testing.T, r *depsRig) {
		fast, err := r.ci.Register(r.ctx, domain.Root(), ports.RegisterRunnerParams{
			Name: "fast", Labels: []string{depsLabel, "other"}, Isolation: domain.CIIsolationVM, Arch: "x64", OS: "linux",
		})
		require.NoError(t, err)
		require.NoError(t, r.store.CI().SetRunnerPriority(r.ctx, fast.Runner.ID, priority))
		fn(t, r, fast.Token)
	})
}

func priorityFetch(r *depsRig, token string, params ports.FetchJobParams) *ports.RunnerJob {
	r.t.Helper()
	res, err := r.ci.FetchJob(r.ctx, token, params)
	require.NoError(r.t, err)
	return res.Job
}

var priorityDeps = ports.FetchJobParams{Kinds: []string{"deps"}}

func TestRunnerPriorityPrefersFastRunner(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps)) // recently finished poll
		run := r.start(time.Minute)
		done := make(chan error, 1)
		go func() {
			_, err := r.ci.FetchJob(r.ctx, r.runner, priorityDeps)
			done <- err
		}()
		synctest.Wait()
		require.Equal(t, domain.CIPhaseReady, r.job(run).Phase)
		j := priorityFetch(r, fast, priorityDeps)
		require.NotNil(t, j)
		require.Equal(t, run.ID, j.Job.RunID)
		require.Equal(t, "fast", j.Job.RunnerName)
		require.NoError(t, <-done)
	})
}

func TestRunnerPriorityGraceWakesSlowRunner(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		run := r.start(time.Minute)
		start := time.Now()
		j := priorityFetch(r, r.runner, priorityDeps)
		require.NotNil(t, j)
		require.Equal(t, run.ID, j.Job.RunID)
		require.Equal(t, 30*time.Second+time.Nanosecond, time.Since(start))
	})
}

func TestRunnerPriorityBusyRunner(t *testing.T) {
	for _, running := range []bool{false, true} {
		label := "assigned"
		if running {
			label = "running"
		}
		t.Run(label, func(t *testing.T) {
			priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
				r.start(time.Minute)
				j := priorityFetch(r, fast, priorityDeps)
				require.NotNil(t, j)
				if running {
					require.NoError(t, r.ci.Heartbeat(r.ctx, j.Token, j.Job.ID))
				}
				run := r.start(time.Minute)
				checkImmediateAssignment(r, run, priorityDeps)
			})
		})
	}
}

func TestRunnerPriorityStalePoll(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		advance(90*time.Second + time.Nanosecond)
		checkImmediateAssignment(r, r.start(time.Minute), priorityDeps)
	})
}

func TestRunnerPriorityHeartbeatIsNotPoll(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		r.start(time.Minute)
		j := priorityFetch(r, fast, priorityDeps)
		require.NotNil(t, j)
		advance(91 * time.Second)
		require.NoError(t, r.ci.Heartbeat(r.ctx, j.Token, j.Job.ID))
		_, err := r.ci.CompleteJob(r.ctx, j.Token, ports.CompleteJobParams{JobID: j.Job.ID, Conclusion: domain.CIFailure})
		require.NoError(t, err)
		checkImmediateAssignment(r, r.start(time.Minute), priorityDeps)
	})
}

func TestRunnerPriorityZeroKeepsFIFO(t *testing.T) {
	priorityRig(t, 0, func(t *testing.T, r *depsRig, other string) {
		require.Nil(t, priorityFetch(r, other, priorityDeps))
		first := r.start(time.Minute)
		advance(time.Nanosecond)
		second := r.start(time.Minute)
		checkImmediateAssignment(r, first, priorityDeps)
		checkImmediateAssignment(r, second, priorityDeps)
	})
}

func TestRunnerPriorityRespectsDepsKinds(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		p := r.params(time.Minute)
		p.Job.Requires = []string{"deps", "deps.gomod-path-majors"}
		run, err := r.ci.StartDepsRun(r.ctx, p)
		require.NoError(t, err)
		checkImmediateAssignment(r, run, ports.FetchJobParams{Kinds: p.Job.Requires})
	})
}

func TestRunnerPriorityRespectsOfferedLabels(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, ports.FetchJobParams{Labels: []string{"other"}, Kinds: priorityDeps.Kinds}))
		checkImmediateAssignment(r, r.start(time.Minute), priorityDeps)
	})
}

func checkImmediateAssignment(r *depsRig, run domain.CIRun, params ports.FetchJobParams) {
	r.t.Helper()
	start := time.Now()
	j := priorityFetch(r, r.runner, params)
	require.NotNil(r.t, j)
	require.Equal(r.t, run.ID, j.Job.RunID)
	require.Zero(r.t, time.Since(start))
}

// startPriorityPoll waits until the background poll has either parked or returned.
func startPriorityPoll(t *testing.T, r *depsRig, token string, params ports.FetchJobParams) <-chan *ports.RunnerJob {
	t.Helper()
	jobs := make(chan *ports.RunnerJob, 1)
	go func() {
		res, err := r.ci.FetchJob(r.ctx, token, params)
		assert.NoError(t, err)
		jobs <- res.Job
	}()
	synctest.Wait()
	return jobs
}

func TestRunnerPriorityAssignmentWakesSlowRunner(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		first := r.start(time.Minute)
		advance(time.Nanosecond)
		second := r.start(time.Minute)
		start := time.Now()
		slow := startPriorityPoll(t, r, r.runner, priorityDeps)
		require.Empty(t, slow)
		job := priorityFetch(r, fast, priorityDeps)
		require.NotNil(t, job)
		require.Equal(t, first.ID, job.Job.RunID)
		job = <-slow
		require.NotNil(t, job)
		require.Equal(t, second.ID, job.Job.RunID)
		require.Zero(t, time.Since(start))
	})
}

func TestRunnerPriorityWindowWakesBeforeGrace(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		advance(85 * time.Second)
		run := r.start(time.Minute)
		start := time.Now()
		job := priorityFetch(r, r.runner, priorityDeps)
		require.NotNil(t, job)
		require.Equal(t, run.ID, job.Job.RunID)
		require.Equal(t, 5*time.Second+time.Nanosecond, time.Since(start))
	})
}

func TestRunnerPriorityOfferChangeWakesSlowRunner(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		run := r.start(time.Minute)
		start := time.Now()
		slow := startPriorityPoll(t, r, r.runner, priorityDeps)
		require.Empty(t, slow)
		other := startPriorityPoll(t, r, fast, ports.FetchJobParams{Labels: []string{"other"}, Kinds: priorityDeps.Kinds})
		job := <-slow
		require.NotNil(t, job)
		require.Equal(t, run.ID, job.Job.RunID)
		require.Zero(t, time.Since(start))
		require.Nil(t, <-other)
	})
}

func TestRunnerPriorityManyWaitersOneJob(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		run := r.start(time.Minute)
		var waiters []<-chan *ports.RunnerJob
		for range 12 {
			poll := startPriorityPoll(t, r, r.runner, priorityDeps)
			require.Empty(t, poll)
			waiters = append(waiters, poll)
		}
		assigned := 0
		for _, poll := range waiters {
			if job := <-poll; job != nil {
				require.Equal(t, run.ID, job.Job.RunID)
				assigned++
			}
		}
		require.Equal(t, 1, assigned)
	})
}

func TestRunnerPriorityOverlappingPolls(t *testing.T) {
	priorityRigWithWindow(t, 10, 2*time.Second, func(t *testing.T, r *depsRig, fast string) {
		// Queue without notifying the existing fast polls, to isolate what happens
		// when their deadlines close them. The slow poll sees the stored ready job.
		first := startPriorityPoll(t, r, fast, priorityDeps)
		advance(5 * time.Second)
		second := startPriorityPoll(t, r, fast, priorityDeps)
		advance(40 * time.Second)
		// StartDepsRun normally wakes existing polls. Seed a ready job using a
		// separate CI instance wired to the same store so only the test poll sees it.
		clock := mocks.NewClock(t)
		clock.EXPECT().Now().RunAndReturn(time.Now).Maybe()
		producer := usecase.NewCI(r.ctx, usecase.CIConfig{Store: r.store.CI(), Meta: r.store, Bus: r.bus, Clock: clock, Owner: "owner"})
		defer producer.Close(r.ctx)
		run, err := producer.StartDepsRun(r.ctx, r.params(time.Minute))
		require.NoError(t, err)
		start := time.Now()
		slow := startPriorityPoll(t, r, r.runner, priorityDeps)
		require.Empty(t, slow)
		require.Nil(t, <-first)
		advance(3 * time.Second) // past the first poll's window, second still open
		require.Empty(t, slow)
		require.Nil(t, <-second)
		job := <-slow
		require.NotNil(t, job)
		require.Equal(t, run.ID, job.Job.RunID)
		require.Equal(t, 12*time.Second+time.Nanosecond, time.Since(start))
	})
}
