// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/cilogs"
	"bnema.dev/ermite/internal/adapters/cisummaries"
	"bnema.dev/ermite/internal/adapters/eventbus"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

// The writes of a run that exists already (a re-run, a flush, the steps of a
// job, its concurrency group) are pinned to the repository of the run (#151):
// the repository deleted and created again under the name after the write was
// authorized, before the first attempt or between two, gets nothing.

const pinWriteWorkflow = `name: pin
on: push
concurrency: deploy
jobs:
  j:
    runs-on: linux
    steps:
      - run: 'true'
`

// writeRig is the CI use cases over the real store, seen through a CIStore
// mock that delegates every call to it: the test intercepts Apply and
// UpdateConcurrency to replace the repository where it wants.
type writeRig struct {
	t     *testing.T
	ctx   context.Context
	store *kvstore.Store
	ci    *usecase.CI
	mock  *mocks.CIStore
	repo  domain.RepoName
	old   domain.RepoID
	now   domain.RepoID

	mu       sync.Mutex
	applied  []domain.RepoID // the RepoID of every Apply the use cases made
	grouped  []domain.RepoID // the repoID of every concurrency update
	onApply  func(n int)     // called before the n-th Apply (1-based) reaches the store
	onUpdate func(n int)     // the same for UpdateConcurrency/UpdateImplicitConcurrency
}

func newWriteRig(t *testing.T) *writeRig {
	t.Helper()
	ctx := t.Context()
	store, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	r := &writeRig{t: t, ctx: ctx, store: store, repo: name(t, "proj"), old: domain.NewRepoID()}
	r.now = r.old
	require.NoError(t, store.Create(ctx, domain.Repo{ID: r.old, Name: r.repo, Visibility: domain.VisibilityPrivate, CreatedAt: now}))
	r.mock = r.delegate(store.CI())
	r.ci = usecase.NewCI(ctx, usecase.CIConfig{
		Store: r.mock, WorkflowState: store.CI(), Logs: cilogs.New(t.TempDir()), Summaries: cisummaries.New(t.TempDir()), Meta: store,
		Repos: mocks.NewGitRepos(t), Reader: mocks.NewRepoReader(t), Git: mocks.NewMergeGit(t), Diff: mocks.NewCIGit(t),
		Bus: eventbus.New(), Clock: &fakeClock{t: now}, Owner: "owner", PublicURL: "https://forge.test",
	})
	t.Cleanup(func() { r.ci.Close(context.Background()) })
	return r
}

// delegate is a CIStore mock whose every method is the real store's, the
// writes recorded and hooked.
func (r *writeRig) delegate(real *kvstore.CI) *mocks.CIStore {
	m := mocks.NewCIStore(r.t)
	m.EXPECT().GetRun(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(real.GetRun).Maybe()
	m.EXPECT().GetRunSource(mock.Anything, mock.Anything).RunAndReturn(real.GetRunSource).Maybe()
	m.EXPECT().GetJob(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(real.GetJob).Maybe()
	m.EXPECT().ListJobs(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(real.ListJobs).Maybe()
	m.EXPECT().FindJobByToken(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(real.FindJobByToken).Maybe()
	m.EXPECT().JobAnnotations(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(real.JobAnnotations).Maybe()
	m.EXPECT().GetActionResolution(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(real.GetActionResolution).Maybe()
	m.EXPECT().ListRunners(mock.Anything).RunAndReturn(real.ListRunners).Maybe()
	m.EXPECT().ListConcurrency(mock.Anything).RunAndReturn(real.ListConcurrency).Maybe()
	m.EXPECT().Apply(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, w ports.CIWrite) (uint64, error) {
		r.mu.Lock()
		r.applied = append(r.applied, w.RepoID)
		n, hook := len(r.applied), r.onApply
		r.mu.Unlock()
		if hook != nil {
			hook(n)
		}
		return real.Apply(ctx, w)
	}).Maybe()
	update := func(real func(context.Context, domain.RepoName, domain.RepoID, string, func(*domain.CIConcurrencyGroupState) error) error) func(context.Context, domain.RepoName, domain.RepoID, string, func(*domain.CIConcurrencyGroupState) error) error {
		return func(ctx context.Context, repo domain.RepoName, id domain.RepoID, group string, fn func(*domain.CIConcurrencyGroupState) error) error {
			r.mu.Lock()
			r.grouped = append(r.grouped, id)
			n, hook := len(r.grouped), r.onUpdate
			r.mu.Unlock()
			if hook != nil {
				hook(n)
			}
			return real(ctx, repo, id, group, fn)
		}
	}
	m.EXPECT().UpdateConcurrency(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(update(real.UpdateConcurrency)).Maybe()
	m.EXPECT().UpdateImplicitConcurrency(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(update(real.UpdateImplicitConcurrency)).Maybe()
	return m
}

// replace deletes the repository and creates another under its name.
func (r *writeRig) replace() {
	r.t.Helper()
	ctx := context.WithoutCancel(r.ctx)
	require.NoError(r.t, r.store.Delete(ctx, r.repo, r.now))
	r.now = domain.NewRepoID()
	require.NoError(r.t, r.store.Create(ctx, domain.Repo{ID: r.now, Name: r.repo, Visibility: domain.VisibilityPrivate, CreatedAt: now.Add(time.Second)}))
}

// run stores a run of the repository with one job: completed, the job ended
// in failure; otherwise the job running under the token secret.
func (r *writeRig) run(status domain.CIStatus, secret string) (domain.CIRun, domain.CIJob) {
	r.t.Helper()
	ci := r.store.CI()
	d, err := ci.CreateRun(r.ctx, r.repo, r.old, ".github/workflows/pin.yml", func(id, number int64) ports.CIRunDraft {
		run := domain.CIRun{Repo: r.repo, ID: id, Number: number, Attempt: 1, WorkflowPath: ".github/workflows/pin.yml", WorkflowName: "pin",
			Event: "push", Ref: "refs/heads/main", Sha: oid("a").String(), Status: status, CreatedAt: now, Trusted: true}
		j := domain.CIJob{ID: domain.NewJobID(id, 0, 0), RunID: id, Attempt: 1, RunAttempt: 1, Repo: r.repo, Key: "j", Name: "j", Planned: true, CreatedAt: now}
		if status == domain.CICompleted {
			run.Conclusion, run.CompletedAt = domain.CIFailure, now
			j.Phase, j.Conclusion, j.CompletedAt = domain.CIPhaseEnded, domain.CIFailure, now
		} else {
			j.Phase, j.TokenHash, j.RunnerID, j.RunnerName, j.StartedAt = domain.CIPhaseRunning, domain.HashTokenSecret(secret), "r1", "alpha", now
		}
		return ports.CIRunDraft{Run: run, Jobs: []domain.CIJob{j}, Source: domain.CIRunSource{WorkflowYAML: pinWriteWorkflow, GithubJSON: "{}"}}
	})
	require.NoError(r.t, err)
	return d.Run, d.Jobs[0]
}

// noRunsInReplacement asserts the replacement has no run, and the old
// repository's writes went nowhere.
func (r *writeRig) noRunsInReplacement() {
	r.t.Helper()
	require.NotEqual(r.t, r.old, r.now, "the repository was replaced")
	ids, err := r.store.CI().RunIDs(r.ctx, r.repo)
	require.NoError(r.t, err)
	assert.Empty(r.t, ids, "no run in the replacement")
	groups, err := r.store.CI().ListConcurrency(r.ctx)
	require.NoError(r.t, err)
	assert.Empty(r.t, groups, "no concurrency group in the replacement")
}

// pinnedTo asserts every write the use cases made was pinned to id.
func (r *writeRig) pinnedTo(id domain.RepoID) {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(r.t, r.applied)
	for _, got := range append(append([]domain.RepoID(nil), r.applied...), r.grouped...) {
		assert.Equal(r.t, id, got)
	}
}

// A re-run is pinned to the repository it was authorized on: the repository
// replaced after the authorization, before the write, gets no new attempt.
func TestRerunIsPinnedToTheAuthorizedRepository(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(map[bool]string{false: "current", true: "replaced"}[replaced], func(t *testing.T) {
			r := newWriteRig(t)
			run, _ := r.run(domain.CICompleted, "")
			if replaced {
				r.onApply = func(n int) {
					if n == 1 {
						r.replace()
					}
				}
			}
			_, err := r.ci.RerunRun(r.ctx, domain.Root(), r.repo, run.ID, true)
			if replaced {
				require.ErrorIs(t, err, domain.ErrNotFound)
				r.noRunsInReplacement()
			} else {
				require.NoError(t, err)
				got, err := r.store.CI().GetRun(r.ctx, r.repo, run.ID)
				require.NoError(t, err)
				assert.EqualValues(t, 2, got.Attempt, "the re-run is stored in the authorized repository")
			}
			r.pinnedTo(r.old)
		})
	}
}

// A flush (here a cancel) is pinned to the repository of the run: replaced
// after the cancel was authorized and before the flush, the replacement gets
// nothing. (A replacement between two attempts of the same write is the
// store's: see the kvstore pin tests.)
func TestRunFlushIsPinnedToTheRunsRepository(t *testing.T) {
	r := newWriteRig(t)
	run, _ := r.run(domain.CIInProgress, jobSecret)
	r.onApply = func(n int) {
		if n == 1 {
			r.replace()
		}
	}
	_, err := r.ci.CancelRun(r.ctx, domain.Root(), r.repo, run.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	r.noRunsInReplacement()
	r.pinnedTo(r.old)
}

// The steps a runner reports are written with the job, pinned to the
// repository the stored job belongs to.
func TestJobStepsArePinnedToTheJobsRepository(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(map[bool]string{false: "current", true: "replaced"}[replaced], func(t *testing.T) {
			r := newWriteRig(t)
			_, j := r.run(domain.CIInProgress, jobSecret)
			if replaced {
				r.onApply = func(n int) {
					if n == 1 {
						r.replace()
					}
				}
			}
			err := r.ci.UpdateJob(r.ctx, jobSecret, j.ID, []ports.StepUpdate{{Number: 1, Name: "build", State: domain.CIStepInProgress, StartedAt: now}}, nil)
			if replaced {
				require.ErrorIs(t, err, domain.ErrNotFound)
				r.noRunsInReplacement()
			} else {
				require.NoError(t, err)
				got, err := r.store.CI().GetJob(r.ctx, j.RunID, 1, j.ID)
				require.NoError(t, err)
				require.Len(t, got.Steps, 1)
			}
			r.pinnedTo(r.old)
		})
	}
}

// The concurrency group a run acquires is pinned to the repository of the
// run: replaced while the run is planned, the replacement gets no group; and
// the reconciliation repairs a group under the ID it is stored under, never
// the replacement's.
func TestConcurrencyGroupsArePinnedToTheRunsRepository(t *testing.T) {
	t.Run("acquire", func(t *testing.T) {
		r := newWriteRig(t)
		run, _ := r.run(domain.CICompleted, "")
		r.onUpdate = func(n int) {
			if n == 1 {
				r.replace() // the re-run is stored, and is planned: it takes its group
			}
		}
		_, err := r.ci.RerunRun(r.ctx, domain.Root(), r.repo, run.ID, false)
		require.ErrorIs(t, err, domain.ErrNotFound)
		r.noRunsInReplacement()
		r.pinnedTo(r.old)
	})
	t.Run("reconcile", func(t *testing.T) {
		r := newWriteRig(t)
		require.NoError(t, r.store.CI().UpdateConcurrency(r.ctx, r.repo, r.old, "deploy", func(st *domain.CIConcurrencyGroupState) error {
			st.Record.Running = &domain.CIConcurrencyEntry{RunID: 999, Attempt: 1}
			return nil
		}))
		r.onUpdate = func(n int) {
			if n == 1 {
				r.replace()
				require.NoError(t, r.store.CI().UpdateConcurrency(r.ctx, r.repo, r.now, "deploy", func(st *domain.CIConcurrencyGroupState) error {
					st.Record.Running = &domain.CIConcurrencyEntry{RunID: 1000, Attempt: 1}
					return nil
				}))
			}
		}
		r.ci.ReconcileConcurrency(r.ctx)
		groups, err := r.store.CI().ListConcurrency(r.ctx)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		assert.Equal(t, r.now, groups[0].RepoID)
		require.NotNil(t, groups[0].State.Record.Running)
		assert.EqualValues(t, 1000, groups[0].State.Record.Running.RunID, "the replacement's group is not pruned")
		r.mu.Lock()
		defer r.mu.Unlock()
		assert.Equal(t, []domain.RepoID{r.old}, r.grouped, "repaired under the ID it was listed with")
	})
}
