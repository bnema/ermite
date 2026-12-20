// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Key layout of the public issue form.
const (
	pendingPrefix = "ispend/" // ispend/<scope>/<id>
	banPrefix     = "isban/"  // isban/<hex of the hash>
	issueKeyKey   = "meta/issuekey"
	issueKeyLen   = 32
)

// PendingIssues is the ermite-kv backed ports.PendingIssueStore. It shares the
// database of the Store it comes from.
type PendingIssues struct {
	db    *kv.DB
	locks *numberLocks
}

var _ ports.PendingIssueStore = (*PendingIssues)(nil)

// PendingIssues returns the pending issue store over the same database. It is
// valid until the Store is closed.
func (s *Store) PendingIssues() *PendingIssues { return &PendingIssues{db: s.db, locks: s.locks} }

func pendingRepoPrefix(sc repoScope) string { return sc.prefix(pendingPrefix) }
func pendingKey(sc repoScope, id domain.PendingIssueID) []byte {
	return []byte(pendingRepoPrefix(sc) + id.String())
}

// Put stores the pending issue under a new key. The repository must still
// have the ID repoID (see guardRepoIDScope): domain.ErrNotFound otherwise.
func (s *PendingIssues) Put(ctx context.Context, repoID domain.RepoID, p domain.PendingIssue) error {
	val, err := encodePending(p)
	if err != nil {
		return err
	}
	var b kv.Batch
	sc, err := guardRepoIDScope(ctx, s.db, &b, p.Repo, repoID)
	if err != nil {
		return err
	}
	b.RequireAbsent(pendingKey(sc, p.ID))
	b.Put(pendingKey(sc, p.ID), val)
	if _, err := s.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			return domain.ErrConflict
		}
		return fmt.Errorf("store pending issue of %q: %w", p.Repo, err)
	}
	return nil
}

// Get reads ispend/<scope>/<id>.
func (s *PendingIssues) Get(ctx context.Context, repoID domain.RepoID, id domain.PendingIssueID) (domain.PendingIssue, error) {
	snap := s.db.Snapshot(ctx)
	sc, repo, err := scopeByID(ctx, snap, repoID)
	if err != nil {
		return domain.PendingIssue{}, err
	}
	item, ok := snap.Get(ctx, pendingKey(sc, id))
	if !ok {
		return domain.PendingIssue{}, domain.ErrNotFound
	}
	return decodePending(repo, id, item)
}

// List reads the pending issues of the repository of ID repoID, or of all
// when it is empty, sorted by
// creation time then repository then id. There are at most
// domain.MaxPendingIssues of them (a little more under a race), so they are
// read and sorted. The page token is the position of the last item returned.
// The repository of a key is named through the repo/ records of the same
// snapshot; a key of an ID that no repository has is skipped.
func (s *PendingIssues) List(ctx context.Context, repoID domain.RepoID, page ports.ListPendingParams) (ports.PendingIssuePage, error) {
	snap := s.db.Snapshot(ctx)
	// One repository: its own scope only. Every repository: the names of
	// all of them.
	var names map[repoScope]domain.RepoName
	prefix := pendingPrefix
	if repoID == "" {
		var bad []badRepoRecord
		var err error
		if names, bad, err = repoNamesByScope(ctx, snap, pendingPrefix); err != nil {
			return ports.PendingIssuePage{}, err
		}
		warnBadRepoRecords(ctx, "pending issues of every repository", bad)
	} else {
		sc, repo, err := scopeByID(ctx, snap, repoID)
		if err != nil {
			return ports.PendingIssuePage{}, err
		}
		prefix = pendingRepoPrefix(sc)
		names = map[repoScope]domain.RepoName{sc: repo}
	}
	var after pendingCursor
	if page.PageToken != "" {
		var err error
		if after, err = parsePendingCursor(page.PageToken); err != nil {
			return ports.PendingIssuePage{}, err
		}
	}
	var all []domain.PendingIssue
	for key, item := range snap.Prefix(ctx, []byte(prefix)) {
		if err := ctx.Err(); err != nil {
			return ports.PendingIssuePage{}, err
		}
		sc, id, err := splitPendingKey(key)
		if err != nil {
			return ports.PendingIssuePage{}, err
		}
		r, ok := names[sc]
		if !ok {
			continue // no repository has that ID, or a key left under a name
		}
		p, err := decodePending(r, id, item)
		if err != nil {
			return ports.PendingIssuePage{}, fmt.Errorf("decode %s: %w", key, err)
		}
		all = append(all, p)
	}
	slices.SortFunc(all, comparePending)
	if page.PageToken != "" {
		all = slices.DeleteFunc(all, func(p domain.PendingIssue) bool { return comparePending(p, after.item()) <= 0 })
	}
	var out ports.PendingIssuePage
	if page.PageSize > 0 && len(all) > page.PageSize {
		all = all[:page.PageSize]
		out.NextPageToken = encodePendingCursor(all[len(all)-1])
	}
	out.Issues = all
	return out, nil
}

func comparePending(a, b domain.PendingIssue) int {
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	if c := strings.Compare(a.Repo.String(), b.Repo.String()); c != 0 {
		return c
	}
	return strings.Compare(a.ID.String(), b.ID.String())
}

type pendingCursor struct {
	nanos int64
	repo  domain.RepoName
	id    domain.PendingIssueID
}

func (c pendingCursor) item() domain.PendingIssue {
	return domain.PendingIssue{Repo: c.repo, ID: c.id, CreatedAt: time.Unix(0, c.nanos)}
}

func encodePendingCursor(p domain.PendingIssue) string {
	return strconv.FormatInt(p.CreatedAt.UnixNano(), 10) + "/" + p.Repo.String() + "/" + p.ID.String()
}

func parsePendingCursor(s string) (pendingCursor, error) {
	bad := fmt.Errorf("%w: page token", domain.ErrInvalid)
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return pendingCursor{}, bad
	}
	n, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return pendingCursor{}, bad
	}
	repo, err := domain.ParseRepoName(parts[1])
	if err != nil {
		return pendingCursor{}, bad
	}
	id, err := domain.ParsePendingIssueID(parts[2])
	if err != nil {
		return pendingCursor{}, bad
	}
	return pendingCursor{nanos: n, repo: repo, id: id}, nil
}

// splitPendingKey cuts ispend/<scope>/<id> into its scope and id.
func splitPendingKey(key []byte) (repoScope, domain.PendingIssueID, error) {
	sc, idStr, ok := cutScope(key, pendingPrefix)
	if !ok {
		return "", "", fmt.Errorf("pending issue key %q", key)
	}
	id, err := domain.ParsePendingIssueID(idStr)
	if err != nil {
		return "", "", fmt.Errorf("pending issue key %q: %w", key, err)
	}
	return sc, id, nil
}

// Count counts the pending issues that List lists over every repository,
// stopping after MaxPendingIssues+1: the keys under ispend/ of a scope whose
// ID a repository holds (its repoid/ reservation, written and deleted with the
// repository record) in the same snapshot. It reads ispend/ only, and each
// distinct scope's reservation once, never the repo/ records: a key of an ID
// that no repository has and one left under a repository name (rekeyOrphans)
// count no more than List shows them, so no leftover fills the cap that
// nobody can moderate. A repository being deleted (fenced) still has its
// record and reservation, so List and Count both include it until Delete
// removes its keys.
func (s *PendingIssues) Count(ctx context.Context) (int, error) {
	snap := s.db.Snapshot(ctx)
	owned := map[repoScope]bool{}
	n := 0
	for key := range snap.Prefix(ctx, []byte(pendingPrefix)) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		sc, _, ok := cutScope(key, pendingPrefix)
		if !ok {
			continue
		}
		has, seen := owned[sc]
		if !seen {
			_, has = snap.Get(ctx, repoIDKey(sc))
			owned[sc] = has
		}
		if !has {
			continue
		}
		n++
		if n > domain.MaxPendingIssues {
			break
		}
	}
	return n, nil
}

// Approve numbers the pending issue from mrseq/<scope> (see createNumbered),
// writes the open issue and its index key and deletes the pending record, in
// one batch that requires the pending record to be unchanged and the
// repository to still have the ID repoID.
func (s *PendingIssues) Approve(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, id domain.PendingIssueID, now time.Time) (domain.Issue, error) {
	var number int64
	err := createNumbered(ctx, s.db, s.locks, repo, repoID, func(b *kv.Batch, sc repoScope, n int64) error {
		key := pendingKey(sc, id)
		item, ok := s.db.Get(ctx, key)
		if !ok {
			return domain.ErrNotFound
		}
		p, err := decodePending(repo, id, item)
		if err != nil {
			return err
		}
		issue := domain.ApprovedIssue(p, now)
		issue.Repo, issue.Number = repo, n
		val, err := encodeIssue(issue)
		if err != nil {
			return err
		}
		b.RequireVersion(key, item.Version)
		b.Delete(key)
		b.RequireAbsent(issueKey(sc, n))
		b.Put(issueKey(sc, n), val)
		indexOpenIssue(b, sc, issue)
		number = n
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Issue{}, domain.ErrNotFound
		}
		return domain.Issue{}, fmt.Errorf("approve pending issue of %q: %w", repo, err)
	}
	return (&Issues{db: s.db, locks: s.locks}).Get(ctx, repoID, number)
}

// Delete removes the pending record, or returns domain.ErrNotFound. Every
// attempt requires the repository to still have the ID repoID (see
// writePinnedRepoID) and the record to be the one it read: a record gone or
// approved meanwhile is domain.ErrNotFound on the next attempt.
func (s *PendingIssues) Delete(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, id domain.PendingIssueID) error {
	return writePinnedRepoID(ctx, s.db, repo, repoID, createTries, "delete pending issue", s.stageDeletePending(ctx, id))
}

// stageDeletePending stages the delete of Delete: domain.ErrNotFound when the
// record is gone.
func (s *PendingIssues) stageDeletePending(ctx context.Context, id domain.PendingIssueID) func(*kv.Batch, repoScope) error {
	return func(b *kv.Batch, sc repoScope) error {
		key := pendingKey(sc, id)
		item, ok := s.db.Get(ctx, key)
		if !ok {
			return domain.ErrNotFound
		}
		b.RequireVersion(key, item.Version)
		b.Delete(key)
		return nil
	}
}

func encodePending(p domain.PendingIssue) ([]byte, error) {
	if p.Repo.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	if _, err := domain.ParsePendingIssueID(p.ID.String()); err != nil {
		return nil, err
	}
	if !utf8.ValidString(p.Author) {
		return nil, errors.New("pending issue author is not valid UTF-8")
	}
	if len(p.IPHash) != domain.IPHashLen {
		return nil, fmt.Errorf("%w: ip hash is %d bytes, want %d", domain.ErrInvalid, len(p.IPHash), domain.IPHashLen)
	}
	return mustMarshal(&storagepb.PendingIssue{
		Title: p.Title.String(), Body: p.Body.String(), Author: p.Author,
		CreatedAt: encodeTime(p.CreatedAt), IpHash: p.IPHash,
	}), nil
}

func decodePending(repo domain.RepoName, id domain.PendingIssueID, item kv.Item) (domain.PendingIssue, error) {
	var pb storagepb.PendingIssue
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.PendingIssue{}, fmt.Errorf("decode pending issue: %w", err)
	}
	title, err := domain.ParseIssueTitle(pb.GetTitle())
	if err != nil {
		return domain.PendingIssue{}, fmt.Errorf("decode pending issue %s of %q: %w", id, repo, err)
	}
	body, err := domain.ParseIssueBody(pb.GetBody())
	if err != nil {
		return domain.PendingIssue{}, fmt.Errorf("decode pending issue %s of %q: %w", id, repo, err)
	}
	return domain.PendingIssue{
		ID: id, Repo: repo, Title: title, Body: body, Author: pb.GetAuthor(),
		CreatedAt: decodeTime(pb.GetCreatedAt()), IPHash: slices.Clone(pb.GetIpHash()), Version: item.Version,
	}, nil
}

// IssueKeys is the ermite-kv backed ports.IssueKeyStore.
type IssueKeys struct {
	db *kv.DB
}

var _ ports.IssueKeyStore = (*IssueKeys)(nil)

// IssueKeys returns the issue key store over the same database. It is valid
// until the Store is closed.
func (s *Store) IssueKeys() *IssueKeys { return &IssueKeys{db: s.db} }

// Key reads meta/issuekey and generates it when absent. The key is never
// logged.
func (k *IssueKeys) Key(ctx context.Context) ([]byte, error) {
	for range updateAttempts {
		if item, ok := k.db.Get(ctx, []byte(issueKeyKey)); ok {
			var m storagepb.IssueKey
			if err := proto.Unmarshal(item.Value, &m); err != nil {
				return nil, fmt.Errorf("decode issue key: %w", err)
			}
			if len(m.GetKey()) != issueKeyLen {
				return nil, fmt.Errorf("decode issue key: %d bytes, want %d", len(m.GetKey()), issueKeyLen)
			}
			return append([]byte(nil), m.GetKey()...), nil
		}
		key := make([]byte, issueKeyLen)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate issue key: %w", err)
		}
		var b kv.Batch
		b.RequireAbsent([]byte(issueKeyKey))
		b.Put([]byte(issueKeyKey), mustMarshal(&storagepb.IssueKey{Key: key}))
		_, err := k.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue // written meanwhile: read it
		}
		if err != nil {
			return nil, fmt.Errorf("store issue key: %w", err)
		}
		log := zerowrap.FromCtx(ctx)
		log.Info().Msg("issue key generated")
		return key, nil
	}
	return nil, fmt.Errorf("store issue key: %w", domain.ErrConflict)
}

// IssueBans is the ermite-kv backed ports.IssueBanStore.
type IssueBans struct {
	db *kv.DB
}

var _ ports.IssueBanStore = (*IssueBans)(nil)

// IssueBans returns the ban store over the same database. It is valid until
// the Store is closed.
func (s *Store) IssueBans() *IssueBans { return &IssueBans{db: s.db} }

func banKey(hash []byte) []byte { return []byte(banPrefix + hex.EncodeToString(hash)) }

// Ban writes isban/<hex hash> with its expiry.
func (s *IssueBans) Ban(ctx context.Context, hash []byte, until time.Time) error {
	if len(hash) != domain.IPHashLen {
		return fmt.Errorf("%w: ban hash is %d bytes, want %d", domain.ErrInvalid, len(hash), domain.IPHashLen)
	}
	var b kv.Batch
	b.Put(banKey(hash), mustMarshal(&storagepb.IssueBan{Until: encodeTime(until)}))
	if _, err := s.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("store ban: %w", err)
	}
	return nil
}

// Banned reads the ban; one that expired is not a ban and is deleted (if it
// has not been replaced meanwhile).
func (s *IssueBans) Banned(ctx context.Context, hash []byte, now time.Time) (bool, error) {
	key := banKey(hash)
	item, ok := s.db.Get(ctx, key)
	if !ok {
		return false, nil
	}
	var pb storagepb.IssueBan
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return false, fmt.Errorf("decode ban: %w", err)
	}
	if now.Before(decodeTime(pb.GetUntil())) {
		return true, nil
	}
	var b kv.Batch
	b.RequireVersion(key, item.Version)
	b.Delete(key)
	if _, err := s.db.Apply(ctx, &b); err != nil && !errors.Is(err, kv.ErrConflict) {
		return false, fmt.Errorf("delete expired ban: %w", err)
	}
	return false, nil
}
