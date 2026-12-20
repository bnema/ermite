// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

func newRetargetRig(t *testing.T) (*mrRig, domain.MergeRequest) {
	t.Helper()
	r, _, child := newStackedMRRig(t)
	return r, child
}

func newStackedMRRig(t *testing.T) (*mrRig, domain.MergeRequest, domain.MergeRequest) {
	t.Helper()
	r := newMRRig(t)
	r.seed()
	r.feature("feat")
	parent := r.open("feat")
	r.sh("checkout", "-q", "-B", "sub", "feat")
	r.commit(author, "d.txt", "dee\n", "add d")
	r.push("sub")
	mr, err := r.mrs.Create(r.ctx, root, r.repo, ports.CreateMergeRequestParams{Title: "stacked", Source: "sub", Target: "feat"})
	require.NoError(t, err)
	r.drain()
	return r, parent, mr
}

func editTarget(r *mrRig, mr domain.MergeRequest, target string) (domain.MergeRequest, error) {
	return r.mrs.Edit(r.ctx, root, r.repo, mr.Number, ports.EditMergeRequestParams{Target: &target})
}

func TestMergeRequestRetarget(t *testing.T) {
	t.Run("changes target and index", testRetargetIndex)
	t.Run("same target", func(t *testing.T) {
		r, mr := newRetargetRig(t)
		before, err := r.store.MergeRequests().Get(r.ctx, r.repoID(t), mr.Number)
		require.NoError(t, err)
		got, err := editTarget(r, mr, "feat")
		require.NoError(t, err)
		assert.Equal(t, before, got)
		assert.Empty(t, r.drain())
	})
	t.Run("invalid targets", testRetargetInvalid)
	t.Run("duplicate", func(t *testing.T) {
		r, mr := newRetargetRig(t)
		r.open("sub")
		_, err := editTarget(r, mr, "main")
		require.ErrorIs(t, err, domain.ErrAlreadyExists)
	})
	t.Run("closed", func(t *testing.T) {
		r, mr := newRetargetRig(t)
		_, err := r.mrs.Close(r.ctx, root, r.repo, mr.Number)
		require.NoError(t, err)
		_, err = editTarget(r, mr, "main")
		require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	})
	t.Run("cancels auto-merge", testRetargetCancelsAutoMerge)
}

func testRetargetIndex(t *testing.T) {
	r, mr := newRetargetRig(t)
	got, err := editTarget(r, mr, "main")
	require.NoError(t, err)
	assert.Equal(t, "main", got.Target)
	events := r.drain()
	require.Len(t, events, 1)
	edited, ok := events[0].(domain.MergeRequestEdited)
	require.True(t, ok)
	assert.Equal(t, mr.Number, edited.MergeRequest.Number)
	assert.Equal(t, []string{"target_branch"}, edited.ChangedFields)
	store := r.store.MergeRequests()
	main, _, err := store.OpenByTarget(r.ctx, r.repoID(t), []string{"main"}, 10)
	require.NoError(t, err)
	assert.Contains(t, main, mr.Number)
	feat, _, err := store.OpenByTarget(r.ctx, r.repoID(t), []string{"feat"}, 10)
	require.NoError(t, err)
	assert.NotContains(t, feat, mr.Number)
}

func testRetargetInvalid(t *testing.T) {
	r, mr := newRetargetRig(t)
	for _, tc := range []struct{ target, message string }{
		{"sub", "must differ from source_branch"},
		{"nope", `branch "nope" does not exist`},
		{"not a branch", "is not a valid branch name"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			_, err := editTarget(r, mr, tc.target)
			require.ErrorIs(t, err, domain.ErrInvalid)
			assert.ErrorContains(t, err, "target_branch")
			assert.ErrorContains(t, err, tc.message)
		})
	}
	assert.Empty(t, r.drain())
}

func testRetargetCancelsAutoMerge(t *testing.T) {
	r, mr := newRetargetRig(t)
	r.mrs.SetChecks(mocks.NewCIChecksReader(t))
	_, err := r.repos.Update(r.ctx, root, r.repo, ports.UpdateRepoParams{AllowAutoMerge: ptr(true)})
	require.NoError(t, err)
	enabled, err := r.mrs.EnableAutoMerge(r.ctx, root, r.repo, mr.Number, ports.EnableAutoMergeParams{HeadID: r.branchHead("sub")})
	require.NoError(t, err)
	require.NotNil(t, enabled.AutoMerge)
	r.drain()

	got, err := editTarget(r, mr, "main")
	require.NoError(t, err)
	assert.Nil(t, got.AutoMerge)
	assert.Nil(t, storedAuto(t, r, mr).AutoMerge)
	events := r.drain()
	require.Len(t, events, 2)
	cancelled, ok := events[1].(domain.MergeRequestAutoMergeCancelled)
	require.True(t, ok)
	assert.Equal(t, mr.Number, cancelled.MergeRequest.Number)
	assert.Equal(t, "retargeted", cancelled.Reason)
}

func TestMergeRetargetsStackedRequests(t *testing.T) {
	for _, mode := range []domain.MergeMode{domain.MergeModeFastForward, domain.MergeModeSquash} {
		t.Run(string(mode), func(t *testing.T) {
			r, parent, child := newStackedMRRig(t)
			gate := make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(gate) }) }
			defer func() { release(); r.mrs.Wait(r.ctx) }()
			r.mrs.SetAfterMergeGate(func() { <-gate })
			head := r.branchHead("feat")
			_, err := r.mrs.Merge(r.ctx, mrM, r.repo, parent.Number, ports.MergeParams{
				Mode: mode, HeadID: head, DeleteSource: true,
			})
			require.NoError(t, err)
			assert.Equal(t, "main", storedAuto(t, r, child).Target, "retargeted before Merge returns")
			release()
			events := r.drain() // waits for afterMerge
			require.Len(t, events, 3)
			merged, ok := events[0].(domain.MergeRequestMerged)
			require.True(t, ok)
			assert.Equal(t, parent.Number, merged.MergeRequest.Number)
			edited, ok := events[1].(domain.MergeRequestEdited)
			require.True(t, ok)
			assert.Equal(t, child.Number, edited.MergeRequest.Number)
			assert.Equal(t, []string{"target_branch"}, edited.ChangedFields)
			assert.Equal(t, "main", edited.MergeRequest.Target)
			push, ok := events[2].(domain.PushEvent)
			require.True(t, ok)
			assert.Contains(t, push.Updates, domain.RefUpdate{Old: head.String(), New: domain.ZeroOID, Ref: "refs/heads/feat"})
			_, err = r.git.BranchHead(r.ctx, r.repo, "feat")
			require.ErrorIs(t, err, domain.ErrNotFound)
		})
	}
	t.Run("duplicate", testMergeSkipsDuplicateChild)
	t.Run("reverse", testMergeSkipsReverseChild)
	t.Run("cancels auto-merge", testMergeRetargetCancelsAutoMerge)
}

func testMergeSkipsDuplicateChild(t *testing.T) {
	r, parent, child := newStackedMRRig(t)
	r.open("sub")
	assertMergeDeletionBlocked(t, r, parent, domain.MergeModeFastForward)
	_, err := r.mrs.Merge(r.ctx, mrM, r.repo, parent.Number, ports.MergeParams{HeadID: r.branchHead("feat")})
	require.NoError(t, err)
	r.drain()
	assert.Equal(t, "feat", storedAuto(t, r, child).Target)
}

func testMergeSkipsReverseChild(t *testing.T) {
	r, parent, child := newStackedMRRig(t)
	r.sh("checkout", "-q", "main")
	r.commit(author, "main.txt", "main\n", "change main")
	r.push("main")
	reverse, err := r.mrs.Create(r.ctx, root, r.repo, ports.CreateMergeRequestParams{Title: "reverse", Source: "main", Target: "feat"})
	require.NoError(t, err)
	assertMergeDeletionBlocked(t, r, parent, domain.MergeModeSquash)
	_, err = r.mrs.Merge(r.ctx, mrM, r.repo, parent.Number, ports.MergeParams{Mode: domain.MergeModeSquash, HeadID: r.branchHead("feat")})
	require.NoError(t, err)
	r.drain()
	assert.Equal(t, "main", storedAuto(t, r, child).Target)
	assert.Equal(t, "feat", storedAuto(t, r, reverse).Target)
}

func assertMergeDeletionBlocked(t *testing.T, r *mrRig, parent domain.MergeRequest, mode domain.MergeMode) {
	t.Helper()
	main, feat := r.branchHead("main"), r.branchHead("feat")
	_, err := r.mrs.Merge(r.ctx, mrM, r.repo, parent.Number, ports.MergeParams{Mode: mode, HeadID: feat, DeleteSource: true})
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	assert.Equal(t, main, r.branchHead("main"))
	assert.Equal(t, feat, r.branchHead("feat"))
	assert.True(t, storedAuto(t, r, parent).IsOpen())
}

func testMergeRetargetCancelsAutoMerge(t *testing.T) {
	r, parent, child := newStackedMRRig(t)
	_, err := r.repos.Update(r.ctx, root, r.repo, ports.UpdateRepoParams{AllowAutoMerge: ptr(true)})
	require.NoError(t, err)
	r.mrs.SetChecks(mocks.NewCIChecksReader(t))
	enabled, err := r.mrs.EnableAutoMerge(r.ctx, root, r.repo, child.Number, ports.EnableAutoMergeParams{HeadID: r.branchHead("sub")})
	require.NoError(t, err)
	require.NotNil(t, enabled.AutoMerge)
	r.mrs.SetChecks(nil)
	r.drain()

	_, err = r.mrs.Merge(r.ctx, mrM, r.repo, parent.Number, ports.MergeParams{HeadID: r.branchHead("feat")})
	require.NoError(t, err)
	got := storedAuto(t, r, child)
	assert.Equal(t, "main", got.Target)
	assert.Nil(t, got.AutoMerge)
	events := r.drain()
	require.Len(t, events, 4)
	cancelled, ok := events[2].(domain.MergeRequestAutoMergeCancelled)
	require.True(t, ok)
	assert.Equal(t, child.Number, cancelled.MergeRequest.Number)
	assert.Equal(t, "retargeted", cancelled.Reason)
}

func TestMergeChecksReviewedTarget(t *testing.T) {
	for _, tc := range []struct{ name, expected string }{{"matching", "main"}, {"absent", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			r, child := newRetargetRig(t)
			head := r.branchHead("sub")
			_, err := editTarget(r, child, "main")
			require.NoError(t, err)
			_, err = r.mrs.Merge(r.ctx, mrM, r.repo, child.Number, ports.MergeParams{HeadID: head, ExpectedTarget: "feat"})
			require.ErrorIs(t, err, domain.ErrPreconditionFailed)
			require.ErrorContains(t, err, "now targets main, not feat: review again")
			assert.True(t, storedAuto(t, r, child).IsOpen())

			res, err := r.mrs.Merge(r.ctx, mrM, r.repo, child.Number, ports.MergeParams{HeadID: head, ExpectedTarget: tc.expected})
			require.NoError(t, err)
			assert.Equal(t, domain.MRStateMerged, res.State)
			r.drain()
		})
	}
}

func TestEnableAutoMergeRejectsSupersededTarget(t *testing.T) {
	r, child := newRetargetRig(t)
	r.mrs.SetChecks(mocks.NewCIChecksReader(t))
	_, err := r.repos.Update(r.ctx, root, r.repo, ports.UpdateRepoParams{AllowAutoMerge: ptr(true)})
	require.NoError(t, err)
	head := r.branchHead("sub")
	_, err = editTarget(r, child, "main")
	require.NoError(t, err)
	_, err = r.mrs.EnableAutoMerge(r.ctx, root, r.repo, child.Number, ports.EnableAutoMergeParams{HeadID: head, ExpectedTarget: "feat"})
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	require.ErrorContains(t, err, "now targets main, not feat: review again")
	assert.Nil(t, storedAuto(t, r, child).AutoMerge)
}

// The open requests could not be listed, so the children of the merged branch
// are unknown. Deleting the source could then orphan one: the merge is refused
// before the target moves. Without the deletion the merge goes on and no child
// is touched.
func TestMergeWhenChildrenCannotBePlanned(t *testing.T) {
	t.Parallel()
	boom := errors.New("kv: store unavailable")
	for _, tc := range []struct {
		name         string
		deleteSource bool
	}{
		{name: "with the source deleted the merge is refused", deleteSource: true},
		{name: "without it the merge goes on", deleteSource: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := domain.Repo{ID: "proj-id", Name: name(t, "proj"), Visibility: domain.VisibilityPrivate, Settings: domain.DefaultRepoSettings()}
			meta, store, git, bus := mocks.NewRepoMetaStore(t), mocks.NewMergeRequestStore(t), mocks.NewMergeGit(t), mocks.NewEventBus(t)
			clock := mocks.NewClock(t)
			clock.EXPECT().Now().Return(now).Maybe()
			sched := mocks.NewMaintenanceScheduler(t)
			mrs := usecase.NewMergeRequests(usecase.MergeRequestsConfig{
				Meta: meta, Store: store, Repos: mocks.NewGitRepos(t), Git: git,
				Signer: mocks.NewCommitSigner(t), Bus: bus, Clock: clock, Maint: sched,
			})
			head := someID(t)
			tip, err := domain.ParseObjectID("1111111111111111111111111111111111111111")
			require.NoError(t, err)
			open := domain.MergeRequest{Repo: repo.Name, Number: 1, State: domain.MRStateOpen, Source: "feat", Target: "main"}

			meta.EXPECT().Get(mock.Anything, repo.Name).Return(repo, nil)
			meta.EXPECT().GetByID(mock.Anything, repo.ID).Return(repo, nil)
			store.EXPECT().Get(mock.Anything, repo.ID, int64(1)).Return(open, nil)
			git.EXPECT().BranchHead(mock.Anything, repo.Name, "feat").Return(head, nil)
			git.EXPECT().BranchHead(mock.Anything, repo.Name, "main").Return(tip, nil)
			git.EXPECT().IsAncestor(mock.Anything, repo.Name, tip, head).Return(true, nil)
			git.EXPECT().IsAncestor(mock.Anything, repo.Name, head, tip).Return(false, nil)
			store.EXPECT().ListOpen(mock.Anything, repo.ID).Return(nil, boom).Once()

			params := ports.MergeParams{HeadID: head, DeleteSource: tc.deleteSource}
			if tc.deleteSource {
				// No UpdateBranch and no Update are expected: the target does
				// not move and nothing is recorded.
				_, err := mrs.Merge(context.Background(), domain.Root(), repo.Name, 1, params)
				require.ErrorIs(t, err, boom)
				return
			}
			git.EXPECT().UpdateBranch(mock.Anything, repo.Name, "main", tip, head).Return(nil).Once()
			meta.EXPECT().MutateForRepo(mock.Anything, repo.Name, repo.ID, mock.Anything).Return(repo, nil)
			sched.EXPECT().Schedule(mock.Anything, repo.Name).Return().Once()
			// The only request written is the merged one: no child is updated.
			store.EXPECT().Update(mock.Anything, repo.ID, mock.MatchedBy(func(mr domain.MergeRequest) bool {
				return mr.Number == 1 && mr.State == domain.MRStateMerged && mr.Target == "main"
			})).Return(nil).Once()
			var events []domain.Event
			var mu sync.Mutex
			bus.EXPECT().Publish(mock.Anything, mock.Anything).Run(func(_ context.Context, ev domain.Event) {
				mu.Lock()
				defer mu.Unlock()
				events = append(events, ev)
			}).Return()

			res, err := mrs.Merge(context.Background(), domain.Root(), repo.Name, 1, params)
			require.NoError(t, err)
			assert.Equal(t, domain.MRStateMerged, res.State)
			assert.Equal(t, head, res.MergedCommitID)
			assert.False(t, res.SourceDeleted)
			mrs.Wait(context.Background())
			mu.Lock()
			defer mu.Unlock()
			require.Len(t, events, 2, "the merge and its push, no edit of a child")
			assert.IsType(t, domain.MergeRequestMerged{}, events[0])
			assert.IsType(t, domain.PushEvent{}, events[1])
		})
	}
}
