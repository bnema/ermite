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
		_, err = r.ci.SetRunnerPriority(r.ctx, domain.Root(), fast.Runner.ID, priority)
		require.NoError(t, err)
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

// A preferred runner holds a job back only while its assigned and running jobs
// are below the capacity of its poll; the slow runner gets it after the grace.
func TestRunnerPriorityCapacity(t *testing.T) {
	const grace = 30*time.Second + time.Nanosecond
	for _, tc := range []struct {
		name             string
		capacity, active int
		wait             time.Duration
	}{
		{"unreported, idle", 0, 0, grace},
		{"unreported, one job", 0, 1, 0},
		{"one slot, one job", 1, 1, 0},
		{"three slots, one job", 3, 1, grace},
		{"three slots, two jobs", 3, 2, grace},
		{"three slots, three jobs", 3, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
				params := ports.FetchJobParams{Kinds: priorityDeps.Kinds, Capacity: tc.capacity}
				require.Nil(t, priorityFetch(r, fast, params))
				for i := range tc.active {
					r.start(time.Minute)
					j := priorityFetch(r, fast, params)
					require.NotNil(t, j)
					if i == 0 { // count a running job along with assigned ones
						require.NoError(t, r.ci.Heartbeat(r.ctx, j.Token, j.Job.ID))
					}
				}
				run := r.start(time.Minute)
				start := time.Now()
				j := priorityFetch(r, r.runner, priorityDeps)
				require.NotNil(t, j)
				require.Equal(t, run.ID, j.Job.RunID)
				require.Equal(t, tc.wait, time.Since(start))
			})
		})
	}
}

// Free slots alone hold nothing back: the runner must have polled recently.
func TestRunnerPriorityFreeSlotsWithoutRecentPoll(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		r.start(time.Minute)
		require.NotNil(t, priorityFetch(r, fast, ports.FetchJobParams{Kinds: priorityDeps.Kinds, Capacity: 3}))
		advance(90*time.Second + time.Nanosecond)
		checkImmediateAssignment(r, r.start(time.Minute), priorityDeps)
	})
}

func TestFetchJobCapacityBounds(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		for _, capacity := range []int{-1, 1025} {
			_, err := r.ci.FetchJob(r.ctx, fast, ports.FetchJobParams{Kinds: priorityDeps.Kinds, Capacity: capacity})
			require.ErrorIs(t, err, domain.ErrInvalid, "capacity %d", capacity)
		}
		// A rejected poll is no offer: nothing is held back.
		checkImmediateAssignment(r, r.start(time.Minute), priorityDeps)
		require.Nil(t, priorityFetch(r, fast, ports.FetchJobParams{Kinds: priorityDeps.Kinds, Capacity: 1024}))
	})
}

// Lowering the capacity releases a deferred job at once, also below the number
// of active jobs. The fast runner lowers it on a retried poll, which gets its
// earlier assignment again and so cannot take the deferred job itself.
func TestRunnerPriorityCapacityDecrease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capacity int
	}{{"to the active count", 2}, {"below the active count", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
				params := ports.FetchJobParams{Kinds: priorityDeps.Kinds, Capacity: 3}
				r.start(time.Minute)
				require.NotNil(t, priorityFetch(r, fast, params))
				r.start(time.Minute)
				params.PollID = "retried"
				second := priorityFetch(r, fast, params)
				require.NotNil(t, second)
				run := r.start(time.Minute)
				start := time.Now()
				slow := startPriorityPoll(t, r, r.runner, priorityDeps)
				require.Empty(t, slow)

				params.Capacity = tc.capacity
				again := priorityFetch(r, fast, params)
				require.NotNil(t, again)
				require.Equal(t, second.Job.ID, again.Job.ID)
				j := <-slow
				require.NotNil(t, j)
				require.Equal(t, run.ID, j.Job.RunID)
				require.Zero(t, time.Since(start))
			})
		})
	}
}

// Only the assignment that takes the last slot releases a deferred job.
func TestRunnerPriorityFinalSlotReleases(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		params := ports.FetchJobParams{Kinds: priorityDeps.Kinds, Capacity: 2}
		require.Nil(t, priorityFetch(r, fast, params))
		var runs []domain.CIRun
		for range 3 {
			runs = append(runs, r.start(time.Minute))
			advance(time.Nanosecond)
		}
		start := time.Now()
		slow := startPriorityPoll(t, r, r.runner, priorityDeps)
		require.Empty(t, slow)

		first := priorityFetch(r, fast, params)
		require.NotNil(t, first)
		require.Equal(t, runs[0].ID, first.Job.RunID)
		synctest.Wait()
		require.Empty(t, slow, "one slot is still free")

		last := priorityFetch(r, fast, params)
		require.NotNil(t, last)
		require.Equal(t, runs[1].ID, last.Job.RunID)
		j := <-slow
		require.NotNil(t, j)
		require.Equal(t, runs[2].ID, j.Job.RunID)
		require.Zero(t, time.Since(start))
	})
}

// A poll refused for its capacity neither replaces the previous offer nor
// makes the runner recent again.
func TestRunnerPriorityRejectedCapacityKeepsOffer(t *testing.T) {
	for _, tc := range []struct {
		name            string
		valid, rejected int
		wait            time.Duration
	}{
		// Held until the valid poll leaves the 90 s window, 10 s from now.
		{"free runner stays free, not refreshed", 3, -1, 10*time.Second + time.Nanosecond},
		{"full runner stays full", 1, 1025, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
				params := ports.FetchJobParams{Kinds: priorityDeps.Kinds, Capacity: tc.valid}
				r.start(time.Minute)
				require.NotNil(t, priorityFetch(r, fast, params))
				advance(80 * time.Second)
				params.Capacity = tc.rejected
				_, err := r.ci.FetchJob(r.ctx, fast, params)
				require.ErrorIs(t, err, domain.ErrInvalid)

				run := r.start(time.Minute)
				start := time.Now()
				j := priorityFetch(r, r.runner, priorityDeps)
				require.NotNil(t, j)
				require.Equal(t, run.ID, j.Job.RunID)
				require.Equal(t, tc.wait, time.Since(start))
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

func TestRunnerPriorityRemovalDuringPoll(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		result := make(chan error, 1)
		go func() {
			_, err := r.ci.FetchJob(r.ctx, fast, priorityDeps)
			result <- err
		}()
		synctest.Wait()
		runner, err := r.store.CI().FindRunnerByToken(r.ctx, domain.HashTokenSecret(fast))
		require.NoError(t, err)
		require.NoError(t, r.ci.RemoveRunner(r.ctx, domain.Root(), runner.ID))
		require.ErrorIs(t, <-result, domain.ErrUnauthenticated)
		checkImmediateAssignment(r, r.start(time.Minute), priorityDeps)
	})
}

func TestRunnerPriorityLoadsPersistedPriorityAtStart(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		r.ci.Close(r.ctx)
		// Use fresh workers and memory over the persisted runner records.
		clock := mocks.NewClock(t)
		clock.EXPECT().Now().RunAndReturn(time.Now).Maybe()
		r.ci = usecase.NewCI(r.ctx, usecase.CIConfig{
			Store: r.store.CI(), Meta: r.store, Logs: r.logs, Bus: r.bus,
			Clock: clock, Owner: "owner", Tick: time.Hour,
		})
		t.Cleanup(func() { r.ci.Close(r.ctx) })
		r.ci.Start()
		synctest.Wait()
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		run := r.start(time.Minute)
		slow := startPriorityPoll(t, r, r.runner, priorityDeps)
		require.Empty(t, slow)
		job := priorityFetch(r, fast, priorityDeps)
		require.NotNil(t, job)
		require.Equal(t, run.ID, job.Job.RunID)
		require.Nil(t, <-slow)
	})
}

func TestRunnerPriorityThreeTiers(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		low, err := r.ci.Register(r.ctx, domain.Root(), ports.RegisterRunnerParams{
			Name: "low", Labels: []string{depsLabel}, Isolation: domain.CIIsolationVM, Arch: "x64", OS: "linux",
		})
		require.NoError(t, err)
		_, err = r.ci.SetRunnerPriority(r.ctx, domain.Root(), low.Runner.ID, -10)
		require.NoError(t, err)
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		require.Nil(t, priorityFetch(r, r.runner, priorityDeps))
		first := r.start(time.Minute)
		advance(time.Nanosecond)
		second := r.start(time.Minute)
		advance(time.Nanosecond)
		third := r.start(time.Minute)
		bottom := startPriorityPoll(t, r, low.Token, priorityDeps)
		middle := startPriorityPoll(t, r, r.runner, priorityDeps)
		require.Empty(t, bottom)
		require.Empty(t, middle)
		start := time.Now()
		for i, job := range []*ports.RunnerJob{priorityFetch(r, fast, priorityDeps), <-middle, <-bottom} {
			require.NotNil(t, job)
			require.Equal(t, []domain.CIRun{first, second, third}[i].ID, job.Job.RunID)
		}
		require.Zero(t, time.Since(start))
	})
}

func TestRunnerPriorityWorkflowKind(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, ports.FetchJobParams{}))
		store := r.store.CI()
		const path = ".github/workflows/test.yml"
		draft, err := store.CreateRun(r.ctx, r.repo, r.repoID, path, func(id, number int64) ports.CIRunDraft {
			return ports.CIRunDraft{
				Run:    domain.CIRun{ID: id, Number: number, Attempt: 1, Repo: r.repo, WorkflowPath: path, Status: domain.CIQueued},
				Source: domain.CIRunSource{Repo: r.repo, GithubJSON: "{}"},
				Jobs: []domain.CIJob{{ID: domain.NewJobID(id, 0, 0), RunID: id, RunAttempt: 1, Attempt: 1, Repo: r.repo,
					Phase: domain.CIPhaseReady, Planned: true, Labels: []string{depsLabel}, ReadyAt: time.Now()}},
			}
		})
		require.NoError(t, err)
		slow := startPriorityPoll(t, r, r.runner, ports.FetchJobParams{})
		require.Empty(t, slow) // an empty kind list reserves workflow jobs
		start := time.Now()
		fastPoll := startPriorityPoll(t, r, fast, priorityDeps)
		job := <-slow // the deps-only replacement releases the workflow job
		require.NotNil(t, job)
		require.Equal(t, draft.Run.ID, job.Job.RunID)
		require.Nil(t, job.Deps)
		require.Zero(t, time.Since(start))
		require.Nil(t, <-fastPoll)
	})
}

func TestRunnerPriorityReplaceKeepsPriority(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, _ string) {
		fast, err := r.ci.Register(r.ctx, domain.Root(), ports.RegisterRunnerParams{
			Name: "fast", Labels: []string{depsLabel, "other"}, Isolation: domain.CIIsolationVM, Arch: "x64", OS: "linux", Replace: true,
		})
		require.NoError(t, err)
		require.Equal(t, 10, fast.Runner.Priority)
		stored, err := r.store.CI().GetRunner(r.ctx, fast.Runner.ID)
		require.NoError(t, err)
		require.Equal(t, 10, stored.Priority)
		// The index follows the new id: the replacement is still preferred.
		require.Nil(t, priorityFetch(r, fast.Token, priorityDeps))
		run := r.start(time.Minute)
		slow := startPriorityPoll(t, r, r.runner, priorityDeps)
		require.Empty(t, slow)
		job := priorityFetch(r, fast.Token, priorityDeps)
		require.NotNil(t, job)
		require.Equal(t, run.ID, job.Job.RunID)
		require.Nil(t, <-slow)
	})
}

func TestRunnerPriorityLoweringReleasesDeferredJob(t *testing.T) {
	priorityRig(t, 10, func(t *testing.T, r *depsRig, fast string) {
		require.Nil(t, priorityFetch(r, fast, priorityDeps))
		run := r.start(time.Minute)
		start := time.Now()
		slow := startPriorityPoll(t, r, r.runner, priorityDeps)
		require.Empty(t, slow)
		runner, err := r.store.CI().FindRunnerByToken(r.ctx, domain.HashTokenSecret(fast))
		require.NoError(t, err)
		_, err = r.ci.SetRunnerPriority(r.ctx, domain.Root(), runner.ID, 0)
		require.NoError(t, err)
		job := <-slow
		require.NotNil(t, job)
		require.Equal(t, run.ID, job.Job.RunID)
		require.Zero(t, time.Since(start))
	})
}
