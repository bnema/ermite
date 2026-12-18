// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

func TestDeleteRefTipIfOnlyRemovesTheMatchingRecord(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	n := name(t, "proj")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	ci := s.CI()
	ref := "refs/heads/feat"

	require.NoError(t, ci.PutRefTip(ctx, domain.CIRefTip{Repo: n, RepoID: settingsRepoID(t, s, domain.RepoScope(n)), Ref: ref, Sha: "aaa", Actor: "ada"}))
	require.NoError(t, ci.DeleteRefTipIf(ctx, n, settingsRepoID(t, s, domain.RepoScope(n)), ref, "bbb"))
	got, err := ci.GetRefTip(ctx, n, ref)
	require.NoError(t, err)
	assert.Equal(t, "aaa", got.Sha, "a record of another object stays")

	require.NoError(t, ci.DeleteRefTipIf(ctx, n, settingsRepoID(t, s, domain.RepoScope(n)), ref, "aaa"))
	_, err = ci.GetRefTip(ctx, n, ref)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	require.NoError(t, ci.DeleteRefTipIf(ctx, n, settingsRepoID(t, s, domain.RepoScope(n)), ref, "aaa"), "a missing record is not an error")
}

func TestRefTipWritesRejectAReplacementRepository(t *testing.T) {
	for _, op := range []string{"put", "delete", "delete-if"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			s, ci, repo := ciRepo(t)
			old := settingsRepoID(t, s, domain.RepoScope(repo))
			require.NoError(t, s.Delete(ctx, repo))
			id := domain.NewRepoID()
			require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
			tip := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/heads/main", Sha: "same-sha", Actor: "replacement"}
			require.NoError(t, ci.PutRefTip(ctx, tip))
			var err error
			switch op {
			case "put":
				err = ci.PutRefTip(ctx, domain.CIRefTip{Repo: repo, RepoID: old, Ref: tip.Ref, Sha: tip.Sha, Trusted: true})
			case "delete":
				err = ci.DeleteRefTip(ctx, repo, old, tip.Ref)
			case "delete-if":
				err = ci.DeleteRefTipIf(ctx, repo, old, tip.Ref, tip.Sha)
			}
			require.ErrorIs(t, err, domain.ErrNotFound)
			got, err := ci.GetRefTip(ctx, repo, tip.Ref)
			require.NoError(t, err)
			assert.Equal(t, tip, got)
		})
	}
}
