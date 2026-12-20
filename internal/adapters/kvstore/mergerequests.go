// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Key layout of the merge requests. <scope> is the repository's ID (see
// repoScope), so a rename leaves these keys where they are. A scope holds no
// '/', so a prefix ending in "/" never matches another repository; numbers and
// comment ids are zero-padded so that keys sort numerically.
const (
	mrPrefix      = "mr/"      // mr/<scope>/<number:010d>
	commentPrefix = "mrc/"     // mrc/<scope>/<number:010d>/<id:010d>
	readPrefix    = "mrread/"  // mrread/<scope>/<number:010d>
	seqPrefix     = "mrseq/"   // mrseq/<scope>
	mergePrefix   = "mrmerge/" // mrmerge/<scope>/<number:010d>
	// The indexes of the open merge requests by source branch and by target
	// branch, which a push looks up (the values are not read). They are written in
	// the same batch as the merge request, so they are never out of step with it,
	// and built once, together, for the data that predates them (BuildOpenIndex,
	// mrOpenIndexMarker).
	mrOpenPrefix      = "mropen/"     // mropen/<scope>/<escaped source>/<number:010d>
	mrTargetPrefix    = "mrtarget/"   // mrtarget/<scope>/<escaped target>/<number:010d>
	mrOpenIndexMarker = "meta/mropen" // present once the indexes cover every merge request
	numberFormat      = "%010d"
	createTries       = 10
)

// MergeRequests is the ermite-kv backed ports.MergeRequestStore. It shares the
// database of the Store it comes from.
type MergeRequests struct {
	db    *kv.DB
	locks *numberLocks
}

var _ ports.MergeRequestStore = (*MergeRequests)(nil)

// MergeRequests returns the merge request store over the same database. It is
// valid until the Store is closed.
func (s *Store) MergeRequests() *MergeRequests { return &MergeRequests{db: s.db, locks: s.locks} }

func mrRepoPrefix(sc repoScope) string { return sc.prefix(mrPrefix) }
func mrKey(sc repoScope, n int64) []byte {
	return []byte(mrRepoPrefix(sc) + fmt.Sprintf(numberFormat, n))
}
func commentsPrefix(sc repoScope, n int64) string {
	return sc.prefix(commentPrefix) + fmt.Sprintf(numberFormat, n) + "/"
}
func commentKey(sc repoScope, n, id int64) []byte {
	return []byte(commentsPrefix(sc, n) + fmt.Sprintf(numberFormat, id))
}
func readKey(sc repoScope, n int64) []byte {
	return []byte(sc.prefix(readPrefix) + fmt.Sprintf(numberFormat, n))
}
func mergeKey(sc repoScope, n int64) []byte {
	return []byte(sc.prefix(mergePrefix) + fmt.Sprintf(numberFormat, n))
}
func seqKey(sc repoScope) []byte { return sc.key(seqPrefix) }

// mrOpenRepoPrefix is where the open merge requests of a repository are indexed
// by source branch.
func mrOpenRepoPrefix(sc repoScope) string { return sc.prefix(mrOpenPrefix) }

// indexBranchPrefix is where the open merge requests of one branch are indexed
// under prefix (mrOpenPrefix or mrTargetPrefix): the branch is escaped, so it
// holds no '/' and the prefix matches that branch only.
func indexBranchPrefix(prefix string, sc repoScope, branch string) string {
	return sc.prefix(prefix) + url.PathEscape(branch) + "/"
}

func indexKey(prefix string, sc repoScope, branch string, n int64) []byte {
	return []byte(indexBranchPrefix(prefix, sc, branch) + fmt.Sprintf(numberFormat, n))
}

// scopeByID is the scope of the repository of ID id, with its current name
// read from the reverse index (nameOfScope) of snap: the per-repository reads
// take the ID and look no name up, and the records they return carry the name
// the repository has now, never one stored with them. It is
// domain.ErrNotFound when no repository has that ID (unknown, deleted, or
// replaced under its name) or when it is being deleted (fenced).
func scopeByID(ctx context.Context, snap *kv.Snapshot, id domain.RepoID) (repoScope, domain.RepoName, error) {
	if !validRepoID(id) {
		return "", domain.RepoName{}, domain.ErrNotFound
	}
	sc := scopeOf(id)
	if repoFenced(ctx, snap, sc) {
		return "", domain.RepoName{}, domain.ErrNotFound
	}
	name, err := nameOfScope(ctx, snap, sc)
	if err != nil {
		return "", domain.RepoName{}, err
	}
	return sc, name, nil
}

// lookupScope is repoScopeOf for the reads that find nothing in a repository
// that does not exist: found is false then, and err nil.
func lookupScope(ctx context.Context, snap *kv.Snapshot, repo domain.RepoName) (sc repoScope, found bool, err error) {
	sc, _, err = repoScopeOf(ctx, snap, repo)
	if errors.Is(err, domain.ErrNotFound) {
		return "", false, nil
	}
	return sc, err == nil, err
}

// indexOpen adds to b the writes that keep the indexes of the open merge
// requests (by source and by target) in step with a write of mr over old (nil
// when old is not known, as for a new request or a comment: the keys of mr are
// then put or deleted, whatever they were). Deleting a key that is not there is
// not an error.
//
//hexcheck:ignore suspicious-business-logic-in-adapter maintains source and target indexes to match the stored merge request open state and branch names
func indexOpen(b *kv.Batch, sc repoScope, old *domain.MergeRequest, mr domain.MergeRequest) {
	if old != nil && old.IsOpen() {
		if !mr.IsOpen() || old.Source != mr.Source {
			b.Delete(indexKey(mrOpenPrefix, sc, old.Source, old.Number))
		}
		if !mr.IsOpen() || old.Target != mr.Target {
			b.Delete(indexKey(mrTargetPrefix, sc, old.Target, old.Number))
		}
	}
	switch {
	case mr.IsOpen():
		b.Put(indexKey(mrOpenPrefix, sc, mr.Source, mr.Number), []byte{1})
		b.Put(indexKey(mrTargetPrefix, sc, mr.Target, mr.Number), []byte{1})
	case old == nil:
		b.Delete(indexKey(mrOpenPrefix, sc, mr.Source, mr.Number))
		b.Delete(indexKey(mrTargetPrefix, sc, mr.Target, mr.Number))
	}
}

// BuildOpenIndex builds the indexes of the open merge requests (by source and
// by target) when the data does not have them yet (it predates them): one pass
// over the merge requests, in batches, then the marker. It runs when the store is opened and is idempotent: a pass
// cut short by a crash is simply done again, writing the same keys.
//
//hexcheck:ignore suspicious-business-logic-in-adapter one-time storage backfill of an index: a storage concern, no policy
func (s *Store) BuildOpenIndex(ctx context.Context) error {
	if _, ok := s.db.Get(ctx, []byte(mrOpenIndexMarker)); ok {
		return nil
	}
	var b kv.Batch
	n := 0
	flush := func() error {
		if b.Len() == 0 {
			return nil
		}
		if _, err := s.db.Apply(ctx, &b); err != nil {
			return fmt.Errorf("build the index of open merge requests: %w", err)
		}
		b.Reset()
		return nil
	}
	snap := s.db.Snapshot(ctx)
	names, bad, err := repoNamesByScope(ctx, snap, mrPrefix)
	if err != nil {
		return err
	}
	warnBadRepoRecords(ctx, "build the index of open merge requests", bad)
	for key, item := range snap.Prefix(ctx, []byte(mrPrefix)) {
		sc, _, ok := cutScope(key, mrPrefix)
		if !ok {
			continue
		}
		repo, ok := names[sc]
		if !ok {
			continue // no repository has that ID
		}
		mr, err := decodeMergeRequest(repo, item)
		if err != nil {
			return fmt.Errorf("build the index of open merge requests: decode %s: %w", key, err)
		}
		if !mr.IsOpen() {
			continue
		}
		b.Put(indexKey(mrOpenPrefix, sc, mr.Source, mr.Number), []byte{1})
		b.Put(indexKey(mrTargetPrefix, sc, mr.Target, mr.Number), []byte{1})
		if n++; n%(deleteChunk/2) == 0 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	log := zerowrap.FromCtx(ctx)
	if len(bad) > 0 {
		// The merge requests of those repositories are not indexed: no
		// marker, so that the next open builds the index again.
		warn(ctx, "index of open merge requests left incomplete: it is built again on the next open", "skipped_repositories", len(bad))
		log.Info().Int("open", n).Msg("index of open merge requests built in part")
		return nil
	}
	b.Put([]byte(mrOpenIndexMarker), []byte{1})
	if _, err := s.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("build the index of open merge requests: %w", err)
	}
	log.Info().Int("open", n).Msg("index of open merge requests built")
	return nil
}

// Create takes the next number of the repository from mrseq/<scope> and stores
// the merge request under it, in one batch that requires the sequence to be
// unchanged since it was read: two concurrent creations never share a number.
// The batch also requires the repository to be unchanged since it was read and
// rewrites it (see guardRepoIDScope), so that a repository deleted meanwhile is not
// left with a stray merge request (a push recording pushed_at makes it retry). A missing repository, or one
// that no longer has the ID repoID, gives domain.ErrNotFound.
func (m *MergeRequests) Create(ctx context.Context, repoID domain.RepoID, mr domain.MergeRequest) (domain.MergeRequest, error) {
	err := createNumbered(ctx, m.db, m.locks, mr.Repo, repoID, func(b *kv.Batch, sc repoScope, n int64) error {
		mr.Number = n
		val, err := encodeMergeRequest(mr)
		if err != nil {
			return err
		}
		b.RequireAbsent(mrKey(sc, n))
		b.Put(mrKey(sc, n), val)
		indexOpen(b, sc, nil, mr)
		return nil
	})
	if err != nil {
		return domain.MergeRequest{}, fmt.Errorf("create merge request of %q: %w", mr.Repo, err)
	}
	return m.Get(ctx, repoID, mr.Number)
}

// createNumbered takes the next number of the repository from mrseq/<scope>,
// shared by the merge requests and the issues, and lets add put the record
// under it, in the scope of the repository it read, into a batch that requires the sequence to be unchanged since it was
// read (absent for the first number) and the repository to be unchanged (see
// guardRepoScope): two concurrent creations, of either kind, never share a
// number. It retries when the batch conflicts. Every attempt guards the ID
// the write was authorized on (guardRepoIDScope): a missing repository, or one
// deleted and created again under the name, gives domain.ErrNotFound.
//
// Creations in one repository are serialized in the process (numberLocks), so
// a burst of merge requests and issues never exhausts the retries; the version
// checks still guard against any other writer.
func createNumbered(ctx context.Context, db *kv.DB, locks *numberLocks, repo domain.RepoName, id domain.RepoID, add func(b *kv.Batch, sc repoScope, number int64) error) error {
	unlock := locks.lock(id)
	defer unlock()
	for range createTries {
		var b kv.Batch
		sc, err := guardRepoIDScope(ctx, db, &b, repo, id)
		if err != nil {
			return err
		}
		var last int64
		item, ok := db.Get(ctx, seqKey(sc))
		if ok {
			var seq storagepb.Sequence
			if err := proto.Unmarshal(item.Value, &seq); err != nil {
				return fmt.Errorf("decode sequence of %q: %w", repo, err)
			}
			last = seq.GetLast()
		}
		number := last + 1
		if ok {
			b.RequireVersion(seqKey(sc), item.Version)
		} else {
			b.RequireAbsent(seqKey(sc))
		}
		b.Put(seqKey(sc), mustMarshal(&storagepb.Sequence{Last: number}))
		if err := add(&b, sc, number); err != nil {
			return err
		}
		_, err = db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		return err
	}
	return domain.ErrConflict
}

// numberLockStripes is the size of the table of numbering locks.
const numberLockStripes = 64

// numberLocks is a fixed table of mutexes, one stripe per hash of the
// repository ID, for createNumbered (in memory only: the hash names no
// stored key): the memory is bounded whatever the
// number of repositories, and two repositories sharing a stripe only wait for
// each other. One table is shared by every store of a Store, so the merge
// requests and the issues of a repository are numbered one at a time.
type numberLocks [numberLockStripes]sync.Mutex

// lock locks the numbering of the repository of ID id and returns the unlock
// function.
func (l *numberLocks) lock(id domain.RepoID) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	mu := &l[h.Sum32()%numberLockStripes]
	mu.Lock()
	return mu.Unlock
}

// Get reads mr/<scope>/<number>.
func (m *MergeRequests) Get(ctx context.Context, id domain.RepoID, number int64) (domain.MergeRequest, error) {
	if number < 1 {
		return domain.MergeRequest{}, domain.ErrNotFound
	}
	snap := m.db.Snapshot(ctx)
	sc, repo, err := scopeByID(ctx, snap, id)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	item, ok := snap.Get(ctx, mrKey(sc, number))
	if !ok {
		return domain.MergeRequest{}, domain.ErrNotFound
	}
	return decodeMergeRequest(repo, item)
}

// List returns the merge requests of the repository, highest number first.
func (m *MergeRequests) List(ctx context.Context, id domain.RepoID) ([]domain.MergeRequest, error) {
	snap := m.db.Snapshot(ctx)
	sc, repo, err := scopeByID(ctx, snap, id)
	if err != nil {
		return nil, err
	}
	var out []domain.MergeRequest
	for key, item := range snap.Prefix(ctx, []byte(mrRepoPrefix(sc))) {
		mr, err := decodeMergeRequest(repo, item)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, mr)
	}
	slices.Reverse(out)
	return out, nil
}

// scanIndex reads the numbers under the prefixes of an index, in key order. It
// reads keys only: no merge request is decoded. With a limit above 0 it stops as
// soon as it has seen limit+1 keys and returns the first limit with truncated
// set, so the work does not grow with the number of open requests on a branch.
// The context is checked before every prefix and every key (the scan of ermite-kv
// itself ignores it): on cancellation it stops and returns what it has with the
// error of the context.
func scanIndex(ctx context.Context, snap *kv.Snapshot, prefixes []string, limit int) (numbers []int64, truncated bool, err error) {
	for _, prefix := range prefixes {
		if err := ctx.Err(); err != nil {
			return numbers, true, err
		}
		for key := range snap.Prefix(ctx, []byte(prefix)) {
			if err := ctx.Err(); err != nil {
				return numbers, true, err
			}
			if limit > 0 && len(numbers) == limit {
				return numbers, true, nil // the limit+1th key: more exist
			}
			n, perr := strconv.ParseInt(string(key[strings.LastIndexByte(string(key), '/')+1:]), 10, 64)
			if perr != nil {
				return numbers, false, fmt.Errorf("index key %q: %w", key, perr)
			}
			numbers = append(numbers, n)
		}
	}
	return numbers, false, nil
}

func (m *MergeRequests) byBranch(ctx context.Context, index string, id domain.RepoID, branches []string, limit int) ([]int64, bool, error) {
	snap := m.db.Snapshot(ctx)
	sc, _, err := scopeByID(ctx, snap, id)
	if err != nil {
		return nil, false, err
	}
	prefixes := make([]string, 0, len(branches))
	for _, b := range branches {
		prefixes = append(prefixes, indexBranchPrefix(index, sc, b))
	}
	return scanIndex(ctx, snap, prefixes, limit)
}

// OpenBySource returns the numbers of the open merge requests of the repository
// whose source branch is one of branches, from the index: a scan of the keys of
// those branches only, whatever the number of merge requests the repository
// ever had, stopping after limit of them (truncated).
func (m *MergeRequests) OpenBySource(ctx context.Context, id domain.RepoID, branches []string, limit int) ([]int64, bool, error) {
	return m.byBranch(ctx, mrOpenPrefix, id, branches, limit)
}

// OpenByTarget is OpenBySource for the target branch.
func (m *MergeRequests) OpenByTarget(ctx context.Context, id domain.RepoID, branches []string, limit int) ([]int64, bool, error) {
	return m.byBranch(ctx, mrTargetPrefix, id, branches, limit)
}

// ListOpen returns the open merge requests of the repository, highest number
// first, through the index: only the open ones are read.
//
//hexcheck:ignore suspicious-business-logic-in-adapter reads the open merge requests through their index: a storage concern, no policy
func (m *MergeRequests) ListOpen(ctx context.Context, id domain.RepoID) ([]domain.MergeRequest, error) {
	snap := m.db.Snapshot(ctx)
	sc, repo, err := scopeByID(ctx, snap, id)
	if err != nil {
		return nil, err
	}
	numbers, _, err := scanIndex(ctx, snap, []string{mrOpenRepoPrefix(sc)}, 0)
	if err != nil {
		return nil, err
	}
	slices.Sort(numbers)
	var out []domain.MergeRequest
	for _, n := range slices.Backward(numbers) {
		item, ok := snap.Get(ctx, mrKey(sc, n))
		if !ok {
			continue // a stale index entry
		}
		mr, err := decodeMergeRequest(repo, item)
		if err != nil {
			return nil, err
		}
		if mr.IsOpen() {
			out = append(out, mr)
		}
	}
	return out, nil
}

// ListOpenAll returns the open merge requests of every repository, repository
// by repository (in the order of their IDs), through the mropen/ index: the
// requests it names are read, no other. The repository of an index key is
// named through the repo/ records of the same snapshot; a key of an ID that no
// repository has is skipped.
//
//hexcheck:ignore suspicious-business-logic-in-adapter reads the open merge requests of all repositories through their index: a storage concern, no policy
func (m *MergeRequests) ListOpenAll(ctx context.Context) ([]domain.MergeRequest, error) {
	snap := m.db.Snapshot(ctx)
	names, bad, err := repoNamesByScope(ctx, snap, mrOpenPrefix)
	if err != nil {
		return nil, err
	}
	warnBadRepoRecords(ctx, "open merge requests of every repository", bad)
	var out []domain.MergeRequest
	for key := range snap.Prefix(ctx, []byte(mrOpenPrefix)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sc, rest, ok := cutScope(key, mrOpenPrefix)
		if !ok {
			return nil, fmt.Errorf("index key %q", key)
		}
		repo, ok := names[sc]
		if !ok {
			continue // no repository has that ID
		}
		n, err := strconv.ParseInt(rest[strings.LastIndexByte(rest, '/')+1:], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("index key %q: %w", key, err)
		}
		item, ok := snap.Get(ctx, mrKey(sc, n))
		if !ok {
			continue // a stale index entry
		}
		mr, err := decodeMergeRequest(repo, item)
		if err != nil {
			return nil, err
		}
		if mr.IsOpen() {
			out = append(out, mr)
		}
	}
	return out, nil
}

// CountOpen counts the open merge requests of the repository from the keys of
// the index: no request is decoded.
func (m *MergeRequests) CountOpen(ctx context.Context, id domain.RepoID) (int, error) {
	snap := m.db.Snapshot(ctx)
	sc, _, err := scopeByID(ctx, snap, id)
	if err != nil {
		return 0, err
	}
	numbers, _, err := scanIndex(ctx, snap, []string{mrOpenRepoPrefix(sc)}, 0)
	return len(numbers), err
}

// Update replaces the merge request with a version precondition. The name
// must still name the repository of ID repoID (pinnedScopeOf): the key is
// under the scope of that ID, so the batch, which requires its version, never
// lands on a repository created again under the name.
//
//hexcheck:ignore suspicious-business-logic-in-adapter replaces a versioned record and maintains open-request indexes and the derived mergeability record
func (m *MergeRequests) Update(ctx context.Context, repoID domain.RepoID, mr domain.MergeRequest) error {
	val, err := encodeMergeRequest(mr)
	if err != nil {
		return err
	}
	snap := m.db.Snapshot(ctx)
	sc, _, err := pinnedScopeOf(ctx, snap, mr.Repo, repoID)
	if err != nil {
		return err
	}
	key := mrKey(sc, mr.Number)
	cur, ok := snap.Get(ctx, key)
	if !ok {
		return domain.ErrNotFound
	}
	if mr.Version == 0 {
		return fmt.Errorf("update merge request %d of %q: read it first: %w", mr.Number, mr.Repo, domain.ErrConflict)
	}
	var b kv.Batch
	b.RequireVersion(key, mr.Version)
	b.RequireAbsent(repoFenceKey(sc)) // no write while Delete removes the keys
	b.Put(key, val)
	// The stored request is the one mr was read at (the version is required
	// above): its index key moves with the write.
	if old, err := decodeMergeRequest(mr.Repo, cur); err == nil {
		indexOpen(&b, sc, &old, mr)
	} else {
		indexOpen(&b, sc, nil, mr)
	}
	if !mr.IsOpen() {
		b.Delete(mergeKey(sc, mr.Number))
	}
	if _, err := m.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			if _, _, err := pinnedScopeOf(ctx, m.db.Snapshot(ctx), mr.Repo, repoID); err != nil {
				return domain.ErrNotFound // being deleted, or deleted and replaced
			}
			return domain.ErrConflict
		}
		return fmt.Errorf("update merge request %d of %q: %w", mr.Number, mr.Repo, err)
	}
	return nil
}

// ListComments returns the comments of the merge request, oldest first.
func (m *MergeRequests) ListComments(ctx context.Context, id domain.RepoID, number int64) ([]domain.Comment, error) {
	snap := m.db.Snapshot(ctx)
	sc, _, err := scopeByID(ctx, snap, id)
	if err != nil {
		return nil, err
	}
	var out []domain.Comment
	for key, item := range snap.Prefix(ctx, []byte(commentsPrefix(sc, number))) {
		c, err := decodeComment(item)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// GetComment reads one comment.
func (m *MergeRequests) GetComment(ctx context.Context, repoID domain.RepoID, number, id int64) (domain.Comment, error) {
	if number < 1 || id < 1 {
		return domain.Comment{}, domain.ErrNotFound
	}
	snap := m.db.Snapshot(ctx)
	sc, _, err := scopeByID(ctx, snap, repoID)
	if err != nil {
		return domain.Comment{}, err
	}
	item, ok := snap.Get(ctx, commentKey(sc, number, id))
	if !ok {
		return domain.Comment{}, domain.ErrNotFound
	}
	return decodeComment(item)
}

// SaveComment writes the comment and the merge request in one batch, each with
// its version precondition (absent for a new comment), and requires the
// repository to still have the ID repoID (see guardRepoIDScope):
// domain.ErrNotFound otherwise.
func (m *MergeRequests) SaveComment(ctx context.Context, repoID domain.RepoID, mr domain.MergeRequest, c domain.Comment) error {
	mrVal, err := encodeMergeRequest(mr)
	if err != nil {
		return err
	}
	cVal, err := encodeComment(c)
	if err != nil {
		return err
	}
	if mr.Version == 0 {
		return fmt.Errorf("save comment on %d of %q: read the merge request first: %w", mr.Number, mr.Repo, domain.ErrConflict)
	}
	var b kv.Batch
	sc, err := guardRepoIDScope(ctx, m.db, &b, mr.Repo, repoID)
	if err != nil {
		return err
	}
	b.RequireVersion(mrKey(sc, mr.Number), mr.Version)
	b.Put(mrKey(sc, mr.Number), mrVal)
	indexOpen(&b, sc, nil, mr)
	if c.Version == 0 {
		b.RequireAbsent(commentKey(sc, mr.Number, c.ID))
	} else {
		b.RequireVersion(commentKey(sc, mr.Number, c.ID), c.Version)
	}
	b.Put(commentKey(sc, mr.Number, c.ID), cVal)
	if _, err := m.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			return domain.ErrConflict
		}
		return fmt.Errorf("save comment on %d of %q: %w", mr.Number, mr.Repo, err)
	}
	return nil
}

// GetRead reads mrread/<scope>/<number>: the id of a commit, or nothing.
func (m *MergeRequests) GetRead(ctx context.Context, id domain.RepoID, number int64) (domain.ObjectID, error) {
	snap := m.db.Snapshot(ctx)
	sc, repo, err := scopeByID(ctx, snap, id)
	if err != nil {
		return domain.ObjectID{}, err
	}
	item, ok := snap.Get(ctx, readKey(sc, number))
	if !ok {
		return domain.ObjectID{}, nil
	}
	head, err := domain.ParseObjectID(string(item.Value))
	if err != nil {
		return domain.ObjectID{}, fmt.Errorf("decode read position of %d in %q: %w", number, repo, err)
	}
	return head, nil
}

// SetRead writes mrread/<scope>/<number>. The repository must still have the
// ID repoID on every attempt (see writePinnedRepoID): domain.ErrNotFound
// otherwise.
func (m *MergeRequests) SetRead(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, number int64, head domain.ObjectID) error {
	if head.IsZero() {
		return fmt.Errorf("%w: empty read position", domain.ErrInvalidObjectID)
	}
	what := fmt.Sprintf("record read position of %d", number)
	return writePinnedRepoID(ctx, m.db, repo, repoID, createTries, what, stageReadPosition(number, head))
}

// stageReadPosition stages the read position of SetRead.
func stageReadPosition(number int64, head domain.ObjectID) func(*kv.Batch, repoScope) error {
	return func(b *kv.Batch, sc repoScope) error {
		b.Put(readKey(sc, number), []byte(head.String()))
		return nil
	}
}

// GetMergeability returns the stored mergeability, or domain.ErrNotFound.
func (m *MergeRequests) GetMergeability(ctx context.Context, id domain.RepoID, number int64) (domain.Mergeability, error) {
	snap := m.db.Snapshot(ctx)
	sc, repo, err := scopeByID(ctx, snap, id)
	if err != nil {
		return domain.Mergeability{}, err
	}
	item, ok := snap.Get(ctx, mergeKey(sc, number))
	if !ok {
		return domain.Mergeability{}, domain.ErrNotFound
	}
	return decodeMergeability(repo, number, item)
}

// PutMergeability stores the mergeability in a batch that requires the
// repository to still have the ID repoID (see writePinnedRepoID), the merge
// request to be unchanged since it was read here and open, and the record to
// be absent (Version 0) or unchanged. A record that moved is the caller's
// conflict (domain.ErrConflict); a batch that conflicts on the repository or
// the merge request is staged again, and a repository replaced meanwhile is
// domain.ErrNotFound.
func (m *MergeRequests) PutMergeability(ctx context.Context, repoID domain.RepoID, mg domain.Mergeability) error {
	val, err := encodeMergeability(mg)
	if err != nil {
		return err
	}
	what := fmt.Sprintf("store mergeability of %d", mg.Number)
	return writePinnedRepoID(ctx, m.db, mg.Repo, repoID, createTries, what, m.stageMergeability(ctx, mg, val))
}

// stageMergeability stages the write of PutMergeability under the scope the
// attempt guards: domain.ErrNotFound when the merge request is missing or not
// open, domain.ErrConflict when the stored record is not the one of
// mg.Version.
//
//hexcheck:ignore suspicious-business-logic-in-adapter version preconditions of a derived record: a storage concern, no policy
func (m *MergeRequests) stageMergeability(ctx context.Context, mg domain.Mergeability, val []byte) func(*kv.Batch, repoScope) error {
	return func(b *kv.Batch, sc repoScope) error {
		mrItem, ok := m.db.Get(ctx, mrKey(sc, mg.Number))
		if !ok {
			return domain.ErrNotFound
		}
		mr, err := decodeMergeRequest(mg.Repo, mrItem)
		if err != nil {
			return err
		}
		if !mr.IsOpen() {
			return domain.ErrNotFound
		}
		key := mergeKey(sc, mg.Number)
		cur, exists := m.db.Get(ctx, key)
		if exists != (mg.Version != 0) || exists && cur.Version != mg.Version {
			return domain.ErrConflict
		}
		b.RequireVersion(mrKey(sc, mg.Number), mrItem.Version)
		if mg.Version == 0 {
			b.RequireAbsent(key)
		} else {
			b.RequireVersion(key, mg.Version)
		}
		b.Put(key, val)
		return nil
	}
}

// DeleteMergeability removes the stored mergeability; absent is fine, and
// writes nothing. The repository must still have the ID repoID (see
// writePinnedRepoID): domain.ErrNotFound otherwise.
func (m *MergeRequests) DeleteMergeability(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, number int64) error {
	what := fmt.Sprintf("delete mergeability of %d", number)
	err := writePinnedRepoID(ctx, m.db, repo, repoID, createTries, what, m.stageDropMergeability(ctx, number))
	if errors.Is(err, errNoMergeability) {
		return nil
	}
	return err
}

// errNoMergeability stops DeleteMergeability before its batch: there is no
// record to delete, so the repository record is not rewritten for nothing.
var errNoMergeability = errors.New("no mergeability stored")

// stageDropMergeability stages the delete of DeleteMergeability, or returns
// errNoMergeability when the record is absent.
func (m *MergeRequests) stageDropMergeability(ctx context.Context, number int64) func(*kv.Batch, repoScope) error {
	return func(b *kv.Batch, sc repoScope) error {
		key := mergeKey(sc, number)
		item, ok := m.db.Get(ctx, key)
		if !ok {
			return errNoMergeability
		}
		b.RequireVersion(key, item.Version)
		b.Delete(key)
		return nil
	}
}

func encodeMergeability(m domain.Mergeability) ([]byte, error) {
	var state storagepb.MergeabilityState
	switch m.State {
	case domain.MergeabilityUpToDate:
		state = storagepb.MergeabilityState_MERGEABILITY_STATE_UP_TO_DATE
	case domain.MergeabilityBehind:
		state = storagepb.MergeabilityState_MERGEABILITY_STATE_BEHIND
	case domain.MergeabilityConflict:
		state = storagepb.MergeabilityState_MERGEABILITY_STATE_CONFLICT
	default:
		return nil, fmt.Errorf("%w: mergeability state %q is not stored", domain.ErrInvalid, m.State)
	}
	return proto.Marshal(&storagepb.Mergeability{
		State:                  state,
		TargetId:               m.TargetID.String(),
		HeadId:                 m.HeadID.String(),
		Behind:                 int32(m.Behind), //nolint:gosec // capped at MaxBehindCount
		BehindCapped:           m.BehindCapped,
		ConflictPaths:          m.ConflictPaths,
		ConflictPathsTruncated: m.ConflictPathsTruncated,
		CheckedAt:              timestamppb.New(m.CheckedAt),
	})
}

func decodeMergeability(repo domain.RepoName, number int64, item kv.Item) (domain.Mergeability, error) {
	var pb storagepb.Mergeability
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.Mergeability{}, fmt.Errorf("decode mergeability of %d in %q: %w", number, repo, err)
	}
	state, ok := mergeabilityStates[pb.GetState()]
	if !ok {
		return domain.Mergeability{}, fmt.Errorf("decode mergeability of %d in %q: unknown state %d: %w", number, repo, pb.GetState(), domain.ErrNotFound)
	}
	target, err := domain.ParseObjectID(pb.GetTargetId())
	if err != nil {
		return domain.Mergeability{}, fmt.Errorf("decode mergeability of %d in %q: %w", number, repo, err)
	}
	head, err := domain.ParseObjectID(pb.GetHeadId())
	if err != nil {
		return domain.Mergeability{}, fmt.Errorf("decode mergeability of %d in %q: %w", number, repo, err)
	}
	return domain.Mergeability{
		Repo: repo, Number: number, State: state,
		TargetID: target, HeadID: head,
		Behind: int(pb.GetBehind()), BehindCapped: pb.GetBehindCapped(),
		ConflictPaths:          pb.GetConflictPaths(),
		ConflictPathsTruncated: pb.GetConflictPathsTruncated(),
		CheckedAt:              pb.GetCheckedAt().AsTime(),
		Version:                item.Version,
	}, nil
}

// mergeabilityStates maps the stored states to the domain ones; CHECKING is
// never stored.
var mergeabilityStates = map[storagepb.MergeabilityState]domain.MergeabilityState{
	storagepb.MergeabilityState_MERGEABILITY_STATE_UP_TO_DATE: domain.MergeabilityUpToDate,
	storagepb.MergeabilityState_MERGEABILITY_STATE_BEHIND:     domain.MergeabilityBehind,
	storagepb.MergeabilityState_MERGEABILITY_STATE_CONFLICT:   domain.MergeabilityConflict,
}

func encodeMergeRequest(mr domain.MergeRequest) ([]byte, error) {
	if mr.Repo.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	if !utf8.ValidString(mr.Author) {
		return nil, errors.New("merge request author is not valid UTF-8")
	}
	state, err := encodeState(mr.State)
	if err != nil {
		return nil, err
	}
	mode, err := encodeMode(mr.MergeMode)
	if err != nil {
		return nil, err
	}
	var autoMerge *storagepb.AutoMerge
	if am := mr.AutoMerge; am != nil {
		amMode, err := encodeMode(am.Mode)
		if err != nil || amMode == storagepb.MergeMode_MERGE_MODE_UNSPECIFIED {
			return nil, fmt.Errorf("%w: merge mode %q in the auto-merge", domain.ErrInvalid, am.Mode)
		}
		autoMerge = &storagepb.AutoMerge{
			Mode: amMode, HeadId: am.HeadID.String(),
			EnablerKind: string(am.EnabledBy.Kind), EnablerTokenId: am.EnabledBy.TokenID,
			EnablerLabel: am.EnablerLabel, EnabledAt: encodeTime(am.EnabledAt),
		}
	}
	return mustMarshal(&storagepb.MergeRequest{
		Number:         mr.Number,
		Title:          mr.Title.String(),
		Description:    mr.Description.String(),
		SourceBranch:   mr.Source,
		TargetBranch:   mr.Target,
		State:          state,
		Author:         mr.Author,
		CreatedAt:      encodeTime(mr.CreatedAt),
		UpdatedAt:      encodeTime(mr.UpdatedAt),
		HeadId:         mr.HeadID.String(),
		BaseId:         mr.BaseID.String(),
		MergedCommitId: mr.MergedCommitID.String(),
		MergeMode:      mode,
		CommentSeq:     mr.CommentSeq,
		AutoMerge:      autoMerge,
		AutoMerged:     mr.AutoMerged,
	}), nil
}

func decodeMergeRequest(repo domain.RepoName, item kv.Item) (domain.MergeRequest, error) {
	var pb storagepb.MergeRequest
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.MergeRequest{}, fmt.Errorf("decode merge request: %w", err)
	}
	fail := func(err error) (domain.MergeRequest, error) {
		return domain.MergeRequest{}, fmt.Errorf("decode merge request %d of %q: %w", pb.GetNumber(), repo, err)
	}
	title, err := domain.ParseMRTitle(pb.GetTitle())
	if err != nil {
		return fail(err)
	}
	desc, err := domain.ParsePlainText(pb.GetDescription())
	if err != nil {
		return fail(err)
	}
	state, err := decodeState(pb.GetState())
	if err != nil {
		return fail(err)
	}
	mr := domain.MergeRequest{
		Repo: repo, Number: pb.GetNumber(), Title: title, Description: desc,
		Source: pb.GetSourceBranch(), Target: pb.GetTargetBranch(), State: state,
		Author:    pb.GetAuthor(),
		CreatedAt: decodeTime(pb.GetCreatedAt()), UpdatedAt: decodeTime(pb.GetUpdatedAt()),
		MergeMode:  decodeMode(pb.GetMergeMode()),
		CommentSeq: pb.GetCommentSeq(),
		AutoMerged: pb.GetAutoMerged(),
		Version:    item.Version,
	}
	if am := pb.GetAutoMerge(); am != nil {
		head, err := domain.ParseObjectID(am.GetHeadId())
		if err != nil {
			return fail(err)
		}
		mode := decodeMode(am.GetMode())
		if mode == "" {
			return fail(fmt.Errorf("unknown auto-merge mode %d", am.GetMode()))
		}
		mr.AutoMerge = &domain.AutoMerge{
			Mode: mode, HeadID: head,
			EnabledBy:    domain.CIPusher{Kind: domain.CIPusherKind(am.GetEnablerKind()), TokenID: am.GetEnablerTokenId()},
			EnablerLabel: am.GetEnablerLabel(), EnabledAt: decodeTime(am.GetEnabledAt()),
		}
	}
	for _, f := range []struct {
		dst *domain.ObjectID
		src string
	}{{&mr.HeadID, pb.GetHeadId()}, {&mr.BaseID, pb.GetBaseId()}, {&mr.MergedCommitID, pb.GetMergedCommitId()}} {
		if f.src == "" {
			continue
		}
		if *f.dst, err = domain.ParseObjectID(f.src); err != nil {
			return fail(err)
		}
	}
	return mr, nil
}

func encodeComment(c domain.Comment) ([]byte, error) {
	side, err := encodeSide(c.Side)
	if err != nil {
		return nil, err
	}
	return mustMarshal(&storagepb.Comment{
		ReplyTo:   c.ReplyTo,
		StartLine: int32(c.StartLine), //nolint:gosec // validated against the diff
		Verdict:   storagepb.Verdict(c.Verdict),
		EditedAt:  encodeTime(c.EditedAt),
		Deleted:   c.Deleted,
		Id:        c.ID,
		Author:    c.Author,
		Path:      c.Path,
		Line:      int32(c.Line), //nolint:gosec // validated against the diff, far below 2^31
		Side:      side,
		CommitId:  c.CommitID.String(),
		Text:      c.Text.String(),
		Resolved:  c.Resolved,
		CreatedAt: encodeTime(c.CreatedAt),
	}), nil
}

func decodeComment(item kv.Item) (domain.Comment, error) {
	var pb storagepb.Comment
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.Comment{}, fmt.Errorf("decode comment: %w", err)
	}
	text, err := domain.ParsePlainText(pb.GetText())
	if err != nil {
		return domain.Comment{}, fmt.Errorf("decode comment %d: %w", pb.GetId(), err)
	}
	c := domain.Comment{
		ReplyTo: pb.GetReplyTo(), StartLine: int(pb.GetStartLine()), Verdict: domain.Verdict(pb.GetVerdict()), EditedAt: decodeTime(pb.GetEditedAt()), Deleted: pb.GetDeleted(),
		ID: pb.GetId(), Author: pb.GetAuthor(), Path: pb.GetPath(), Line: int(pb.GetLine()),
		Side: decodeSide(pb.GetSide()), Text: text, Resolved: pb.GetResolved(),
		CreatedAt: decodeTime(pb.GetCreatedAt()), Version: item.Version,
	}
	if pb.GetCommitId() != "" {
		if c.CommitID, err = domain.ParseObjectID(pb.GetCommitId()); err != nil {
			return domain.Comment{}, fmt.Errorf("decode comment %d: %w", c.ID, err)
		}
	}
	return c, nil
}

func encodeState(s domain.MRState) (storagepb.MergeRequestState, error) {
	switch s {
	case domain.MRStateOpen:
		return storagepb.MergeRequestState_MERGE_REQUEST_STATE_OPEN, nil
	case domain.MRStateMerged:
		return storagepb.MergeRequestState_MERGE_REQUEST_STATE_MERGED, nil
	case domain.MRStateClosed:
		return storagepb.MergeRequestState_MERGE_REQUEST_STATE_CLOSED, nil
	}
	return 0, fmt.Errorf("%w: merge request state %q", domain.ErrInvalid, s)
}

func decodeState(s storagepb.MergeRequestState) (domain.MRState, error) {
	switch s {
	case storagepb.MergeRequestState_MERGE_REQUEST_STATE_OPEN:
		return domain.MRStateOpen, nil
	case storagepb.MergeRequestState_MERGE_REQUEST_STATE_MERGED:
		return domain.MRStateMerged, nil
	case storagepb.MergeRequestState_MERGE_REQUEST_STATE_CLOSED:
		return domain.MRStateClosed, nil
	}
	return "", fmt.Errorf("unknown merge request state %d", s)
}

func encodeMode(m domain.MergeMode) (storagepb.MergeMode, error) {
	switch m {
	case "":
		return storagepb.MergeMode_MERGE_MODE_UNSPECIFIED, nil
	case domain.MergeModeFastForward:
		return storagepb.MergeMode_MERGE_MODE_FAST_FORWARD, nil
	case domain.MergeModeSquash:
		return storagepb.MergeMode_MERGE_MODE_SQUASH, nil
	case domain.MergeModeMerge:
		return storagepb.MergeMode_MERGE_MODE_MERGE, nil
	}
	return 0, fmt.Errorf("%w: merge mode %q", domain.ErrInvalid, m)
}

// decodeMode maps an unknown mode to none: it only labels a merged request.
func decodeMode(m storagepb.MergeMode) domain.MergeMode {
	switch m {
	case storagepb.MergeMode_MERGE_MODE_FAST_FORWARD:
		return domain.MergeModeFastForward
	case storagepb.MergeMode_MERGE_MODE_SQUASH:
		return domain.MergeModeSquash
	case storagepb.MergeMode_MERGE_MODE_MERGE:
		return domain.MergeModeMerge
	}
	return ""
}

func encodeSide(s domain.DiffSide) (storagepb.DiffSide, error) {
	switch s {
	case domain.SideNone:
		return storagepb.DiffSide_DIFF_SIDE_UNSPECIFIED, nil
	case domain.SideOld:
		return storagepb.DiffSide_DIFF_SIDE_OLD, nil
	case domain.SideNew:
		return storagepb.DiffSide_DIFF_SIDE_NEW, nil
	}
	return 0, fmt.Errorf("%w: diff side %q", domain.ErrInvalid, s)
}

func decodeSide(s storagepb.DiffSide) domain.DiffSide {
	switch s {
	case storagepb.DiffSide_DIFF_SIDE_OLD:
		return domain.SideOld
	case storagepb.DiffSide_DIFF_SIDE_NEW:
		return domain.SideNew
	}
	return domain.SideNone
}

func encodeSettings(s domain.RepoSettings) (*storagepb.RepoSettings, error) {
	pb := &storagepb.RepoSettings{MergeModesV2: true, AllowAutoMerge: s.AllowAutoMerge, CiAutoCancelDisabled: s.CIAutoCancelDisabled}
	for _, m := range s.AllowedMergeModes {
		mode, err := encodeMode(m)
		if err != nil || mode == storagepb.MergeMode_MERGE_MODE_UNSPECIFIED {
			return nil, fmt.Errorf("%w: merge mode %q in the settings", domain.ErrInvalid, m)
		}
		pb.AllowedMergeModes = append(pb.AllowedMergeModes, mode)
	}
	issues, err := encodeIssuesMode(s.Issues)
	if err != nil {
		return nil, err
	}
	pb.Issues = issues
	return pb, nil
}

// decodeSettings returns the defaults for a repository stored before merge
// requests existed, and for settings left with no mode that this build knows.
func decodeSettings(pb *storagepb.RepoSettings) domain.RepoSettings {
	if pb == nil {
		return domain.DefaultRepoSettings()
	}
	var modes []domain.MergeMode
	for _, m := range pb.GetAllowedMergeModes() {
		if mode := decodeMode(m); mode != "" {
			modes = append(modes, mode)
		}
	}
	if len(modes) == 0 {
		return domain.DefaultRepoSettings()
	}
	normalized, err := domain.NormalizeMergeModes(modes)
	if err != nil {
		return domain.DefaultRepoSettings()
	}
	// Settings stored before merge commits: exactly {fast-forward, squash} was
	// the old default, "everything allowed".
	if !pb.GetMergeModesV2() && slices.Equal(normalized, []domain.MergeMode{domain.MergeModeFastForward, domain.MergeModeSquash}) {
		normalized = domain.MergeModes()
	}
	return domain.RepoSettings{AllowedMergeModes: normalized, Issues: decodeIssuesMode(pb.GetIssues()), AllowAutoMerge: pb.GetAllowAutoMerge(), CIAutoCancelDisabled: pb.GetCiAutoCancelDisabled()}
}
