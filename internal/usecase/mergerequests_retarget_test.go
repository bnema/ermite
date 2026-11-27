// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

func newRetargetRig(t *testing.T) (*mrRig, domain.MergeRequest) {
	t.Helper()
	r := newMRRig(t)
	r.seed()
	r.feature("feat")
	r.open("feat")
	r.sh("checkout", "-q", "-B", "sub", "feat")
	r.commit(author, "d.txt", "dee\n", "add d")
	r.push("sub")
	mr, err := r.mrs.Create(r.ctx, root, r.repo, ports.CreateMergeRequestParams{Title: "stacked", Source: "sub", Target: "feat"})
	require.NoError(t, err)
	r.drain()
	return r, mr
}

func editTarget(r *mrRig, mr domain.MergeRequest, target string) (domain.MergeRequest, error) {
	return r.mrs.Edit(r.ctx, root, r.repo, mr.Number, ports.EditMergeRequestParams{Target: &target})
}

func TestMergeRequestRetarget(t *testing.T) {
	t.Run("changes target and index", testRetargetIndex)
	t.Run("same target", func(t *testing.T) {
		r, mr := newRetargetRig(t)
		before, err := r.store.MergeRequests().Get(r.ctx, r.repo, mr.Number)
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
	main, _, err := store.OpenByTarget(r.ctx, r.repo, []string{"main"}, 10)
	require.NoError(t, err)
	assert.Contains(t, main, mr.Number)
	feat, _, err := store.OpenByTarget(r.ctx, r.repo, []string{"feat"}, 10)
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
