// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

func retargetOID(t *testing.T, c string) domain.ObjectID {
	t.Helper()
	id, err := domain.ParseObjectID(strings.Repeat(c, 40))
	require.NoError(t, err)
	return id
}

// An opening or a synchronize handled after a retarget is tested against the
// tip of the new target, not dropped and not against the base of its snapshot.
func TestPullEventFollowsRetarget(t *testing.T) {
	for _, action := range []string{domain.PullOpened, domain.PullSynchronize} {
		t.Run(action, func(t *testing.T) {
			repo, err := domain.ParseRepoName("proj")
			require.NoError(t, err)
			head, oldBase, newBase := retargetOID(t, "a"), retargetOID(t, "b"), retargetOID(t, "c")
			mr := domain.MergeRequest{Repo: repo, Number: 1, Source: "sub", Target: "main", State: domain.MRStateOpen}
			store := mocks.NewMergeRequestStore(t)
			git := mocks.NewMergeGit(t)
			pull := mocks.NewPullGit(t)
			store.EXPECT().Get(mock.Anything, repo, mr.Number).Return(mr, nil)
			git.EXPECT().BranchHead(mock.Anything, repo, "main").Return(newBase, nil).Once()
			pull.EXPECT().PullRef(mock.Anything, repo, domain.PullMergeRef(mr.Number)).Return(domain.ObjectID{}, domain.ErrNotFound).Once()
			// The test merge is of the new target's tip; a conflict ends the event here.
			pull.EXPECT().TestMerge(mock.Anything, repo, newBase, head).Return(domain.ObjectID{}, false, nil).Once()
			git.EXPECT().BranchHead(mock.Anything, repo, "sub").Return(domain.ObjectID{}, domain.ErrNotFound).Once()
			c := &CI{cfg: CIConfig{MRs: store, Git: git, Pull: pull}}
			c.pull = newPullQueue(1, 1, 1)
			e := pullEvent{repo: repo, number: mr.Number, action: action, targetBranch: "feat", head: head, base: oldBase, trusted: true}
			require.NoError(t, c.handlePullEvent(t.Context(), e))
		})
	}
}

// The trust of a rebound event needs the tip of the new target to be trusted
// too, and is never gained by a retarget.
func TestRebindPullChecksTheTrustOfTheNewTarget(t *testing.T) {
	repo, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	head, oldBase, newBase := retargetOID(t, "a"), retargetOID(t, "b"), retargetOID(t, "c")
	mr := domain.MergeRequest{Repo: repo, Number: 1, Source: "sub", Target: "main", State: domain.MRStateOpen}
	for _, tc := range []struct {
		name               string
		trusted, tipTrust  bool
		tipSha             domain.ObjectID
		want, readsTheTips bool
	}{
		{name: "trusted tip", trusted: true, tipTrust: true, tipSha: newBase, want: true, readsTheTips: true},
		{name: "untrusted tip", trusted: true, tipSha: newBase, readsTheTips: true},
		{name: "record of another commit", trusted: true, tipTrust: true, tipSha: oldBase, readsTheTips: true},
		{name: "untrusted event stays untrusted", tipTrust: true, tipSha: newBase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git := mocks.NewMergeGit(t)
			tips := mocks.NewCIRefTipStore(t)
			git.EXPECT().BranchHead(mock.Anything, repo, "main").Return(newBase, nil).Once()
			if tc.readsTheTips {
				tips.EXPECT().GetRefTip(mock.Anything, repo, "refs/heads/main").
					Return(domain.CIRefTip{Repo: repo, Ref: "refs/heads/main", Sha: tc.tipSha.String(), Trusted: tc.tipTrust}, nil).Once()
			}
			c := &CI{cfg: CIConfig{Git: git, RefTips: tips}}
			e := pullEvent{repo: repo, number: mr.Number, action: domain.PullOpened, targetBranch: "feat", head: head, base: oldBase, trusted: tc.trusted, actorTrusted: true}
			got, err := c.rebindPull(t.Context(), e, mr)
			require.NoError(t, err)
			require.Equal(t, newBase, got.base)
			require.Equal(t, "main", got.targetBranch)
			require.Equal(t, head, got.head)
			require.Equal(t, tc.want, got.trusted)
			require.True(t, got.actorTrusted, "the cause is unchanged")
		})
	}
}

func TestPullRefPublicationRejectsTargetChangeUnderGate(t *testing.T) {
	repo, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	head, err := domain.ParseObjectID(strings.Repeat("a", 40))
	require.NoError(t, err)
	mr := domain.MergeRequest{Repo: repo, Number: 1, Source: "sub", Target: "feat", State: domain.MRStateOpen}
	fresh := mr
	fresh.Target = "main"
	store := mocks.NewMergeRequestStore(t)
	gate := mocks.NewPullGate(t)
	gate.EXPECT().WhileOpen(mock.Anything, repo, mr.Number, mock.Anything).RunAndReturn(
		func(ctx context.Context, _ domain.RepoName, _ int64, fn func() error) error {
			store.EXPECT().Get(ctx, repo, mr.Number).Return(fresh, nil).Once()
			return fn()
		}).Once()
	c := &CI{cfg: CIConfig{MRs: store, Git: mocks.NewMergeGit(t), Pull: mocks.NewPullGit(t)}}
	c.pull = newPullQueue(1, 1, 1)
	c.pull.gate = gate
	st := pullState{head: head, base: head, merge: head, clean: true}
	require.ErrorIs(t, c.publishPull(t.Context(), mr, st), errPullRetargeted)
}
