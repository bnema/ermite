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

func TestPullEventSkipsSupersededTarget(t *testing.T) {
	for _, action := range []string{domain.PullOpened, domain.PullSynchronize} {
		t.Run(action, func(t *testing.T) {
			store := mocks.NewMergeRequestStore(t)
			repo, err := domain.ParseRepoName("proj")
			require.NoError(t, err)
			mr := domain.MergeRequest{Repo: repo, Number: 1, Target: "main", State: domain.MRStateOpen}
			store.EXPECT().Get(mock.Anything, repo, mr.Number).Return(mr, nil).Once()
			c := &CI{cfg: CIConfig{MRs: store, Pull: mocks.NewPullGit(t)}}
			e := pullEvent{repo: repo, number: mr.Number, action: action, targetBranch: "feat", run: true}
			require.NoError(t, c.handlePullEvent(t.Context(), e))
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
