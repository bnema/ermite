// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	kv "bnema.dev/ermite-kv"
	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"google.golang.org/protobuf/proto"
)

const issueRefPrefix = "isref/" // isref/<scope>/<issue:010d>/<mr:010d>
const mrRefPrefix = "mrref/"    // mrref/<scope>/<mr:010d>

// IssueLinks stores the derived issue-to-merge-request index.
type IssueLinks struct{ db *kv.DB }

var _ ports.IssueLinkStore = (*IssueLinks)(nil)

// IssueLinks returns a link store sharing this Store's database and lifetime.
func (s *Store) IssueLinks() *IssueLinks { return &IssueLinks{db: s.db} }

func mrRefKey(sc repoScope, mr int64) []byte {
	return []byte(sc.prefix(mrRefPrefix) + fmt.Sprintf(numberFormat, mr))
}
func issueRefKeys(sc repoScope, issue int64) string {
	return sc.prefix(issueRefPrefix) + fmt.Sprintf(numberFormat, issue) + "/"
}
func issueRefKey(sc repoScope, issue, mr int64) []byte {
	return []byte(issueRefKeys(sc, issue) + fmt.Sprintf(numberFormat, mr))
}

// ReplaceLinks atomically replaces both directions of the index.
func (l *IssueLinks) ReplaceLinks(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, mr int64, issues, closes []int64, ref ports.ReferenceEvent) (added, removed []domain.IssueLink, err error) {
	// The repository is read once, from the snapshot the references are
	// read from: its scope names the keys and its version guards the batch
	// (see guardRepoScope), so a repository that no longer has the ID repoID
	// is not written to. A missing one is reported after the arguments.
	snap := l.db.Snapshot(ctx)
	sc, repoItem, repoErr := pinnedScopeOf(ctx, snap, repo, repoID)
	if repoErr != nil && !errors.Is(repoErr, domain.ErrNotFound) {
		return nil, nil, repoErr
	}
	key := mrRefKey(sc, mr)
	var item kv.Item
	exists := false
	if repoErr == nil {
		item, exists = snap.Get(ctx, key)
	}
	var old storagepb.MergeRequestReferences
	if exists {
		if err := proto.Unmarshal(item.Value, &old); err != nil {
			return nil, nil, fmt.Errorf("decode MR references: %w", err)
		}
	}
	issues, closes, err = normalizeLinks(issues, closes)
	if err != nil {
		return nil, nil, err
	}
	issueSet, closeSet := toSet(issues), toSet(closes)
	oldIssues, oldCloses := toSet(old.GetIssues()), toSet(old.GetCloses())
	if repoErr != nil {
		return nil, nil, repoErr
	}
	var b kv.Batch
	guardRepoItem(&b, repo, sc, repoItem)
	if exists {
		b.RequireVersion(key, item.Version)
	} else {
		b.RequireAbsent(key)
	}
	for _, n := range old.GetIssues() {
		_, wasClosing := oldCloses[n]
		if _, ok := issueSet[n]; !ok {
			b.Delete(issueRefKey(sc, n, mr))
			removed = append(removed, domain.IssueLink{Issue: n, MergeRequest: mr, Closes: wasClosing})
		} else if _, still := closeSet[n]; wasClosing && !still {
			removed = append(removed, domain.IssueLink{Issue: n, MergeRequest: mr, Closes: true})
		}
	}
	for _, n := range issues {
		_, closing := closeSet[n]
		b.Put(issueRefKey(sc, n, mr), mustMarshal(&storagepb.IssueLink{Closes: closing}))
		_, was := oldIssues[n]
		_, wasClosing := oldCloses[n]
		if !was || closing && !wasClosing {
			added = append(added, domain.IssueLink{Issue: n, MergeRequest: mr, Closes: closing})
		}
	}
	for _, link := range added {
		if err := prepareIssueEvents(ctx, l.db, &b, sc, link.Issue, []domain.IssueEvent{{Kind: domain.IssueEventReferenced, MergeRequest: mr, Closes: link.Closes, Actor: ref.Actor, CreatedAt: ref.At}}); err != nil {
			return nil, nil, err
		}
	}
	b.Put(key, mustMarshal(&storagepb.MergeRequestReferences{Issues: issues, Closes: closes}))
	if _, err := l.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			return nil, nil, domain.ErrConflict
		}
		return nil, nil, fmt.Errorf("replace issue links: %w", err)
	}
	return added, removed, nil
}

// normalizeLinks sorts and dedups the issues and the closes of ReplaceLinks:
// domain.ErrInvalid for a number below 1, or a close that is not an issue.
func normalizeLinks(issues, closes []int64) (sortedIssues, sortedCloses []int64, err error) {
	issues = slices.Compact(slices.Sorted(slices.Values(issues)))
	closes = slices.Compact(slices.Sorted(slices.Values(closes)))
	for _, n := range issues {
		if n < 1 {
			return nil, nil, domain.ErrInvalid
		}
	}
	for _, n := range closes {
		if _, ok := slices.BinarySearch(issues, n); !ok {
			return nil, nil, domain.ErrInvalid
		}
	}
	return issues, closes, nil
}

// pinnedScopeOf is repoScopeOf for a write authorized on the repository of ID
// id: domain.ErrNotFound when the name names another repository (deleted and
// created again), or one being deleted.
func pinnedScopeOf(ctx context.Context, snap *kv.Snapshot, repo domain.RepoName, id domain.RepoID) (repoScope, kv.Item, error) {
	sc, item, err := repoScopeOf(ctx, snap, repo)
	if err != nil {
		return sc, item, err
	}
	if id == "" || sc.id() != id || repoFenced(ctx, snap, sc) {
		return sc, item, domain.ErrNotFound
	}
	return sc, item, nil
}

// LinksOfIssue returns links ordered by merge request number.
func (l *IssueLinks) LinksOfIssue(ctx context.Context, repo domain.RepoName, issue int64, limit int) ([]domain.IssueLink, error) {
	snap := l.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return nil, err
	}
	var result []domain.IssueLink
	prefix := issueRefKeys(sc, issue)
	for key, item := range snap.Prefix(ctx, []byte(prefix)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mr, err := strconv.ParseInt(strings.TrimPrefix(string(key), prefix), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("decode issue link key: %w", err)
		}
		var pb storagepb.IssueLink
		if err := proto.Unmarshal(item.Value, &pb); err != nil {
			return nil, fmt.Errorf("decode issue link: %w", err)
		}
		result = append(result, domain.IssueLink{Issue: issue, MergeRequest: mr, Closes: pb.GetCloses()})
		if limit > 0 && len(result) >= limit {
			break
		}
	}
	return result, nil
}

// LinksOfMergeRequest returns the links recorded by its last rebuild.
func (l *IssueLinks) LinksOfMergeRequest(ctx context.Context, repo domain.RepoName, mr int64) ([]domain.IssueLink, error) {
	snap := l.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return nil, err
	}
	item, ok := snap.Get(ctx, mrRefKey(sc, mr))
	if !ok {
		return nil, nil
	}
	var pb storagepb.MergeRequestReferences
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return nil, fmt.Errorf("decode MR references: %w", err)
	}
	var result []domain.IssueLink
	for _, n := range pb.GetIssues() {
		result = append(result, domain.IssueLink{Issue: n, MergeRequest: mr, Closes: slices.Contains(pb.GetCloses(), n)})
	}
	return result, nil
}

func toSet(numbers []int64) map[int64]struct{} {
	set := make(map[int64]struct{}, len(numbers))
	for _, n := range numbers {
		set[n] = struct{}{}
	}
	return set
}

// EventsOfMergeRequest returns history, including references no longer linked,
// ordered by time, then issue and sequence, capped at MaxIssueEvents.
func (l *IssueLinks) EventsOfMergeRequest(ctx context.Context, repo domain.RepoName, mr int64) ([]domain.IssueEvent, error) {
	snap := l.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return nil, err
	}
	out := make(issueEventMaxHeap, 0, MaxIssueEvents)
	prefix := mrEventsPrefix(sc, mr)
	for key, item := range snap.Prefix(ctx, []byte(prefix)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		num, _, ok := strings.Cut(strings.TrimPrefix(string(key), prefix), "/")
		if !ok {
			return nil, fmt.Errorf("invalid MR event key %q", key)
		}
		issue, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("decode MR event key: %w", err)
		}
		ev, err := decodeIssueEvent(item.Value, issue)
		if err != nil {
			return nil, err
		}
		if len(out) < MaxIssueEvents {
			heap.Push(&out, ev)
		} else if domain.CompareIssueEvents(ev, out[0]) < 0 {
			out[0] = ev
			heap.Fix(&out, 0)
		}
	}
	slices.SortFunc(out, domain.CompareIssueEvents)
	return out, ctx.Err()
}

// issueEventMaxHeap keeps the latest retained event at the root.
type issueEventMaxHeap []domain.IssueEvent

func (h issueEventMaxHeap) Len() int           { return len(h) }
func (h issueEventMaxHeap) Less(i, j int) bool { return domain.CompareIssueEvents(h[i], h[j]) > 0 }
func (h issueEventMaxHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *issueEventMaxHeap) Push(x any)        { *h = append(*h, x.(domain.IssueEvent)) }
func (h *issueEventMaxHeap) Pop() any {
	old := *h
	n := len(old) - 1
	x := old[n]
	old[n] = domain.IssueEvent{}
	*h = old[:n]
	return x
}
