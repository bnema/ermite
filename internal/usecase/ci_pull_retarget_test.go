// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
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
			const id = domain.RepoID("rid")
			store.EXPECT().Get(mock.Anything, id, mr.Number).Return(mr, nil)
			git.EXPECT().BranchHead(mock.Anything, domain.RepoID("rid"), "main").Return(newBase, nil).Once()
			pull.EXPECT().PullRef(mock.Anything, domain.RepoID("rid"), domain.PullMergeRef(mr.Number)).Return(domain.ObjectID{}, domain.ErrNotFound).Once()
			// The test merge is of the new target's tip; a conflict ends the event here.
			pull.EXPECT().TestMerge(mock.Anything, domain.RepoID("rid"), newBase, head).Return(domain.ObjectID{}, false, nil).Once()
			git.EXPECT().BranchHead(mock.Anything, domain.RepoID("rid"), "sub").Return(domain.ObjectID{}, domain.ErrNotFound).Once()
			c := &CI{cfg: CIConfig{MRs: store, Git: git, Pull: pull}}
			c.pull = newPullQueue(1, 1, 1)
			e := pullEvent{repo: repo, repoID: id, number: mr.Number, action: action, targetBranch: "feat", head: head, base: oldBase, trusted: true}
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
			git.EXPECT().BranchHead(mock.Anything, domain.RepoID("rid"), "main").Return(newBase, nil).Once()
			if tc.readsTheTips {
				tips.EXPECT().GetRefTip(mock.Anything, domain.RepoID("rid"), "refs/heads/main").
					Return(domain.CIRefTip{Repo: repo, Ref: "refs/heads/main", Sha: tc.tipSha.String(), Trusted: tc.tipTrust}, nil).Once()
			}
			c := &CI{cfg: CIConfig{Git: git, RefTips: tips}}
			e := pullEvent{repo: repo, repoID: "rid", number: mr.Number, action: domain.PullOpened, targetBranch: "feat", head: head, base: oldBase, trusted: tc.trusted, actorTrusted: true}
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
	const id = domain.RepoID("rid")
	store := mocks.NewMergeRequestStore(t)
	gate := mocks.NewPullGate(t)
	gate.EXPECT().WhileOpen(mock.Anything, id, mr.Number, mock.Anything).RunAndReturn(
		func(ctx context.Context, _ domain.RepoID, _ int64, fn func() error) error {
			store.EXPECT().Get(ctx, id, mr.Number).Return(fresh, nil).Once()
			return fn()
		}).Once()
	c := &CI{cfg: CIConfig{MRs: store, Git: mocks.NewMergeGit(t), Pull: mocks.NewPullGit(t)}}
	c.pull = newPullQueue(1, 1, 1)
	c.pull.gate = gate
	st := pullState{head: head, base: head, merge: head, clean: true}
	require.ErrorIs(t, c.publishPull(t.Context(), id, mr, st), errPullRetargeted)
}

// retargetGate is a PullGate over a store mock: every WhileOpen in the
// repository of ID id makes the request read under it return the next of
// targets.
func retargetGate(t *testing.T, store *mocks.MergeRequestStore, id domain.RepoID, mr domain.MergeRequest, targets ...string) *mocks.PullGate {
	t.Helper()
	gate := mocks.NewPullGate(t)
	for _, target := range targets {
		fresh := mr
		fresh.Target = target
		gate.EXPECT().WhileOpen(mock.Anything, id, mr.Number, mock.Anything).RunAndReturn(
			func(ctx context.Context, _ domain.RepoID, _ int64, fn func() error) error {
				store.EXPECT().Get(ctx, id, mr.Number).Return(fresh, nil).Once()
				return fn()
			}).Once()
	}
	return gate
}

// The run of an open request is stored only while its target is the one the
// run was computed for.
func TestCreateRunRejectsTargetChangeUnderGate(t *testing.T) {
	repo, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	mr := domain.MergeRequest{Repo: repo, Number: 1, Source: "sub", Target: "feat", State: domain.MRStateOpen}
	build := func(id, number int64) ports.CIRunDraft { return ports.CIRunDraft{} }
	failure := errors.New("store unavailable")
	for _, tc := range []struct {
		name, action, target string
		getErr, want         error
		gated, stored        bool
	}{
		{name: "same target", action: domain.PullOpened, target: "feat", gated: true, stored: true},
		{name: "retargeted opening", action: domain.PullOpened, target: "main", gated: true, want: errPullRetargeted},
		{name: "retargeted synchronize", action: domain.PullSynchronize, target: "main", gated: true, want: errPullRetargeted},
		{name: "unreadable request", action: domain.PullOpened, getErr: failure, gated: true, want: failure},
		{name: "closing is not gated", action: domain.PullClosed, stored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mrs := mocks.NewMergeRequestStore(t)
			store := mocks.NewCIStore(t)
			c := &CI{cfg: CIConfig{Store: store, MRs: mrs}}
			c.pull = newPullQueue(1, 1, 1)
			if tc.gated {
				gate := mocks.NewPullGate(t)
				gate.EXPECT().WhileOpen(mock.Anything, domain.RepoID("rid"), mr.Number, mock.Anything).RunAndReturn(
					func(ctx context.Context, _ domain.RepoID, _ int64, fn func() error) error {
						fresh := mr
						fresh.Target = tc.target
						mrs.EXPECT().Get(ctx, domain.RepoID("rid"), mr.Number).Return(fresh, tc.getErr).Once()
						return fn()
					}).Once()
				c.pull.gate = gate
			}
			if tc.stored {
				store.EXPECT().CreateRun(mock.Anything, repo, domain.RepoID("rid"), "ci.yml", mock.Anything).Return(ports.CIRunDraft{}, nil).Once()
			}
			f := pushFacts{pull: &pullFacts{mr: mr, action: tc.action}}
			_, err := c.createRun(t.Context(), f, repo, "rid", "ci.yml", build)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

type retargetClock struct{}

func (retargetClock) Now() time.Time { return time.Unix(1700000000, 0) }

// A retarget between the publication of the refs and the creation of the run
// stores no run, and is not a failure of the event.
func TestPullEventStartsNoRunWhenRetargetedBeforeItsCreation(t *testing.T) {
	repo, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	head, base, merge := retargetOID(t, "a"), retargetOID(t, "b"), retargetOID(t, "c")
	mr := domain.MergeRequest{Repo: repo, Number: 1, Source: "sub", Target: "feat", State: domain.MRStateOpen}
	const wfPath = ".github/workflows/pr.yml"
	const wf = "on:\n  pull_request:\njobs:\n  j:\n    runs-on: x\n    steps:\n      - run: 'true'\n"

	mrs := mocks.NewMergeRequestStore(t)
	git := mocks.NewMergeGit(t)
	pull := mocks.NewPullGit(t)
	store := mocks.NewCIStore(t) // no CreateRun expected
	meta := mocks.NewRepoMetaStore(t)
	repos := mocks.NewGitRepos(t)
	reader := mocks.NewRepoReader(t)

	const id = domain.RepoID("rid")
	mrs.EXPECT().Get(mock.Anything, id, mr.Number).Return(mr, nil).Once()
	// The merge ref already is the merge of the event: nothing to compute.
	pull.EXPECT().PullRef(mock.Anything, domain.RepoID("rid"), domain.PullMergeRef(mr.Number)).Return(merge, nil).Once()
	git.EXPECT().ListRange(mock.Anything, domain.RepoID("rid"), domain.ObjectID{}, merge, 1).
		Return([]domain.Commit{{ID: merge, Parents: []domain.ObjectID{base, head}}}, false, nil).Once()
	// Publication sees the same target and a source that moved on: no ref moves.
	git.EXPECT().BranchHead(mock.Anything, domain.RepoID("rid"), "sub").Return(base, nil).Once()
	store.EXPECT().ListRunners(mock.Anything).Return([]domain.CIRunner{{ID: "r1"}}, nil).Once()
	meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{ID: id, Name: repo}, nil).Once()
	repos.EXPECT().DefaultBranch(mock.Anything, id).Return("main", true, nil).Once()
	git.EXPECT().ListRange(mock.Anything, domain.RepoID("rid"), domain.ObjectID{}, head, 1).Return([]domain.Commit{{ID: head, Message: "change"}}, false, nil).Once()
	git.EXPECT().MergeBase(mock.Anything, domain.RepoID("rid"), base, head).Return(domain.ObjectID{}, errors.New("unavailable")).Once()
	reader.EXPECT().GetTree(mock.Anything, id, domain.RevisionOf(merge), mock.Anything, false).
		Return(domain.Tree{Entries: []domain.TreeEntry{{Name: "pr.yml", Path: wfPath, Kind: domain.EntryFile, Size: int64(len(wf))}}}, nil).Once()
	reader.EXPECT().OpenBlob(mock.Anything, id, domain.RevisionOf(merge), mock.Anything).
		Return(domain.BlobInfo{}, io.NopCloser(strings.NewReader(wf)), nil).Once()

	c := &CI{cfg: CIConfig{MRs: mrs, Git: git, Pull: pull, Store: store, Meta: meta, Repos: repos, Reader: reader, Clock: retargetClock{}}}
	c.pull = newPullQueue(1, 1, 1)
	// Under the gate: the target of the event when the refs are published,
	// another one when the run is stored.
	c.pull.gate = retargetGate(t, mrs, id, mr, "feat", "main")
	e := pullEvent{repo: repo, repoID: id, number: mr.Number, action: domain.PullOpened, targetBranch: "feat", head: head, base: base, run: true}
	require.NoError(t, c.handlePullEvent(t.Context(), e))
}
