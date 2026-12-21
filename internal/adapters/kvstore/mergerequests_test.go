// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	kv "bnema.dev/ermite-kv"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
)

func newMR(t *testing.T, repo domain.RepoName, title string) domain.MergeRequest {
	t.Helper()
	ti, err := domain.ParseMRTitle(title)
	require.NoError(t, err)
	desc, err := domain.ParsePlainText("why\nand how")
	require.NoError(t, err)
	return domain.MergeRequest{
		Repo: repo, Title: ti, Description: desc, Source: "feat/x", Target: "main",
		State: domain.MRStateOpen, Author: "agent", CreatedAt: created, UpdatedAt: created,
	}
}

func oid(c byte) domain.ObjectID {
	id, err := domain.ParseObjectID(strings.Repeat(string(c), 40))
	if err != nil {
		panic(err)
	}
	return id
}

// repoWithMRs opens a store holding repository "proj".
func repoWithMRs(t *testing.T) (*kvstore.Store, *kvstore.MergeRequests, domain.RepoName) {
	t.Helper()
	s := openStore(t, t.TempDir())
	n := name(t, "proj")
	require.NoError(t, s.Create(context.Background(), domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	return s, s.MergeRequests(), n
}

func TestMergeRequestNumbersAreSequentialPerRepository(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	other := name(t, "other")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: other, CreatedAt: created, Visibility: domain.VisibilityPublic}))

	for want := int64(1); want <= 3; want++ {
		got, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
		require.NoError(t, err)
		assert.Equal(t, want, got.Number)
	}
	got, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, other), newMR(t, other, "t"))
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.Number, "each repository counts on its own")

	_, err = mrs.Create(ctx, s.CI().RepoIDForTest(t, name(t, "ghost")), newMR(t, name(t, "ghost"), "t"))
	assert.ErrorIs(t, err, domain.ErrNotFound, "no merge request for a missing repository")
}

func TestMergeRequestRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	in := newMR(t, n, "Ajoute « ça »")
	in.HeadID, in.BaseID, in.MergedCommitID = oid('a'), oid('b'), oid('c')
	in.MergeMode = domain.MergeModeSquash
	in.State = domain.MRStateMerged
	in.CommentSeq = 4
	created1, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, in.Repo), in)
	require.NoError(t, err)

	got, err := mrs.Get(ctx, idOf(t, s, n), created1.Number)
	require.NoError(t, err)
	assert.NotZero(t, got.Version)
	in.Number, in.Version = 1, got.Version
	assert.Equal(t, in, got)

	_, err = mrs.Get(ctx, idOf(t, s, n), 2)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = mrs.Get(ctx, idOf(t, s, n), 0)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = mrs.Get(ctx, idOf(t, s, n), -3)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestMergeRequestAutoMergeRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)

	set := newMR(t, n, "Auto")
	set.AutoMerge = &domain.AutoMerge{
		Mode: domain.MergeModeSquash, HeadID: oid('d'),
		EnabledBy:    domain.CIPusher{Kind: domain.CIPusherToken, TokenID: "tok1"},
		EnablerLabel: "ci-bot", EnabledAt: created,
	}
	created1, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, set.Repo), set)
	require.NoError(t, err)
	got, err := mrs.Get(ctx, idOf(t, s, n), created1.Number)
	require.NoError(t, err)
	require.NotNil(t, got.AutoMerge)
	assert.Equal(t, *set.AutoMerge, *got.AutoMerge)
	assert.False(t, got.AutoMerged)

	unset := newMR(t, n, "Merged by auto")
	unset.State = domain.MRStateMerged
	unset.AutoMerged = true
	created2, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, unset.Repo), unset)
	require.NoError(t, err)
	got, err = mrs.Get(ctx, idOf(t, s, n), created2.Number)
	require.NoError(t, err)
	assert.Nil(t, got.AutoMerge)
	assert.True(t, got.AutoMerged)
}

func TestMergeRequestListIsNewestFirstAndPerRepository(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	// "proj-2" shares the prefix "proj": its keys must not leak into proj's.
	sib := name(t, "proj-2")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: sib, CreatedAt: created, Visibility: domain.VisibilityPublic}))
	for range 12 { // beyond 10: numbers sort numerically, not as text
		_, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
		require.NoError(t, err)
	}
	_, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, sib), newMR(t, sib, "sibling"))
	require.NoError(t, err)

	list, err := mrs.List(ctx, idOf(t, s, n))
	require.NoError(t, err)
	require.Len(t, list, 12)
	for i, mr := range list {
		assert.Equal(t, int64(12-i), mr.Number)
		assert.Equal(t, n, mr.Repo)
	}
	_, err = mrs.List(ctx, domain.NewRepoID())
	require.ErrorIs(t, err, domain.ErrNotFound, "an ID no repository has")
}

func TestConcurrentCreateNeverSharesANumber(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	const workers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		numbers []int64
	)
	for range workers {
		wg.Go(func() {
			got, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
			if assert.NoError(t, err) {
				mu.Lock()
				numbers = append(numbers, got.Number)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	assert.ElementsMatch(t, []int64{1, 2, 3, 4, 5, 6, 7, 8}, numbers)
}

func TestMergeRequestUpdateNeedsTheVersionItWasReadAt(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	first, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
	require.NoError(t, err)

	a, err := mrs.Get(ctx, idOf(t, s, n), first.Number)
	require.NoError(t, err)
	b := a
	a.State = domain.MRStateClosed
	require.NoError(t, mrs.Update(ctx, s.CI().RepoIDForTest(t, a.Repo), a))

	b.State = domain.MRStateMerged
	assert.ErrorIs(t, mrs.Update(ctx, s.CI().RepoIDForTest(t, b.Repo), b), domain.ErrConflict, "b was read before a wrote")

	got, err := mrs.Get(ctx, idOf(t, s, n), first.Number)
	require.NoError(t, err)
	assert.Equal(t, domain.MRStateClosed, got.State)

	gone := got
	gone.Number = 99
	assert.ErrorIs(t, mrs.Update(ctx, s.CI().RepoIDForTest(t, gone.Repo), gone), domain.ErrNotFound)
	fresh := newMR(t, n, "never read")
	fresh.Number = first.Number
	assert.ErrorIs(t, mrs.Update(ctx, s.CI().RepoIDForTest(t, fresh.Repo), fresh), domain.ErrConflict, "an unread request has no version")
}

func newComment(t *testing.T, id int64, text string) domain.Comment {
	t.Helper()
	pt, err := domain.ParsePlainText(text)
	require.NoError(t, err)
	return domain.Comment{
		ID: id, Author: "root", Path: "a.txt", Line: 3, Side: domain.SideNew,
		CommitID: oid('d'), Text: pt, CreatedAt: created.Add(time.Duration(id) * time.Minute),
	}
}

func TestComments(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	first, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
	require.NoError(t, err)

	// Twelve comments: ids sort numerically too.
	for id := int64(1); id <= 12; id++ {
		mr, err := mrs.Get(ctx, idOf(t, s, n), first.Number)
		require.NoError(t, err)
		mr.CommentSeq = id
		c := newComment(t, id, "note")
		if id == 2 {
			c.Path, c.Line, c.Side = "", 0, domain.SideNone
		}
		require.NoError(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, c))
	}
	list, err := mrs.ListComments(ctx, idOf(t, s, n), first.Number)
	require.NoError(t, err)
	require.Len(t, list, 12)
	for i, c := range list {
		assert.Equal(t, int64(i+1), c.ID, "oldest first")
	}
	assert.True(t, list[1].IsGeneral())
	assert.Equal(t, domain.SideNone, list[1].Side)
	assert.Equal(t, domain.SideNew, list[0].Side)

	mr, err := mrs.Get(ctx, idOf(t, s, n), first.Number)
	require.NoError(t, err)
	assert.Equal(t, int64(12), mr.CommentSeq)

	c, err := mrs.GetComment(ctx, idOf(t, s, n), first.Number, 3)
	require.NoError(t, err)
	assert.NotZero(t, c.Version)
	assert.Equal(t, "note", c.Text.String())
	assert.Equal(t, oid('d'), c.CommitID)
	for _, id := range []int64{0, 13, -1} {
		_, err = mrs.GetComment(ctx, idOf(t, s, n), first.Number, id)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	}

	// Another merge request's comments are not listed.
	second, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t2"))
	require.NoError(t, err)
	list, err = mrs.ListComments(ctx, idOf(t, s, n), second.Number)
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestSaveCommentPreconditions(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	first, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
	require.NoError(t, err)
	mr, err := mrs.Get(ctx, idOf(t, s, n), first.Number)
	require.NoError(t, err)

	mr.CommentSeq = 1
	require.NoError(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, newComment(t, 1, "one")))

	// The same id again, from the same stale read: the request moved on.
	assert.ErrorIs(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, newComment(t, 1, "dup")), domain.ErrConflict)

	// A fresh read of the request but a new comment with an existing id.
	mr, err = mrs.Get(ctx, idOf(t, s, n), first.Number)
	require.NoError(t, err)
	assert.ErrorIs(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, newComment(t, 1, "dup")), domain.ErrConflict, "a new comment must not overwrite")

	// Resolving needs the comment version.
	c, err := mrs.GetComment(ctx, idOf(t, s, n), first.Number, 1)
	require.NoError(t, err)
	stale := c
	c.Resolved = true
	require.NoError(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, c))
	mr, err = mrs.Get(ctx, idOf(t, s, n), first.Number)
	require.NoError(t, err)
	stale.Resolved = false
	assert.ErrorIs(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, stale), domain.ErrConflict)

	// An unread request cannot be saved with.
	assert.ErrorIs(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, newMR(t, n, "x").Repo), newMR(t, n, "x"), newComment(t, 2, "n")), domain.ErrConflict)
}

func TestReadPosition(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	got, err := mrs.GetRead(ctx, idOf(t, s, n), 1)
	require.NoError(t, err)
	assert.True(t, got.IsZero())

	require.NoError(t, mrs.SetRead(ctx, n, s.CI().RepoIDForTest(t, n), 1, oid('a')))
	require.NoError(t, mrs.SetRead(ctx, n, s.CI().RepoIDForTest(t, n), 1, oid('b')))
	got, err = mrs.GetRead(ctx, idOf(t, s, n), 1)
	require.NoError(t, err)
	assert.Equal(t, oid('b'), got)
	got, err = mrs.GetRead(ctx, idOf(t, s, n), 2)
	require.NoError(t, err)
	assert.True(t, got.IsZero())
	assert.Error(t, mrs.SetRead(ctx, n, s.CI().RepoIDForTest(t, n), 1, domain.ObjectID{}))
}

// TestDeleteDropsTheMergeRequestsOfTheRepository: deleting a repository drops
// its merge requests, comments, read positions and number sequence, and only
// its own; a repository created again under the name starts at !1.
func TestDeleteDropsTheMergeRequestsOfTheRepository(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	sib := name(t, "proj-2")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: sib, CreatedAt: created, Visibility: domain.VisibilityPublic}))

	for _, repo := range []domain.RepoName{n, sib} {
		mr, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, repo), newMR(t, repo, "t"))
		require.NoError(t, err)
		mr.CommentSeq = 1
		require.NoError(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, newComment(t, 1, "note")))
		require.NoError(t, mrs.SetRead(ctx, repo, s.CI().RepoIDForTest(t, repo), mr.Number, oid('a')))
	}

	old := idOf(t, s, n)
	require.NoError(t, s.DeleteNamedForTest(ctx, n))

	// The ID of the deleted repository reads nothing: not found.
	_, err := mrs.List(ctx, old)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = mrs.ListComments(ctx, old, 1)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = mrs.GetRead(ctx, old, 1)
	require.ErrorIs(t, err, domain.ErrNotFound)

	list, err := mrs.List(ctx, idOf(t, s, sib))
	require.NoError(t, err)
	require.Len(t, list, 1, "a repository whose name starts like the deleted one keeps its requests")
	comments, err := mrs.ListComments(ctx, idOf(t, s, sib), 1)
	require.NoError(t, err)
	assert.Len(t, comments, 1)

	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, CreatedAt: created, Visibility: domain.VisibilityPrivate}))
	again, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "fresh"))
	require.NoError(t, err)
	assert.Equal(t, int64(1), again.Number)
}

// TestWritesAfterDeleteLeaveNothing: a comment or a read position written for
// a repository that was deleted meanwhile is refused, so that a repository
// created again under the name does not inherit it (GO-002).
func TestWritesAfterDeleteLeaveNothing(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	mr, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
	require.NoError(t, err)

	require.NoError(t, s.DeleteNamedForTest(ctx, n))

	mr.CommentSeq = 1
	assert.ErrorIs(t, mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, newComment(t, 1, "late")), domain.ErrNotFound)
	assert.ErrorIs(t, mrs.SetRead(ctx, n, s.CI().RepoIDForTest(t, n), mr.Number, oid('a')), domain.ErrNotFound)
	_, err = mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "late"))
	assert.ErrorIs(t, err, domain.ErrNotFound)

	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, CreatedAt: created, Visibility: domain.VisibilityPublic}))
	assertNoMergeRequestKeys(t, s, mrs, n)
}

func assertNoMergeRequestKeys(t *testing.T, s *kvstore.Store, mrs *kvstore.MergeRequests, n domain.RepoName) {
	t.Helper()
	ctx := context.Background()
	list, err := mrs.List(ctx, idOf(t, s, n))
	require.NoError(t, err)
	assert.Empty(t, list, "merge requests")
	comments, err := mrs.ListComments(ctx, idOf(t, s, n), 1)
	require.NoError(t, err)
	assert.Empty(t, comments, "comments")
	read, err := mrs.GetRead(ctx, idOf(t, s, n), 1)
	require.NoError(t, err)
	assert.True(t, read.IsZero(), "read position")
}

// TestDeleteRacingWithWrites: writes racing with Delete either land before it
// and are deleted, or are refused (not found after it, or a conflict when the
// retries run out under this contention); nothing is left for a repository
// created again under the name. Delete itself may report a conflict under the
// same contention and is then called again.
func TestDeleteRacingWithWrites(t *testing.T) {
	ctx := context.Background()
	for round := range 20 {
		s, mrs, n := repoWithMRs(t)
		mr, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
		require.NoError(t, err)

		var wg sync.WaitGroup
		for w := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 30 {
					if w%2 == 0 {
						err := mrs.SetRead(ctx, n, s.CI().RepoIDForTest(t, n), mr.Number, oid('a'))
						if err != nil {
							assert.True(t, errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrNotFound), "round %d: %v", round, err)
							return
						}
						continue
					}
					cur, err := mrs.Get(ctx, idOf(t, s, n), mr.Number)
					if err != nil {
						return
					}
					cur.CommentSeq = int64(w*1000 + i + 1)
					err = mrs.SaveComment(ctx, s.CI().RepoIDForTest(t, cur.Repo), cur, newComment(t, cur.CommentSeq, "note"))
					if err != nil && !assert.True(t, errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrNotFound), "round %d: %v", round, err) {
						return
					}
				}
			}()
		}
		// Delete gives up with a conflict when the writers keep rewriting the
		// repository key for deleteTries listings in a row; it is documented as
		// safe to call again, as a caller does.
		var delErr error
		for range 20 {
			if delErr = s.DeleteNamedForTest(ctx, n); !errors.Is(delErr, domain.ErrConflict) {
				break
			}
		}
		wg.Wait()
		require.NoError(t, delErr)

		require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, CreatedAt: created, Visibility: domain.VisibilityPublic}))
		assertNoMergeRequestKeys(t, s, mrs, n)
		again, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "fresh"))
		require.NoError(t, err)
		assert.Equal(t, int64(1), again.Number)
	}
}

func TestDeleteManyMergeRequests(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	for range 1100 {
		_, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
		require.NoError(t, err)
	}
	old := idOf(t, s, n)
	require.NoError(t, s.DeleteNamedForTest(ctx, n))
	_, err := mrs.List(ctx, old)
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Zero(t, s.CountKeysForTest(ctx, kvstore.ScopePrefixForTest("mr/", old)))
	_, err = s.Get(ctx, n)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestRepoSettings(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	n := name(t, "proj")

	// Created without settings: they are stored explicitly, with the defaults.
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, CreatedAt: created, Visibility: domain.VisibilityPrivate}))
	got, err := s.Get(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, domain.DefaultRepoSettings(), got.Settings)

	got.Settings = domain.RepoSettings{AllowedMergeModes: []domain.MergeMode{domain.MergeModeSquash}, Issues: domain.IssuesOwner}
	_, err = s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) { r.Settings = got.Settings; return true, nil })
	require.NoError(t, err)
	again, err := s.Get(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, got.Settings, again.Settings)

	got.Settings = domain.RepoSettings{AllowedMergeModes: []domain.MergeMode{"rebase"}}
	_, err = s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) { r.Settings = got.Settings; return true, nil })
	assert.ErrorIs(t, err, domain.ErrInvalid)
}

func TestRepoSettingsKeepAllowAutoMerge(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	n := name(t, "proj")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, CreatedAt: created, Visibility: domain.VisibilityPrivate}))
	got, err := s.Get(ctx, n)
	require.NoError(t, err)
	assert.False(t, got.Settings.AllowAutoMerge)

	settings := domain.DefaultRepoSettings()
	settings.AllowAutoMerge = true
	settings.CIAutoCancelDisabled = true
	_, err = s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) { r.Settings = settings; return true, nil })
	require.NoError(t, err)
	got, err = s.Get(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, settings, got.Settings)
}

// TestRepoWithoutStoredSettingsReadsTheDefaults: a repository stored before
// merge requests existed has no settings field.
func TestRepoWithoutStoredSettingsReadsTheDefaults(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))

	// Write a legacy value straight into the database.
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	legacy, err := proto.Marshal(&storagepb.Repo{Name: "legacy", Id: string(domain.NewRepoID()), Visibility: storagepb.Visibility_VISIBILITY_PUBLIC})
	require.NoError(t, err)
	var b kv.Batch
	b.Put([]byte("repo/legacy"), legacy)
	_, err = db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, db.Close(ctx))

	s = openStore(t, dir)
	got, err := s.Get(ctx, name(t, "legacy"))
	require.NoError(t, err)
	assert.Equal(t, domain.DefaultRepoSettings(), got.Settings)
	list, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, domain.DefaultRepoSettings(), list[0].Settings)
}

func TestSigningSeed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openStore(t, dir)
	calls := 0
	gen := func() ([]byte, error) {
		calls++
		return []byte(strings.Repeat(string(rune('a'+calls)), kvstore.SigningSeedLen)), nil
	}

	first, err := s.SigningSeed(ctx, gen, created)
	require.NoError(t, err)
	require.Len(t, first, kvstore.SigningSeedLen)
	second, err := s.SigningSeed(ctx, gen, created)
	require.NoError(t, err)
	assert.Equal(t, first, second, "generated once")
	assert.Equal(t, 1, calls)

	// It survives a restart.
	require.NoError(t, s.Close(ctx))
	s2 := openStore(t, dir)
	third, err := s2.SigningSeed(ctx, gen, created)
	require.NoError(t, err)
	assert.Equal(t, first, third)
	assert.Equal(t, 1, calls)
}

func TestSigningSeedConcurrentFirstStart(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		seeds [][]byte
		n     byte
	)
	for range 6 {
		wg.Go(func() {
			seed, err := s.SigningSeed(ctx, func() ([]byte, error) {
				mu.Lock()
				defer mu.Unlock()
				n++
				return []byte(strings.Repeat(string(rune('A'+n)), kvstore.SigningSeedLen)), nil
			}, created)
			if assert.NoError(t, err) {
				mu.Lock()
				seeds = append(seeds, seed)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	for _, seed := range seeds {
		assert.Equal(t, seeds[0], seed, "every caller gets the winner's seed")
	}
}

func TestSigningSeedRejectsBadGenerators(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	_, err := s.SigningSeed(ctx, func() ([]byte, error) { return []byte("short"), nil }, created)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "short")
	_, err = s.SigningSeed(ctx, func() ([]byte, error) { return nil, assert.AnError }, created)
	require.ErrorIs(t, err, assert.AnError)
}

func TestNoteFieldsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, store, name := repoWithMRs(t)
	mr, err := store.Create(ctx, s.CI().RepoIDForTest(t, name), newMR(t, name, "notes"))
	require.NoError(t, err)
	for id := int64(1); id <= 2; id++ {
		mr, err = store.Get(ctx, idOf(t, s, name), mr.Number)
		require.NoError(t, err)
		c := newComment(t, id, "note")
		if id == 2 {
			c.ReplyTo = 1
			c.StartLine = 1
			c.Verdict = domain.VerdictApprove
			c.EditedAt = created
			c.Deleted = true
		}
		mr.CommentSeq = id
		require.NoError(t, store.SaveComment(ctx, s.CI().RepoIDForTest(t, mr.Repo), mr, c))
		got, err := store.GetComment(ctx, idOf(t, s, name), mr.Number, id)
		require.NoError(t, err)
		c.Version = got.Version
		assert.Equal(t, c, got)
	}
}

// TestStoredOldDefaultModesGainMerge: settings written before merge commits
// (no merge_modes_v2) with exactly {fast-forward, squash} read with merge too;
// the same set written by this build is an explicit choice and stays.
func TestStoredOldDefaultModesGainMerge(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))

	put := func(db *kv.DB, repo string, modes ...storagepb.MergeMode) {
		id := domain.NewRepoID()
		val, err := proto.Marshal(&storagepb.Repo{Name: repo, Id: string(id), Visibility: storagepb.Visibility_VISIBILITY_PUBLIC,
			Settings: &storagepb.RepoSettings{AllowedMergeModes: modes}})
		require.NoError(t, err)
		var b kv.Batch
		b.Put([]byte("repo/"+repo), val)
		b.Put([]byte("repoid/"+id.Scope()), []byte(repo)) // its ID reservation, as Create writes it
		_, err = db.Apply(ctx, &b)
		require.NoError(t, err)
	}
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	put(db, "old", storagepb.MergeMode_MERGE_MODE_FAST_FORWARD, storagepb.MergeMode_MERGE_MODE_SQUASH)
	put(db, "single", storagepb.MergeMode_MERGE_MODE_SQUASH)
	require.NoError(t, db.Close(ctx))

	s = openStore(t, dir)
	old, err := s.Get(ctx, name(t, "old"))
	require.NoError(t, err)
	assert.Equal(t, domain.MergeModes(), old.Settings.AllowedMergeModes)
	single, err := s.Get(ctx, name(t, "single"))
	require.NoError(t, err)
	assert.Equal(t, []domain.MergeMode{domain.MergeModeSquash}, single.Settings.AllowedMergeModes)

	// An explicit {ff, squash} written now is kept.
	_, err = s.MutateNamedForTest(ctx, old.Name, func(r *domain.Repo) (bool, error) {
		r.Settings.AllowedMergeModes = []domain.MergeMode{domain.MergeModeFastForward, domain.MergeModeSquash}
		return true, nil
	})
	require.NoError(t, err)
	again, err := s.Get(ctx, name(t, "old"))
	require.NoError(t, err)
	assert.Equal(t, []domain.MergeMode{domain.MergeModeFastForward, domain.MergeModeSquash}, again.Settings.AllowedMergeModes)
}

func mergeability(mr domain.MergeRequest) domain.Mergeability {
	return domain.Mergeability{
		Repo: mr.Repo, Number: mr.Number, State: domain.MergeabilityConflict,
		TargetID: oid('a'), HeadID: oid('b'), Behind: 3, BehindCapped: true,
		ConflictPaths: []string{"a.txt", "b/c.txt"}, ConflictPathsTruncated: true, CheckedAt: created,
	}
}

func TestPutMergeabilityCAS(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	mr, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
	require.NoError(t, err)

	_, err = mrs.GetMergeability(ctx, idOf(t, s, n), mr.Number)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	m := mergeability(mr)
	require.NoError(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), m))
	assert.ErrorIs(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), m), domain.ErrConflict, "version 0 needs it absent")

	got, err := mrs.GetMergeability(ctx, idOf(t, s, n), mr.Number)
	require.NoError(t, err)
	assert.NotZero(t, got.Version)
	m.Version = got.Version
	assert.Equal(t, m, got)

	next := got
	next.State = domain.MergeabilityUpToDate
	require.NoError(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), next))
	assert.ErrorIs(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), next), domain.ErrConflict, "stale version")

	require.NoError(t, mrs.DeleteMergeability(ctx, n, s.CI().RepoIDForTest(t, n), mr.Number))
	require.NoError(t, mrs.DeleteMergeability(ctx, n, s.CI().RepoIDForTest(t, n), mr.Number), "absent is fine")
	_, err = mrs.GetMergeability(ctx, idOf(t, s, n), mr.Number)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	missing := mergeability(mr)
	missing.Number = 99
	assert.ErrorIs(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), missing), domain.ErrNotFound)

	checking := mergeability(mr)
	checking.State = domain.MergeabilityChecking
	assert.ErrorIs(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), checking), domain.ErrInvalid)
}

func TestMergeabilityRefusedAndDroppedWhenNotOpen(t *testing.T) {
	for _, state := range []domain.MRState{domain.MRStateMerged, domain.MRStateClosed} {
		ctx := context.Background()
		s, mrs, n := repoWithMRs(t)
		mr, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
		require.NoError(t, err)
		require.NoError(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), mergeability(mr)))

		cur, err := mrs.Get(ctx, idOf(t, s, n), mr.Number)
		require.NoError(t, err)
		cur.State = state
		require.NoError(t, mrs.Update(ctx, s.CI().RepoIDForTest(t, cur.Repo), cur))
		_, err = mrs.GetMergeability(ctx, idOf(t, s, n), mr.Number)
		assert.ErrorIs(t, err, domain.ErrNotFound, state)

		assert.ErrorIs(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), mergeability(mr)), domain.ErrNotFound, "a late worker never resurrects it: %s", state)
	}
}

func TestDeleteWipesMergeability(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	mr, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "t"))
	require.NoError(t, err)
	require.NoError(t, mrs.PutMergeability(ctx, s.CI().RepoIDForTest(t, n), mergeability(mr)))
	require.NoError(t, s.DeleteNamedForTest(ctx, n))
	_, err = mrs.GetMergeability(ctx, idOf(t, s, n), mr.Number)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// idOf is the ID of the repository that n names now, for the reads by ID; a
// name that names no repository gives an ID no repository has, so that the
// read is domain.ErrNotFound.
func idOf(t *testing.T, s *kvstore.Store, n domain.RepoName) domain.RepoID {
	t.Helper()
	r, err := s.Get(context.Background(), n)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.NewRepoID()
	}
	require.NoError(t, err)
	return r.ID
}
