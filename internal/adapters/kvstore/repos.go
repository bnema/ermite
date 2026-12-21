// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"runtime"
	"slices"
	"time"
	"unicode/utf8"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

const repoPrefix = "repo/"

func repoKey(name domain.RepoName) []byte { return []byte(repoPrefix + name.String()) }

// repoIDPrefix holds the reservation of each repository ID, repoid/<scope>,
// whose value is the current name of the repository: the reverse index from
// the ID to the name (nameOfScope). Create writes it with the repository
// record and requires it absent, so that no two repositories share an ID
// (their keys would mix under one scope); the re-key writes it, or names it,
// for every repository (rekeyRepos). A rename rewrites it with the repo/<name>
// record. Delete removes it with the repository record.
const repoIDPrefix = "repoid/"

// repoIDKey is the reservation of the ID of the repository of scope sc.
func repoIDKey(sc repoScope) []byte { return sc.key(repoIDPrefix) }

// nameOfScope returns the current name of the repository of scope sc, read
// from its ID reservation (repoIDKey) in one read. It is domain.ErrNotFound
// when no repository has that ID.
func nameOfScope(ctx context.Context, r kvReader, sc repoScope) (domain.RepoName, error) {
	item, ok := r.Get(ctx, repoIDKey(sc))
	if !ok {
		return domain.RepoName{}, domain.ErrNotFound
	}
	name, err := domain.ParseRepoName(string(item.Value))
	if err != nil {
		return domain.RepoName{}, fmt.Errorf("%w: reservation %s names no repository: %w", domain.ErrInvalid, repoIDKey(sc), err)
	}
	return name, nil
}

// scopeNames resolves repository IDs to the current names of their
// repositories (nameOfScope) in one reader, each ID once: the readers of the
// global records that store the ID of their repository.
type scopeNames struct {
	r   kvReader
	got map[domain.RepoID]scopeName
}

type scopeName struct {
	name domain.RepoName
	err  error
}

func newScopeNames(r kvReader) *scopeNames {
	return &scopeNames{r: r, got: map[domain.RepoID]scopeName{}}
}

// of returns the current name of the repository with that ID, or
// domain.ErrNotFound when no repository has it (an empty ID included: a
// record bound to no repository).
func (n *scopeNames) of(ctx context.Context, id domain.RepoID) (domain.RepoName, error) {
	if id == "" {
		return domain.RepoName{}, domain.ErrNotFound
	}
	if got, ok := n.got[id]; ok {
		return got.name, got.err
	}
	name, err := nameOfScope(ctx, n.r, scopeOf(id))
	n.got[id] = scopeName{name: name, err: err}
	return name, err
}

// liveScope returns the scope of the repository of ID id and its current
// name, read from r like GetByID: found is false, with a nil error, when no
// repository has that ID (unknown, deleted, being deleted, or a reservation
// whose name holds another repository). It is how the readers by ID name
// their records: never by a name stored in a value.
func liveScope(ctx context.Context, r *kv.Snapshot, id domain.RepoID) (sc repoScope, name domain.RepoName, found bool, err error) {
	sc, name, _, err = repoRecordOf(ctx, r, id)
	if errors.Is(err, domain.ErrNotFound) {
		return "", domain.RepoName{}, false, nil
	}
	if err != nil {
		return "", domain.RepoName{}, false, err
	}
	return sc, name, true, nil
}

// repoRecordOf finds the repository of ID id through its ID reservation
// (nameOfScope), read from the snapshot r: its scope, its current name and its
// repo/<name> record, which the writes bound to the ID guard
// (guardRepoItem). It is domain.ErrNotFound when no repository has that ID:
// an invalid ID, unknown, deleted, being deleted (fenced), or a reservation
// whose name holds another repository. The name is only the index the record
// is found under: a rename moves it, and a write that guarded the record of
// the old name conflicts and reads it again under the new one. Its three
// reads (the fence, the reservation, the record) come from one snapshot, so
// that a rename committed between them never reads as a missing repository:
// it can only make the batch built on them conflict.
func repoRecordOf(ctx context.Context, r *kv.Snapshot, id domain.RepoID) (repoScope, domain.RepoName, kv.Item, error) {
	if !validRepoID(id) {
		return "", domain.RepoName{}, kv.Item{}, domain.ErrNotFound
	}
	sc := scopeOf(id)
	if repoFenced(ctx, r, sc) {
		return "", domain.RepoName{}, kv.Item{}, domain.ErrNotFound
	}
	name, err := nameOfScope(ctx, r, sc)
	if err != nil {
		return "", domain.RepoName{}, kv.Item{}, err
	}
	item, ok := r.Get(ctx, repoKey(name))
	if !ok {
		return "", domain.RepoName{}, kv.Item{}, domain.ErrNotFound
	}
	_, cur, err := decodeRepoNameID(item.Value)
	if err != nil {
		return "", domain.RepoName{}, kv.Item{}, err
	}
	if cur != id {
		return "", domain.RepoName{}, kv.Item{}, domain.ErrNotFound
	}
	return sc, name, item, nil
}

// repoFencePrefix holds the deletion fence of a repository, repodel/<scope>.
// Delete writes it before it deletes the keys of the repository in chunks, and
// removes it with the repo/<name> record. Every write that names the
// repository requires it absent (guardRepoItem, repoScopes.fence), and a
// write that finds it is domain.ErrNotFound: no write of the repository
// commits between the chunks of Delete, so none recreates a key that an
// earlier chunk deleted and that the later ones no longer list (the indexes
// of a job updated in place, the blocks of an artifact).
const repoFencePrefix = "repodel/"

// repoFenceKey is the deletion fence of the repository of scope sc.
func repoFenceKey(sc repoScope) []byte { return sc.key(repoFencePrefix) }

// kvReader is a database or a snapshot.
type kvReader interface {
	Get(ctx context.Context, key []byte) (kv.Item, bool)
}

// repoFenced tells whether the repository of scope sc is being deleted.
func repoFenced(ctx context.Context, r kvReader, sc repoScope) bool {
	_, ok := r.Get(ctx, repoFenceKey(sc))
	return ok
}

// Create stores repo with an "absent" precondition: a repository with that
// name, or a concurrent Create that commits first, yields
// domain.ErrAlreadyExists. The ID must be able to name a scope (validRepoID,
// checked by encodeRepo) and be used by no other repository: Create reserves
// it in the same batch (repoIDKey), and an ID reserved already is
// domain.ErrConflict. A former name of another repository (rename/<name>) is
// free, but its record stays until ClaimName, so a creation rolled back
// before then keeps the redirect.
func (s *Store) Create(ctx context.Context, repo domain.Repo) error {
	return s.create(ctx, repo, false)
}

// CreateOnPush leaves former names available only to explicit creation.
func (s *Store) CreateOnPush(ctx context.Context, repo domain.Repo) error {
	return s.create(ctx, repo, true)
}

func (s *Store) create(ctx context.Context, repo domain.Repo, guardFormer bool) error {
	val, err := encodeRepo(repo)
	if err != nil {
		return err
	}
	key := repoKey(repo.Name)
	idKey := repoIDKey(scopeOf(repo.ID))
	for range repoMutationTries {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.createOnce(ctx, s.db.Snapshot(ctx), repo, val, guardFormer)
		if err == nil {
			return nil
		}
		if !errors.Is(err, kv.ErrConflict) {
			return fmt.Errorf("create repository %q: %w", repo.Name, err)
		}
		snap := s.db.Snapshot(ctx)
		_, named := snap.Get(ctx, key)
		_, used := snap.Get(ctx, idKey)
		switch {
		case named:
			return domain.ErrAlreadyExists
		case used:
			return fmt.Errorf("create repository %q: %w: its ID is used by another repository", repo.Name, domain.ErrConflict)
		}
		// CreateOnPush saw no rename record, and one was written meanwhile.
	}
	return fmt.Errorf("create repository %q: %w", repo.Name, domain.ErrConflict)
}

// createOnce is one attempt of Create, its record encoded as val, read from
// snap: kv.ErrConflict means a write committed since snap. With guardFormer,
// a rename record of the name refuses the creation.
func (s *Store) createOnce(ctx context.Context, snap *kv.Snapshot, repo domain.Repo, val []byte, guardFormer bool) error {
	key := repoKey(repo.Name)
	idKey := repoIDKey(scopeOf(repo.ID))
	var b kv.Batch
	b.RequireAbsent(key)
	b.RequireAbsent(idKey)
	if guardFormer {
		former := formerNameKey(repo.Name.String())
		if _, ok := snap.Get(ctx, former); ok {
			return domain.ErrNotFound
		}
		b.RequireAbsent(former)
	}
	b.Put(key, val)
	b.Put(idKey, []byte(repo.Name.String()))
	_, err := s.db.Apply(ctx, &b)
	return err
}

// ClaimName removes the rename record of the current name of the repository
// of ID id, and its entry in the reverse index of the repository it points
// to (reclaimFormerName), in one batch that requires the repository live.
func (s *Store) ClaimName(ctx context.Context, id domain.RepoID) error {
	for range repoMutationTries {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.claimOnce(ctx, s.db.Snapshot(ctx), id)
		if !errors.Is(err, kv.ErrConflict) {
			return err
		}
	}
	return fmt.Errorf("claim the name of repository %s: %w", id, domain.ErrConflict)
}

// claimOnce is one attempt of ClaimName, read from snap: kv.ErrConflict
// means a write committed since snap.
func (s *Store) claimOnce(ctx context.Context, snap *kv.Snapshot, id domain.RepoID) error {
	sc, name, _, err := repoRecordOf(ctx, snap, id)
	if err != nil {
		return err
	}
	if _, ok := snap.Get(ctx, formerNameKey(name.String())); !ok {
		return nil
	}
	reservation, ok := snap.Get(ctx, repoIDKey(sc))
	if !ok {
		return domain.ErrNotFound
	}
	var b kv.Batch
	b.RequireVersion(repoIDKey(sc), reservation.Version)
	b.RequireAbsent(repoFenceKey(sc))
	others := otherHistories{}
	reclaimFormerName(ctx, snap, &b, name, nil, id, others)
	others.write(&b)
	_, err = s.db.Apply(ctx, &b)
	return err
}

// Get returns the repository or domain.ErrNotFound.
func (s *Store) Get(ctx context.Context, name domain.RepoName) (domain.Repo, error) {
	item, ok := s.db.Get(ctx, repoKey(name))
	if !ok {
		return domain.Repo{}, domain.ErrNotFound
	}
	return decodeRepo(item.Value)
}

// GetByID returns the repository of ID id, found through its ID reservation
// (nameOfScope) in one snapshot. It is domain.ErrNotFound when no repository
// has that ID: unknown, deleted (even when its name was taken again), or being
// deleted (fenced).
func (s *Store) GetByID(ctx context.Context, id domain.RepoID) (domain.Repo, error) {
	if !validRepoID(id) {
		return domain.Repo{}, domain.ErrNotFound
	}
	snap := s.db.Snapshot(ctx)
	sc := scopeOf(id)
	if repoFenced(ctx, snap, sc) {
		return domain.Repo{}, domain.ErrNotFound
	}
	name, err := nameOfScope(ctx, snap, sc)
	if err != nil {
		return domain.Repo{}, err
	}
	item, ok := snap.Get(ctx, repoKey(name))
	if !ok {
		return domain.Repo{}, domain.ErrNotFound
	}
	repo, err := decodeRepo(item.Value)
	if err != nil {
		return domain.Repo{}, err
	}
	if repo.ID != id {
		return domain.Repo{}, domain.ErrNotFound
	}
	return repo, nil
}

// List returns every repository ordered by name.
func (s *Store) List(ctx context.Context) ([]domain.Repo, error) {
	var repos []domain.Repo
	for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(repoPrefix)) {
		repo, err := decodeRepo(item.Value)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		repos = append(repos, repo)
	}
	return repos, nil
}

const repoMutationTries = 8

// MutateForRepo applies a retry-safe mutation, under the version it read, to
// the repository of ID id, found by its ID (repoRecordOf) on every attempt:
// name only names it in the errors, so a repository renamed since the caller
// read it is still mutated. Every attempt checks the deletion fence
// (repoFenceKey) and its batch requires it absent and the record at the
// version read: a repository missing, being deleted, or deleted (even when
// created again under the name) is domain.ErrNotFound, on the first attempt
// as on a retry. fn may change neither the name nor the ID.
func (s *Store) MutateForRepo(ctx context.Context, name domain.RepoName, id domain.RepoID, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
	for range repoMutationTries {
		if err := ctx.Err(); err != nil {
			return domain.Repo{}, err
		}
		sc, cur, item, err := repoRecordOf(ctx, s.db.Snapshot(ctx), id)
		if err != nil {
			return domain.Repo{}, err
		}
		repo, err := decodeRepo(item.Value)
		if err != nil {
			return domain.Repo{}, err
		}
		changed, err := fn(&repo)
		if err != nil {
			return domain.Repo{}, err
		}
		if repo.Name != cur {
			return domain.Repo{}, fmt.Errorf("mutate repository name: %w", domain.ErrInvalidName)
		}
		if repo.ID != id {
			return domain.Repo{}, fmt.Errorf("mutate repository ID: %w", domain.ErrInvalid)
		}
		if !changed {
			return decodeRepo(item.Value)
		}
		val, err := encodeRepo(repo)
		if err != nil {
			return domain.Repo{}, err
		}
		var b kv.Batch
		b.RequireVersion(repoKey(cur), item.Version)
		b.RequireAbsent(repoFenceKey(sc))
		b.Put(repoKey(cur), val)
		if _, err := s.db.Apply(ctx, &b); err != nil {
			if errors.Is(err, kv.ErrConflict) {
				continue
			}
			return domain.Repo{}, fmt.Errorf("mutate repository %q: %w", name, err)
		}
		return decodeRepo(val)
	}
	return domain.Repo{}, domain.ErrConflict
}

// guardRepoIDScope makes the batch depend on the repository of ID id, found
// by its ID (repoRecordOf): it requires its repo/<name> record to be at the
// version just read and rewrites it, which gives it a new version, and
// requires the repository not to be fenced for deletion (repoFenceKey).
// Every write that adds a key under the repository (a merge request, a
// comment, a read position, a CI run, job or check, a release) goes through
// it or guards the record it read the same way (guardRepoItem), so that
//
//   - such a write fails with domain.ErrNotFound once the repository is deleted,
//     or while Delete removes it, and leaves no key that a repository created
//     again under the name would inherit;
//   - Store.Delete, which requires the version of the repository key it listed
//     the keys at, notices a write that got in after the listing and lists again;
//   - a rename, which moves the record to another name, makes the batch
//     conflict, and the next attempt finds the record under the new name.
//
// It returns the scope of the ID, which names the keys of the batch, and
// domain.ErrNotFound when no repository has that ID (an empty one included)
// or it is being deleted.
func guardRepoIDScope(ctx context.Context, db *kv.DB, b *kv.Batch, id domain.RepoID) (repoScope, error) {
	sc, name, item, err := repoRecordOf(ctx, db.Snapshot(ctx), id)
	if err != nil {
		return "", err
	}
	guardRepoItem(b, name, sc, item)
	return sc, nil
}

// guardRepoItem is guardRepoIDScope for a repository record item of scope sc
// read already: the batch requires item at its version, rewrites it, and
// requires the repository not to be fenced for deletion.
func guardRepoItem(b *kv.Batch, name domain.RepoName, sc repoScope, item kv.Item) {
	b.RequireVersion(repoKey(name), item.Version)
	b.Put(repoKey(name), item.Value)
	b.RequireAbsent(repoFenceKey(sc))
}

// deleteChunk is how many keys of the repository one batch of Delete deletes
// before the last one, which also removes the repository record, its ID
// reservation and its fence.
const deleteChunk = 1000

// deleteTries bounds the attempts of Delete to fence the repository, and its
// listings: a listing is repeated when a metadata write to the repository got
// in after it, or its record moved (created again under the name, renamed).
const deleteTries = 32

// Delete removes the repository of ID id and everything keyed to it: its
// merge requests, issues, CI records, releases, settings and the other
// families of repoDataFamilies. The repository is found by its ID
// (deleteTarget): name only names it in the errors, and a repository renamed
// since the caller read it is deleted under its current name. The Git data is
// moved to the trash by the caller; the metadata is not kept anywhere, so a
// repository created again under the same name starts clean, with its numbers
// starting at 1. A missing repository is not an error. A name that names
// another repository (deleted and created again) is domain.ErrNotFound and
// deletes nothing: Delete never removes a repository other than the one of ID
// id. An empty id is domain.ErrInvalid.
//
// Delete first fences the repository (fenceRepo): from then on every write
// of the repository fails with domain.ErrNotFound. The keys are then deleted
// in chunks, each key after the keys reached only through it, and the
// repository record goes with the last chunk, together with its ID
// reservation and the fence (repoRecordKeys): a
// delete that fails half way leaves the repository, fenced, which the caller
// can delete again. The last batch requires the repository key at the version
// the keys were listed at: a metadata write that got in after the listing
// makes it fail and the keys are listed again.
func (s *Store) Delete(ctx context.Context, name domain.RepoName, id domain.RepoID) error {
	if id == "" {
		return fmt.Errorf("delete repository data of %q: %w: no repository ID", name, domain.ErrInvalid)
	}
	for range deleteTries {
		sc, err := s.fenceRepo(ctx, name, id)
		if err != nil {
			return fmt.Errorf("delete repository data of %q: %w", name, err)
		}
		if sc == "" {
			return nil // gone already
		}
		err = s.deleteFenced(ctx, name, sc)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("delete repository data of %q: %w", name, err)
		}
		return nil
	}
	return fmt.Errorf("delete repository data of %q: %w", name, domain.ErrConflict)
}

// deleteTarget finds the repository of ID id for Delete, fenced or not, in
// one snapshot: its current name, read from its ID reservation (nameOfScope),
// and its repo/<name> record. When no record under the reservation has that
// ID, name decides, as it did before the reservation: found is false when no
// repository has that name (gone already), and a repository of another ID
// under it is domain.ErrNotFound.
func deleteTarget(ctx context.Context, r *kv.Snapshot, name domain.RepoName, id domain.RepoID) (cur domain.RepoName, item kv.Item, found bool, err error) {
	if validRepoID(id) {
		cur, err = nameOfScope(ctx, r, scopeOf(id))
		switch {
		case err == nil:
			if item, ok := r.Get(ctx, repoKey(cur)); ok {
				if _, got, err := decodeRepoNameID(item.Value); err == nil && got == id {
					return cur, item, true, nil
				}
			}
		case !errors.Is(err, domain.ErrNotFound):
			return domain.RepoName{}, kv.Item{}, false, err
		}
	}
	item, ok := r.Get(ctx, repoKey(name))
	if !ok {
		return domain.RepoName{}, kv.Item{}, false, nil
	}
	sc, err := scopeOfItem(item)
	if err != nil {
		return domain.RepoName{}, kv.Item{}, false, err
	}
	if sc.id() != id {
		return domain.RepoName{}, kv.Item{}, false, domain.ErrNotFound
	}
	return name, item, true, nil
}

// fenceRepo writes the deletion fence of the repository of ID id
// (repoFenceKey), found by deleteTarget, unless it is there already, and
// returns its scope. The batch requires the record it read
// the ID from, so that the fence never names a repository created again under
// the name meanwhile. A missing repository is not fenced: "". One with
// another ID under name is not fenced either: domain.ErrNotFound.
func (s *Store) fenceRepo(ctx context.Context, name domain.RepoName, id domain.RepoID) (repoScope, error) {
	for range deleteTries {
		cur, item, found, err := deleteTarget(ctx, s.db.Snapshot(ctx), name, id)
		if err != nil || !found {
			return "", err
		}
		sc := scopeOf(id)
		if repoFenced(ctx, s.db, sc) {
			return sc, nil
		}
		var b kv.Batch
		b.RequireVersion(repoKey(cur), item.Version)
		b.RequireAbsent(repoFenceKey(sc))
		b.Put(repoFenceKey(sc), nil)
		_, err = s.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return "", err
		}
		return sc, nil
	}
	return "", domain.ErrConflict
}

// deleteFenced lists the keys of the repository fenced under sc and deletes
// them in chunks, then the record and the fence. The record is found under
// the current name of the repository, read from its ID reservation; name,
// the one the caller knows, only when the reservation is gone. kv.ErrConflict
// means the repository changed since the listing: fence it again and list
// again.
func (s *Store) deleteFenced(ctx context.Context, name domain.RepoName, sc repoScope) error {
	snap := s.db.Snapshot(ctx)
	if cur, err := nameOfScope(ctx, snap, sc); err == nil {
		name = cur
	}
	repoItem, repoOK := snap.Get(ctx, repoKey(name))
	var fence kv.Item
	if repoOK {
		got, err := scopeOfItem(repoItem)
		if err != nil {
			return err
		}
		var fenced bool
		if fence, fenced = snap.Get(ctx, repoFenceKey(got)); got != sc || !fenced {
			return kv.ErrConflict // created again under the name: fence the new one
		}
	}
	keys, err := repoDataKeys(ctx, snap, name)
	if err != nil {
		return err
	}
	// The keys are snap's own (repoDataKeys): it stays reachable until the
	// last batch has copied them.
	defer runtime.KeepAlive(snap)
	// Every chunk but the last deletes keys only: the fence keeps the
	// writes of the repository out until the last one.
	for len(keys) > deleteChunk {
		var b kv.Batch
		for _, k := range keys[:deleteChunk] {
			b.Delete(k)
		}
		if _, err := s.db.Apply(ctx, &b); err != nil {
			return err
		}
		keys = keys[deleteChunk:]
	}
	var b kv.Batch
	if repoOK {
		b.RequireVersion(repoKey(name), repoItem.Version)
		b.RequireVersion(repoFenceKey(sc), fence.Version)
	} else {
		b.RequireAbsent(repoKey(name))
	}
	for _, k := range keys {
		b.Delete(k)
	}
	stageFormerNamesDelete(ctx, snap, &b, sc)
	for _, k := range repoRecordKeys(name, sc) {
		b.Delete(k)
	}
	_, err = s.db.Apply(ctx, &b)
	return err
}

// repoRecordKeys are the keys of the repository itself, which the last batch
// of Delete removes after every other key (repoDataKeys): its repo/<name>
// record and, under its scope sc ("" for a missing repository: none), its ID
// reservation, the reverse index of its rename records (formerNamesKey, whose
// records stageFormerNamesDelete removes in the same batch) and its deletion
// fence.
func repoRecordKeys(name domain.RepoName, sc repoScope) [][]byte {
	if sc == "" {
		return [][]byte{repoKey(name)}
	}
	return [][]byte{repoKey(name), repoIDKey(sc), formerNamesKey(sc), repoFenceKey(sc)}
}

// repoKeyShape tells how the keys of a family name their repository.
type repoKeyShape uint8

const (
	repoKeyAlone  repoKeyShape = iota // <prefix><name or scope>: one key per repository
	repoKeyNested                     // <prefix><name or scope>/<rest>
)

// repoDataFamily is one family of per-repository keys, which Delete removes
// with the repository.
type repoDataFamily struct {
	prefix string
	shape  repoKeyShape
	// byScope tells that the keys name the repository by its scope (see
	// repoScope) instead of its name: the family is in rekeyFamilies.
	byScope bool
	// globals are the prefixes of the keys named by a global ID (run, job,
	// token, artifact, release) that go with a record of the family, and
	// dependents lists them for one record (key, item), each key after the
	// keys reached only through it.
	globals    []string
	dependents func(ctx context.Context, snap *kv.Snapshot, key []byte, item kv.Item) [][]byte
}

// repoDataScan is a family of keys named by a global ID whose records name
// their repository, by its ID, in the value only: Delete scans it whole.
type repoDataScan struct {
	prefix string
	owns   func(item kv.Item, sc repoScope) bool
}

// repoDataFamilies is the inventory of the per-repository keys, in the order
// Delete removes them. The traffic unique keys come before the aggregates, so
// that a chunked delete interrupted half way never leaves unique markers
// without their aggregates.
var repoDataFamilies = []repoDataFamily{
	// Merge requests.
	{prefix: mrPrefix, shape: repoKeyNested, byScope: true},
	{prefix: commentPrefix, shape: repoKeyNested, byScope: true},
	{prefix: readPrefix, shape: repoKeyNested, byScope: true},
	{prefix: mrOpenPrefix, shape: repoKeyNested, byScope: true},
	{prefix: mrTargetPrefix, shape: repoKeyNested, byScope: true},
	{prefix: mrRefPrefix, shape: repoKeyNested, byScope: true},
	{prefix: mergePrefix, shape: repoKeyNested, byScope: true},
	{prefix: seqPrefix, shape: repoKeyAlone, byScope: true},
	// Issues.
	{prefix: issueEventPrefix, shape: repoKeyNested, byScope: true},
	{prefix: mrEventPrefix, shape: repoKeyNested, byScope: true},
	{prefix: issuePrefix, shape: repoKeyNested, byScope: true},
	{prefix: issueCommentPrefix, shape: repoKeyNested, byScope: true},
	{prefix: issueOpenPrefix, shape: repoKeyNested, byScope: true},
	{prefix: issueRefPrefix, shape: repoKeyNested, byScope: true},
	{prefix: pendingPrefix, shape: repoKeyNested, byScope: true},
	// CI.
	{prefix: runPrefix, shape: repoKeyNested, byScope: true, globals: runGlobals, dependents: runDependents},
	{prefix: repoTokenRepoPrefix, shape: repoKeyNested, byScope: true, globals: repoTokenGlobals, dependents: repoTokenDependents},
	{prefix: artifactPrefix, shape: repoKeyNested, byScope: true, globals: []string{artifactIDPrefix, artifactBlkPrefix}, dependents: artifactDependents},
	{prefix: artifactUsePrefix, shape: repoKeyAlone, byScope: true},
	{prefix: checkPrefix, shape: repoKeyNested, byScope: true},
	{prefix: runNumPrefix, shape: repoKeyNested, byScope: true},
	{prefix: implicitConcurPrefix, shape: repoKeyNested, byScope: true},
	{prefix: implicitMarkPrefix, shape: repoKeyNested, byScope: true},
	{prefix: concurPrefix, shape: repoKeyNested, byScope: true},
	{prefix: concurMarkPrefixAll, shape: repoKeyNested, byScope: true},
	{prefix: refTipPrefix, shape: repoKeyNested, byScope: true},
	{prefix: workflowOffPrefix, shape: repoKeyNested, byScope: true},
	// Releases.
	{prefix: relUsePrefix, shape: repoKeyAlone, byScope: true},
	{prefix: relLatestPrefix, shape: repoKeyAlone, byScope: true},
	{prefix: relPrefix, shape: repoKeyNested, byScope: true},
	{prefix: relTagPrefix, shape: repoKeyNested, byScope: true},
	{prefix: relAssetsPrefix, shape: repoKeyNested, byScope: true},
	// Attachments.
	{prefix: attachmentPrefix, shape: repoKeyNested, byScope: true, globals: []string{attachmentIDPrefix}, dependents: attachmentDependents},
	{prefix: attachmentUsagePrefix, shape: repoKeyAlone, byScope: true},
	// CI settings: the repository's own and its environments'.
	{prefix: secretPrefix + "r/", shape: repoKeyNested, byScope: true},
	{prefix: variablePrefix + "r/", shape: repoKeyNested, byScope: true},
	{prefix: secretPrefix + "e/", shape: repoKeyNested, byScope: true},
	{prefix: variablePrefix + "e/", shape: repoKeyNested, byScope: true},
	{prefix: envPrefix, shape: repoKeyNested, byScope: true},
	// Mirror, dependencies (dseen/ is global and stays), languages, traffic.
	{prefix: mirrorRepoPrefix, shape: repoKeyAlone, byScope: true},
	{prefix: mirrorStatePrefix, shape: repoKeyAlone, byScope: true},
	{prefix: mirrorSnapshotPrefix, shape: repoKeyAlone, byScope: true},
	{prefix: depsPendPrefix, shape: repoKeyAlone, byScope: true},
	{prefix: depsIgnPrefix, shape: repoKeyNested, byScope: true},
	{prefix: languagesPrefix, shape: repoKeyAlone, byScope: true},
	{prefix: trafficUniquePrefix, shape: repoKeyNested, byScope: true},
	{prefix: trafficAggPrefix, shape: repoKeyNested, byScope: true},
}

// repoDataScans are the scanned families of Delete.
var repoDataScans = []repoDataScan{
	{prefix: relAssetPrefix, owns: releaseAssetOf},
}

// records yields the keys of the family that belong to the repository: seg is
// its name, or its scope for a family byScope.
func (f repoDataFamily) records(ctx context.Context, snap *kv.Snapshot, seg string) iter.Seq2[[]byte, kv.Item] {
	if f.shape == repoKeyAlone {
		return func(yield func([]byte, kv.Item) bool) {
			key := []byte(f.prefix + seg)
			if item, ok := snap.Get(ctx, key); ok {
				yield(key, item)
			}
		}
	}
	return snap.Prefix(ctx, []byte(f.prefix+seg+"/"))
}

// repoDataKeys lists every key of snap that belongs to the repository, except
// its repo/<name> record: the inventory of Delete, read from repoDataFamilies
// and repoDataScans. Every key comes after the keys reached only through it,
// recursively (a record after its dependents, a job after its indexes, a token
// record after its entries): a chunked delete interrupted anywhere keeps a key
// that lists the rest again. The families byScope are listed under the scope
// of the repo/<name> record of snap; with no such record, they have no key.
//
// The keys of the families and scans are those of snap, not copies (a store
// holds far more traffic keys than any other): they stay valid while snap is
// reachable, and the caller must keep it so until it is done with them.
func repoDataKeys(ctx context.Context, snap *kv.Snapshot, name domain.RepoName) ([][]byte, error) {
	sc, found, err := lookupScope(ctx, snap, name)
	if err != nil {
		return nil, err
	}
	var keys [][]byte
	for _, f := range repoDataFamilies {
		seg := name.String()
		if f.byScope {
			if !found {
				continue
			}
			seg = string(sc)
		}
		for key, item := range f.records(ctx, snap, seg) {
			if f.dependents != nil {
				keys = append(keys, f.dependents(ctx, snap, key, item)...)
			}
			keys = append(keys, key)
		}
	}
	if !found {
		return keys, nil
	}
	for _, scan := range repoDataScans {
		for key, item := range snap.Prefix(ctx, []byte(scan.prefix)) {
			if scan.owns(item, sc) {
				keys = append(keys, key)
			}
		}
	}
	return keys, nil
}

func encodeRepo(r domain.Repo) ([]byte, error) {
	if r.Name.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	if !validRepoID(r.ID) {
		return nil, fmt.Errorf("%w: repository %s has no valid ID: %q", domain.ErrInvalid, r.Name, r.ID)
	}
	if !utf8.ValidString(r.Description) {
		return nil, errors.New("repository description is not valid UTF-8")
	}
	vis, err := encodeVisibility(r.Visibility)
	if err != nil {
		return nil, err
	}
	// Store defaults explicitly so future default changes do not alter stored repositories.
	settings := r.EffectiveSettings()
	pbSettings, err := encodeSettings(settings)
	if err != nil {
		return nil, err
	}
	pb := &storagepb.Repo{
		Name:        r.Name.String(),
		Id:          string(r.ID),
		Description: r.Description,
		Topics:      r.Topics,
		Visibility:  vis,
		CreatedAt:   encodeTime(r.CreatedAt),
		PushedAt:    encodeTime(r.PushedAt),
		ActiveAt:    encodeTime(r.ActiveAt),
		Archived:    r.Archived,
		Settings:    pbSettings,
	}
	return mustMarshal(pb), nil
}

func decodeRepo(val []byte) (domain.Repo, error) {
	var pb storagepb.Repo
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.Repo{}, fmt.Errorf("decode repository: %w", err)
	}
	name, err := domain.ParseRepoName(pb.GetName())
	if err != nil {
		return domain.Repo{}, fmt.Errorf("decode repository: %w", err)
	}
	id, err := domain.ParseRepoID(pb.GetId())
	if err != nil {
		return domain.Repo{}, fmt.Errorf("decode repository: %w", err)
	}
	return domain.Repo{
		Name:        name,
		ID:          id,
		Description: pb.GetDescription(),
		Topics:      slices.Clone(pb.GetTopics()),
		Visibility:  decodeVisibility(pb.GetVisibility()),
		CreatedAt:   decodeTime(pb.GetCreatedAt()),
		PushedAt:    decodeTime(pb.GetPushedAt()),
		ActiveAt:    decodeTime(pb.GetActiveAt()),
		Archived:    pb.GetArchived(),
		Settings:    decodeSettings(pb.GetSettings()),
	}, nil
}

func encodeVisibility(v domain.Visibility) (storagepb.Visibility, error) {
	switch v {
	case domain.VisibilityPublic:
		return storagepb.Visibility_VISIBILITY_PUBLIC, nil
	case domain.VisibilityPrivate:
		return storagepb.Visibility_VISIBILITY_PRIVATE, nil
	}
	return storagepb.Visibility_VISIBILITY_UNSPECIFIED, fmt.Errorf("%w: %q", domain.ErrInvalidVisibility, v)
}

// decodeVisibility maps anything but public to private, including the
// unspecified value and values from a newer schema: the safe side.
func decodeVisibility(v storagepb.Visibility) domain.Visibility {
	if v == storagepb.Visibility_VISIBILITY_PUBLIC {
		return domain.VisibilityPublic
	}
	return domain.VisibilityPrivate
}

func encodeTime(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func decodeTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

// upgradeRepoIDs adds IDs without changing any other stored repository
// fields. It commits in chunks (upgradeChunks) and skips the repositories that
// already have an ID, so it resumes after a crash.
func (s *Store) upgradeRepoIDs(ctx context.Context) error {
	c := upgradeChunks{db: s.db}
	for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(repoPrefix)) {
		var repo storagepb.Repo
		if err := proto.Unmarshal(item.Value, &repo); err != nil {
			return fmt.Errorf("decode %s for repository ID upgrade: %w", key, err)
		}
		if repo.GetId() != "" {
			continue
		}
		repo.Id = string(domain.NewRepoID())
		c.put(key, item.Version, mustMarshal(&repo))
		if err := c.next(ctx); err != nil {
			return err
		}
	}
	return c.flush(ctx)
}

// repoScopes resolves the scopes of the repositories one batch writes under,
// by their IDs. Each repository is read once, through its ID reservation
// (repoRecordOf): the keys of the batch are named by the scope of the ID, and
// guard requires the repo/<name> record read then at the version read (see
// guardRepoIDScope), so a batch never writes under the scope of a repository
// it does not require, and a rename (which moves the record) makes it
// conflict rather than fail.
type repoScopes struct {
	db  *kv.DB
	got map[domain.RepoID]scopedRepo
}

type scopedRepo struct {
	sc   repoScope
	name domain.RepoName
	item kv.Item
}

func newRepoScopes(db *kv.DB) *repoScopes {
	return &repoScopes{db: db, got: map[domain.RepoID]scopedRepo{}}
}

// scope returns the scope of the repository of ID id, or domain.ErrNotFound
// when no repository has it or it is being deleted (repoFenceKey).
func (r *repoScopes) scope(ctx context.Context, id domain.RepoID) (repoScope, error) {
	if s, ok := r.got[id]; ok {
		return s.sc, nil
	}
	sc, name, item, err := repoRecordOf(ctx, r.db.Snapshot(ctx), id)
	if err != nil {
		return "", err
	}
	r.got[id] = scopedRepo{sc: sc, name: name, item: item}
	return sc, nil
}

// read reads the repository of ID id for its deletion fence (fence), for a
// write whose keys are not named by its scope (a job, an annotation). A
// missing repository is domain.ErrNotFound only when required, or when it is
// being deleted or was replaced: name, the name the record of the write
// carries, now names another repository (replacedUnder). Otherwise a key
// stored already of a repository that is gone was left by no Delete, which
// removes the record last, and its own preconditions decide.
func (r *repoScopes) read(ctx context.Context, id domain.RepoID, name domain.RepoName, required bool) error {
	_, err := r.scope(ctx, id)
	if required || !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if (validRepoID(id) && repoFenced(ctx, r.db, scopeOf(id))) || replacedUnder(ctx, r.db, name, id) {
		return err
	}
	return nil
}

// replacedUnder tells, for a repository of ID id that no longer exists,
// whether name now names another one: the repository was deleted and
// another created under its name. It only tells a replaced repository from a
// gone one, for the error of a write that found no repository of ID id; the
// scope of a write never comes from it.
func replacedUnder(ctx context.Context, r kvReader, name domain.RepoName, id domain.RepoID) bool {
	if name.IsZero() {
		return false
	}
	item, ok := r.Get(ctx, repoKey(name))
	if !ok {
		return false
	}
	_, cur, err := decodeRepoNameID(item.Value)
	return err != nil || cur != id
}

// fence makes the batch require that no repository read so far is fenced for
// deletion: every batch staged through repoScopes calls it, whether it
// guards the records or not, so that no write lands between the chunks of
// Delete.
func (r *repoScopes) fence(b *kv.Batch) {
	for _, s := range r.got {
		b.RequireAbsent(repoFenceKey(s.sc))
	}
}

// fenced tells whether a repository read so far is now fenced for deletion:
// a batch that failed on its fence is domain.ErrNotFound.
func (r *repoScopes) fenced(ctx context.Context) bool {
	for _, s := range r.got {
		if repoFenced(ctx, r.db, s.sc) {
			return true
		}
	}
	return false
}

// guard stages the guard of the repository of ID id (guardRepoIDScope) on the
// record its scope was read from.
func (r *repoScopes) guard(ctx context.Context, b *kv.Batch, id domain.RepoID) error {
	if _, err := r.scope(ctx, id); err != nil {
		return err
	}
	s := r.got[id]
	guardRepoItem(b, s.name, s.sc, s.item)
	return nil
}

// onlyRecordsMoved tells, after a batch guarded on ids failed, whether the
// guarded records explain it: every one of those repositories still exists,
// and the record of at least one has another version or another name (a
// metadata write, a rename). It is false when a repository is gone, or when
// none of them moved, so that the conflict came from another precondition of
// the batch.
func (r *repoScopes) onlyRecordsMoved(ctx context.Context, ids map[domain.RepoID]bool) bool {
	moved := false
	snap := r.db.Snapshot(ctx)
	for id := range ids {
		was, ok := r.got[id]
		if !ok {
			return false
		}
		_, name, item, err := repoRecordOf(ctx, snap, id)
		if err != nil {
			return false
		}
		if name != was.name || item.Version != was.item.Version {
			moved = true
		}
	}
	return moved
}

// writePinnedRepoID is the retry loop of a write keyed by the scope of the
// repository of ID id: every attempt guards that ID (guardRepoIDScope), lets
// stage add the writes under its scope and applies the batch. The write is
// domain.ErrNotFound once no repository has the ID (deleted, even when
// created again under the name, or being deleted), on the first attempt as on
// a retry; a rename only makes an attempt conflict. A conflict is retried up
// to tries attempts, then domain.ErrConflict; what and repo (the name the
// caller knows) prefix the errors.
func writePinnedRepoID(ctx context.Context, db *kv.DB, repo domain.RepoName, id domain.RepoID, tries int, what string, stage func(b *kv.Batch, sc repoScope) error) error {
	for range tries {
		var b kv.Batch
		sc, err := guardRepoIDScope(ctx, db, &b, id)
		if err != nil {
			return err
		}
		if err := stage(&b, sc); err != nil {
			return err
		}
		_, err = db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s of %q: %w", what, repo, err)
		}
		return nil
	}
	return fmt.Errorf("%s of %q: %w", what, repo, domain.ErrConflict)
}
