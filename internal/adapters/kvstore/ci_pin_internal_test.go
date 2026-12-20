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

// pinRun is a run with one job of the pinRepo repository, read back with its
// versions, and the ID of that repository.
func pinRun(t *testing.T, s *Store, n domain.RepoName) (domain.CIRun, domain.CIJob, domain.RepoID) {
	t.Helper()
	ctx := context.Background()
	id := scopeOfRepo(t, s, n).id()
	d, err := s.CI().CreateRun(ctx, n, id, "w.yml", func(runID, number int64) ports.CIRunDraft {
		j := domain.CIJob{ID: domain.NewJobID(runID, 0, 0), RunID: runID, Attempt: 1, RunAttempt: 1, Repo: n, Key: "build", Name: "build", Phase: domain.CIPhaseWaiting, CreatedAt: rekeyCreated}
		return ports.CIRunDraft{
			Run:    domain.CIRun{Repo: n, ID: runID, Number: number, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated},
			Jobs:   []domain.CIJob{j},
			Source: domain.CIRunSource{WorkflowYAML: "on: push", GithubJSON: "{}"},
		}
	})
	require.NoError(t, err)
	job, err := s.CI().GetJob(ctx, d.Run.ID, 1, d.Jobs[0].ID)
	require.NoError(t, err)
	require.Equal(t, id, job.RepoID, "a stored job comes back with the ID of its repository")
	return d.Run, job, id
}

// pinnedWrites are CI writes of every kind of record, all of the run's
// repository: each must be refused once that repository was replaced.
func pinnedWrites(n domain.RepoName, id domain.RepoID, run domain.CIRun, job domain.CIJob) map[string]ports.CIWrite {
	newRun := domain.CIRun{Repo: n, ID: run.ID + 100, Number: 100, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}
	newJob := job
	newJob.RunAttempt, newJob.Version, newJob.RepoID = 2, 0, ""
	ann := ports.CIStepAnnotations{Repo: n, Exec: ports.CILogRef{RunID: run.ID, JobID: job.ID, Attempt: 1}, Step: 1,
		Items: []domain.CIAnnotation{{Level: domain.AnnotationNotice, Message: "late", Step: 1}}}
	return map[string]ports.CIWrite{
		"new run":     {RepoID: id, Runs: []domain.CIRun{newRun}},
		"new job":     {RepoID: id, Jobs: []domain.CIJob{newJob}},
		"check":       {RepoID: id, Checks: []domain.CICheck{{ID: job.ID, Repo: n, Sha: "abc", Name: "build", Status: domain.CIQueued, RunID: run.ID, JobID: job.ID, Attempt: 1, CreatedAt: rekeyCreated}}},
		"annotations": {RepoID: id, Annotations: []ports.CIStepAnnotations{ann}},
		"token": {RepoID: id, RepoTokens: []domain.CIRepoToken{{
			ID: "late", Hash: domain.HashTokenSecret("ermitegh_late"), Repo: n, RunID: run.ID, RunAttempt: 1, JobID: job.ID, ExpiresAt: rekeyCreated.Add(1e12), CreatedAt: rekeyCreated,
		}}},
	}
}

// ciKeysOf counts the CI keys stored under the scope sc.
func ciKeysOf(ctx context.Context, s *Store, sc repoScope) int {
	n := 0
	for _, p := range []string{runPrefix, checkPrefix} {
		for range s.db.Snapshot(ctx).Prefix(ctx, []byte(sc.prefix(p))) {
			n++
		}
	}
	return n
}

// A CI write authorized on a repository that was deleted and created again
// under its name before the write is domain.ErrNotFound, whatever it writes,
// and lands nothing under the new repository.
func TestCIApplyRefusesAReplacementBeforeTheFirstAttempt(t *testing.T) {
	for name := range pinnedWrites(domain.RepoName{}, "", domain.CIRun{}, domain.CIJob{}) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, n := pinRepo(t)
			run, job, id := pinRun(t, s, n)
			replaceRepo(t, s, n)
			fresh := scopeOfRepo(t, s, n)
			_, err := s.CI().Apply(ctx, pinnedWrites(n, id, run, job)[name])
			require.ErrorIs(t, err, domain.ErrNotFound)
			assert.Zero(t, ciKeysOf(ctx, s, fresh), "nothing under the new repository")
			assert.Zero(t, s.CountKeysForTest(ctx, annotPrefix))
			assert.Zero(t, s.CountKeysForTest(ctx, repoTokenPrefix))
		})
	}
}

// A stored job, and the resolutions of a run, carry the ID of their
// repository: once it is replaced, a write of them is domain.ErrNotFound.
func TestCIApplyRefusesStoredRecordsOfAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	run, job, id := pinRun(t, s, n)
	replaceRepo(t, s, n)
	newID := scopeOfRepo(t, s, n).id()

	job.Phase = domain.CIPhaseReady
	_, err := s.CI().Apply(ctx, ports.CIWrite{RepoID: id, Jobs: []domain.CIJob{job}})
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.CI().Apply(ctx, ports.CIWrite{RepoID: newID, Jobs: []domain.CIJob{job}})
	require.ErrorIs(t, err, domain.ErrNotFound, "nor is the job of the old one moved to the new one")

	res := ports.CIWrite{RepoID: id, Resolutions: []domain.CIActionResolution{{RunID: run.ID, RunAttempt: 1, Key: "a/b@v1", NameWithOwner: "a/b", ResolvedSHA: "1", Source: domain.CIActionGitHub}}}
	_, err = s.CI().Apply(ctx, res)
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Zero(t, s.CountKeysForTest(ctx, resolutionPrefix))

	_, err = s.CI().Apply(ctx, ports.CIWrite{Runs: []domain.CIRun{run}})
	require.ErrorIs(t, err, domain.ErrInvalid, "a write bound to no ID")
}

// A repository replaced between the staging of a CI write and its batch makes
// the retry domain.ErrNotFound: the write is staged once, and nothing lands
// under either scope.
func TestCIApplyRefusesAReplacementBetweenRetries(t *testing.T) {
	for name := range pinnedWrites(domain.RepoName{}, "", domain.CIRun{}, domain.CIJob{}) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, n := pinRepo(t)
			run, job, id := pinRun(t, s, n)
			first := scopeOfRepo(t, s, n)
			before := ciKeysOf(ctx, s, first)
			attempts := 0
			_, err := s.CI().applyWith(ctx, pinnedWrites(n, id, run, job)[name], func(ctx context.Context, b *kv.Batch) (uint64, error) {
				attempts++
				if attempts == 1 {
					replaceRepo(t, s, n)
				}
				return s.db.Apply(ctx, b)
			})
			require.ErrorIs(t, err, domain.ErrNotFound)
			assert.Equal(t, 1, attempts, "not staged again for the new repository")
			assert.Zero(t, ciKeysOf(ctx, s, scopeOfRepo(t, s, n)), "nothing under the new repository")
			assert.Zero(t, ciKeysOf(ctx, s, first), "the old one is deleted whole")
			assert.Positive(t, before)
			assert.Zero(t, s.CountKeysForTest(ctx, annotPrefix))
			assert.Zero(t, s.CountKeysForTest(ctx, repoTokenPrefix))
		})
	}
}

// A concurrency group update authorized on a repository replaced before it is
// domain.ErrNotFound: fn never sees the group of the new repository.
func TestUpdateConcurrencyRefusesAReplacementBeforeTheFirstAttempt(t *testing.T) {
	for _, implicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "implicit"}[implicit], func(t *testing.T) {
			ctx := context.Background()
			s, n := pinRepo(t)
			ci := s.CI()
			id := scopeOfRepo(t, s, n).id()
			replaceRepo(t, s, n)
			newID := scopeOfRepo(t, s, n).id()
			hold := func(st *domain.CIConcurrencyGroupState) error {
				st.Record.Running = &domain.CIConcurrencyEntry{RunID: 1, Attempt: 1}
				return nil
			}
			require.NoError(t, ci.updateConcurrency(ctx, n, newID, "g", hold, implicit))
			err := ci.updateConcurrency(ctx, n, id, "g", func(*domain.CIConcurrencyGroupState) error {
				t.Error("called on the group of the new repository")
				return nil
			}, implicit)
			require.ErrorIs(t, err, domain.ErrNotFound)
			err = ci.updateConcurrency(ctx, n, "", "g", func(*domain.CIConcurrencyGroupState) error {
				t.Error("called without an ID")
				return nil
			}, implicit)
			require.ErrorIs(t, err, domain.ErrInvalid)
			groups, err := ci.ListConcurrency(ctx)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			assert.Equal(t, newID, groups[0].RepoID, "a group is listed with the ID it is stored under")
			assert.EqualValues(t, 1, groups[0].State.Record.Running.RunID, "the group of the new repository is untouched")
		})
	}
}

// A repository replaced while fn decides is domain.ErrNotFound on the retry:
// fn is called once, and the decision lands in neither repository.
func TestUpdateConcurrencyRefusesAReplacementBetweenRetries(t *testing.T) {
	for _, implicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "implicit"}[implicit], func(t *testing.T) {
			ctx := context.Background()
			s, n := pinRepo(t)
			ci := s.CI()
			id := scopeOfRepo(t, s, n).id()
			calls := 0
			err := ci.updateConcurrency(ctx, n, id, "g", func(st *domain.CIConcurrencyGroupState) error {
				calls++
				if calls == 1 {
					replaceRepo(t, s, n)
				}
				st.Record.Running = &domain.CIConcurrencyEntry{RunID: 7, Attempt: 1}
				return nil
			}, implicit)
			require.ErrorIs(t, err, domain.ErrNotFound)
			assert.Equal(t, 1, calls)
			groups, err := ci.ListConcurrency(ctx)
			require.NoError(t, err)
			assert.Empty(t, groups)
		})
	}
}

// A batch of resolutions alone names its repository only through the run of
// each resolution: replaced between two attempts, the retry is
// domain.ErrNotFound (not domain.ErrConflict), and no resolution lands.
func TestCIApplyResolutionsOnlyRefusesAReplacementBetweenRetries(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	run, _, id := pinRun(t, s, n)
	w := ports.CIWrite{RepoID: id, Resolutions: []domain.CIActionResolution{{
		RunID: run.ID, RunAttempt: 1, Key: "a/b@v1", NameWithOwner: "a/b", ResolvedSHA: "1", Source: domain.CIActionGitHub,
	}}}
	attempts := 0
	_, err := s.CI().applyWith(ctx, w, func(ctx context.Context, b *kv.Batch) (uint64, error) {
		attempts++
		if attempts == 1 {
			replaceRepo(t, s, n)
		}
		return s.db.Apply(ctx, b)
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, attempts)
	assert.Zero(t, s.CountKeysForTest(ctx, resolutionPrefix))
}

// foreignFlush is the flush of a job of the run's repository n that also
// issues the archive token of a commit of another repository, foreign: the
// token is bound to the ID of foreign, not to the run's.
func foreignFlush(t *testing.T, s *Store, n domain.RepoName) (ports.CIWrite, domain.RepoName) {
	t.Helper()
	ctx := context.Background()
	foreign := mustRepoName(t, "action")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: foreign, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	run, job, id := pinRun(t, s, n)
	job.Phase, job.RunnerID = domain.CIPhaseRunning, "r1"
	arch := domain.CIRepoToken{
		ID: "arch", Hash: domain.HashTokenSecret("ermitegh_arch"), Repo: foreign, RepoID: scopeOfRepo(t, s, foreign).id(),
		RunID: run.ID, RunAttempt: 1, JobID: job.ID, Archive: true, Sha: "1111111111111111111111111111111111111111",
		ExpiresAt: rekeyCreated.Add(time.Hour), CreatedAt: rekeyCreated,
	}
	own := domain.CIRepoToken{
		ID: "own", Hash: domain.HashTokenSecret("ermitegh_own"), Repo: n, RunID: run.ID, RunAttempt: 1, JobID: job.ID,
		ExpiresAt: rekeyCreated.Add(time.Hour), CreatedAt: rekeyCreated,
	}
	return ports.CIWrite{RepoID: id, Jobs: []domain.CIJob{job}, RepoTokens: []domain.CIRepoToken{own, arch}}, foreign
}

// A flush with a foreign archive token: the foreign repository is held to the
// token's own ID (a replaced one refuses the token, domain.ErrConflict as
// before, a missing one domain.ErrNotFound, and the flush is not written); the run's repository is held to the
// pin (replaced between two attempts: domain.ErrNotFound, nothing lands).
func TestCIApplyWithAForeignArchiveToken(t *testing.T) {
	t.Run("current", func(t *testing.T) {
		ctx := context.Background()
		s, n := pinRepo(t)
		w, _ := foreignFlush(t, s, n)
		_, err := s.CI().Apply(ctx, w)
		require.NoError(t, err)
		assert.Equal(t, 2, s.CountKeysForTest(ctx, repoTokenPrefix))
	})
	t.Run("foreign replaced", func(t *testing.T) {
		ctx := context.Background()
		s, n := pinRepo(t)
		w, foreign := foreignFlush(t, s, n)
		replaceRepo(t, s, foreign)
		_, err := s.CI().Apply(ctx, w)
		require.ErrorIs(t, err, domain.ErrConflict, "the token is of another repository than the one now under the name")
		assert.Zero(t, s.CountKeysForTest(ctx, repoTokenPrefix))
		job, err := s.CI().GetJob(ctx, w.Jobs[0].RunID, 1, w.Jobs[0].ID)
		require.NoError(t, err)
		assert.Equal(t, domain.CIPhaseWaiting, job.Phase, "the flush is not written")
	})
	t.Run("foreign missing", func(t *testing.T) {
		ctx := context.Background()
		s, n := pinRepo(t)
		w, foreign := foreignFlush(t, s, n)
		require.NoError(t, s.DeleteNamedForTest(ctx, foreign))
		_, err := s.CI().Apply(ctx, w)
		require.ErrorIs(t, err, domain.ErrNotFound, "the token's repository is gone, and nothing took its name")
		require.NotErrorIs(t, err, domain.ErrConflict)
		assert.Zero(t, s.CountKeysForTest(ctx, repoTokenPrefix))
		job, err := s.CI().GetJob(ctx, w.Jobs[0].RunID, 1, w.Jobs[0].ID)
		require.NoError(t, err)
		assert.Equal(t, domain.CIPhaseWaiting, job.Phase, "the flush is not written")
	})
	t.Run("run repository replaced between attempts", func(t *testing.T) {
		ctx := context.Background()
		s, n := pinRepo(t)
		w, _ := foreignFlush(t, s, n)
		first := scopeOfRepo(t, s, n)
		attempts := 0
		_, err := s.CI().applyWith(ctx, w, func(ctx context.Context, b *kv.Batch) (uint64, error) {
			attempts++
			if attempts == 1 {
				replaceRepo(t, s, n)
			}
			return s.db.Apply(ctx, b)
		})
		require.ErrorIs(t, err, domain.ErrNotFound)
		assert.Equal(t, 1, attempts)
		assert.Zero(t, s.CountKeysForTest(ctx, repoTokenPrefix))
		assert.Zero(t, ciKeysOf(ctx, s, first))
		assert.Zero(t, ciKeysOf(ctx, s, scopeOfRepo(t, s, n)))
	})
}
