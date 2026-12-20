// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// existingDataKeys is the Delete inventory of the probe repository, without the
// keys it lists that the store does not hold.
func existingDataKeys(t *testing.T, s *Store) []string {
	t.Helper()
	ctx := context.Background()
	snap := s.db.Snapshot(ctx)
	var keys []string
	seen := map[string]bool{}
	inventory, err := repoDataKeys(ctx, snap, mustRepoName(t, rekeyProbe))
	require.NoError(t, err)
	for _, k := range inventory {
		if _, ok := snap.Get(ctx, k); ok && !seen[string(k)] {
			seen[string(k)] = true
			keys = append(keys, string(k))
		}
	}
	return keys
}

func deleteRaw(t *testing.T, s *Store, keys []string) {
	t.Helper()
	var b kv.Batch
	for _, k := range keys {
		b.Delete([]byte(k))
	}
	_, err := s.db.Apply(context.Background(), &b)
	require.NoError(t, err)
}

// A chunked Delete can stop after any key of its inventory. Whatever the cut,
// the inventory read again lists every key still in the store: none is
// orphaned for the retry.
func TestDeleteInventoryResumesAtEveryCut(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	fillEveryFamily(t, s, mustRepoName(t, rekeyProbe))
	order := existingDataKeys(t, s)
	require.NotEmpty(t, order)
	for i, k := range order {
		deleteRaw(t, s, []string{k})
		listed := map[string]bool{}
		again, err := repoDataKeys(ctx, s.db.Snapshot(ctx), mustRepoName(t, rekeyProbe))
		require.NoError(t, err)
		for _, l := range again {
			listed[string(l)] = true
		}
		for _, rest := range order[i+1:] {
			if !listed[rest] {
				t.Errorf("after deleting up to %q, %q is still stored but no longer listed", k, rest)
			}
		}
	}
}

// An archive token that a job of another repository holds to read this one is
// found only through ghtokenrepo/: Delete removes all its keys, whether it
// runs whole or stops right after the token record, and the foreign run and
// job stay.
func TestDeleteRemovesForeignReaderTokens(t *testing.T) {
	ctx := context.Background()
	for _, cutAfterRecord := range []bool{false, true} {
		s := openInternal(t)
		repo := mustRepoName(t, rekeyProbe)
		fr := fillEveryFamily(t, s, repo)
		for _, k := range readerTokenKeys(fr) {
			_, ok := s.db.Get(ctx, []byte(k))
			require.True(t, ok, "fixture stores %q", k)
		}
		if cutAfterRecord {
			order := existingDataKeys(t, s)
			record := slices.Index(order, string(repoTokenKey(fr.token.ID)))
			require.GreaterOrEqual(t, record, 0, "the reader token is in the inventory")
			deleteRaw(t, s, order[:record+1])
		}
		require.NoError(t, s.DeleteNamedForTest(ctx, repo))
		for _, k := range readerTokenKeys(fr) {
			_, ok := s.db.Get(ctx, []byte(k))
			assert.False(t, ok, "cut=%v: %q survives", cutAfterRecord, k)
		}
		ci := s.CI()
		_, err := ci.GetRun(ctx, scopeOfRepo(t, s, mustRepoName(t, rekeyForeign)).id(), fr.runID)
		assert.NoError(t, err, "the foreign run stays")
		_, err = ci.GetJob(ctx, fr.runID, 1, fr.jobID)
		assert.NoError(t, err, "the foreign job stays")
	}
}

// Sweep stopped right after a run record, then run again, leaves none of the
// checks the run owns: they are listed before the record that finds them.
func TestSweepAfterAnInterruptedChunkLeavesNoCheck(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	ci := s.CI()
	sha := strings.Repeat("a", 40)
	d, err := ci.CreateRun(ctx, repo, ci.RepoIDForTest(t, repo), "w.yml", func(id, number int64) ports.CIRunDraft {
		var draft ports.CIRunDraft
		draft.Run = domain.CIRun{Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: "w.yml", WorkflowName: "ci", Event: "push", Ref: "refs/heads/main", Sha: sha, Status: domain.CIQueued, CreatedAt: rekeyCreated}
		for i := range 2 {
			j := domain.CIJob{ID: domain.NewJobID(id, i, 0), RunID: id, Attempt: 1, RunAttempt: 1, Repo: repo, Key: "build", Name: "build", Phase: domain.CIPhaseReady, ReadyAt: rekeyCreated, CreatedAt: rekeyCreated, Index: i, Planned: true}
			draft.Jobs = append(draft.Jobs, j)
			draft.Checks = append(draft.Checks, domain.CICheck{ID: j.ID, Repo: repo, Sha: sha, Name: j.Name, Status: domain.CIQueued, RunID: id, JobID: j.ID, Attempt: 1, WorkflowName: "ci", CreatedAt: rekeyCreated})
		}
		draft.Source = domain.CIRunSource{WorkflowYAML: "on: push", GithubJSON: "{}"}
		return draft
	})
	require.NoError(t, err)
	run, err := ci.GetRun(ctx, ci.RepoIDForTest(t, repo), d.Run.ID)
	require.NoError(t, err)
	run.Status, run.Conclusion, run.CompletedAt = domain.CICompleted, domain.CISuccess, rekeyCreated
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, repo), Runs: []domain.CIRun{run}})
	require.NoError(t, err)
	before := rekeyCreated.Add(time.Hour)

	sc, _, err := repoScopeOf(ctx, s.db.Snapshot(ctx), repo)
	require.NoError(t, err)
	_, keys, err := ci.sweepKeys(ctx, s.db.Snapshot(ctx), before)
	require.NoError(t, err)
	record := slices.IndexFunc(keys, func(k []byte) bool { return string(k) == string(runKey(sc, d.Run.ID)) })
	require.GreaterOrEqual(t, record, 0)
	var cut []string
	for _, k := range keys[:record+1] {
		cut = append(cut, string(k))
	}
	deleteRaw(t, s, cut) // the chunks committed before the stop

	_, err = ci.Sweep(ctx, before)
	require.NoError(t, err)
	assert.Zero(t, s.CountKeysForTest(ctx, checksPrefix(sc, sha)), "no check of the swept run survives")
}

// The cases of GO-004: Delete stopped right after a job record or a token
// record, then run again, leaves nothing of the repository behind.
func TestDeleteAfterAnInterruptedChunkLeavesNoOrphan(t *testing.T) {
	ctx := context.Background()
	probe := openInternal(t)
	fillEveryFamily(t, probe, mustRepoName(t, rekeyProbe))
	var cuts []int
	for i, k := range existingDataKeys(t, probe) {
		if strings.HasPrefix(k, jobPrefix) || strings.HasPrefix(k, repoTokenPrefix) {
			cuts = append(cuts, i+1)
		}
	}
	require.NotEmpty(t, cuts, "the fixture holds jobs and tokens")

	for _, cut := range cuts {
		s := openInternal(t)
		repo := mustRepoName(t, rekeyProbe)
		fillEveryFamily(t, s, repo)
		before := map[string]bool{}
		for k := range s.db.Snapshot(ctx).Prefix(ctx, nil) {
			before[string(k)] = true
		}
		order := existingDataKeys(t, s)
		deleteRaw(t, s, order[:cut]) // the chunks committed before the stop
		require.NoError(t, s.DeleteNamedForTest(ctx, repo))
		for _, k := range order {
			_, ok := s.db.Get(ctx, []byte(k))
			assert.False(t, ok, "cut after %q: %q is left behind", order[cut-1], k)
		}
		for k := range s.db.Snapshot(ctx).Prefix(ctx, nil) {
			if before[string(k)] && !strings.HasPrefix(string(k), journalPrefix) && strings.Contains(string(k), rekeyProbe) {
				t.Errorf("cut after %q: %q survives the delete", order[cut-1], k)
			}
		}
	}
}

// A chunked Delete fences the repository first: a runner that updates a job
// stored already between two chunks (here, right before the chunk that holds
// the job record) fails with domain.ErrNotFound instead of putting back its
// ready, active and token indexes, which the later chunks would no longer
// list. The rest of the delete leaves no key of the repository.
func TestDeleteFenceStopsAJobUpdateBetweenChunks(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, rekeyProbe)
	fillEveryFamily(t, s, repo)
	sc, _, err := repoScopeOf(ctx, s.db.Snapshot(ctx), repo)
	require.NoError(t, err)
	before := map[string]bool{}
	for k := range s.db.Snapshot(ctx).Prefix(ctx, nil) {
		before[string(k)] = true
	}

	got, err := s.fenceRepo(ctx, repo, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)
	require.Equal(t, sc, got)
	order := existingDataKeys(t, s)
	record := slices.IndexFunc(order, func(k string) bool {
		if !strings.HasPrefix(k, jobPrefix) {
			return false
		}
		item, ok := s.db.Get(ctx, []byte(k))
		require.True(t, ok)
		j, err := decodeJob(ctx, newScopeNames(s.db), item)
		require.NoError(t, err)
		return j.Repo == repo
	})
	require.GreaterOrEqual(t, record, 0, "the fixture holds a job of the repository")
	item, ok := s.db.Get(ctx, []byte(order[record]))
	require.True(t, ok)
	job, err := decodeJob(ctx, newScopeNames(s.db), item)
	require.NoError(t, err)
	deleteRaw(t, s, order[:record]) // the chunks committed before the job record

	job.Phase, job.ReadyAt = domain.CIPhaseReady, rekeyCreated.Add(time.Minute)
	job.TokenHash = domain.HashTokenSecret("ermitejob_late")
	_, err = s.CI().Apply(ctx, ports.CIWrite{RepoID: job.RepoID, Jobs: []domain.CIJob{job}})
	require.ErrorIs(t, err, domain.ErrNotFound, "a fenced repository takes no write")

	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	for k := range s.db.Snapshot(ctx).Prefix(ctx, nil) {
		ks := string(k)
		if strings.HasPrefix(ks, journalPrefix) {
			continue
		}
		assert.False(t, strings.Contains(ks, string(sc)), "%q survives the delete", ks)
		assert.False(t, !before[ks] && !strings.HasPrefix(ks, journalPrefix), "%q was written during the delete", ks)
		if before[ks] {
			assert.NotContains(t, ks, rekeyProbe, "%q survives the delete", ks)
		}
	}
	ref := jobRef(job.RunID, job.RunAttempt, job.ID)
	for _, k := range [][]byte{readyKey(job.ReadyAt, ref), activeKey(ref), jobTokenKey(job.TokenHash)} {
		_, ok := s.db.Get(ctx, k)
		assert.False(t, ok, "index %q outlives its job", k)
	}
}

// Every write path of a fenced repository is domain.ErrNotFound, and the
// repository stays readable: a failed Delete is run again by the caller.
func TestFencedRepositoryTakesNoWrite(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	_, err := s.fenceRepo(ctx, repo, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)

	_, err = s.Get(ctx, repo)
	require.NoError(t, err, "a fenced repository is still read")
	_, err = s.CI().CreateRun(ctx, repo, s.CI().RepoIDForTest(t, repo), "w.yml", func(id, number int64) ports.CIRunDraft {
		return ports.CIRunDraft{Run: domain.CIRun{Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}}
	})
	assert.ErrorIs(t, err, domain.ErrNotFound, "CreateRun")
	title, err := domain.ParseMRTitle("t")
	require.NoError(t, err)
	_, err = s.MergeRequests().Create(ctx, scopeOfRepo(t, s, repo).id(), domain.MergeRequest{Repo: repo, Title: title, Source: "a", Target: "main", State: domain.MRStateOpen, Author: "a", CreatedAt: rekeyCreated, UpdatedAt: rekeyCreated})
	assert.ErrorIs(t, err, domain.ErrNotFound, "MergeRequests.Create")
	assert.ErrorIs(t, s.CI().WriteRefTips(ctx, repo, scopeOfRepo(t, s, repo).id(), []domain.CIRefTip{{Repo: repo, RepoID: scopeOfRepo(t, s, repo).id(), Ref: "refs/heads/main", Sha: strings.Repeat("a", 40)}}, nil), domain.ErrNotFound, "WriteRefTips")

	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	_, err = s.Get(ctx, repo)
	require.ErrorIs(t, err, domain.ErrNotFound)
	for k := range s.db.Snapshot(ctx).Prefix(ctx, []byte(repoFencePrefix)) {
		t.Errorf("fence %q outlives the repository", k)
	}
}

// A batch of action resolutions alone, written between two chunks of a Delete
// (here, right after the chunk that held the resolutions), fails with
// domain.ErrNotFound instead of putting back actres/ keys that the later
// chunks no longer list; once the run is gone, it fails the same way.
func TestDeleteFenceStopsAResolutionsOnlyFlushBetweenChunks(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, rekeyProbe)
	fillEveryFamily(t, s, repo)
	_, err := s.fenceRepo(ctx, repo, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)
	order := existingDataKeys(t, s)
	cut := slices.IndexFunc(order, func(k string) bool { return strings.HasPrefix(k, resolutionPrefix) })
	require.GreaterOrEqual(t, cut, 0, "the fixture holds a resolution")
	var runID int64
	_, err = fmt.Sscanf(strings.TrimPrefix(order[cut], resolutionPrefix), "%020d", &runID)
	require.NoError(t, err)
	deleteRaw(t, s, order[:cut+1]) // the chunks committed up to the resolution

	late := ports.CIWrite{RepoID: s.CI().RepoIDForTest(t, repo), Resolutions: []domain.CIActionResolution{{
		RunID: runID, RunAttempt: 1, Key: "actions/setup-go@v5", NameWithOwner: "actions/setup-go",
		ResolvedSHA: strings.Repeat("2", 40), Source: domain.CIActionGitHub,
	}}}
	_, err = s.CI().Apply(ctx, late)
	require.ErrorIs(t, err, domain.ErrNotFound, "a fenced repository takes no resolution")

	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	assert.Zero(t, s.CountKeysForTest(ctx, resolutionPrefix), "no resolution outlives the delete")
	_, err = s.CI().Apply(ctx, late)
	require.ErrorIs(t, err, domain.ErrNotFound, "the run is gone")
	assert.Zero(t, s.CountKeysForTest(ctx, resolutionPrefix))
}
