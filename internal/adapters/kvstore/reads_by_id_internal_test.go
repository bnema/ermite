// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// readsOf reads everything the merge request and issue stores hold of the
// repository of ID id (merge request 1, issue 2) and returns the error of each
// read, by name.
func readsOf(ctx context.Context, s *Store, id domain.RepoID) map[string]error {
	mrs, is, links, pending := s.MergeRequests(), s.Issues(), s.IssueLinks(), s.PendingIssues()
	errs := map[string]error{}
	errOf := func(_ any, err error) error { return err }
	errs["mr.Get"] = errOf(mrs.Get(ctx, id, 1))
	errs["mr.List"] = errOf(mrs.List(ctx, id))
	errs["mr.ListOpen"] = errOf(mrs.ListOpen(ctx, id))
	errs["mr.CountOpen"] = errOf(mrs.CountOpen(ctx, id))
	_, _, errs["mr.OpenBySource"] = mrs.OpenBySource(ctx, id, []string{"feat/x"}, 0)
	_, _, errs["mr.OpenByTarget"] = mrs.OpenByTarget(ctx, id, []string{"main"}, 0)
	errs["mr.ListComments"] = errOf(mrs.ListComments(ctx, id, 1))
	errs["mr.GetComment"] = errOf(mrs.GetComment(ctx, id, 1, 1))
	errs["mr.GetRead"] = errOf(mrs.GetRead(ctx, id, 1))
	errs["is.Get"] = errOf(is.Get(ctx, id, 2))
	errs["is.List"] = errOf(is.List(ctx, id, ports.ListIssuesParams{}))
	errs["is.CountOpen"] = errOf(is.CountOpen(ctx, id))
	errs["is.ListComments"] = errOf(is.ListComments(ctx, id, 2))
	errs["is.ListEvents"] = errOf(is.ListEvents(ctx, id, 2))
	errs["links.LinksOfIssue"] = errOf(links.LinksOfIssue(ctx, id, 2, 0))
	errs["links.LinksOfMergeRequest"] = errOf(links.LinksOfMergeRequest(ctx, id, 1))
	errs["links.EventsOfMergeRequest"] = errOf(links.EventsOfMergeRequest(ctx, id, 1))
	errs["pending.List"] = errOf(pending.List(ctx, id, ports.ListPendingParams{}))
	return errs
}

// fillByID gives the repository n a merge request (1) with a comment and a
// read position, and an issue (2) with a comment.
func fillByID(t *testing.T, s *Store, n domain.RepoName) domain.RepoID {
	t.Helper()
	ctx := context.Background()
	id := scopeOfRepo(t, s, n).id()
	mr := createTestMR(t, s, n)
	mr.CommentSeq = 1
	text, err := domain.ParsePlainText("note")
	require.NoError(t, err)
	require.NoError(t, s.MergeRequests().SaveComment(ctx, id, mr, domain.Comment{ID: 1, Author: "a", Text: text, CreatedAt: rekeyCreated}))
	require.NoError(t, s.MergeRequests().SetRead(ctx, n, id, mr.Number, oidOf('a')))
	issue, err := s.Issues().Create(ctx, id, pinIssue(t, n))
	require.NoError(t, err)
	issue.CommentSeq = 1
	body, err := domain.ParseIssueBody("note")
	require.NoError(t, err)
	require.NoError(t, s.Issues().SaveComment(ctx, id, issue, domain.IssueComment{ID: 1, Author: "a", Text: body, CreatedAt: rekeyCreated}))
	return id
}

func oidOf(c byte) domain.ObjectID {
	b := make([]byte, 40)
	for i := range b {
		b[i] = c
	}
	id, err := domain.ParseObjectID(string(b))
	if err != nil {
		panic(err)
	}
	return id
}

// A repository deleted and created again under its name shares no read with
// the old one: the old ID reads nothing (domain.ErrNotFound), and the new one
// reads only its own records.
func TestReadsByIDDoNotFollowTheName(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	old := fillByID(t, s, n)
	for read, err := range readsOf(ctx, s, old) {
		require.NoError(t, err, read)
	}

	replaceRepo(t, s, n)
	cur := scopeOfRepo(t, s, n).id()
	require.NotEqual(t, old, cur)
	for read, err := range readsOf(ctx, s, old) {
		assert.ErrorIs(t, err, domain.ErrNotFound, "%s of the deleted repository", read)
	}

	list, err := s.MergeRequests().List(ctx, cur)
	require.NoError(t, err)
	assert.Empty(t, list, "the new repository starts empty")
	_, err = s.MergeRequests().Get(ctx, cur, 1)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Issues().Get(ctx, cur, 2)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	read, err := s.MergeRequests().GetRead(ctx, cur, 1)
	require.NoError(t, err)
	assert.True(t, read.IsZero())

	mr := createTestMR(t, s, n)
	got, err := s.MergeRequests().Get(ctx, cur, mr.Number)
	require.NoError(t, err)
	assert.Equal(t, mr, got)
}

// The reads of a repository being deleted (fenced) are domain.ErrNotFound,
// like those of an ID no repository has.
func TestReadsByIDOfAFencedOrUnknownRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := fillByID(t, s, n)
	for read, err := range readsOf(ctx, s, domain.NewRepoID()) {
		assert.ErrorIs(t, err, domain.ErrNotFound, "%s of an unknown ID", read)
	}
	for read, err := range readsOf(ctx, s, "") {
		if read == "pending.List" {
			continue // an empty ID lists the pending issues of every repository
		}
		assert.ErrorIs(t, err, domain.ErrNotFound, "%s of an empty ID", read)
	}
	_, err := s.fenceRepo(ctx, n, id)
	require.NoError(t, err)
	for read, err := range readsOf(ctx, s, id) {
		assert.ErrorIs(t, err, domain.ErrNotFound, "%s of a fenced repository", read)
	}
}

// The records a read by ID returns carry the name the repository has now,
// read from the reverse index: a rename that rewrites only repo/<name> and
// the reservation shows up at once, whatever name is stored with them.
func TestReadsByIDNameTheCurrentRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := fillByID(t, s, n)
	p := pinPending(t, n)
	require.NoError(t, s.PendingIssues().Put(ctx, id, p))
	renamed := mustRepoName(t, "renamed")
	simulateRename(t, s, n, renamed)

	mr, err := s.MergeRequests().Get(ctx, id, 1)
	require.NoError(t, err)
	assert.Equal(t, renamed, mr.Repo)
	open, err := s.MergeRequests().ListOpen(ctx, id)
	require.NoError(t, err)
	require.Len(t, open, 1)
	assert.Equal(t, renamed, open[0].Repo)
	issue, err := s.Issues().Get(ctx, id, 2)
	require.NoError(t, err)
	assert.Equal(t, renamed, issue.Repo)
	page, err := s.Issues().List(ctx, id, ports.ListIssuesParams{})
	require.NoError(t, err)
	require.Len(t, page.Issues, 1)
	assert.Equal(t, renamed, page.Issues[0].Repo)
	got, err := s.PendingIssues().Get(ctx, id, p.ID)
	require.NoError(t, err)
	assert.Equal(t, renamed, got.Repo)
	pending, err := s.PendingIssues().List(ctx, id, ports.ListPendingParams{})
	require.NoError(t, err)
	require.Len(t, pending.Issues, 1)
	assert.Equal(t, renamed, pending.Issues[0].Repo)

	mg := domain.Mergeability{Repo: renamed, Number: 1, State: domain.MergeabilityUpToDate, TargetID: oidOf('b'), HeadID: oidOf('c'), CheckedAt: rekeyCreated.Add(time.Minute)}
	require.NoError(t, s.MergeRequests().PutMergeability(ctx, id, mg))
	stored, err := s.MergeRequests().GetMergeability(ctx, id, 1)
	require.NoError(t, err)
	assert.Equal(t, renamed, stored.Repo)
}
