// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// The retry loops of the issues and merge requests read the record again by
// name after a conflict. When the repository was deleted and created again in
// between, the record read is the replacement's: the write still carries the
// ID the caller was authorized on, so the store refuses it (domain.ErrNotFound)
// and nothing is published.
func TestRetryLoopsKeepTheAuthorizedRepositoryID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("issue close", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		mine := domain.Issue{Repo: u.repo.Name, Number: 3, State: domain.IssueStateOpen, Version: 1}
		theirs := domain.Issue{Repo: u.repo.Name, Number: 3, State: domain.IssueStateOpen, Version: 7}
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(mine, nil).Once()
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(theirs, nil).Once()
		u.store.EXPECT().Update(mock.Anything, u.repo.ID, mock.MatchedBy(func(i domain.Issue) bool { return i.Version == 1 }), mock.Anything).Return(domain.ErrConflict).Once()
		u.store.EXPECT().Update(mock.Anything, u.repo.ID, mock.MatchedBy(func(i domain.Issue) bool { return i.Version == 7 }), mock.Anything).Return(domain.ErrNotFound).Once()
		_, err := u.issues.Close(ctx, issuePrincipal(domain.ScopeIssueWrite), u.repo.Name, 3)
		require.ErrorIs(t, err, domain.ErrNotFound)
	})

	t.Run("issue comment", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		mine := domain.Issue{Repo: u.repo.Name, Number: 3, State: domain.IssueStateOpen, Version: 1}
		theirs := domain.Issue{Repo: u.repo.Name, Number: 3, State: domain.IssueStateOpen, Version: 7}
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(mine, nil).Once()
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(theirs, nil).Once()
		u.store.EXPECT().SaveComment(mock.Anything, u.repo.ID, mock.MatchedBy(func(i domain.Issue) bool { return i.Version == 1 }), mock.Anything).Return(domain.ErrConflict).Once()
		u.store.EXPECT().SaveComment(mock.Anything, u.repo.ID, mock.MatchedBy(func(i domain.Issue) bool { return i.Version == 7 }), mock.Anything).Return(domain.ErrNotFound).Once()
		_, err := u.issues.AddComment(ctx, issuePrincipal(domain.ScopeIssueWrite), u.repo.Name, 3, "hi")
		require.ErrorIs(t, err, domain.ErrNotFound)
	})

	t.Run("merge request ready", func(t *testing.T) {
		t.Parallel()
		u := newMRUnit(t)
		u.meta.EXPECT().Get(mock.Anything, u.repo.Name).Return(u.repo, nil)
		draft, err := domain.ParseMRTitle("WIP: work")
		require.NoError(t, err)
		mine := domain.MergeRequest{Repo: u.repo.Name, Number: 1, State: domain.MRStateOpen, Title: draft, Version: 1}
		theirs := domain.MergeRequest{Repo: u.repo.Name, Number: 1, State: domain.MRStateOpen, Title: draft, Version: 7}
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(1)).Return(mine, nil).Once()
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(1)).Return(theirs, nil).Once()
		u.store.EXPECT().Update(mock.Anything, u.repo.ID, mock.MatchedBy(func(mr domain.MergeRequest) bool { return mr.Version == 1 })).Return(domain.ErrConflict).Once()
		u.store.EXPECT().Update(mock.Anything, u.repo.ID, mock.MatchedBy(func(mr domain.MergeRequest) bool { return mr.Version == 7 })).Return(domain.ErrNotFound).Once()
		_, err = u.mrs.MarkReady(ctx, domain.Root(), u.repo.Name, 1)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
}
