// SPDX-License-Identifier: AGPL-3.0-or-later
package kvstore_test

import (
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"slices"
	"testing"
	"time"
)

func TestIssueLinksReplace(t *testing.T) {
	ctx := context.Background()
	s, _, repo := repoWithMRs(t)
	links := s.IssueLinks()
	added, removed, err := links.ReplaceLinks(ctx, repo, s.CI().RepoIDForTest(t, repo), 9, []int64{3, 2, 3}, []int64{2}, ports.ReferenceEvent{})
	require.NoError(t, err)
	assert.Equal(t, []domain.IssueLink{{Issue: 2, MergeRequest: 9, Closes: true}, {Issue: 3, MergeRequest: 9}}, added)
	assert.Empty(t, removed)
	got, err := links.LinksOfMergeRequest(ctx, idOf(t, s, repo), 9)
	require.NoError(t, err)
	assert.Equal(t, added, got)
	added, removed, err = links.ReplaceLinks(ctx, repo, s.CI().RepoIDForTest(t, repo), 9, []int64{2, 3}, []int64{2}, ports.ReferenceEvent{})
	require.NoError(t, err)
	assert.Empty(t, added)
	assert.Empty(t, removed)
	added, removed, err = links.ReplaceLinks(ctx, repo, s.CI().RepoIDForTest(t, repo), 9, []int64{3, 4}, []int64{3}, ports.ReferenceEvent{})
	require.NoError(t, err)
	assert.Equal(t, []domain.IssueLink{{Issue: 3, MergeRequest: 9, Closes: true}, {Issue: 4, MergeRequest: 9}}, added)
	assert.Equal(t, []domain.IssueLink{{Issue: 2, MergeRequest: 9, Closes: true}}, removed)
	got, err = links.LinksOfIssue(ctx, idOf(t, s, repo), 2, 100)
	require.NoError(t, err)
	assert.Empty(t, got)
	added, removed, err = links.ReplaceLinks(ctx, repo, s.CI().RepoIDForTest(t, repo), 9, []int64{3}, nil, ports.ReferenceEvent{})
	require.NoError(t, err)
	assert.Empty(t, added)
	assert.Equal(t, []domain.IssueLink{{Issue: 3, MergeRequest: 9, Closes: true}, {Issue: 4, MergeRequest: 9}}, removed)
	for _, mr := range []int64{12, 1, 5} {
		_, _, err = links.ReplaceLinks(ctx, repo, s.CI().RepoIDForTest(t, repo), mr, []int64{3}, nil, ports.ReferenceEvent{})
		require.NoError(t, err)
	}
	got, err = links.LinksOfIssue(ctx, idOf(t, s, repo), 3, 2)
	require.NoError(t, err)
	assert.Equal(t, []domain.IssueLink{{Issue: 3, MergeRequest: 1}, {Issue: 3, MergeRequest: 5}}, got)
	isref, mrref := scoped(t, s, "isref/", repo), scoped(t, s, "mrref/", repo)
	require.Positive(t, countKeys(t, s, isref))
	require.Positive(t, countKeys(t, s, mrref))
	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	assert.Zero(t, countKeys(t, s, isref))
	assert.Zero(t, countKeys(t, s, mrref))
	_, _, err = links.ReplaceLinks(ctx, repo, s.CI().RepoIDForTest(t, repo), 9, []int64{2}, nil, ports.ReferenceEvent{})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestIssueClosedByRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, repo := repoWithMRs(t)
	issue := newIssue(t, repo, "closed by merge")
	issue.State = domain.IssueStateClosed
	issue.ClosedByMergeRequest = 17
	stored, err := s.Issues().Create(ctx, s.CI().RepoIDForTest(t, issue.Repo), issue)
	require.NoError(t, err)
	assert.Equal(t, int64(17), stored.ClosedByMergeRequest)
	stored.ClosedByMergeRequest = 0
	require.NoError(t, s.Issues().Update(ctx, s.CI().RepoIDForTest(t, stored.Repo), stored))
	stored, err = s.Issues().Get(ctx, idOf(t, s, repo), stored.Number)
	require.NoError(t, err)
	assert.Zero(t, stored.ClosedByMergeRequest)
}

func TestMRHistoryKeepsEarliestEvents(t *testing.T) {
	ctx := context.Background()
	s, _, repo := repoWithMRs(t)
	var want []domain.IssueEvent
	// Issue keys and insertion order both differ from timestamp order. Equal
	// timestamps across issues also exercise the issue/sequence tie breakers.
	for i := 0; i < 3; i++ {
		issue, err := s.Issues().Create(ctx, s.CI().RepoIDForTest(t, repo), newIssue(t, repo, "history"))
		require.NoError(t, err)
		var events []domain.IssueEvent
		for j := 0; j < 240; j++ {
			events = append(events, domain.IssueEvent{Kind: domain.IssueEventReferenced, MergeRequest: 9, CreatedAt: time.Unix(int64(240-j), 0)})
		}
		require.NoError(t, s.Issues().Update(ctx, s.CI().RepoIDForTest(t, issue.Repo), issue, events...))
		stored, err := s.Issues().ListEvents(ctx, idOf(t, s, repo), issue.Number)
		require.NoError(t, err)
		want = append(want, stored...)
	}
	slices.SortFunc(want, domain.CompareIssueEvents)
	require.Greater(t, len(want), kvstore.MaxIssueEvents)
	got, err := s.IssueLinks().EventsOfMergeRequest(ctx, idOf(t, s, repo), 9)
	require.NoError(t, err)
	assert.Equal(t, want[:kvstore.MaxIssueEvents], got)
	assert.Equal(t, kvstore.MaxIssueEvents, cap(got))
}
