// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

func TestDeleteRefTipExhaustsRepositoryGuardConflicts(t *testing.T) {
	ctx := t.Context()
	s, repo := pinRepo(t)
	ci := s.CI()
	id := scopeOfRepo(t, s, repo).id()
	tip := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/heads/main", Sha: "tip"}
	require.NoError(t, ci.PutRefTip(ctx, tip))
	attempts := 0
	err := ci.deleteRefTipWithApply(ctx, repo, id, tip.Ref, nil, func(ctx context.Context, batch *kv.Batch) (uint64, error) {
		attempts++
		var competing kv.Batch
		item, ok := s.db.Get(ctx, repoKey(repo))
		require.True(t, ok)
		competing.Put(repoKey(repo), item.Value)
		_, err := s.db.Apply(ctx, &competing)
		require.NoError(t, err)
		seq, err := s.db.Apply(ctx, batch)
		require.ErrorIs(t, err, kv.ErrConflict)
		return seq, err
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	require.Equal(t, updateAttemptsTip, attempts)
	got, err := ci.GetRefTip(ctx, repo, tip.Ref)
	require.NoError(t, err)
	require.Equal(t, tip, got)
}
