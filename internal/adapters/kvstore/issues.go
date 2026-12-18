// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Key layout of the issues, like that of the merge requests: by the scope of
// the repository (see repoScope). The numbers come from the sequence of the
// merge requests (mrseq/<scope>): an issue and a merge request never share one.
const (
	issueEventPrefix   = "isev/"   // isev/<scope>/<issue:010d>/<seq:010d>
	mrEventPrefix      = "mrev/"   // mrev/<scope>/<mr:010d>/<issue:010d>/<seq:010d>
	issuePrefix        = "is/"     // is/<scope>/<number:010d>
	issueCommentPrefix = "isc/"    // isc/<scope>/<number:010d>/<id:010d>
	issueOpenPrefix    = "isopen/" // isopen/<scope>/<number:010d>, written with the issue
)

// Issues is the ermite-kv backed ports.IssueStore. It shares the database of
// the Store it comes from.
type Issues struct {
	db    *kv.DB
	locks *numberLocks
}

var _ ports.IssueStore = (*Issues)(nil)

// Issues returns the issue store over the same database. It is valid until the
// Store is closed.
func (s *Store) Issues() *Issues { return &Issues{db: s.db, locks: s.locks} }

func issueRepoPrefix(sc repoScope) string { return sc.prefix(issuePrefix) }
func issueKey(sc repoScope, n int64) []byte {
	return []byte(issueRepoPrefix(sc) + fmt.Sprintf(numberFormat, n))
}
func issueCommentsPrefix(sc repoScope, n int64) string {
	return sc.prefix(issueCommentPrefix) + fmt.Sprintf(numberFormat, n) + "/"
}
func issueCommentKey(sc repoScope, n, id int64) []byte {
	return []byte(issueCommentsPrefix(sc, n) + fmt.Sprintf(numberFormat, id))
}
func issueOpenRepoPrefix(sc repoScope) string { return sc.prefix(issueOpenPrefix) }
func issueOpenKey(sc repoScope, n int64) []byte {
	return []byte(issueOpenRepoPrefix(sc) + fmt.Sprintf(numberFormat, n))
}

// indexOpenIssue adds to b the write that keeps the index of the open issues in
// step with the issue: the key is put when it is open, deleted otherwise
// (deleting a key that is not there is not an error).
func indexOpenIssue(b *kv.Batch, sc repoScope, issue domain.Issue) {
	if issue.IsOpen() {
		b.Put(issueOpenKey(sc, issue.Number), []byte{1})
		return
	}
	b.Delete(issueOpenKey(sc, issue.Number))
}

// Create takes the next number of the repository from mrseq/<scope>, the
// sequence of the merge requests, and stores the issue under it; see
// createNumbered. A missing repository, or one that no longer has the ID
// repoID, gives domain.ErrNotFound.
func (i *Issues) Create(ctx context.Context, repoID domain.RepoID, issue domain.Issue) (domain.Issue, error) {
	err := createNumbered(ctx, i.db, i.locks, issue.Repo, repoID, func(b *kv.Batch, sc repoScope, n int64) error {
		issue.Number = n
		val, err := encodeIssue(issue)
		if err != nil {
			return err
		}
		b.RequireAbsent(issueKey(sc, n))
		b.Put(issueKey(sc, n), val)
		indexOpenIssue(b, sc, issue)
		return nil
	})
	if err != nil {
		return domain.Issue{}, fmt.Errorf("create issue of %q: %w", issue.Repo, err)
	}
	return i.Get(ctx, issue.Repo, issue.Number)
}

// Get reads is/<scope>/<number>.
func (i *Issues) Get(ctx context.Context, repo domain.RepoName, number int64) (domain.Issue, error) {
	if number < 1 {
		return domain.Issue{}, domain.ErrNotFound
	}
	snap := i.db.Snapshot(ctx)
	sc, _, err := repoScopeOf(ctx, snap, repo)
	if err != nil {
		return domain.Issue{}, err
	}
	item, ok := snap.Get(ctx, issueKey(sc, number))
	if !ok {
		return domain.Issue{}, domain.ErrNotFound
	}
	return decodeIssue(repo, item)
}

// List returns a page of the issues of the repository, highest number first. The
// page token is the last number of the previous page.
func (i *Issues) List(ctx context.Context, repo domain.RepoName, params ports.ListIssuesParams) (ports.IssuePage, error) {
	before := int64(0) // 0: from the highest
	if params.PageToken != "" {
		n, err := strconv.ParseInt(params.PageToken, 10, 64)
		if err != nil || n < 1 {
			return ports.IssuePage{}, fmt.Errorf("%w: page token", domain.ErrInvalid)
		}
		before = n
	}
	snap := i.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return ports.IssuePage{}, err
	}
	// The keys sort by number: walk [first, cursor) ascending, keep the last
	// PageSize+1 matching records undecoded (the extra one tells whether
	// another page follows), then decode only those.
	start := []byte(issueRepoPrefix(sc))
	end := append(slices.Clone(start[:len(start)-1]), '/'+1) // the prefix ends in '/'
	if before > 0 {
		end = issueKey(sc, before)
	}
	keep := params.PageSize + 1
	var window []kv.Item
	for _, item := range snap.Range(ctx, start, end) {
		if params.State != "" {
			var pb storagepb.Issue
			if err := proto.Unmarshal(item.Value, &pb); err != nil {
				return ports.IssuePage{}, fmt.Errorf("decode issue: %w", err)
			}
			st, err := decodeIssueState(pb.GetState())
			if err != nil {
				return ports.IssuePage{}, fmt.Errorf("decode issue of %q: %w", repo, err)
			}
			if st != params.State {
				continue
			}
		}
		window = append(window, item)
		if params.PageSize > 0 && len(window) >= 2*keep {
			window = append(window[:0], window[len(window)-keep:]...)
		}
	}
	if params.PageSize > 0 && len(window) > keep {
		window = window[len(window)-keep:]
	}
	all := make([]domain.Issue, 0, len(window))
	for _, item := range slices.Backward(window) {
		issue, err := decodeIssue(repo, item)
		if err != nil {
			return ports.IssuePage{}, err
		}
		all = append(all, issue)
	}
	var page ports.IssuePage
	if params.PageSize > 0 && len(all) > params.PageSize {
		all = all[:params.PageSize]
		page.NextPageToken = strconv.FormatInt(all[len(all)-1].Number, 10)
	}
	page.Issues = all
	return page, nil
}

// CountOpen counts index keys without decoding issues.
func (i *Issues) CountOpen(ctx context.Context, repo domain.RepoName) (int, error) {
	snap := i.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return 0, err
	}
	n := 0
	for range snap.Prefix(ctx, []byte(issueOpenRepoPrefix(sc))) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n++
	}
	return n, ctx.Err()
}

// ListOpenAll returns the open issues of every repository through the isopen/
// index: the issues it names are read, no other. The repository of an index
// key is named through the repo/ records of the same snapshot; a key of an ID
// that no repository has is skipped.
//
//hexcheck:ignore suspicious-business-logic-in-adapter reads the open issues of all repositories through their index: a storage concern, no policy
func (i *Issues) ListOpenAll(ctx context.Context) ([]domain.Issue, error) {
	snap := i.db.Snapshot(ctx)
	names, bad, err := repoNamesByScope(ctx, snap, issueOpenPrefix)
	if err != nil {
		return nil, err
	}
	warnBadRepoRecords(ctx, "open issues of every repository", bad)
	var out []domain.Issue
	for key := range snap.Prefix(ctx, []byte(issueOpenPrefix)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sc, num, ok := cutScope(key, issueOpenPrefix)
		if !ok {
			return nil, fmt.Errorf("index key %q", key)
		}
		repo, ok := names[sc]
		if !ok {
			continue // no repository has that ID
		}
		n, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("index key %q: %w", key, err)
		}
		item, ok := snap.Get(ctx, issueKey(sc, n))
		if !ok {
			continue // a stale index entry
		}
		issue, err := decodeIssue(repo, item)
		if err != nil {
			return nil, err
		}
		if issue.IsOpen() {
			out = append(out, issue)
		}
	}
	return out, nil
}

// Update replaces the issue with a version precondition and moves its index key
// in the same batch. The repository must still have the ID repoID (see
// guardRepoIDScope), so that a concurrent delete of the repository leaves no
// index key behind and a repository created again under the name is not
// written to.
func (i *Issues) Update(ctx context.Context, repoID domain.RepoID, issue domain.Issue, events ...domain.IssueEvent) error {
	val, err := encodeIssue(issue)
	if err != nil {
		return err
	}
	if issue.Version == 0 {
		if _, err := i.Get(ctx, issue.Repo, issue.Number); err != nil {
			return err
		}
		return fmt.Errorf("update issue %d of %q: read it first: %w", issue.Number, issue.Repo, domain.ErrConflict)
	}
	var b kv.Batch
	sc, err := guardRepoIDScope(ctx, i.db, &b, issue.Repo, repoID)
	if err != nil {
		return err
	}
	key := issueKey(sc, issue.Number)
	if _, ok := i.db.Get(ctx, key); !ok {
		return domain.ErrNotFound
	}
	b.RequireVersion(key, issue.Version)
	b.Put(key, val)
	indexOpenIssue(&b, sc, issue)
	if err := prepareIssueEvents(ctx, i.db, &b, sc, issue.Number, events); err != nil {
		return err
	}
	if _, err := i.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			return domain.ErrConflict
		}
		return fmt.Errorf("update issue %d of %q: %w", issue.Number, issue.Repo, err)
	}
	return nil
}

// ListComments returns the comments of the issue, oldest first.
func (i *Issues) ListComments(ctx context.Context, repo domain.RepoName, number int64) ([]domain.IssueComment, error) {
	snap := i.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return nil, err
	}
	var out []domain.IssueComment
	for key, item := range snap.Prefix(ctx, []byte(issueCommentsPrefix(sc, number))) {
		c, err := decodeIssueComment(item)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// SaveComment writes the comment and the issue in one batch, each with its
// version precondition (absent for a new comment), and requires the repository
// to still have the ID repoID (see guardRepoIDScope): domain.ErrNotFound
// otherwise.
func (i *Issues) SaveComment(ctx context.Context, repoID domain.RepoID, issue domain.Issue, c domain.IssueComment) error {
	issueVal, err := encodeIssue(issue)
	if err != nil {
		return err
	}
	cVal, err := encodeIssueComment(c)
	if err != nil {
		return err
	}
	if issue.Version == 0 {
		return fmt.Errorf("save comment on %d of %q: read the issue first: %w", issue.Number, issue.Repo, domain.ErrConflict)
	}
	var b kv.Batch
	sc, err := guardRepoIDScope(ctx, i.db, &b, issue.Repo, repoID)
	if err != nil {
		return err
	}
	b.RequireVersion(issueKey(sc, issue.Number), issue.Version)
	b.Put(issueKey(sc, issue.Number), issueVal)
	indexOpenIssue(&b, sc, issue)
	ckey := issueCommentKey(sc, issue.Number, c.ID)
	if c.Version == 0 {
		b.RequireAbsent(ckey)
	} else {
		b.RequireVersion(ckey, c.Version)
	}
	b.Put(ckey, cVal)
	if _, err := i.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			return domain.ErrConflict
		}
		return fmt.Errorf("save comment on %d of %q: %w", issue.Number, issue.Repo, err)
	}
	return nil
}

func encodeIssue(issue domain.Issue) ([]byte, error) {
	if issue.Repo.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	if !utf8.ValidString(issue.Author) {
		return nil, errors.New("issue author is not valid UTF-8")
	}
	state, err := encodeIssueState(issue.State)
	if err != nil {
		return nil, err
	}
	return mustMarshal(&storagepb.Issue{
		Number:               issue.Number,
		Title:                issue.Title.String(),
		Body:                 issue.Body.String(),
		State:                state,
		Author:               issue.Author,
		CreatedAt:            encodeTime(issue.CreatedAt),
		UpdatedAt:            encodeTime(issue.UpdatedAt),
		CommentSeq:           issue.CommentSeq,
		External:             issue.External,
		ClosedByMergeRequest: issue.ClosedByMergeRequest,
	}), nil
}

func decodeIssue(repo domain.RepoName, item kv.Item) (domain.Issue, error) {
	var pb storagepb.Issue
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.Issue{}, fmt.Errorf("decode issue: %w", err)
	}
	fail := func(err error) (domain.Issue, error) {
		return domain.Issue{}, fmt.Errorf("decode issue %d of %q: %w", pb.GetNumber(), repo, err)
	}
	title, err := domain.ParseIssueTitle(pb.GetTitle())
	if err != nil {
		return fail(err)
	}
	body, err := domain.ParseIssueBody(pb.GetBody())
	if err != nil {
		return fail(err)
	}
	state, err := decodeIssueState(pb.GetState())
	if err != nil {
		return fail(err)
	}
	return domain.Issue{
		Repo: repo, Number: pb.GetNumber(), Title: title, Body: body, State: state,
		Author:    pb.GetAuthor(),
		CreatedAt: decodeTime(pb.GetCreatedAt()), UpdatedAt: decodeTime(pb.GetUpdatedAt()),
		CommentSeq:           pb.GetCommentSeq(),
		External:             pb.GetExternal(),
		ClosedByMergeRequest: pb.GetClosedByMergeRequest(),
		Version:              item.Version,
	}, nil
}

func encodeIssueComment(c domain.IssueComment) ([]byte, error) {
	if !utf8.ValidString(c.Author) {
		return nil, errors.New("issue comment author is not valid UTF-8")
	}
	return mustMarshal(&storagepb.IssueComment{
		Id:        c.ID,
		Author:    c.Author,
		Text:      c.Text.String(),
		CreatedAt: encodeTime(c.CreatedAt),
	}), nil
}

func decodeIssueComment(item kv.Item) (domain.IssueComment, error) {
	var pb storagepb.IssueComment
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.IssueComment{}, fmt.Errorf("decode issue comment: %w", err)
	}
	text, err := domain.ParseIssueBody(pb.GetText())
	if err != nil {
		return domain.IssueComment{}, fmt.Errorf("decode issue comment %d: %w", pb.GetId(), err)
	}
	return domain.IssueComment{
		ID: pb.GetId(), Author: pb.GetAuthor(), Text: text,
		CreatedAt: decodeTime(pb.GetCreatedAt()), Version: item.Version,
	}, nil
}

func encodeIssueState(s domain.IssueState) (storagepb.IssueState, error) {
	switch s {
	case domain.IssueStateOpen:
		return storagepb.IssueState_ISSUE_STATE_OPEN, nil
	case domain.IssueStateResolved:
		return storagepb.IssueState_ISSUE_STATE_RESOLVED, nil
	case domain.IssueStateClosed:
		return storagepb.IssueState_ISSUE_STATE_CLOSED, nil
	}
	return 0, fmt.Errorf("%w: issue state %q", domain.ErrInvalid, s)
}

func decodeIssueState(s storagepb.IssueState) (domain.IssueState, error) {
	switch s {
	case storagepb.IssueState_ISSUE_STATE_OPEN:
		return domain.IssueStateOpen, nil
	case storagepb.IssueState_ISSUE_STATE_RESOLVED:
		return domain.IssueStateResolved, nil
	case storagepb.IssueState_ISSUE_STATE_CLOSED:
		return domain.IssueStateClosed, nil
	case storagepb.IssueState_ISSUE_STATE_PENDING:
		return "", errors.New("stored issue is pending: a numbered issue is open or closed")
	}
	return "", fmt.Errorf("unknown issue state %d", s)
}

func encodeIssuesMode(m domain.IssuesMode) (storagepb.IssuesMode, error) {
	switch m {
	case "":
		return storagepb.IssuesMode_ISSUES_MODE_UNSPECIFIED, nil
	case domain.IssuesOff:
		return storagepb.IssuesMode_ISSUES_MODE_OFF, nil
	case domain.IssuesOwner:
		return storagepb.IssuesMode_ISSUES_MODE_OWNER, nil
	case domain.IssuesPublic:
		return storagepb.IssuesMode_ISSUES_MODE_PUBLIC, nil
	}
	return 0, fmt.Errorf("%w: issues mode %q in the settings", domain.ErrInvalid, m)
}

// decodeIssuesMode reads an unspecified or unknown mode as off: the safe side.
func decodeIssuesMode(m storagepb.IssuesMode) domain.IssuesMode {
	switch m {
	case storagepb.IssuesMode_ISSUES_MODE_OWNER:
		return domain.IssuesOwner
	case storagepb.IssuesMode_ISSUES_MODE_PUBLIC:
		return domain.IssuesPublic
	}
	return domain.IssuesOff
}

// MaxIssueEvents caps the append-only history of each issue. Further events
// are silently dropped without preventing the associated write.
const MaxIssueEvents = 500

// ListEvents returns the append-only issue history in sequence order.
func (i *Issues) ListEvents(ctx context.Context, repo domain.RepoName, number int64) ([]domain.IssueEvent, error) {
	snap := i.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return nil, err
	}
	var out []domain.IssueEvent
	for _, item := range snap.Prefix(ctx, []byte(issueEventsPrefix(sc, number))) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ev, err := decodeIssueEvent(item.Value, number)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
		if len(out) == MaxIssueEvents {
			break
		}
	}
	return out, ctx.Err()
}

func issueEventsPrefix(sc repoScope, issue int64) string {
	return sc.prefix(issueEventPrefix) + fmt.Sprintf(numberFormat, issue) + "/"
}

// prepareIssueEvents allocates dense per-issue sequences. RequireAbsent makes
// concurrent appenders conflict; callers retry the entire associated write.
// Scan once for a group so multiple events in one batch get distinct sequences.
func prepareIssueEvents(ctx context.Context, db *kv.DB, b *kv.Batch, sc repoScope, issue int64, events []domain.IssueEvent) error {
	if len(events) == 0 {
		return nil
	}
	prefix := issueEventsPrefix(sc, issue)
	var seq int64
	count := 0
	for key := range db.Snapshot(ctx).Prefix(ctx, []byte(prefix)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := strconv.ParseInt(strings.TrimPrefix(string(key), prefix), 10, 64)
		if err != nil {
			return fmt.Errorf("decode issue event key: %w", err)
		}
		seq = max(seq, n)
		count++
	}
	for _, ev := range events {
		if count >= MaxIssueEvents {
			break
		}
		seq++
		ev.ID = seq
		val, err := encodeIssueEvent(ev)
		if err != nil {
			return err
		}
		key := []byte(prefix + fmt.Sprintf(numberFormat, seq))
		b.RequireAbsent(key)
		b.Put(key, val)
		if ev.MergeRequest != 0 {
			b.Put([]byte(mrEventsPrefix(sc, ev.MergeRequest)+fmt.Sprintf(numberFormat, issue)+"/"+fmt.Sprintf(numberFormat, seq)), val)
		}
		count++
	}
	return ctx.Err()
}

func mrEventsPrefix(sc repoScope, mr int64) string {
	return sc.prefix(mrEventPrefix) + fmt.Sprintf(numberFormat, mr) + "/"
}

func encodeIssueEvent(ev domain.IssueEvent) ([]byte, error) {
	var kind storagepb.IssueEventKind
	switch ev.Kind {
	case domain.IssueEventReferenced:
		kind = storagepb.IssueEventKind_ISSUE_EVENT_KIND_REFERENCED
	case domain.IssueEventClosed:
		kind = storagepb.IssueEventKind_ISSUE_EVENT_KIND_CLOSED
	case domain.IssueEventReopened:
		kind = storagepb.IssueEventKind_ISSUE_EVENT_KIND_REOPENED
	case domain.IssueEventEdited:
		kind = storagepb.IssueEventKind_ISSUE_EVENT_KIND_EDITED
	case domain.IssueEventResolved:
		kind = storagepb.IssueEventKind_ISSUE_EVENT_KIND_RESOLVED
	default:
		return nil, fmt.Errorf("%w: issue event kind %q", domain.ErrInvalid, ev.Kind)
	}
	if !utf8.ValidString(ev.Actor) {
		return nil, errors.New("issue event actor is not valid UTF-8")
	}
	return mustMarshal(&storagepb.IssueEvent{Seq: ev.ID, Kind: kind, ChangedFields: ev.ChangedFields, MergeRequest: ev.MergeRequest, Closes: ev.Closes, Actor: ev.Actor, CreatedAt: encodeTime(ev.CreatedAt)}), nil
}

func decodeIssueEvent(val []byte, issue int64) (domain.IssueEvent, error) {
	var pb storagepb.IssueEvent
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.IssueEvent{}, fmt.Errorf("decode issue event: %w", err)
	}
	var kind domain.IssueEventKind
	switch pb.GetKind() {
	case storagepb.IssueEventKind_ISSUE_EVENT_KIND_REFERENCED:
		kind = domain.IssueEventReferenced
	case storagepb.IssueEventKind_ISSUE_EVENT_KIND_CLOSED:
		kind = domain.IssueEventClosed
	case storagepb.IssueEventKind_ISSUE_EVENT_KIND_REOPENED:
		kind = domain.IssueEventReopened
	case storagepb.IssueEventKind_ISSUE_EVENT_KIND_EDITED:
		kind = domain.IssueEventEdited
	case storagepb.IssueEventKind_ISSUE_EVENT_KIND_RESOLVED:
		kind = domain.IssueEventResolved
	default:
		return domain.IssueEvent{}, fmt.Errorf("unknown issue event kind %d", pb.GetKind())
	}
	return domain.IssueEvent{ID: pb.GetSeq(), ChangedFields: pb.GetChangedFields(), Issue: issue, Kind: kind, MergeRequest: pb.GetMergeRequest(), Closes: pb.GetCloses(), Actor: pb.GetActor(), CreatedAt: decodeTime(pb.GetCreatedAt())}, nil
}
