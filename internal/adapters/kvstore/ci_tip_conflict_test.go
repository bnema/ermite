// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// competingApply returns an apply that rewrites the repository record before
// applying the batch for the first conflicts calls, so that those attempts
// conflict on the repository guard; it counts the attempts.
func competingApply(t *testing.T, s *Store, repo domain.RepoName, conflicts int, attempts *int) func(context.Context, *kv.Batch) (uint64, error) {
	t.Helper()
	return func(ctx context.Context, batch *kv.Batch) (uint64, error) {
		*attempts++
		if *attempts <= conflicts {
			var competing kv.Batch
			item, ok := s.db.Get(ctx, repoKey(repo))
			require.True(t, ok)
			competing.Put(repoKey(repo), item.Value)
			_, err := s.db.Apply(ctx, &competing)
			require.NoError(t, err)
		}
		return s.db.Apply(ctx, batch)
	}
}

func TestDeleteRefTipIfExhaustsRepositoryGuardConflicts(t *testing.T) {
	ctx := t.Context()
	s, repo := pinRepo(t)
	ci := s.CI()
	id := scopeOfRepo(t, s, repo).id()
	tip := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/heads/main", Sha: "tip"}
	require.NoError(t, ci.WriteRefTips(ctx, repo, id, []domain.CIRefTip{tip}, nil))
	attempts := 0
	err := ci.deleteRefTipWithApply(ctx, repo, id, tip.Ref, tip.Sha, competingApply(t, s, repo, updateAttemptsTip, &attempts))
	require.ErrorIs(t, err, domain.ErrConflict)
	require.Equal(t, updateAttemptsTip, attempts)
	got, err := ci.GetRefTip(ctx, repo, tip.Ref)
	require.NoError(t, err)
	require.Equal(t, tip, got)
}

// seedTips stores the records of main and of v1, and returns them with the
// write of a push that moves main, creates feat and deletes v1.
func seedTips(t *testing.T, s *Store, repo domain.RepoName) (before []domain.CIRefTip, puts []domain.CIRefTip, deleted []string) {
	t.Helper()
	id := scopeOfRepo(t, s, repo).id()
	before = []domain.CIRefTip{
		{Repo: repo, RepoID: id, Ref: "refs/heads/main", Sha: "old-main", Actor: "root", Trusted: true},
		{Repo: repo, RepoID: id, Ref: "refs/tags/v1", Sha: "old-tag", Actor: "root", Trusted: true},
	}
	require.NoError(t, s.CI().WriteRefTips(t.Context(), repo, id, before, nil))
	puts = []domain.CIRefTip{
		{Repo: repo, RepoID: id, Ref: "refs/heads/main", Sha: "new-main", Actor: "agent"},
		{Repo: repo, RepoID: id, Ref: "refs/heads/feat", Sha: "new-feat", Actor: "agent"},
	}
	return before, puts, []string{"refs/tags/v1"}
}

// A write of several refs whose conflicts exhaust the retries changes no
// record: neither the first ref's nor the deletion.
func TestWriteRefTipsExhaustedConflictsLeaveEveryRecord(t *testing.T) {
	ctx := t.Context()
	s, repo := pinRepo(t)
	ci := s.CI()
	before, puts, deleted := seedTips(t, s, repo)
	attempts := 0
	err := ci.writeRefTipsWithApply(ctx, repo, before[0].RepoID, puts, deleted, competingApply(t, s, repo, updateAttemptsTip, &attempts))
	require.ErrorIs(t, err, domain.ErrConflict)
	require.Equal(t, updateAttemptsTip, attempts)
	for _, want := range before {
		got, err := ci.GetRefTip(ctx, repo, want.Ref)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err = ci.GetRefTip(ctx, repo, "refs/heads/feat")
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// A conflict retries the whole write: every record of the push lands at once
// on the next attempt.
func TestWriteRefTipsRetriesTheWholeBatchOnConflict(t *testing.T) {
	ctx := t.Context()
	s, repo := pinRepo(t)
	ci := s.CI()
	before, puts, deleted := seedTips(t, s, repo)
	attempts := 0
	require.NoError(t, ci.writeRefTipsWithApply(ctx, repo, before[0].RepoID, puts, deleted, competingApply(t, s, repo, 1, &attempts)))
	require.Equal(t, 2, attempts)
	for _, want := range puts {
		got, err := ci.GetRefTip(ctx, repo, want.Ref)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := ci.GetRefTip(ctx, repo, deleted[0])
	require.ErrorIs(t, err, domain.ErrNotFound)
}
