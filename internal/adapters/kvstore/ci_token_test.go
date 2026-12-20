// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

func repoToken(id, secret string, run jobRefT, repo domain.RepoName, archive bool) domain.CIRepoToken {
	return domain.CIRepoToken{
		ID: id, Hash: domain.HashTokenSecret(secret), Repo: repo, RunID: run.RunID, RunAttempt: 1, JobID: run.JobID,
		Archive: archive, ExpiresAt: created.Add(time.Hour), CreatedAt: created,
	}
}

func TestCIRepoTokensLifecycle(t *testing.T) {
	ctx := context.Background()
	s, ci, n := ciRepo(t)
	id := ci.RepoIDForTest(t, n)
	d, err := ci.CreateRun(ctx, n, id, "w.yml", draftOf(n, "w.yml", 2))
	require.NoError(t, err)
	a, b := d.Jobs[0], d.Jobs[1]
	refA := jobRefT{RunID: d.Run.ID, JobID: a.ID}
	refB := jobRefT{RunID: d.Run.ID, JobID: b.ID}

	own := repoToken("t1", "ermitegh_own", refA, n, false)
	arch := repoToken("t2", "ermitegh_arch", refA, n, true)
	other := repoToken("t3", "ermitegh_other", refB, n, false)
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RepoTokens: []domain.CIRepoToken{own, arch, other}})
	require.NoError(t, err)

	got, err := ci.FindRepoTokenByHash(ctx, own.Hash)
	require.NoError(t, err)
	assert.Equal(t, own.ID, got.ID)
	assert.Equal(t, n, got.Repo)
	assert.False(t, got.Archive)
	assert.True(t, got.ExpiresAt.Equal(own.ExpiresAt))
	byID, err := ci.GetRepoToken(ctx, "t2")
	require.NoError(t, err)
	assert.True(t, byID.Archive)
	_, err = ci.FindRepoTokenByHash(ctx, domain.HashTokenSecret("ermitegh_nope"))
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.GetRepoToken(ctx, "../token/x")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// They live apart from the stored tokens: ListTokens-style reads see none.
	stored, err := s.Tokens().List(ctx)
	require.NoError(t, err)
	assert.Empty(t, stored)
	_, err = s.Tokens().FindByHash(ctx, own.Hash)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Tokens().Get(ctx, "t1")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// A token that exists is not created twice.
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RepoTokens: []domain.CIRepoToken{own}})
	assert.Error(t, err)

	// Revoking a job deletes its tokens, and only its tokens.
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RevokeJobs: []ports.CIJobRef{{RunID: d.Run.ID, RunAttempt: 1, JobID: a.ID}}})
	require.NoError(t, err)
	for _, tok := range []domain.CIRepoToken{own, arch} {
		_, err = ci.FindRepoTokenByHash(ctx, tok.Hash)
		assert.ErrorIs(t, err, domain.ErrNotFound, tok.ID)
		_, err = ci.GetRepoToken(ctx, tok.ID)
		assert.ErrorIs(t, err, domain.ErrNotFound, tok.ID)
	}
	_, err = ci.FindRepoTokenByHash(ctx, other.Hash)
	assert.NoError(t, err, "the other job keeps its token")

	// Revoking again, or a job without tokens, changes nothing.
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RevokeJobs: []ports.CIJobRef{{RunID: d.Run.ID, RunAttempt: 1, JobID: a.ID}, {RunID: 99, RunAttempt: 1, JobID: "99-0-0"}}})
	require.NoError(t, err)

	// A token can be revoked and created again in one batch (a new assignment).
	again := repoToken("t4", "ermitegh_again", refB, n, false)
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RevokeJobs: []ports.CIJobRef{{RunID: d.Run.ID, RunAttempt: 1, JobID: b.ID}}, RepoTokens: []domain.CIRepoToken{again}})
	require.NoError(t, err)
	_, err = ci.FindRepoTokenByHash(ctx, other.Hash)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.FindRepoTokenByHash(ctx, again.Hash)
	assert.NoError(t, err)

	// A token of a repository that no longer exists cannot be created.
	require.NoError(t, s.DeleteNamedForTest(ctx, n))
	_, err = ci.FindRepoTokenByHash(ctx, again.Hash)
	assert.ErrorIs(t, err, domain.ErrNotFound, "deleting the repository deletes the tokens of its runs")
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: id, RepoTokens: []domain.CIRepoToken{repoToken("t5", "ermitegh_late", refA, n, false)}})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCIActionResolutionsAreKeptPerAttemptAndSwept(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	r := domain.CIActionResolution{
		RunID: d.Run.ID, RunAttempt: 1, Key: "actions/checkout@v4", NameWithOwner: "actions/checkout",
		ResolvedSHA: "1111111111111111111111111111111111111111", Source: domain.CIActionGitHub,
	}
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Resolutions: []domain.CIActionResolution{r}})
	require.NoError(t, err)

	got, err := ci.GetActionResolution(ctx, d.Run.ID, 1, "actions/checkout@v4")
	require.NoError(t, err)
	assert.Equal(t, r, got)

	// A resolution of this server keeps the ID of its repository.
	own := domain.CIActionResolution{
		RunID: d.Run.ID, RunAttempt: 1, Key: "owner/lib@v1", NameWithOwner: "owner/lib",
		ResolvedSHA: "2222222222222222222222222222222222222222", Source: domain.CIActionErmite, RepoID: "0123456789abcdef0123456789abcdef",
	}
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Resolutions: []domain.CIActionResolution{own}})
	require.NoError(t, err)
	got, err = ci.GetActionResolution(ctx, d.Run.ID, 1, "owner/lib@v1")
	require.NoError(t, err)
	assert.Equal(t, own, got)
	_, err = ci.GetActionResolution(ctx, d.Run.ID, 2, "actions/checkout@v4")
	assert.ErrorIs(t, err, domain.ErrNotFound, "another attempt resolves again")
	_, err = ci.GetActionResolution(ctx, d.Run.ID, 1, "actions/checkout@v5")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// With a token of the run, both go when the run is swept.
	tok := repoToken("t1", "ermitegh_x", jobRefT{RunID: d.Run.ID, JobID: d.Jobs[0].ID}, n, false)
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RepoTokens: []domain.CIRepoToken{tok}})
	require.NoError(t, err)
	run, _ := ci.GetRun(ctx, ci.RepoIDForTest(t, n), d.Run.ID)
	run.Status, run.Conclusion, run.CompletedAt = domain.CICompleted, domain.CISuccess, created
	job, _ := ci.GetJob(ctx, run.ID, 1, d.Jobs[0].ID)
	job.Phase, job.Conclusion = domain.CIPhaseEnded, domain.CISuccess
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Runs: []domain.CIRun{run}, Jobs: []domain.CIJob{job}})
	require.NoError(t, err)
	ids, err := ci.Sweep(ctx, created.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, []int64{d.Run.ID}, ids)
	_, err = ci.GetActionResolution(ctx, d.Run.ID, 1, "actions/checkout@v4")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.FindRepoTokenByHash(ctx, tok.Hash)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// jobRefT names a job of the first attempt of a run in these tests.
type jobRefT struct {
	RunID int64
	JobID string
}

// GO-006: an archive token is indexed by the repository it reads, so deleting
// that repository deletes it, though it belongs to a job of another one.
func TestCIArchiveTokensGoWithTheRepositoryTheyRead(t *testing.T) {
	ctx := context.Background()
	s, ci, run := ciRepo(t)
	target := name(t, "action")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: target, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	d, err := ci.CreateRun(ctx, run, ci.RepoIDForTest(t, run), "w.yml", draftOf(run, "w.yml", 1))
	require.NoError(t, err)
	ref := jobRefT{RunID: d.Run.ID, JobID: d.Jobs[0].ID}

	own := repoToken("own", "ermitegh_own", ref, run, false)
	arch := repoToken("arch", "ermitegh_arch", ref, target, true)
	arch.RepoID = ci.RepoIDForTest(t, target) // a token of another repository names its ID
	arch.Sha = "1111111111111111111111111111111111111111"
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, run), RepoTokens: []domain.CIRepoToken{own, arch}})
	require.NoError(t, err)
	got, err := ci.FindRepoTokenByHash(ctx, arch.Hash)
	require.NoError(t, err)
	assert.Equal(t, arch.Sha, got.Sha, "the commit is stored")
	assert.True(t, got.Archive)

	require.NoError(t, s.DeleteNamedForTest(ctx, target))
	_, err = ci.FindRepoTokenByHash(ctx, arch.Hash)
	assert.ErrorIs(t, err, domain.ErrNotFound, "gone with the repository it reads")
	_, err = ci.GetRepoToken(ctx, "arch")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.FindRepoTokenByHash(ctx, own.Hash)
	assert.NoError(t, err, "the token of the run's own repository is untouched")

	// Revoking the job afterwards finds no stale entry to trip on.
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, run), RevokeJobs: []ports.CIJobRef{{RunID: d.Run.ID, RunAttempt: 1, JobID: ref.JobID}}})
	require.NoError(t, err)
	_, err = ci.FindRepoTokenByHash(ctx, own.Hash)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// GO-001: the pusher recorded with a run comes back with its source.
func TestCIRunSourceKeepsThePusher(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	for i, p := range []domain.CIPusher{{Kind: domain.CIPusherRoot}, {Kind: domain.CIPusherOwner}, {Kind: domain.CIPusherToken, TokenID: "abc123"}, {}} {
		d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", func(id, number int64) ports.CIRunDraft {
			dr := draftOf(n, "w.yml", 0)(id, number)
			dr.Source.Pusher = p
			return dr
		})
		require.NoError(t, err, i)
		src, err := ci.GetRunSource(ctx, d.Run.ID)
		require.NoError(t, err)
		assert.Equal(t, p, src.Pusher)
	}
}

func TestCIRepoTokenKeepsItsPermissions(t *testing.T) {
	ctx := context.Background()
	_, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	ref := jobRefT{RunID: d.Run.ID, JobID: d.Jobs[0].ID}
	with := repoToken("p1", "ermitegh_with", ref, n, false)
	with.Permissions = map[string]string{"contents": "write", "metadata": "read"}
	without := repoToken("p2", "ermitegh_without", ref, n, false)
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RepoTokens: []domain.CIRepoToken{with, without}})
	require.NoError(t, err)

	got, err := ci.GetRepoToken(ctx, "p1")
	require.NoError(t, err)
	assert.Equal(t, with.Permissions, got.Permissions)
	got, err = ci.FindRepoTokenByHash(ctx, without.Hash)
	require.NoError(t, err)
	assert.Empty(t, got.Permissions, "a token stored without permissions reads back as the default")
	assert.Equal(t, []domain.Scope{domain.ScopeRepoRead}, domain.RepoTokenPrincipal(got).Scopes())
}

// A job repository token is bound to the repository's ID: it is stamped at
// write, a mismatching ID is refused, and a repository record under the same
// name with another ID does not revive it.
func TestCIRepoTokenBindsToTheRepositoryID(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openStore(t, dir)
	ci := s.CI()
	n := name(t, "proj")
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	ref := jobRefT{RunID: d.Run.ID, JobID: d.Jobs[0].ID}

	stale := repoToken("stale", "ermitegh_stale", ref, n, false)
	stale.RepoID = domain.NewRepoID()
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RepoTokens: []domain.CIRepoToken{stale}})
	assert.ErrorIs(t, err, domain.ErrConflict, "an ID of another repository is refused")

	own := repoToken("own", "ermitegh_own", ref, n, false)
	arch := repoToken("arch", "ermitegh_arch", ref, n, true)
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RepoTokens: []domain.CIRepoToken{own, arch}})
	require.NoError(t, err)
	for _, tok := range []domain.CIRepoToken{own, arch} {
		got, err := ci.FindRepoTokenByHash(ctx, tok.Hash)
		require.NoError(t, err)
		assert.Equal(t, id, got.RepoID, "stamped with the repository's ID")
	}

	// Replace the record with one of another ID, bypassing Delete's cleanup:
	// the ID check alone rejects the tokens.
	require.NoError(t, s.Close(ctx))
	putRaw(t, dir, "repo/proj", mustProto(t, &storagepb.Repo{Name: "proj", Id: string(domain.NewRepoID()), Visibility: storagepb.Visibility_VISIBILITY_PRIVATE}))
	s = openStore(t, dir)
	ci = s.CI()
	for _, tok := range []domain.CIRepoToken{own, arch} {
		_, err = ci.FindRepoTokenByHash(ctx, tok.Hash)
		assert.ErrorIs(t, err, domain.ErrNotFound, tok.ID)
		_, err = ci.GetRepoToken(ctx, tok.ID)
		assert.ErrorIs(t, err, domain.ErrNotFound, tok.ID)
	}
}

// A metadata write to the repository between the snapshot and the batch of a
// token flush (activity, settings) does not fail the flush: the token is bound
// to the ID, not to the version of the repository record.
func TestCIRepoTokenFlushSurvivesAConcurrentRepoMutate(t *testing.T) {
	ctx := context.Background()
	s, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	ref := jobRefT{RunID: d.Run.ID, JobID: d.Jobs[0].ID}
	restore := kvstore.SetAfterRepoTokenSnapshot(func() {
		_, merr := s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) {
			r.ActiveAt = r.ActiveAt.Add(time.Minute)
			return true, nil
		})
		require.NoError(t, merr)
	})
	defer restore()
	own := repoToken("own", "ermitegh_own", ref, n, false)
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), RepoTokens: []domain.CIRepoToken{own}})
	require.NoError(t, err)
	restore()
	got, err := ci.FindRepoTokenByHash(ctx, own.Hash)
	require.NoError(t, err)
	repo, err := s.Get(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, repo.ID, got.RepoID)

	// A run written with the tokens: the batch guards the repository on the
	// record read before the write, fails once, and is staged again.
	once := false
	restore = kvstore.SetAfterRepoTokenSnapshot(func() {
		if once {
			return
		}
		once = true
		_, merr := s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) {
			r.ActiveAt = r.ActiveAt.Add(time.Minute)
			return true, nil
		})
		require.NoError(t, merr)
	})
	defer restore()
	run := d.Run
	run.Status = domain.CIInProgress
	mixed := repoToken("mixed", "ermitegh_mixed", ref, n, false)
	v, err := ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Runs: []domain.CIRun{run}, RepoTokens: []domain.CIRepoToken{mixed}})
	require.NoError(t, err)
	restore()
	stored, err := ci.GetRun(ctx, ci.RepoIDForTest(t, n), run.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.CIInProgress, stored.Status)
	assert.Equal(t, v, stored.Version)
	_, err = ci.FindRepoTokenByHash(ctx, mixed.Hash)
	require.NoError(t, err)
}

// The retry of a flush after a metadata write never hides another conflict:
// a run or a job written meanwhile is domain.ErrConflict, the repository
// created again under its name domain.ErrNotFound (the write is pinned to the
// first one), and the tokens of the batch are not written.
func TestCIRepoTokenFlushStillConflicts(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, s *kvstore.Store, ci *kvstore.CI, n domain.RepoName, run domain.CIRun)
		want  error
	}{
		{"the run moved", func(t *testing.T, s *kvstore.Store, ci *kvstore.CI, n domain.RepoName, run domain.CIRun) {
			run.Status = domain.CICompleted
			_, err := ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Runs: []domain.CIRun{run}})
			require.NoError(t, err)
		}, domain.ErrConflict},
		{"the job moved", func(t *testing.T, _ *kvstore.Store, ci *kvstore.CI, _ domain.RepoName, run domain.CIRun) {
			jobs, err := ci.ListJobs(ctx, run.ID, run.Attempt)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			j := jobs[0]
			j.Phase = domain.CIPhaseWaiting
			_, err = ci.Apply(ctx, ports.CIWrite{RepoID: j.RepoID, Jobs: []domain.CIJob{j}})
			require.NoError(t, err)
		}, domain.ErrConflict},
		{"the repository was created again", func(t *testing.T, s *kvstore.Store, _ *kvstore.CI, n domain.RepoName, _ domain.CIRun) {
			require.NoError(t, s.DeleteNamedForTest(ctx, n))
			require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
		}, domain.ErrNotFound}, // pinned to the first one: never written to the new one
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ci, n := ciRepo(t)
			d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
			require.NoError(t, err)
			ref := jobRefT{RunID: d.Run.ID, JobID: d.Jobs[0].ID}
			calls, inside := 0, false
			restore := kvstore.SetAfterRepoTokenSnapshot(func() {
				if inside {
					return // the write of the case stages its own batch
				}
				calls++
				if calls > 1 {
					return
				}
				inside = true
				defer func() { inside = false }()
				_, merr := s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) {
					r.ActiveAt = r.ActiveAt.Add(time.Minute)
					return true, nil
				})
				require.NoError(t, merr)
				tc.write(t, s, ci, n, d.Run)
			})
			defer restore()
			run := d.Run
			run.Status = domain.CIInProgress
			job := d.Jobs[0]
			job.Name = "build (renamed)"
			tok := repoToken("tok", "ermitegh_tok", ref, n, false)
			_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Runs: []domain.CIRun{run}, Jobs: []domain.CIJob{job}, RepoTokens: []domain.CIRepoToken{tok}})
			require.ErrorIs(t, err, tc.want)
			assert.Equal(t, 1, calls, "not staged again")
			restore()
			_, err = ci.GetRepoToken(ctx, tok.ID)
			assert.ErrorIs(t, err, domain.ErrNotFound)
		})
	}
}

// A repository whose record moves before every attempt of a flush exhausts
// the retries of Apply: domain.ErrConflict, and nothing of the batch is
// committed.
func TestCIApplyGivesUpWhenTheRepositoryKeepsMoving(t *testing.T) {
	ctx := context.Background()
	s, ci, n := ciRepo(t)
	d, err := ci.CreateRun(ctx, n, ci.RepoIDForTest(t, n), "w.yml", draftOf(n, "w.yml", 1))
	require.NoError(t, err)
	ref := jobRefT{RunID: d.Run.ID, JobID: d.Jobs[0].ID}
	calls := 0
	restore := kvstore.SetAfterRepoTokenSnapshot(func() {
		calls++
		_, merr := s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) {
			r.ActiveAt = r.ActiveAt.Add(time.Minute)
			return true, nil
		})
		require.NoError(t, merr)
	})
	defer restore()
	run := d.Run
	run.Status = domain.CIInProgress
	tok := repoToken("tok", "ermitegh_tok", ref, n, false)
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, n), Runs: []domain.CIRun{run}, RepoTokens: []domain.CIRepoToken{tok}})
	require.ErrorIs(t, err, domain.ErrConflict)
	restore()
	assert.Equal(t, kvstore.ApplyTriesForTest, calls, "every attempt staged, none more")
	stored, err := ci.GetRun(ctx, ci.RepoIDForTest(t, n), run.ID)
	require.NoError(t, err)
	assert.Equal(t, d.Run.Status, stored.Status)
	assert.Equal(t, d.Run.Version, stored.Version)
	_, err = ci.GetRepoToken(ctx, tok.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	count, err := ci.CountRepoTokens(ctx, n)
	require.NoError(t, err)
	assert.Zero(t, count)
}
