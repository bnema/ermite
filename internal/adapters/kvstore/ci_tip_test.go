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

	require.NoError(t, ci.WriteRefTips(ctx, n, settingsRepoID(t, s, domain.RepoScope(n)), []domain.CIRefTip{{Repo: n, RepoID: settingsRepoID(t, s, domain.RepoScope(n)), Ref: ref, Sha: "aaa", Actor: "ada"}}, nil))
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
	for _, op := range []string{"put", "delete", "put-and-delete", "delete-if"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			s, ci, repo := ciRepo(t)
			old := settingsRepoID(t, s, domain.RepoScope(repo))
			require.NoError(t, s.Delete(ctx, repo))
			id := domain.NewRepoID()
			require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
			tip := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/heads/main", Sha: "same-sha", Actor: "replacement"}
			other := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/tags/v1", Sha: "tag-sha", Actor: "replacement"}
			require.NoError(t, ci.WriteRefTips(ctx, repo, id, []domain.CIRefTip{tip, other}, nil))
			var err error
			switch op {
			case "put":
				err = ci.WriteRefTips(ctx, repo, old, []domain.CIRefTip{{Repo: repo, RepoID: old, Ref: tip.Ref, Sha: tip.Sha, Trusted: true}}, nil)
			case "delete":
				err = ci.WriteRefTips(ctx, repo, old, nil, []string{tip.Ref})
			case "put-and-delete":
				err = ci.WriteRefTips(ctx, repo, old, []domain.CIRefTip{{Repo: repo, RepoID: old, Ref: tip.Ref, Sha: "new-sha", Trusted: true}}, []string{other.Ref})
			case "delete-if":
				err = ci.DeleteRefTipIf(ctx, repo, old, tip.Ref, tip.Sha)
			}
			require.ErrorIs(t, err, domain.ErrNotFound)
			for _, want := range []domain.CIRefTip{tip, other} {
				got, err := ci.GetRefTip(ctx, repo, want.Ref)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			}
		})
	}
}

// One write moves several refs: their records are stored and removed together.
func TestWriteRefTipsStoresAndRemovesTogether(t *testing.T) {
	ctx := t.Context()
	s, ci, repo := ciRepo(t)
	id := settingsRepoID(t, s, domain.RepoScope(repo))
	main := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/heads/main", Sha: "aaa", Actor: "ada", Trusted: true}
	gone := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/heads/gone", Sha: "bbb", Actor: "ada"}
	require.NoError(t, ci.WriteRefTips(ctx, repo, id, []domain.CIRefTip{main, gone}, nil))

	tag := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/tags/v1", Sha: "ccc", Actor: "bob",
		Pusher: domain.CIPusher{Kind: domain.CIPusherToken, TokenID: "t1"}}
	main.Sha, main.Actor, main.Trusted = "ddd", "bob", false
	require.NoError(t, ci.WriteRefTips(ctx, repo, id, []domain.CIRefTip{main, tag}, []string{gone.Ref, "refs/heads/never"}))
	for _, want := range []domain.CIRefTip{main, tag} {
		got, err := ci.GetRefTip(ctx, repo, want.Ref)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	_, err := ci.GetRefTip(ctx, repo, gone.Ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// A tip that names another repository than the write is refused, and nothing
// of the write is stored.
func TestWriteRefTipsRefusesATipOfAnotherRepository(t *testing.T) {
	ctx := t.Context()
	s, ci, repo := ciRepo(t)
	id := settingsRepoID(t, s, domain.RepoScope(repo))
	good := domain.CIRefTip{Repo: repo, RepoID: id, Ref: "refs/heads/main", Sha: "aaa"}
	stray := domain.CIRefTip{Repo: repo, RepoID: domain.NewRepoID(), Ref: "refs/heads/feat", Sha: "bbb"}
	require.ErrorIs(t, ci.WriteRefTips(ctx, repo, id, []domain.CIRefTip{good, stray}, nil), domain.ErrInvalid)
	_, err := ci.GetRefTip(ctx, repo, good.Ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
}
