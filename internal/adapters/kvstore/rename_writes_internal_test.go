// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"strings"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// renameWrite is a write that was authorized on the repository, under the name
// it had then (old), and is applied after a rename: it carries that name and
// the ID of the repository, as an operation in flight does.
type renameWrite struct {
	name  string
	write func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error
	// check reads the write back by the ID, under the new name.
	check func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID)
}

// renameWrites are the writes of every family bound to the repository ID:
// each must land after a rename, under the scope of the ID.
func renameWrites(t *testing.T) []renameWrite {
	t.Helper()
	ctx := context.Background()
	return []renameWrite{
		{name: "CI run, job and check", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			_, err := s.CI().CreateRun(ctx, old, id, "w.yml", func(runID, number int64) ports.CIRunDraft {
				j := domain.CIJob{ID: domain.NewJobID(runID, 0, 0), RunID: runID, Attempt: 1, RunAttempt: 1, Repo: old, Key: "build", Name: "build", Phase: domain.CIPhaseWaiting, CreatedAt: rekeyCreated}
				return ports.CIRunDraft{
					Run:    domain.CIRun{Repo: old, ID: runID, Number: number, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated},
					Jobs:   []domain.CIJob{j},
					Checks: []domain.CICheck{{ID: j.ID, Repo: old, Sha: "abc", Name: "build", Status: domain.CIQueued, RunID: runID, JobID: j.ID, Attempt: 1, CreatedAt: rekeyCreated}},
					Source: domain.CIRunSource{WorkflowYAML: "on: push", GithubJSON: "{}"},
				}
			})
			return err
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			runs, err := s.CI().ListRuns(ctx, id, 0, 10)
			require.NoError(t, err)
			require.Len(t, runs, 2)
			for _, r := range runs {
				assert.Equal(t, renamed, r.Repo)
			}
			open, err := s.CI().ListOpenRuns(ctx)
			require.NoError(t, err)
			for _, r := range open {
				if r.Repo.String() != "foreign" {
					assert.Equal(t, renamed, r.Repo, "an open run is named by the current name")
				}
			}
			checks, _, err := s.CI().ListChecks(ctx, id, "abc", 10)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			assert.Equal(t, renamed, checks[0].Repo)
		}},
		{name: "CI update of a stored job, its annotations and a token", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			runs, err := s.CI().ListRuns(ctx, id, 0, 1)
			require.NoError(t, err)
			jobs, err := s.CI().ListJobs(ctx, runs[0].ID, 1)
			require.NoError(t, err)
			j := jobs[0]
			j.Repo, j.Phase = old, domain.CIPhaseReady
			return applyCI(ctx, s, ports.CIWrite{RepoID: id, Jobs: []domain.CIJob{j},
				Annotations: []ports.CIStepAnnotations{{Repo: old, Exec: ports.CILogRef{RunID: j.RunID, JobID: j.ID, Attempt: 1}, Step: 1,
					Items: []domain.CIAnnotation{{Level: domain.AnnotationNotice, Message: "late", Step: 1}}}},
				RepoTokens: []domain.CIRepoToken{{
					ID: "late", Hash: domain.HashTokenSecret("ermitegh_late"), Repo: old, RunID: j.RunID, RunAttempt: 1, JobID: j.ID,
					ExpiresAt: rekeyCreated.Add(time.Hour), CreatedAt: rekeyCreated,
				}},
			})
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			tok, err := s.CI().FindRepoTokenByHash(ctx, domain.HashTokenSecret("ermitegh_late"))
			require.NoError(t, err)
			assert.Equal(t, id, tok.RepoID)
			assert.Equal(t, renamed, tok.Repo)
			n, err := s.CI().CountRepoTokens(ctx, renamed)
			require.NoError(t, err)
			assert.Positive(t, n, "the token is listed under the repository")
		}},
		{name: "CI ref tips and workflows", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			tip := domain.CIRefTip{Repo: old, RepoID: id, Ref: "refs/heads/late", Sha: "abc", Actor: "a"}
			if err := s.CI().WriteRefTips(ctx, old, id, []domain.CIRefTip{tip}, nil); err != nil {
				return err
			}
			return s.CI().DisableWorkflow(ctx, old, id, "late.yml", rekeyCreated)
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			tip, err := s.CI().GetRefTip(ctx, id, "refs/heads/late")
			require.NoError(t, err)
			assert.Equal(t, renamed, tip.Repo)
			off, err := s.CI().DisabledWorkflows(ctx, id)
			require.NoError(t, err)
			assert.Contains(t, off, "late.yml")
		}},
		{name: "CI concurrency group", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			return s.CI().UpdateConcurrency(ctx, old, id, "late", func(st *domain.CIConcurrencyGroupState) error {
				st.Record.Running = &domain.CIConcurrencyEntry{RunID: 1, Attempt: 1}
				return nil
			})
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			groups, err := s.CI().ListConcurrency(ctx)
			require.NoError(t, err)
			var found bool
			for _, g := range groups {
				if g.Group == domain.ConcurrencyKey("late") {
					found = true
					assert.Equal(t, id, g.RepoID)
					assert.Equal(t, renamed, g.Repo)
				}
			}
			assert.True(t, found)
		}},
		{name: "CI artifacts", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			used, version, err := s.Artifacts().ArtifactUsage(ctx, id)
			require.NoError(t, err)
			aid, err := s.Artifacts().NextArtifactID(ctx)
			require.NoError(t, err)
			a := domain.CIArtifact{ID: aid, Repo: old, RunID: 7, Attempt: 1, JobID: "1-0-0", Name: "late", MediaType: domain.CIArtifactZip,
				State: domain.CIArtifactPending, CreatedAt: rekeyCreated, ExpiresAt: rekeyCreated.Add(time.Hour)}
			return s.Artifacts().ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: old, RepoID: id, Used: used + 1, UsageVersion: version, Put: []domain.CIArtifact{a}})
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			listed, err := s.Artifacts().RunArtifacts(ctx, id, 7)
			require.NoError(t, err)
			require.Len(t, listed, 1)
			assert.Equal(t, renamed, listed[0].Repo)
		}},
		{name: "merge requests and issues", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			mr, err := s.MergeRequests().Create(ctx, id, domain.MergeRequest{Repo: old, Title: mustMRTitle(t, "late"), Source: "late", Target: "main",
				State: domain.MRStateOpen, Author: "a", CreatedAt: rekeyCreated, UpdatedAt: rekeyCreated})
			if err != nil {
				return err
			}
			mr.Repo, mr.Title = old, mustMRTitle(t, "late, edited")
			if err := s.MergeRequests().Update(ctx, id, mr); err != nil {
				return err
			}
			if err := s.MergeRequests().SetRead(ctx, old, id, mr.Number, testOID(t, "a")); err != nil {
				return err
			}
			if err := s.MergeRequests().PutMergeability(ctx, id, pinMergeability(t, old, mr.Number)); err != nil {
				return err
			}
			issue, err := s.Issues().Create(ctx, id, pinIssue(t, old))
			if err != nil {
				return err
			}
			if err := s.PendingIssues().Put(ctx, id, pinPending(t, old)); err != nil {
				return err
			}
			_, _, err = s.IssueLinks().ReplaceLinks(ctx, old, id, mr.Number, []int64{issue.Number}, nil, ports.ReferenceEvent{Actor: "a", At: rekeyCreated})
			return err
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			mrs, _, err := s.MergeRequests().OpenBySource(ctx, id, []string{"late"}, 10)
			require.NoError(t, err)
			require.Len(t, mrs, 1)
			mr, err := s.MergeRequests().Get(ctx, id, mrs[0])
			require.NoError(t, err)
			assert.Equal(t, renamed, mr.Repo)
			assert.Equal(t, "late, edited", mr.Title.String())
			links, err := s.IssueLinks().LinksOfMergeRequest(ctx, id, mr.Number)
			require.NoError(t, err)
			assert.Len(t, links, 1)
		}},
		{name: "releases", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			used, version, err := s.Releases().ReleaseUsage(ctx, id)
			require.NoError(t, err)
			rid, err := s.Releases().NextReleaseID(ctx)
			require.NoError(t, err)
			rel := domain.Release{ID: rid, Repo: old, Tag: "late", Title: "late", CreatedAt: rekeyCreated}
			return s.Releases().ApplyReleases(ctx, ports.ReleaseWrite{Repo: old, RepoID: id, Used: used, UsageVersion: version, PutReleases: []domain.Release{rel}})
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			rel, err := s.Releases().GetReleaseByTag(ctx, id, "late")
			require.NoError(t, err)
			assert.Equal(t, renamed, rel.Repo)
		}},
		{name: "settings, environment, languages, dependencies and mirror", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			if _, err := s.Settings().PutVariable(ctx, domain.RepoScope(old), id, "LATE", "1", rekeyCreated); err != nil {
				return err
			}
			if _, err := s.Settings().CreateEnvironment(ctx, old, id, "late", rekeyCreated); err != nil {
				return err
			}
			if err := s.Languages().Put(ctx, id, domain.RepoLanguages{Repo: old}); err != nil {
				return err
			}
			if _, err := s.Deps().MutateForRepo(ctx, old, id, func(d *domain.RepoDeps) (bool, error) { return true, nil }); err != nil {
				return err
			}
			return s.PutRepoConfig(ctx, old, id, domain.MirrorRepoConfig{Repo: old, URL: "https://example.com/late.git"})
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			envs, err := s.Settings().ListEnvironments(ctx, id)
			require.NoError(t, err)
			var names []string
			for _, e := range envs {
				names = append(names, e.Name)
				assert.Equal(t, renamed, e.Repo)
			}
			assert.Contains(t, names, "late")
			cfg, err := s.GetRepoConfig(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, renamed, cfg.Repo)
		}},
		{name: "push record (pushed_at)", write: func(t *testing.T, s *Store, old domain.RepoName, id domain.RepoID) error {
			_, err := s.MutateForRepo(ctx, old, id, func(r *domain.Repo) (bool, error) {
				r.PushedAt = rekeyCreated.Add(time.Hour)
				return true, nil
			})
			return err
		}, check: func(t *testing.T, s *Store, renamed domain.RepoName, id domain.RepoID) {
			r, err := s.GetByID(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, renamed, r.Name)
			assert.True(t, r.PushedAt.Equal(rekeyCreated.Add(time.Hour)))
		}},
	}
}

// applyCI is CI.Apply without the version it returns.
func applyCI(ctx context.Context, s *Store, w ports.CIWrite) error {
	_, err := s.CI().Apply(ctx, w)
	return err
}

// A rename that rewrites only the name index (simulateRename) in the middle
// of live operations does not make them fail: every write authorized under
// the old name, bound to the ID, lands under the scope of the ID, and reads
// back by the ID under the new name. Delete by the ID, under either name,
// then leaves nothing of the repository behind.
func TestWritesSurviveARename(t *testing.T) {
	ctx := context.Background()
	for _, deleteAs := range []string{"new name", "old name"} {
		t.Run("delete under the "+deleteAs, func(t *testing.T) {
			s := openInternal(t)
			old, renamed := mustRepoName(t, "proj"), mustRepoName(t, "proj-renamed")
			fillEveryFamilyWith(t, s, old, "foreign")
			id := scopeOfRepo(t, s, old).id()
			simulateRename(t, s, old, renamed)

			_, err := s.Get(ctx, old)
			require.ErrorIs(t, err, domain.ErrNotFound, "the old name is no longer an index")
			r, err := s.GetByID(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, renamed, r.Name)

			for _, w := range renameWrites(t) {
				require.NoError(t, w.write(t, s, old, id), w.name)
				w.check(t, s, renamed, id)
			}
			_, err = s.Get(ctx, old)
			require.ErrorIs(t, err, domain.ErrNotFound, "no write recreated the old name")

			name := renamed
			if deleteAs == "old name" {
				name = old
			}
			require.NoError(t, s.Delete(ctx, name, id))
			_, err = s.GetByID(ctx, id)
			require.ErrorIs(t, err, domain.ErrNotFound)
			sc := scopeOf(id)
			for k := range s.db.Snapshot(ctx).Prefix(ctx, nil) {
				ks := string(k)
				if strings.HasPrefix(ks, journalPrefix) {
					continue
				}
				assert.NotContains(t, ks, string(sc), "Delete leaves a key of the renamed repository")
				assert.NotEqual(t, string(repoKey(renamed)), ks)
				assert.NotEqual(t, string(repoKey(old)), ks)
			}
			assert.Zero(t, s.CountKeysForTest(ctx, formerNamePrefix), "Delete leaves a rename record")
		})
	}
}

// A write that guarded the record under the old name and is applied after
// the rename conflicts on it, and its retry lands under the scope of the ID:
// a rename between the staging and the batch only costs an attempt.
func TestARenameBetweenStagingAndBatchIsRetried(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	renamed := mustRepoName(t, "proj-renamed")
	var staged []repoScope
	err := writePinnedRepoID(ctx, s.db, n, id, 5, "test write", func(b *kv.Batch, sc repoScope) error {
		staged = append(staged, sc)
		if len(staged) == 1 {
			simulateRename(t, s, n, renamed)
		}
		b.Put(sc.key("pin/"), []byte("x"))
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []repoScope{scopeOf(id), scopeOf(id)}, staged)
	_, ok := s.db.Get(ctx, scopeOf(id).key("pin/"))
	assert.True(t, ok)

	run, job, _ := pinRun(t, s, renamed)
	attempts := 0
	job.Repo, job.Phase = n, domain.CIPhaseReady
	_, err = s.CI().applyWith(ctx, ports.CIWrite{RepoID: id, Jobs: []domain.CIJob{job}, Runs: []domain.CIRun{{Repo: n, ID: run.ID + 1, Number: 9, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}}},
		func(ctx context.Context, b *kv.Batch) (uint64, error) {
			attempts++
			if attempts == 1 {
				simulateRename(t, s, renamed, n)
			}
			return s.db.Apply(ctx, b)
		})
	require.NoError(t, err)
	assert.Equal(t, 2, attempts, "the rename costs one attempt")
	got, err := s.CI().GetRun(ctx, id, run.ID+1)
	require.NoError(t, err)
	assert.Equal(t, n, got.Repo)
}

// The reads that find a repository by its ID (the fence, the reservation, the
// record) come from one snapshot: a rename committed after the snapshot, so
// between any two of them, reads as the repository under its old name, never
// as a missing one; the batch guarded on that record conflicts, and the next
// attempt, on a new snapshot, finds it under the new name.
func TestARenameBetweenTheReadsOfTheIDIsAConflict(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	renamed := mustRepoName(t, "proj-renamed")

	before := s.db.Snapshot(ctx)
	simulateRename(t, s, n, renamed)
	// Read live, the reservation now names the new name and the old record is
	// gone: mixed, the two reads would find no repository.
	live, err := nameOfScope(ctx, s.db.Snapshot(ctx), scopeOf(id))
	require.NoError(t, err)
	require.Equal(t, renamed, live)
	_, ok := s.db.Get(ctx, repoKey(n))
	require.False(t, ok)

	sc, name, item, err := repoRecordOf(ctx, before, id)
	require.NoError(t, err, "the snapshot holds the repository whole, under its old name")
	assert.Equal(t, n, name)
	var b kv.Batch
	guardRepoItem(&b, name, sc, item)
	b.Put(sc.key("pin/"), []byte("x"))
	_, err = s.db.Apply(ctx, &b)
	require.ErrorIs(t, err, kv.ErrConflict, "the record it guards moved")
	_, ok = s.db.Get(ctx, sc.key("pin/"))
	assert.False(t, ok)
	// The retry, on a new snapshot, finds the repository under the new name
	// and lands.
	sc, name, item, err = repoRecordOf(ctx, s.db.Snapshot(ctx), id)
	require.NoError(t, err)
	assert.Equal(t, renamed, name)
	var retry kv.Batch
	guardRepoItem(&retry, name, sc, item)
	retry.Put(sc.key("pin/"), []byte("x"))
	_, err = s.db.Apply(ctx, &retry)
	require.NoError(t, err)
	_, ok = s.db.Get(ctx, sc.key("pin/"))
	assert.True(t, ok)

	// MutateForRepo: a rename after its reads (fn runs on them) costs one
	// attempt; the mutation lands on the renamed repository.
	calls := 0
	got, err := s.MutateForRepo(ctx, n, id, func(r *domain.Repo) (bool, error) {
		calls++
		if calls == 1 {
			simulateRename(t, s, renamed, n)
		}
		r.ActiveAt = rekeyCreated.Add(time.Hour)
		return true, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, n, got.Name)
	assert.True(t, got.ActiveAt.Equal(rekeyCreated.Add(time.Hour)))

	// repoScopes: the scope read before the rename, guarded and applied after
	// it, conflicts; onlyRecordsMoved and repoStill read the repository whole
	// again and let the write retry.
	scopes := newRepoScopes(s.db)
	_, err = scopes.scope(ctx, id)
	require.NoError(t, err)
	simulateRename(t, s, n, renamed)
	var b2 kv.Batch
	require.NoError(t, scopes.guard(ctx, &b2, id))
	scopes.fence(&b2)
	_, err = s.db.Apply(ctx, &b2)
	require.ErrorIs(t, err, kv.ErrConflict)
	assert.False(t, scopes.fenced(ctx))
	assert.True(t, repoStill(ctx, s.db, scopes, id))
	assert.True(t, scopes.onlyRecordsMoved(ctx, map[domain.RepoID]bool{id: true}), "the rename is a move of the record")
}
