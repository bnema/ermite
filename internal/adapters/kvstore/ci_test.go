// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// ciRepo opens a store holding repository "proj".
func ciRepo(t *testing.T) (*kvstore.Store, *kvstore.CI, domain.RepoName) {
	t.Helper()
	s := openStore(t, t.TempDir())
	n := name(t, "proj")
	require.NoError(t, s.Create(context.Background(), domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	return s, s.CI(), n
}

func draftOf(repo domain.RepoName, workflow string, jobs int) func(id, number int64) ports.CIRunDraft {
	return func(id, number int64) ports.CIRunDraft {
		d := ports.CIRunDraft{
			Run: domain.CIRun{
				Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: workflow, WorkflowName: "ci", Event: "push",
				Ref: "refs/heads/main", Sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.CIQueued, CreatedAt: created,
			},
			Source: domain.CIRunSource{WorkflowYAML: "on: push", GithubJSON: "{}"},
		}
		for i := range jobs {
			j := domain.CIJob{
				ID: domain.NewJobID(id, i, 0), RunID: id, Attempt: 1, RunAttempt: 1, Repo: repo, Key: "build", Name: "build",
				Phase: domain.CIPhaseReady, ReadyAt: created.Add(time.Duration(i) * time.Second), CreatedAt: created,
				Labels: []string{"self-hosted"}, Index: i, TimeoutMinutes: 360, Planned: true,
			}
			d.Jobs = append(d.Jobs, j)
			d.Checks = append(d.Checks, domain.CICheck{
				ID: j.ID, Repo: repo, Sha: d.Run.Sha, Name: j.Name, Status: domain.CIQueued, RunID: id, JobID: j.ID, Attempt: 1,
				WorkflowName: "ci", CreatedAt: created,
			})
		}
		return d
	}
}

func TestCICreateRunTakesIncreasingIdsAndPerWorkflowNumbers(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)

	a, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), ".github/workflows/ci.yml", draftOf(n, ".github/workflows/ci.yml", 1))
	require.NoError(t, err)
	b, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), ".github/workflows/ci.yml", draftOf(n, ".github/workflows/ci.yml", 1))
	require.NoError(t, err)
	c, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), ".github/workflows/lint.yml", draftOf(n, ".github/workflows/lint.yml", 0))
	require.NoError(t, err)

	assert.Equal(t, []int64{1, 2, 3}, []int64{a.Run.ID, b.Run.ID, c.Run.ID})
	assert.Equal(t, []int64{1, 2, 1}, []int64{a.Run.Number, b.Run.Number, c.Run.Number})
	assert.NotZero(t, a.Run.Version)
}

func TestCIConcurrentCreateRunNeverSharesAnId(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	var mu sync.Mutex
	ids := map[int64]bool{}
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
			if assert.NoError(t, err) {
				mu.Lock()
				defer mu.Unlock()
				assert.False(t, ids[d.Run.ID], "id %d handed out twice", d.Run.ID)
				ids[d.Run.ID] = true
			}
		}()
	}
	wg.Wait()
	assert.Len(t, ids, 12)
}

func TestCICreateRunFailsOnAMissingRepository(t *testing.T) {
	_, ci, _ := ciRepo(t)
	ghost := name(t, "ghost")
	_, err := ci.CreateRun(context.Background(), ghost, ci.RepoIDForTest(t, ghost), "w.yml", draftOf(ghost, "w.yml", 1))
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCIJobIndexesFollowThePhase(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 2))
	require.NoError(t, err)

	ready, err := ci.ListReadyJobs(ctx, 10)
	require.NoError(t, err)
	require.Len(t, ready, 2)
	assert.Equal(t, d.Jobs[0].ID, ready[0].ID, "oldest first")

	open, err := ci.ListOpenRuns(ctx)
	require.NoError(t, err)
	assert.Len(t, open, 1)

	// Assign the first job: it leaves the queue, enters the active set and its
	// token becomes findable.
	j := ready[0]
	hash := domain.HashTokenSecret("ermitejob_x")
	j.Phase, j.TokenHash, j.AssignedAt = domain.CIPhaseAssigned, hash, created.Add(time.Minute)
	j.TokenValidUntil = created.Add(48 * time.Hour)
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Jobs: []domain.CIJob{j}})
	require.NoError(t, err)

	ready, _ = ci.ListReadyJobs(ctx, 10)
	assert.Len(t, ready, 1)
	active, err := ci.ListActiveJobs(ctx)
	require.NoError(t, err)
	require.Len(t, active, 1)
	assert.Equal(t, j.ID, active[0].ID)
	found, err := ci.FindJobByToken(ctx, hash, created.Add(2*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, j.ID, found.ID)
	_, err = ci.FindJobByToken(ctx, hash, created.Add(72*time.Hour))
	assert.ErrorIs(t, err, domain.ErrNotFound, "an expired token is not found")

	// A new token replaces the old one.
	j2, err := ci.GetJob(ctx, j.RunID, j.RunAttempt, j.ID)
	require.NoError(t, err)
	j2.TokenHash = domain.HashTokenSecret("ermitejob_y")
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Jobs: []domain.CIJob{j2}})
	require.NoError(t, err)
	_, err = ci.FindJobByToken(ctx, hash, created.Add(2*time.Minute))
	assert.ErrorIs(t, err, domain.ErrNotFound, "the replaced token is gone")

	// End it.
	j3, _ := ci.GetJob(ctx, j.RunID, j.RunAttempt, j.ID)
	j3.Phase, j3.Conclusion = domain.CIPhaseEnded, domain.CISuccess
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Jobs: []domain.CIJob{j3}})
	require.NoError(t, err)
	active, _ = ci.ListActiveJobs(ctx)
	assert.Empty(t, active)
}

func TestCIApplyChecksVersions(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)

	a, err := ci.GetRun(ctx, ci.RepoIDForTest(t, n), d.Run.ID)
	require.NoError(t, err)
	b := a
	a.Status = domain.CIInProgress
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Runs: []domain.CIRun{a}})
	require.NoError(t, err)
	b.Status = domain.CICompleted
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Runs: []domain.CIRun{b}})
	assert.ErrorIs(t, err, domain.ErrConflict, "a write on a stale copy loses")
}

func TestCIChecksAreOrderedAndLimited(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 3))
	require.NoError(t, err)

	checks, more, err := ci.ListChecks(ctx, ci.RepoIDForTest(t, n), d.Run.Sha, 10)
	require.NoError(t, err)
	assert.Len(t, checks, 3)
	assert.False(t, more)
	checks, more, err = ci.ListChecks(ctx, ci.RepoIDForTest(t, n), d.Run.Sha, 2)
	require.NoError(t, err)
	assert.Len(t, checks, 2)
	assert.True(t, more)
	none, _, err := ci.ListChecks(ctx, ci.RepoIDForTest(t, n), "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 10)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestCIListRunsNewestFirstAndBounded(t *testing.T) {
	ctx := context.Background()
	s, ci, n := ciRepo(t)
	other := name(t, "other")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: other, Visibility: domain.VisibilityPublic, CreatedAt: created}))
	_, err := ci.CreateRun(ctx, other, ci.RepoIDForTest(t, other), "w.yml", draftOf(other, "w.yml", 0))
	require.NoError(t, err)
	for range 5 {
		_, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 0))
		require.NoError(t, err)
	}
	runs, err := ci.ListRuns(ctx, ci.RepoIDForTest(t, n), 0, 3)
	require.NoError(t, err)
	require.Len(t, runs, 3)
	assert.Equal(t, []int64{6, 5, 4}, []int64{runs[0].ID, runs[1].ID, runs[2].ID})
	runs, err = ci.ListRuns(ctx, ci.RepoIDForTest(t, n), 4, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{3, 2}, []int64{runs[0].ID, runs[1].ID})
	runs, err = ci.ListRuns(ctx, ci.RepoIDForTest(t, n), 0, 0)
	require.NoError(t, err)
	require.Len(t, runs, 5)
	assert.Equal(t, int64(6), runs[0].ID)
	assert.Equal(t, int64(2), runs[4].ID)
	ids, err := ci.RunIDs(ctx, ci.RepoIDForTest(t, n))
	require.NoError(t, err)
	assert.Len(t, ids, 5)
}

func TestCIRunnersCreateReplaceFindRemove(t *testing.T) {
	ctx := context.Background()
	_, ci, _ := ciRepo(t)
	h1, h2 := domain.HashTokenSecret("ermiterun_1"), domain.HashTokenSecret("ermiterun_2")
	r1 := domain.CIRunner{ID: "r1", Name: "Alpha", Labels: []string{"linux"}, Isolation: domain.CIIsolationVM, TokenHash: h1, RegisteredAt: created}
	_, err := ci.CreateRunner(ctx, r1, false)
	require.NoError(t, err)

	r2 := domain.CIRunner{ID: "r2", Name: "alpha", TokenHash: h2, RegisteredAt: created}
	_, err = ci.CreateRunner(ctx, r2, false)
	assert.ErrorIs(t, err, domain.ErrAlreadyExists, "names are case-insensitive")

	removed, err := ci.CreateRunner(ctx, r2, true)
	require.NoError(t, err)
	require.Len(t, removed, 1)
	assert.Equal(t, "r1", removed[0].ID)
	_, err = ci.FindRunnerByToken(ctx, h1)
	assert.ErrorIs(t, err, domain.ErrNotFound, "the replaced runner's token stops working")
	got, err := ci.FindRunnerByToken(ctx, h2)
	require.NoError(t, err)
	assert.Equal(t, "r2", got.ID)

	list, err := ci.ListRunners(ctx)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	_, err = ci.RemoveRunner(ctx, "r2")
	require.NoError(t, err)
	_, err = ci.RemoveRunner(ctx, "r2")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.FindRunnerByToken(ctx, h2)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	// The name is free again.
	_, err = ci.CreateRunner(ctx, domain.CIRunner{ID: "r3", Name: "alpha", TokenHash: domain.HashTokenSecret("ermiterun_3")}, false)
	assert.NoError(t, err)
}

func TestCISetRunnerVersion(t *testing.T) {
	ctx := context.Background()
	_, ci, _ := ciRepo(t)
	h := domain.HashTokenSecret("ermiterun_v")
	_, err := ci.CreateRunner(ctx, domain.CIRunner{ID: "r1", Name: "alpha", Version: "v1", TokenHash: h, RegisteredAt: created}, false)
	require.NoError(t, err)

	require.NoError(t, ci.SetRunnerVersion(ctx, "r1", "v2"))
	got, err := ci.GetRunner(ctx, "r1")
	require.NoError(t, err)
	assert.Equal(t, "v2", got.Version)
	assert.Equal(t, h, got.TokenHash, "the rest of the record is kept")
	assert.Equal(t, "alpha", got.Name)

	// An unchanged version is not written.
	before, ok := ci.RawVersionForTest(ctx, "r1")
	require.True(t, ok)
	require.NoError(t, ci.SetRunnerVersion(ctx, "r1", "v2"))
	after, _ := ci.RawVersionForTest(ctx, "r1")
	assert.Equal(t, before, after)

	assert.ErrorIs(t, ci.SetRunnerVersion(ctx, "gone", "v1"), domain.ErrNotFound)
}

func TestCISweepRemovesOldCompletedRunsOnly(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	oldRun, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	newRun, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	openRun, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)

	for _, tc := range []struct {
		d  ports.CIRunDraft
		at time.Time
	}{{oldRun, created}, {newRun, created.Add(100 * 24 * time.Hour)}} {
		run, _ := ci.GetRun(ctx, ci.RepoIDForTest(t, n), tc.d.Run.ID)
		run.Status, run.Conclusion, run.CompletedAt = domain.CICompleted, domain.CISuccess, tc.at
		job, _ := ci.GetJob(ctx, run.ID, 1, tc.d.Jobs[0].ID)
		job.Phase, job.Conclusion = domain.CIPhaseEnded, domain.CISuccess
		_, err := ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Runs: []domain.CIRun{run}, Jobs: []domain.CIJob{job}})
		require.NoError(t, err)
	}

	ids, err := ci.Sweep(ctx, created.Add(90*24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, []int64{oldRun.Run.ID}, ids)

	_, err = ci.GetRun(ctx, ci.RepoIDForTest(t, n), oldRun.Run.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.GetRunSource(ctx, oldRun.Run.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	jobs, _ := ci.ListJobs(ctx, oldRun.Run.ID, 1)
	assert.Empty(t, jobs)
	_, err = ci.GetRun(ctx, ci.RepoIDForTest(t, n), newRun.Run.ID)
	assert.NoError(t, err)
	_, err = ci.GetRun(ctx, ci.RepoIDForTest(t, n), openRun.Run.ID)
	assert.NoError(t, err, "an open run is never swept")

	// Numbers are never reused.
	next, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 0))
	require.NoError(t, err)
	assert.Equal(t, int64(4), next.Run.Number)
}

func TestCIRepositoryDeletionRemovesEverythingAndRestartsNumbers(t *testing.T) {
	ctx := context.Background()
	s, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 2))
	require.NoError(t, err)
	_, err = ci.CreateRunner(ctx, domain.CIRunner{ID: "r1", Name: "a", TokenHash: domain.HashTokenSecret("x")}, false)
	require.NoError(t, err)

	require.NoError(t, s.DeleteNamedForTest(ctx, n))

	_, err = ci.GetRun(ctx, ci.RepoIDForTest(t, n), d.Run.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.GetRunSource(ctx, d.Run.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	jobs, _ := ci.ListJobs(ctx, d.Run.ID, 1)
	assert.Empty(t, jobs)
	checks, _, _ := ci.ListChecks(ctx, ci.RepoIDForTest(t, n), d.Run.Sha, 10)
	assert.Empty(t, checks)
	ready, _ := ci.ListReadyJobs(ctx, 10)
	assert.Empty(t, ready)
	open, _ := ci.ListOpenRuns(ctx)
	assert.Empty(t, open)
	runners, _ := ci.ListRunners(ctx)
	assert.Len(t, runners, 1, "runners do not belong to a repository")

	// A repository created again under the name starts its run numbers at 1,
	// while ids are never reused.
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	again, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 0))
	require.NoError(t, err)
	assert.Equal(t, int64(1), again.Run.Number)
	assert.Equal(t, int64(2), again.Run.ID)
}

func TestCIStateSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	n := name(t, "proj")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	ci := s.CI()
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	j := d.Jobs[0]
	hash := domain.HashTokenSecret("ermitejob_z")
	j.Phase, j.TokenHash, j.RunnerID, j.RunnerName = domain.CIPhaseRunning, hash, "r1", "alpha"
	j.Steps = []domain.CIStep{{Number: 1, Name: "Set up job", State: domain.CIStepCompleted, Conclusion: domain.CISuccess, HasLines: true, LogStart: 0}}
	j.Outputs = map[string]string{"a": "b"}
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Jobs: []domain.CIJob{j}})
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))

	s2, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	defer func() { _ = s2.Close(ctx) }()
	ci2 := s2.CI()
	got, err := ci2.FindJobByToken(ctx, hash, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, domain.CIPhaseRunning, got.Phase)
	assert.Equal(t, "alpha", got.RunnerName)
	assert.Equal(t, map[string]string{"a": "b"}, got.Outputs)
	require.Len(t, got.Steps, 1)
	assert.True(t, got.Steps[0].HasLines)
	active, _ := ci2.ListActiveJobs(ctx)
	assert.Len(t, active, 1)
}

func TestCICancelReasonsRoundTrip(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	for _, reason := range []domain.CICancelReason{domain.CICancelUser, domain.CICancelFailFast, domain.CICancelTimeout, domain.CICancelNone} {
		j, err := ci.GetJob(ctx, d.Run.ID, 1, d.Jobs[0].ID)
		require.NoError(t, err)
		j.CancelReason, j.CancelMessage, j.CancelRequestedAt = reason, "why", created
		_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Jobs: []domain.CIJob{j}})
		require.NoError(t, err)
		got, err := ci.GetJob(ctx, d.Run.ID, 1, d.Jobs[0].ID)
		require.NoError(t, err)
		assert.Equal(t, reason, got.CancelReason)
	}
}

// Run.Name round-trips, and a run stored without one (before the field existed)
// reads as its workflow name.
func TestCIRunNameRoundTripsAndDefaultsToTheWorkflowName(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)

	old, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), ".github/workflows/ci.yml", draftOf(n, ".github/workflows/ci.yml", 0))
	require.NoError(t, err)
	got, err := ci.GetRun(ctx, ci.RepoIDForTest(t, n), old.Run.ID)
	require.NoError(t, err)
	assert.Equal(t, "ci", got.WorkflowName)
	assert.Equal(t, "ci", got.Name, "no stored name: the workflow name")

	named, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), ".github/workflows/ci.yml", func(id, number int64) ports.CIRunDraft {
		d := draftOf(n, ".github/workflows/ci.yml", 0)(id, number)
		d.Run.Name = "run push on branch by someone"
		return d
	})
	require.NoError(t, err)
	got, err = ci.GetRun(ctx, ci.RepoIDForTest(t, n), named.Run.ID)
	require.NoError(t, err)
	assert.Equal(t, "run push on branch by someone", got.Name)
	assert.Equal(t, "ci", got.WorkflowName, "the workflow name is unchanged")
}

func TestCIRunTrustedRoundTripsAndDefaultsToFalse(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)

	old, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), ".github/workflows/ci.yml", draftOf(n, ".github/workflows/ci.yml", 0))
	require.NoError(t, err)
	got, err := ci.GetRun(ctx, ci.RepoIDForTest(t, n), old.Run.ID)
	require.NoError(t, err)
	assert.False(t, got.Trusted, "a run without the flag is not trusted")

	trusted, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), ".github/workflows/ci.yml", func(id, number int64) ports.CIRunDraft {
		d := draftOf(n, ".github/workflows/ci.yml", 0)(id, number)
		d.Run.Trusted = true
		return d
	})
	require.NoError(t, err)
	got, err = ci.GetRun(ctx, ci.RepoIDForTest(t, n), trusted.Run.ID)
	require.NoError(t, err)
	assert.True(t, got.Trusted)
}

// A dependency job (CIJob.Deps) round-trips and is listed ready like any job.
func TestCIDepsJobRoundTripsAndIsListedReady(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	want := &domain.CIDepsJob{
		GoVersion: "1.26.1", NodeVersion: "22", Requires: []string{"deps", "deps.npm"},
		Details: []domain.CIDepsUpdate{
			{Ref: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "golang.org/x/mod", Version: "v0.2.0"}, NewName: "example.com/mod/v2", Range: "^2.0.0", Manager: "pnpm", ManagerVersion: "9.15.0", Root: "web"},
			{Ref: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Directory: "tools", Name: "golang.org/x/text", Version: "v0.3.0"}},
		},
	}
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), domain.DepsWorkflowPath, func(id, number int64) ports.CIRunDraft {
		d := draftOf(n, domain.DepsWorkflowPath, 1)(id, number)
		d.Run.Event, d.Run.WorkflowName = domain.CIEventDependencies, domain.DepsWorkflowName
		d.Jobs[0].Deps = want
		d.Checks = nil
		return d
	})
	require.NoError(t, err)

	ready, err := ci.ListReadyJobs(ctx, 10)
	require.NoError(t, err)
	require.Len(t, ready, 1)
	assert.Equal(t, want, ready[0].Deps)

	got, err := ci.GetRun(ctx, ci.RepoIDForTest(t, n), d.Run.ID)
	require.NoError(t, err)
	assert.True(t, got.IsDeps())
	jobs, err := ci.ListJobs(ctx, d.Run.ID, d.Run.Attempt)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, want, jobs[0].Deps)

	plain, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	jobs, err = ci.ListJobs(ctx, plain.Run.ID, plain.Run.Attempt)
	require.NoError(t, err)
	assert.Nil(t, jobs[0].Deps, "a workflow job has no deps")
}

func TestCISetRunnerKinds(t *testing.T) {
	ctx := context.Background()
	_, ci, _ := ciRepo(t)
	h := domain.HashTokenSecret("ermiterun_v")
	_, err := ci.CreateRunner(ctx, domain.CIRunner{ID: "r1", Name: "alpha", Version: "v1", TokenHash: h, RegisteredAt: created}, false)
	require.NoError(t, err)

	require.NoError(t, ci.SetRunnerKinds(ctx, "r1", []string{"deps", "deps.npm"}))
	got, err := ci.GetRunner(ctx, "r1")
	require.NoError(t, err)
	assert.Equal(t, []string{"deps", "deps.npm"}, got.Kinds)
	assert.Equal(t, h, got.TokenHash, "the rest of the record is kept")
	assert.Equal(t, "alpha", got.Name)

	// An unchanged version is not written.
	before, ok := ci.RawVersionForTest(ctx, "r1")
	require.True(t, ok)
	require.NoError(t, ci.SetRunnerKinds(ctx, "r1", []string{"deps", "deps.npm"}))
	after, _ := ci.RawVersionForTest(ctx, "r1")
	assert.Equal(t, before, after)

	assert.ErrorIs(t, ci.SetRunnerKinds(ctx, "gone", []string{"deps"}), domain.ErrNotFound)
}

func TestDecodeLegacyDepsJob(t *testing.T) {
	old := &storagepb.CIDepsJob{GoVersion: "1.24", Updates: []*storagepb.DepRef{{Ecosystem: "gomod", Name: "example.com/lib", Version: "v1.2.0"}}} //nolint:staticcheck // a job queued before schema 12
	data, err := proto.Marshal(old)
	require.NoError(t, err)
	var stored storagepb.CIDepsJob
	require.NoError(t, proto.Unmarshal(data, &stored))
	got := kvstore.DecodeDepsJob(&stored)
	require.Equal(t, []domain.CIDepsUpdate{{Ref: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "example.com/lib", Version: "v1.2.0"}}}, got.Details)
	require.Empty(t, kvstore.EncodeDepsJob(got).GetUpdates()) //nolint:staticcheck // new jobs leave the deprecated field empty
	require.Len(t, kvstore.EncodeDepsJob(got).GetDetails(), 1)
}

func TestCISetRunnerPriority(t *testing.T) {
	ctx := context.Background()
	_, ci, _ := ciRepo(t)
	h := domain.HashTokenSecret("ermiterun_priority")
	_, err := ci.CreateRunner(ctx, domain.CIRunner{ID: "r1", Name: "alpha", TokenHash: h}, false)
	require.NoError(t, err)
	original, err := ci.GetRunner(ctx, "r1")
	require.NoError(t, err)
	require.Zero(t, original.Priority)
	for _, priority := range []int{100, -100, 0} {
		set, err := ci.SetRunnerPriority(ctx, "r1", priority)
		require.NoError(t, err)
		got, err := ci.FindRunnerByToken(ctx, h)
		require.NoError(t, err)
		want := original
		want.Priority = priority
		assert.Equal(t, want, got)
		assert.Equal(t, want, set, "the runner as stored")
		before, ok := ci.RawVersionForTest(ctx, "r1")
		require.True(t, ok)
		set, err = ci.SetRunnerPriority(ctx, "r1", priority)
		require.NoError(t, err)
		assert.Equal(t, want, set, "unchanged still answers the runner")
		after, _ := ci.RawVersionForTest(ctx, "r1")
		assert.Equal(t, before, after)
	}
	for priority, tc := range map[int]struct {
		id   string
		want error
	}{101: {"r1", domain.ErrInvalid}, -101: {"r1", domain.ErrInvalid}, 0: {"gone", domain.ErrNotFound}} {
		_, err := ci.SetRunnerPriority(ctx, tc.id, priority)
		assert.ErrorIs(t, err, tc.want, priority)
	}
}

func TestCIReplaceRunnerKeepsPriority(t *testing.T) {
	ctx := context.Background()
	_, ci, _ := ciRepo(t)
	r1 := domain.CIRunner{ID: "r1", Name: "alpha", TokenHash: domain.HashTokenSecret("ermiterun_1"), RegisteredAt: created}
	_, err := ci.CreateRunner(ctx, r1, false)
	require.NoError(t, err)
	_, err = ci.SetRunnerPriority(ctx, "r1", 7)
	require.NoError(t, err)
	removed, err := ci.CreateRunner(ctx, domain.CIRunner{ID: "r2", Name: "alpha", TokenHash: domain.HashTokenSecret("ermiterun_2"), RegisteredAt: created}, true)
	require.NoError(t, err)
	require.Len(t, removed, 1)
	assert.Equal(t, 7, removed[0].Priority)
	got, err := ci.GetRunner(ctx, "r2")
	require.NoError(t, err)
	assert.Equal(t, 7, got.Priority)
}

func TestCIUpdateRunnerPauseAndLabels(t *testing.T) {
	ctx := context.Background()
	_, ci, _ := ciRepo(t)
	h := domain.HashTokenSecret("ermiterun_manage")
	_, err := ci.CreateRunner(ctx, domain.CIRunner{
		ID: "r1", Name: "alpha", OS: "linux", Arch: "x64",
		Labels: domain.RunnerLabels([]string{"ubuntu-latest"}, "linux", "x64"), TokenHash: h,
	}, false)
	require.NoError(t, err)

	paused := true
	updated, err := ci.UpdateRunner(ctx, "r1", ports.UpdateRunnerParams{Paused: &paused, SetLabels: true, Labels: []string{"GPU", "fast"}})
	require.NoError(t, err)
	assert.True(t, updated.Paused)
	assert.Equal(t, []string{"fast", "gpu", "linux", "self-hosted", "x64"}, updated.Labels)

	// Unchanged update skips write.
	before, ok := ci.RawVersionForTest(ctx, "r1")
	require.True(t, ok)
	_, err = ci.UpdateRunner(ctx, "r1", ports.UpdateRunnerParams{Paused: &paused})
	require.NoError(t, err)
	after, _ := ci.RawVersionForTest(ctx, "r1")
	assert.Equal(t, before, after)

	// Resume and clear custom labels (keeps implicit labels).
	resumed := false
	updated, err = ci.UpdateRunner(ctx, "r1", ports.UpdateRunnerParams{Paused: &resumed, SetLabels: true, Labels: nil})
	require.NoError(t, err)
	assert.False(t, updated.Paused)
	assert.Equal(t, []string{"linux", "self-hosted", "x64"}, updated.Labels)

	// Invalid label is rejected.
	_, err = ci.UpdateRunner(ctx, "r1", ports.UpdateRunnerParams{SetLabels: true, Labels: []string{"bad label!"}})
	assert.ErrorIs(t, err, domain.ErrInvalid)
	_, err = ci.UpdateRunner(ctx, "gone", ports.UpdateRunnerParams{Paused: &paused})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}
