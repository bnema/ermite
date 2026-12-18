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

// A deletion fence written after a write read the repository, and before its
// batch commits, fails the write: the batch requires the fence absent, so no
// key lands between the chunks of Delete. Each case fences through a seam the
// write already has (its callback or its snapshot hook) and checks that the
// key it would write is absent.
func TestFenceAfterTheSnapshotFailsTheWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error
		key   func(sc repoScope) []byte
	}{
		{
			name: "deps MutateForRepo",
			write: func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error {
				_, err := s.Deps().MutateForRepo(context.Background(), repo, scopeOfRepo(t, s, repo).id(), func(d *domain.RepoDeps) (bool, error) {
					fence() // fn runs between the read and the batch
					d.SnoozedUntil = rekeyCreated
					return true, nil
				})
				return err
			},
			key: depsPendKey,
		},
		{
			name: "settings write",
			write: func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error {
				return s.Settings().write(context.Background(), domain.RepoScope(repo), scopeOfRepo(t, s, repo), "store variable", func(b *kv.Batch, where string) error {
					fence()
					b.Put(settingKey(variablePrefix, where, "LATE"), []byte("v"))
					return nil
				})
			},
			key: func(sc repoScope) []byte {
				return settingKey(variablePrefix, settingWhere(domain.RepoScope(domain.RepoName{}), sc), "LATE")
			},
		},
		{
			name: "mirror write",
			write: func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error {
				return writePinnedRepoID(context.Background(), s.db, repo, scopeOfRepo(t, s, repo).id(), updateAttempts, "store mirror record", func(b *kv.Batch, sc repoScope) error {
					fence() // the stage of PutRepoConfig, PutStatus and PutSnapshot
					b.Put(sc.key(mirrorRepoPrefix), []byte("late"))
					return nil
				})
			},
			key: func(sc repoScope) []byte { return sc.key(mirrorRepoPrefix) },
		},
		{
			name: "traffic Record",
			write: func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error {
				// The steps of recordPrefix, with the fence between its
				// snapshot and its batch.
				ctx := context.Background()
				w := newTrafficWrite(s.db.Snapshot(ctx), true)
				_, err := w.addHits(ctx, []domain.TrafficHit{{Repo: repo, Kind: domain.TrafficView, At: rekeyCreated.Add(time.Hour)}})
				require.NoError(t, err)
				require.NoError(t, w.finish())
				require.Positive(t, w.b.Len(), "the hit is staged")
				fence()
				_, err = s.db.Apply(ctx, &w.b)
				require.ErrorIs(t, err, kv.ErrConflict, "the staged batch requires the fence absent")
				// recordPrefix retries: its next snapshot sees the fence and
				// drops the hit, which is not an error for a deleted repository.
				require.NoError(t, s.Traffic().Record(ctx, []domain.TrafficHit{{Repo: repo, Kind: domain.TrafficView, At: rekeyCreated.Add(time.Hour)}}))
				return domain.ErrNotFound
			},
			key: func(sc repoScope) []byte {
				return []byte(trafficAggKey(sc, trafficDaily, trafficStart(rekeyCreated.Add(time.Hour), trafficDaily)))
			},
		},
		{
			// Update and PutMergeability check no fence before their batch:
			// a fence written before the call is seen by the batch only, as
			// one written after their snapshot.
			name: "MR Update",
			write: func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error {
				mr := createTestMR(t, s, repo)
				fence()
				mr.Title = mustMRTitle(t, "late")
				return s.MergeRequests().Update(context.Background(), scopeOfRepo(t, s, repo).id(), mr)
			},
		},
		{
			name: "MR PutMergeability",
			write: func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error {
				mr := createTestMR(t, s, repo)
				fence()
				return s.MergeRequests().PutMergeability(context.Background(), scopeOfRepo(t, s, repo).id(), domain.Mergeability{Repo: repo, Number: mr.Number, State: domain.MergeabilityUpToDate, TargetID: testOID(t, "a"), HeadID: testOID(t, "b"), CheckedAt: rekeyCreated})
			},
			key: func(sc repoScope) []byte { return mergeKey(sc, 1) },
		},
		{
			name: "DeleteEnvironment",
			write: func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error {
				_, err := s.Settings().CreateEnvironment(context.Background(), repo, scopeOfRepo(t, s, repo).id(), "late", rekeyCreated)
				require.NoError(t, err)
				afterSettingsSnapshot = fence
				t.Cleanup(func() { afterSettingsSnapshot = nil })
				return s.Settings().DeleteEnvironment(context.Background(), repo, scopeOfRepo(t, s, repo).id(), "late")
			},
			// The environment stays: the delete did not commit.
			key: nil,
		},
		{
			name: "CI Apply",
			write: func(t *testing.T, s *Store, repo domain.RepoName, fence func()) error {
				ctx := context.Background()
				d, err := s.CI().CreateRun(ctx, repo, s.CI().RepoIDForTest(t, repo), "w.yml", func(id, number int64) ports.CIRunDraft {
					return ports.CIRunDraft{Run: domain.CIRun{Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}}
				})
				require.NoError(t, err)
				afterRepoTokenSnapshot = fence
				t.Cleanup(func() { afterRepoTokenSnapshot = nil })
				run := d.Run
				run.Status = domain.CIInProgress
				_, err = s.CI().Apply(ctx, ports.CIWrite{RepoID: s.CI().RepoIDForTest(t, repo), Runs: []domain.CIRun{run}})
				return err
			},
			key: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := openInternal(t)
			repo := mustRepoName(t, "proj")
			require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
			sc, _, err := repoScopeOf(ctx, s.db.Snapshot(ctx), repo)
			require.NoError(t, err)
			fenced := false
			fence := func() {
				if !fenced {
					fenced = true
					_, err := s.fenceRepo(ctx, repo, scopeOfRepo(t, s, repo).id())
					require.NoError(t, err)
				}
			}
			err = tc.write(t, s, repo, fence)
			require.True(t, fenced, "the write reached its seam")
			require.ErrorIs(t, err, domain.ErrNotFound)
			if tc.key != nil {
				_, ok := s.db.Get(ctx, tc.key(sc))
				assert.False(t, ok, "%s was written under a fenced repository", tc.key(sc))
			}
		})
	}
}

// Create refuses an ID with a dangling reservation but no repository record:
// domain.ErrConflict, not domain.ErrAlreadyExists, and nothing is written.
// This state is injected directly; Delete removes both keys atomically.
func TestCreateRejectsDanglingRepoIDReservation(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	var b kv.Batch
	b.Delete(repoKey(repo)) // the record gone, repoid/<scope> still there
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)

	err = s.Create(ctx, domain.Repo{ID: id, Name: repo, Visibility: domain.VisibilityPublic, CreatedAt: rekeyCreated})
	require.ErrorIs(t, err, domain.ErrConflict)
	require.NotErrorIs(t, err, domain.ErrAlreadyExists)
	_, err = s.Get(ctx, repo)
	require.ErrorIs(t, err, domain.ErrNotFound, "nothing was created")
}

func mustMRTitle(t *testing.T, s string) domain.MRTitle {
	t.Helper()
	title, err := domain.ParseMRTitle(s)
	require.NoError(t, err)
	return title
}

func createTestMR(t *testing.T, s *Store, repo domain.RepoName) domain.MergeRequest {
	t.Helper()
	mr, err := s.MergeRequests().Create(context.Background(), scopeOfRepo(t, s, repo).id(), domain.MergeRequest{Repo: repo, Title: mustMRTitle(t, "t"), Source: "a", Target: "main", State: domain.MRStateOpen, Author: "a", CreatedAt: rekeyCreated, UpdatedAt: rekeyCreated})
	require.NoError(t, err)
	return mr
}

func testOID(t *testing.T, c string) domain.ObjectID {
	t.Helper()
	id, err := domain.ParseObjectID(strings.Repeat(c, 40))
	require.NoError(t, err)
	return id
}

// ApplyReleases, ReplaceLinks and Languages.Put read the fence from their own
// snapshot, then guard their batch on the record read (guardRepoItem). They
// have no seam between the two, so the batch guard is checked on its own: a
// batch staged before the fence conflicts once the fence is written. A fence
// already written fails each of them.
func TestFenceFailsTheRepositoryGuardedWrites(t *testing.T) {
	ctx := context.Background()
	t.Run("guardRepoItem", func(t *testing.T) {
		s := openInternal(t)
		repo := mustRepoName(t, "proj")
		require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
		sc, item, err := repoScopeOf(ctx, s.db.Snapshot(ctx), repo)
		require.NoError(t, err)
		var b kv.Batch
		guardRepoItem(&b, repo, sc, item)
		b.Put(languagesKey(sc), []byte("late"))
		_, err = s.fenceRepo(ctx, repo, scopeOfRepo(t, s, repo).id())
		require.NoError(t, err)
		_, err = s.db.Apply(ctx, &b)
		require.ErrorIs(t, err, kv.ErrConflict)
		_, ok := s.db.Get(ctx, languagesKey(sc))
		assert.False(t, ok)
	})
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, s *Store, repo domain.RepoName, id domain.RepoID) error
	}{
		{"ApplyReleases", func(t *testing.T, s *Store, repo domain.RepoName, id domain.RepoID) error {
			return s.Releases().ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: id, Used: 0, PutReleases: []domain.Release{{ID: 1, Repo: repo, Tag: "v1", Draft: true, Author: "a", CreatedAt: rekeyCreated, UpdatedAt: rekeyCreated}}})
		}},
		{"ReplaceLinks", func(t *testing.T, s *Store, repo domain.RepoName, id domain.RepoID) error {
			_, _, err := s.IssueLinks().ReplaceLinks(ctx, repo, id, 1, nil, nil, ports.ReferenceEvent{Actor: "a", At: rekeyCreated})
			return err
		}},
		{"Languages.Put", func(t *testing.T, s *Store, repo domain.RepoName, id domain.RepoID) error {
			return s.Languages().Put(ctx, id, domain.RepoLanguages{Repo: repo, RepoCreatedAt: rekeyCreated, Commit: testOID(t, "a"), Version: 1, ComputedAt: rekeyCreated})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openInternal(t)
			repo := mustRepoName(t, "proj")
			id := domain.NewRepoID()
			require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
			_, err := s.fenceRepo(ctx, repo, scopeOfRepo(t, s, repo).id())
			require.NoError(t, err)
			require.ErrorIs(t, tc.write(t, s, repo, id), domain.ErrNotFound)
		})
	}
}
