// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// rekeyedPrefixes are the prefixes of the merge requests, issues and pending
// issues, which the re-key moves from the name to the ID.
var rekeyedPrefixes = []string{
	"mr/", "mrc/", "mrread/", "mropen/", "mrtarget/", "mrmerge/", "mrseq/", "mrref/",
	"is/", "isc/", "isopen/", "isev/", "mrev/", "isref/", "ispend/",
}

// seedSchema16Repo writes, by name as a schema 16 build does, a repository
// with an open merge request (1) and a closed one (2), sharing the sequence
// with an open issue (3) that the first one closes and a closed issue (4),
// plus comments, a read position, a mergeability, the link and its events,
// and a pending issue. The titles carry the name, to tell the repositories
// apart.
func seedSchema16Repo(t *testing.T, vals map[string][]byte, repo string, id domain.RepoID, pending domain.PendingIssueID) {
	t.Helper()
	at := timestamppb.New(created)
	num := func(n int64) string { return fmt.Sprintf("%010d", n) }
	vals["repo/"+repo] = mustProto(t, &storagepb.Repo{Name: repo, Id: string(id), Visibility: storagepb.Visibility_VISIBILITY_PUBLIC})
	vals["mrseq/"+repo] = mustProto(t, &storagepb.Sequence{Last: 4})
	for n, st := range map[int64]storagepb.MergeRequestState{
		1: storagepb.MergeRequestState_MERGE_REQUEST_STATE_OPEN,
		2: storagepb.MergeRequestState_MERGE_REQUEST_STATE_CLOSED,
	} {
		vals["mr/"+repo+"/"+num(n)] = mustProto(t, &storagepb.MergeRequest{
			Number: n, Title: repo + " mr", SourceBranch: "feat/a", TargetBranch: "main", State: st, Author: "a",
			CreatedAt: at, UpdatedAt: at, CommentSeq: 1,
		})
	}
	vals["mropen/"+repo+"/feat%2Fa/"+num(1)] = []byte{1}
	vals["mrtarget/"+repo+"/main/"+num(1)] = []byte{1}
	vals["mrc/"+repo+"/"+num(1)+"/"+num(1)] = mustProto(t, &storagepb.Comment{Id: 1, Author: "a", Text: repo + " note", CreatedAt: at})
	vals["mrread/"+repo+"/"+num(1)] = []byte(strings.Repeat("a", 40))
	vals["mrmerge/"+repo+"/"+num(1)] = mustProto(t, &storagepb.Mergeability{
		State: storagepb.MergeabilityState_MERGEABILITY_STATE_BEHIND, TargetId: strings.Repeat("b", 40),
		HeadId: strings.Repeat("c", 40), Behind: 2, CheckedAt: at,
	})
	for n, st := range map[int64]storagepb.IssueState{3: storagepb.IssueState_ISSUE_STATE_OPEN, 4: storagepb.IssueState_ISSUE_STATE_CLOSED} {
		vals["is/"+repo+"/"+num(n)] = mustProto(t, &storagepb.Issue{
			Number: n, Title: repo + " issue", Body: "b", State: st, Author: "a", CreatedAt: at, UpdatedAt: at, CommentSeq: 1,
		})
	}
	vals["isopen/"+repo+"/"+num(3)] = []byte{1}
	vals["isc/"+repo+"/"+num(3)+"/"+num(1)] = mustProto(t, &storagepb.IssueComment{Id: 1, Author: "a", Text: repo + " remark", CreatedAt: at})
	vals["isref/"+repo+"/"+num(3)+"/"+num(1)] = mustProto(t, &storagepb.IssueLink{Closes: true})
	vals["mrref/"+repo+"/"+num(1)] = mustProto(t, &storagepb.MergeRequestReferences{Issues: []int64{3}, Closes: []int64{3}})
	ev := mustProto(t, &storagepb.IssueEvent{
		Seq: 1, Kind: storagepb.IssueEventKind_ISSUE_EVENT_KIND_REFERENCED, MergeRequest: 1, Closes: true, Actor: repo, CreatedAt: at,
	})
	vals["isev/"+repo+"/"+num(3)+"/"+num(1)] = ev
	vals["mrev/"+repo+"/"+num(1)+"/"+num(3)+"/"+num(1)] = ev
	vals["ispend/"+repo+"/"+pending.String()] = mustProto(t, &storagepb.PendingIssue{
		Title: repo + " pending", Body: "b", Author: "a", CreatedAt: at, IpHash: bytes.Repeat([]byte{7}, domain.IPHashLen),
	})
}

// A schema 16 store, its merge requests, issues and pending issues by name,
// opens re-keyed: every key is under the ID, none is left under a name, the
// adapter reads everything back, the scans over every repository name each
// item after its repository, and the numbering goes on.
func TestRekeyMovesMergeRequestsAndIssues(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	names := []string{"proj", "proj-2"}
	ids := map[string]domain.RepoID{}
	pendings := map[string]domain.PendingIssueID{}
	vals := map[string][]byte{
		"meta/schema": mustProto(t, &storagepb.SchemaVersion{Version: 16}),
		"meta/mropen": {1},
	}
	for _, n := range names {
		ids[n] = domain.NewRepoID()
		pid, err := domain.NewPendingIssueID()
		require.NoError(t, err)
		pendings[n] = pid
		seedSchema16Repo(t, vals, n, ids[n], pid)
	}
	putRawMany(t, dir, vals)

	s := openStore(t, dir)
	mrs, is, links, ps := s.MergeRequests(), s.Issues(), s.IssueLinks(), s.PendingIssues()
	for _, n := range names {
		repo := name(t, n)
		mr, err := mrs.Get(ctx, idOf(t, s, repo), 1)
		require.NoError(t, err, n)
		assert.Equal(t, n+" mr", mr.Title.String())
		all, err := mrs.List(ctx, idOf(t, s, repo))
		require.NoError(t, err)
		assert.Len(t, all, 2)
		open, err := mrs.ListOpen(ctx, idOf(t, s, repo))
		require.NoError(t, err)
		require.Len(t, open, 1)
		assert.Equal(t, int64(1), open[0].Number)
		cnt, err := mrs.CountOpen(ctx, idOf(t, s, repo))
		require.NoError(t, err)
		assert.Equal(t, 1, cnt)
		src, _, err := mrs.OpenBySource(ctx, idOf(t, s, repo), []string{"feat/a"}, 10)
		require.NoError(t, err)
		assert.Equal(t, []int64{1}, src)
		dst, _, err := mrs.OpenByTarget(ctx, idOf(t, s, repo), []string{"main"}, 10)
		require.NoError(t, err)
		assert.Equal(t, []int64{1}, dst)
		comments, err := mrs.ListComments(ctx, idOf(t, s, repo), 1)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, n+" note", comments[0].Text.String())
		_, err = mrs.GetComment(ctx, idOf(t, s, repo), 1, 1)
		require.NoError(t, err)
		read, err := mrs.GetRead(ctx, idOf(t, s, repo), 1)
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("a", 40), read.String())
		mg, err := mrs.GetMergeability(ctx, idOf(t, s, repo), 1)
		require.NoError(t, err)
		assert.Equal(t, domain.MergeabilityBehind, mg.State)

		issue, err := is.Get(ctx, idOf(t, s, repo), 3)
		require.NoError(t, err)
		assert.Equal(t, n+" issue", issue.Title.String())
		page, err := is.List(ctx, idOf(t, s, repo), ports.ListIssuesParams{})
		require.NoError(t, err)
		assert.Len(t, page.Issues, 2)
		icnt, err := is.CountOpen(ctx, idOf(t, s, repo))
		require.NoError(t, err)
		assert.Equal(t, 1, icnt)
		icomments, err := is.ListComments(ctx, idOf(t, s, repo), 3)
		require.NoError(t, err)
		require.Len(t, icomments, 1)
		assert.Equal(t, n+" remark", icomments[0].Text.String())
		events, err := is.ListEvents(ctx, idOf(t, s, repo), 3)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, n, events[0].Actor)

		ofIssue, err := links.LinksOfIssue(ctx, idOf(t, s, repo), 3, 10)
		require.NoError(t, err)
		assert.Equal(t, []domain.IssueLink{{Issue: 3, MergeRequest: 1, Closes: true}}, ofIssue)
		ofMR, err := links.LinksOfMergeRequest(ctx, idOf(t, s, repo), 1)
		require.NoError(t, err)
		assert.Equal(t, []domain.IssueLink{{Issue: 3, MergeRequest: 1, Closes: true}}, ofMR)
		mrEvents, err := links.EventsOfMergeRequest(ctx, idOf(t, s, repo), 1)
		require.NoError(t, err)
		assert.Equal(t, events, mrEvents)

		p, err := ps.Get(ctx, idOf(t, s, repo), pendings[n])
		require.NoError(t, err)
		assert.Equal(t, n+" pending", p.Title.String())
		own, err := ps.List(ctx, idOf(t, s, repo), ports.ListPendingParams{})
		require.NoError(t, err)
		require.Len(t, own.Issues, 1)
		assert.Equal(t, repo, own.Issues[0].Repo)
	}

	// The scans over every repository name the repository of each item.
	openMRs, err := mrs.ListOpenAll(ctx)
	require.NoError(t, err)
	var got []string
	for _, mr := range openMRs {
		got = append(got, fmt.Sprintf("%s#%d %s", mr.Repo, mr.Number, mr.Title))
	}
	assert.ElementsMatch(t, []string{"proj#1 proj mr", "proj-2#1 proj-2 mr"}, got)
	openIssues, err := is.ListOpenAll(ctx)
	require.NoError(t, err)
	got = nil
	for _, i := range openIssues {
		got = append(got, fmt.Sprintf("%s#%d %s", i.Repo, i.Number, i.Title))
	}
	assert.ElementsMatch(t, []string{"proj#3 proj issue", "proj-2#3 proj-2 issue"}, got)
	allPending, err := ps.List(ctx, "", ports.ListPendingParams{})
	require.NoError(t, err)
	got = nil
	for _, p := range allPending.Issues {
		got = append(got, fmt.Sprintf("%s %s %s", p.Repo, p.ID, p.Title))
	}
	assert.Equal(t, []string{
		fmt.Sprintf("proj %s proj pending", pendings["proj"]),
		fmt.Sprintf("proj-2 %s proj-2 pending", pendings["proj-2"]),
	}, got, "sorted by time, then repository name")
	pcnt, err := ps.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, pcnt)

	// The sequence moved with the rest: the numbering goes on.
	next, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, name(t, "proj")), newMR(t, name(t, "proj"), "next"))
	require.NoError(t, err)
	assert.Equal(t, int64(5), next.Number)
	approved, err := ps.Approve(ctx, name(t, "proj-2"), s.CI().RepoIDForTest(t, name(t, "proj-2")), pendings["proj-2"], created)
	require.NoError(t, err)
	assert.Equal(t, int64(5), approved.Number)
	require.NoError(t, s.Close(ctx))

	assert.Equal(t, uint32(kvstore.SchemaVersion), readSchema(t, dir))
	assert.Equal(t, uint32(18), readSchema(t, dir))
	for _, prefix := range rekeyedPrefixes {
		keys := rawPrefix(t, dir, prefix)
		assert.NotEmpty(t, keys, prefix)
		for k := range keys {
			assert.True(t, strings.HasPrefix(k, prefix+"@"), "key %q is still under a name", k)
		}
		for _, n := range names {
			if prefix == "ispend/" && n == "proj-2" {
				continue // approved above
			}
			want := kvstore.ScopePrefixForTest(prefix, ids[n])
			if prefix == "mrseq/" {
				want = strings.TrimSuffix(want, "/")
			}
			assert.True(t, slices.ContainsFunc(keysOf(keys), func(k string) bool { return strings.HasPrefix(k, want) }),
				"no key of %s under %s", n, want)
		}
	}
}

func keysOf(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// The scans over every repository skip the keys of an ID that no repository
// has, instead of failing or naming them after another repository.
func TestScansSkipKeysOfAnUnknownID(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	_, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "kept"))
	require.NoError(t, err)
	issue, err := s.Issues().Create(ctx, s.CI().RepoIDForTest(t, n), newIssue(t, n, "kept"))
	require.NoError(t, err)
	require.NoError(t, s.PendingIssues().Put(ctx, s.CI().RepoIDForTest(t, n), newPending(t, n, "kept", "", created)))

	ghost := domain.NewRepoID()
	num := fmt.Sprintf("%010d", 1)
	mr := mustProto(t, &storagepb.MergeRequest{Number: 1, Title: "ghost", SourceBranch: "x", TargetBranch: "main", State: storagepb.MergeRequestState_MERGE_REQUEST_STATE_OPEN})
	pid, err := domain.NewPendingIssueID()
	require.NoError(t, err)
	for k, v := range map[string][]byte{
		kvstore.ScopePrefixForTest("mr/", ghost) + num:              mr,
		kvstore.ScopePrefixForTest("mropen/", ghost) + "x/" + num:   {1},
		kvstore.ScopePrefixForTest("is/", ghost) + num:              mustProto(t, &storagepb.Issue{Number: 1, Title: "ghost", State: storagepb.IssueState_ISSUE_STATE_OPEN}),
		kvstore.ScopePrefixForTest("isopen/", ghost) + num:          {1},
		kvstore.ScopePrefixForTest("ispend/", ghost) + pid.String(): mustProto(t, &storagepb.PendingIssue{Title: "ghost", IpHash: bytes.Repeat([]byte{7}, domain.IPHashLen)}),
	} {
		require.NoError(t, s.PutRawForTest(ctx, k, v))
	}

	open, err := mrs.ListOpenAll(ctx)
	require.NoError(t, err)
	require.Len(t, open, 1)
	assert.Equal(t, n, open[0].Repo)
	issues, err := s.Issues().ListOpenAll(ctx)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, issue.Number, issues[0].Number)
	pending, err := s.PendingIssues().List(ctx, "", ports.ListPendingParams{})
	require.NoError(t, err)
	require.Len(t, pending.Issues, 1)
	assert.Equal(t, n, pending.Issues[0].Repo)
}

// A repository deleted and created again under its name gets a new ID: it
// starts clean even if a key of the old one were left behind.
func TestRecreatedRepositoryDoesNotSeeTheOldID(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	_, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "old"))
	require.NoError(t, err)
	old := scoped(t, s, "mr/", n)
	mr := mustProto(t, &storagepb.MergeRequest{Number: 7, Title: "stray", SourceBranch: "x", TargetBranch: "main", State: storagepb.MergeRequestState_MERGE_REQUEST_STATE_OPEN})
	require.NoError(t, s.DeleteNamedForTest(ctx, n))
	require.NoError(t, s.PutRawForTest(ctx, old+fmt.Sprintf("%010d", 7), mr))

	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	all, err := mrs.List(ctx, idOf(t, s, n))
	require.NoError(t, err)
	assert.Empty(t, all)
	_, err = mrs.Get(ctx, idOf(t, s, n), 7)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}
