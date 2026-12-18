// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// The families the writes of merge requests and issues add keys to.
var mrIssueFamilies = []string{
	mrPrefix, seqPrefix, readPrefix, mergePrefix, mrOpenPrefix, mrTargetPrefix,
	issuePrefix, issueOpenPrefix, pendingPrefix, mrRefPrefix, issueRefPrefix, issueEventPrefix,
}

// assertNoKeysUnder checks that the repository of scope sc holds no key of the
// merge request and issue families.
func assertNoKeysUnder(t *testing.T, s *Store, sc repoScope) {
	t.Helper()
	ctx := context.Background()
	for _, prefix := range mrIssueFamilies {
		assert.Zero(t, s.CountKeysForTest(ctx, sc.prefix(prefix)), prefix)
		_, ok := s.db.Get(ctx, sc.key(prefix))
		assert.False(t, ok, prefix)
	}
}

func pinIssue(t *testing.T, repo domain.RepoName) domain.Issue {
	t.Helper()
	title, err := domain.ParseIssueTitle("t")
	require.NoError(t, err)
	return domain.Issue{Repo: repo, Title: title, State: domain.IssueStateOpen, Author: "a", CreatedAt: rekeyCreated, UpdatedAt: rekeyCreated}
}

func pinPending(t *testing.T, repo domain.RepoName) domain.PendingIssue {
	t.Helper()
	id, err := domain.NewPendingIssueID()
	require.NoError(t, err)
	title, err := domain.ParseIssueTitle("t")
	require.NoError(t, err)
	return domain.PendingIssue{ID: id, Repo: repo, Title: title, Author: "a", CreatedAt: rekeyCreated, IPHash: bytes.Repeat([]byte{7}, domain.IPHashLen)}
}

func pinMergeability(t *testing.T, repo domain.RepoName, number int64) domain.Mergeability {
	t.Helper()
	return domain.Mergeability{Repo: repo, Number: number, State: domain.MergeabilityUpToDate, TargetID: testOID(t, "a"), HeadID: testOID(t, "b"), CheckedAt: rekeyCreated}
}

// Every write of the merge requests and issues authorized on a repository
// that was deleted and created again under its name before the write is
// domain.ErrNotFound, and leaves the replacement untouched.
func TestMRIssueWritesRefuseAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// seed writes to the replacement what the write could touch.
		seed  func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID, mr domain.MergeRequest, p domain.PendingIssue)
		write func(s *Store, n domain.RepoName, old domain.RepoID, mr domain.MergeRequest, p domain.PendingIssue) error
		check func(t *testing.T, s *Store, n domain.RepoName, sc repoScope, mr domain.MergeRequest, p domain.PendingIssue)
	}{
		{name: "MergeRequests.Create", write: func(s *Store, n domain.RepoName, old domain.RepoID, mr domain.MergeRequest, _ domain.PendingIssue) error {
			_, err := s.MergeRequests().Create(ctx, old, mr)
			return err
		}},
		{name: "Issues.Create", write: func(s *Store, n domain.RepoName, old domain.RepoID, _ domain.MergeRequest, _ domain.PendingIssue) error {
			_, err := s.Issues().Create(ctx, old, pinIssue(t, n))
			return err
		}},
		{name: "MergeRequests.SetRead", write: func(s *Store, n domain.RepoName, old domain.RepoID, _ domain.MergeRequest, _ domain.PendingIssue) error {
			return s.MergeRequests().SetRead(ctx, n, old, 1, testOID(t, "a"))
		}},
		{
			name: "MergeRequests.PutMergeability",
			seed: func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID, mr domain.MergeRequest, _ domain.PendingIssue) {
				_, err := s.MergeRequests().Create(ctx, id, mr)
				require.NoError(t, err)
			},
			write: func(s *Store, n domain.RepoName, old domain.RepoID, _ domain.MergeRequest, _ domain.PendingIssue) error {
				return s.MergeRequests().PutMergeability(ctx, old, pinMergeability(t, n, 1))
			},
			check: func(t *testing.T, s *Store, n domain.RepoName, sc repoScope, _ domain.MergeRequest, _ domain.PendingIssue) {
				_, ok := s.db.Get(ctx, mergeKey(sc, 1))
				assert.False(t, ok, "no mergeability on the replacement")
			},
		},
		{
			name: "MergeRequests.DeleteMergeability",
			seed: func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID, mr domain.MergeRequest, _ domain.PendingIssue) {
				_, err := s.MergeRequests().Create(ctx, id, mr)
				require.NoError(t, err)
				require.NoError(t, s.MergeRequests().PutMergeability(ctx, id, pinMergeability(t, n, 1)))
			},
			write: func(s *Store, n domain.RepoName, old domain.RepoID, _ domain.MergeRequest, _ domain.PendingIssue) error {
				return s.MergeRequests().DeleteMergeability(ctx, n, old, 1)
			},
			check: func(t *testing.T, s *Store, n domain.RepoName, sc repoScope, _ domain.MergeRequest, _ domain.PendingIssue) {
				_, ok := s.db.Get(ctx, mergeKey(sc, 1))
				assert.True(t, ok, "the mergeability of the replacement is kept")
			},
		},
		{name: "PendingIssues.Put", write: func(s *Store, n domain.RepoName, old domain.RepoID, _ domain.MergeRequest, p domain.PendingIssue) error {
			return s.PendingIssues().Put(ctx, old, p)
		}},
		{
			name: "PendingIssues.Approve",
			seed: func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID, _ domain.MergeRequest, p domain.PendingIssue) {
				require.NoError(t, s.PendingIssues().Put(ctx, id, p))
			},
			write: func(s *Store, n domain.RepoName, old domain.RepoID, _ domain.MergeRequest, p domain.PendingIssue) error {
				_, err := s.PendingIssues().Approve(ctx, n, old, p.ID, rekeyCreated)
				return err
			},
			check: func(t *testing.T, s *Store, n domain.RepoName, sc repoScope, _ domain.MergeRequest, p domain.PendingIssue) {
				_, ok := s.db.Get(ctx, pendingKey(sc, p.ID))
				assert.True(t, ok, "the pending issue of the replacement is kept")
				_, ok = s.db.Get(ctx, issueKey(sc, 1))
				assert.False(t, ok)
			},
		},
		{
			name: "PendingIssues.Delete",
			seed: func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID, _ domain.MergeRequest, p domain.PendingIssue) {
				require.NoError(t, s.PendingIssues().Put(ctx, id, p))
			},
			write: func(s *Store, n domain.RepoName, old domain.RepoID, _ domain.MergeRequest, p domain.PendingIssue) error {
				return s.PendingIssues().Delete(ctx, n, old, p.ID)
			},
			check: func(t *testing.T, s *Store, n domain.RepoName, sc repoScope, _ domain.MergeRequest, p domain.PendingIssue) {
				_, ok := s.db.Get(ctx, pendingKey(sc, p.ID))
				assert.True(t, ok, "the pending issue of the replacement is kept")
			},
		},
		{name: "IssueLinks.ReplaceLinks", write: func(s *Store, n domain.RepoName, old domain.RepoID, _ domain.MergeRequest, _ domain.PendingIssue) error {
			_, _, err := s.IssueLinks().ReplaceLinks(ctx, n, old, 1, []int64{2}, []int64{2}, ports.ReferenceEvent{Actor: "a", At: rekeyCreated})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, n := pinRepo(t)
			old := scopeOfRepo(t, s, n).id()
			replaceRepo(t, s, n)
			sc := scopeOfRepo(t, s, n)
			mr := domain.MergeRequest{Repo: n, Title: mustMRTitle(t, "t"), Source: "a", Target: "main", State: domain.MRStateOpen, Author: "a", CreatedAt: rekeyCreated, UpdatedAt: rekeyCreated}
			p := pinPending(t, n)
			if tc.seed != nil {
				tc.seed(t, s, n, sc.id(), mr, p)
			}
			require.ErrorIs(t, tc.write(s, n, old, mr, p), domain.ErrNotFound)
			if tc.check != nil {
				tc.check(t, s, n, sc, mr, p)
				return
			}
			assertNoKeysUnder(t, s, sc)
		})
	}
}

// replaceAfterFirst wraps stage: its first call stages, then replaces the
// repository, so that the batch conflicts and the write is attempted again.
func replaceAfterFirst(t *testing.T, s *Store, n domain.RepoName, calls *int, stage func(*kv.Batch, repoScope) error) func(*kv.Batch, repoScope) error {
	return func(b *kv.Batch, sc repoScope) error {
		*calls++
		err := stage(b, sc)
		if *calls == 1 {
			replaceRepo(t, s, n)
		}
		return err
	}
}

// A repository replaced after the first attempt of a numbered creation was
// staged fails the retry with domain.ErrNotFound: nothing is numbered under
// either repository.
func TestCreateNumberedRefusesAReplacementBetweenRetries(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	first := scopeOfRepo(t, s, n)
	calls := 0
	err := createNumbered(ctx, s.db, s.locks, n, first.id(), func(b *kv.Batch, sc repoScope, number int64) error {
		calls++
		assert.Equal(t, first, sc)
		b.Put(issueKey(sc, number), []byte("x"))
		if calls == 1 {
			replaceRepo(t, s, n)
		}
		return nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, calls)
	assertNoKeysUnder(t, s, first)
	assertNoKeysUnder(t, s, scopeOfRepo(t, s, n))
}

// The stages of the writes pinned through writePinnedRepoID refuse, on their
// retry, a repository replaced after their first attempt was staged.
func TestMRIssueStagesRefuseAReplacementBetweenRetries(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		seed  func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID) domain.PendingIssue
		stage func(t *testing.T, s *Store, n domain.RepoName, p domain.PendingIssue) func(*kv.Batch, repoScope) error
	}{
		{name: "SetRead", stage: func(t *testing.T, s *Store, n domain.RepoName, _ domain.PendingIssue) func(*kv.Batch, repoScope) error {
			return stageReadPosition(1, testOID(t, "a"))
		}},
		{
			name: "PutMergeability",
			seed: func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID) domain.PendingIssue {
				createTestMR(t, s, n)
				return domain.PendingIssue{}
			},
			stage: func(t *testing.T, s *Store, n domain.RepoName, _ domain.PendingIssue) func(*kv.Batch, repoScope) error {
				mg := pinMergeability(t, n, 1)
				val, err := encodeMergeability(mg)
				require.NoError(t, err)
				return s.MergeRequests().stageMergeability(ctx, mg, val)
			},
		},
		{name: "DeleteMergeability", stage: func(t *testing.T, s *Store, n domain.RepoName, _ domain.PendingIssue) func(*kv.Batch, repoScope) error {
			return stageDropMergeability(1)
		}},
		{
			name: "PendingIssues.Delete",
			seed: func(t *testing.T, s *Store, n domain.RepoName, id domain.RepoID) domain.PendingIssue {
				p := pinPending(t, n)
				require.NoError(t, s.PendingIssues().Put(ctx, id, p))
				return p
			},
			stage: func(t *testing.T, s *Store, n domain.RepoName, p domain.PendingIssue) func(*kv.Batch, repoScope) error {
				return s.PendingIssues().stageDeletePending(ctx, p.ID)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, n := pinRepo(t)
			first := scopeOfRepo(t, s, n)
			var p domain.PendingIssue
			if tc.seed != nil {
				p = tc.seed(t, s, n, first.id())
			}
			calls := 0
			err := writePinnedRepoID(ctx, s.db, n, first.id(), createTries, "test write", replaceAfterFirst(t, s, n, &calls, tc.stage(t, s, n, p)))
			require.ErrorIs(t, err, domain.ErrNotFound)
			assert.Equal(t, 1, calls, "not staged for the replacement")
			assertNoKeysUnder(t, s, first)
			assertNoKeysUnder(t, s, scopeOfRepo(t, s, n))
		})
	}
}

// The batch of ReplaceLinks and of PendingIssues.Put guards the repository
// record it read: a repository replaced before the batch commits makes it
// conflict (the caller tries again, and the retry finds another ID).
func TestSingleBatchWritesConflictOnAReplacement(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	first := scopeOfRepo(t, s, n)
	var b kv.Batch
	sc, err := guardRepoIDScope(ctx, s.db, &b, n, first.id())
	require.NoError(t, err)
	b.Put(pendingKey(sc, pinPending(t, n).ID), []byte("x"))
	replaceRepo(t, s, n)
	_, err = s.db.Apply(ctx, &b)
	require.ErrorIs(t, err, kv.ErrConflict)
	assertNoKeysUnder(t, s, first)
	assertNoKeysUnder(t, s, scopeOfRepo(t, s, n))
}
