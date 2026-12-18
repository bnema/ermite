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
func liveScope(ctx context.Context, r kvReader, id domain.RepoID) (sc repoScope, name domain.RepoName, found bool, err error) {
	if !validRepoID(id) {
		return "", domain.RepoName{}, false, nil
	}
	sc = scopeOf(id)
	if repoFenced(ctx, r, sc) {
		return "", domain.RepoName{}, false, nil
	}
	name, err = nameOfScope(ctx, r, sc)
	if errors.Is(err, domain.ErrNotFound) {
		return "", domain.RepoName{}, false, nil
	}
	if err != nil {
		return "", domain.RepoName{}, false, err
	}
	item, ok := r.Get(ctx, repoKey(name))
	if !ok {
		return "", domain.RepoName{}, false, nil
	}
	_, cur, err := decodeRepoNameID(item.Value)
	if err != nil {
		return "", domain.RepoName{}, false, err
	}
	if cur != id {
		return "", domain.RepoName{}, false, nil
	}
	return sc, name, true, nil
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
// domain.ErrConflict.
func (s *Store) Create(ctx context.Context, repo domain.Repo) error {
	val, err := encodeRepo(repo)
	if err != nil {
		return err
	}
	key := repoKey(repo.Name)
	idKey := repoIDKey(scopeOf(repo.ID))
	var b kv.Batch
	b.RequireAbsent(key)
	b.RequireAbsent(idKey)
	b.Put(key, val)
	b.Put(idKey, []byte(repo.Name.String()))
	if _, err := s.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			snap := s.db.Snapshot(ctx)
			_, named := snap.Get(ctx, key)
			if _, used := snap.Get(ctx, idKey); used && !named {
				return fmt.Errorf("create repository %q: %w: its ID %s is used by another repository", repo.Name, domain.ErrConflict, repo.ID)
			}
			return domain.ErrAlreadyExists
		}
		return fmt.Errorf("create repository %q: %w", repo.Name, err)
	}
	return nil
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
// the repository of ID id named name. Every attempt checks that ID and the
// deletion fence (repoFenceKey) and its batch requires both: a repository
// missing, being deleted, or deleted and created again under the name is
// domain.ErrNotFound, on the first attempt as on a retry.
func (s *Store) MutateForRepo(ctx context.Context, name domain.RepoName, id domain.RepoID, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
	key := repoKey(name)
	for range repoMutationTries {
		if err := ctx.Err(); err != nil {
			return domain.Repo{}, err
		}
		item, ok := s.db.Get(ctx, key)
		if !ok {
			return domain.Repo{}, domain.ErrNotFound
		}
		repo, err := decodeRepo(item.Value)
		if err != nil {
			return domain.Repo{}, err
		}
		if id == "" || repo.ID != id || repoFenced(ctx, s.db, scopeOf(id)) {
			return domain.Repo{}, domain.ErrNotFound
		}
		changed, err := fn(&repo)
		if err != nil {
			return domain.Repo{}, err
		}
		if repo.Name != name {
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
		b.RequireVersion(key, item.Version)
		b.RequireAbsent(repoFenceKey(scopeOf(id)))
		b.Put(key, val)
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

// guardRepoScope makes the batch depend on the repository: it requires the
// repository key to be at the version just read and rewrites it, which gives it
// a new version, and requires the repository not to be fenced for deletion
// (repoFenceKey). Every write that adds a key under the repository (a merge
// request, a comment, a read position, a CI run, job or check, a release)
// goes through it or guards the record it read the same way (guardRepoItem),
// so that
//
//   - such a write fails with domain.ErrNotFound once the repository is deleted,
//     or while Delete removes it, and leaves no key that a repository created
//     again under the name would inherit;
//   - Store.Delete, which requires the version of the repository key it listed
//     the keys at, notices a write that got in after the listing and lists again.
//
// It returns the scope of the record it guards on, so that the keys of the
// batch name the repository the batch requires, and domain.ErrNotFound when
// the repository does not exist or is being deleted.
func guardRepoScope(ctx context.Context, db *kv.DB, b *kv.Batch, repo domain.RepoName) (repoScope, error) {
	item, ok := db.Get(ctx, repoKey(repo))
	if !ok {
		return "", domain.ErrNotFound
	}
	sc, err := scopeOfItem(repo, item)
	if err != nil {
		return "", err
	}
	if repoFenced(ctx, db, sc) {
		return "", domain.ErrNotFound
	}
	guardRepoItem(b, repo, sc, item)
	return sc, nil
}

// guardRepoIDScope is guardRepoScope for a write authorized on the repository
// of ID id: a repository that no longer has that ID (deleted and created again
// under the name) is domain.ErrNotFound, like a missing one.
func guardRepoIDScope(ctx context.Context, db *kv.DB, b *kv.Batch, repo domain.RepoName, id domain.RepoID) (repoScope, error) {
	sc, err := guardRepoScope(ctx, db, b, repo)
	if err != nil {
		return "", err
	}
	if id == "" || sc.id() != id {
		return "", domain.ErrNotFound
	}
	return sc, nil
}

// guardRepoItem is guardRepoScope for a repository record item of scope sc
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
// in after it, or the name names another repository than the one fenced.
const deleteTries = 32

// Delete removes the repository of ID id named name and everything keyed to
// it: its merge requests, issues, CI records, releases, settings and the other
// families of repoDataFamilies. The Git data is moved to the trash by the
// caller; the metadata is not kept anywhere, so a repository created again
// under the same name starts clean, with its numbers starting at 1. A missing
// repository is not an error. A name that names another repository (deleted
// and created again) is domain.ErrNotFound and deletes nothing: Delete never
// removes a repository other than the one of ID id. An empty id is
// domain.ErrInvalid.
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

// fenceRepo writes the deletion fence of the repository of ID id named name
// (repoFenceKey), unless it is there already, and returns its scope. The batch
// requires the record it read the ID from, so that the fence never names a
// repository created again under the name meanwhile. A missing repository is
// not fenced: "". One with another ID is not fenced either: domain.ErrNotFound.
func (s *Store) fenceRepo(ctx context.Context, name domain.RepoName, id domain.RepoID) (repoScope, error) {
	for range deleteTries {
		item, ok := s.db.Get(ctx, repoKey(name))
		if !ok {
			return "", nil
		}
		sc, err := scopeOfItem(name, item)
		if err != nil {
			return "", err
		}
		if sc.id() != id {
			return "", domain.ErrNotFound
		}
		if repoFenced(ctx, s.db, sc) {
			return sc, nil
		}
		var b kv.Batch
		b.RequireVersion(repoKey(name), item.Version)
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

// deleteFenced lists the keys of the repository fenced under sc ("" for a
// missing repository) and deletes them in chunks, then the record and the
// fence. kv.ErrConflict means the repository changed since the listing: fence
// it again and list again.
func (s *Store) deleteFenced(ctx context.Context, name domain.RepoName, sc repoScope) error {
	snap := s.db.Snapshot(ctx)
	repoItem, repoOK := snap.Get(ctx, repoKey(name))
	var fence kv.Item
	if repoOK {
		got, err := scopeOfItem(name, repoItem)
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
	for _, k := range repoRecordKeys(name, sc) {
		b.Delete(k)
	}
	_, err = s.db.Apply(ctx, &b)
	return err
}

// repoRecordKeys are the keys of the repository itself, which the last batch
// of Delete removes after every other key (repoDataKeys): its repo/<name>
// record and, under its scope sc ("" for a missing repository: none), its ID
// reservation and its deletion fence.
func repoRecordKeys(name domain.RepoName, sc repoScope) [][]byte {
	if sc == "" {
		return [][]byte{repoKey(name)}
	}
	return [][]byte{repoKey(name), repoIDKey(sc), repoFenceKey(sc)}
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
	return domain.Repo{
		Name:        name,
		ID:          domain.RepoID(pb.GetId()),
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

// repoScopes resolves the scopes of the repositories one batch writes under.
// Each repository is read once, from its repo/<name> record: the keys of the
// batch are named by the scope of that record, and guard requires that same
// record at the version read (see guardRepoScope), so a batch never writes under
// the scope of a repository it does not require.
type repoScopes struct {
	db  *kv.DB
	got map[domain.RepoName]scopedRepo
}

type scopedRepo struct {
	sc   repoScope
	id   domain.RepoID
	item kv.Item
}

func newRepoScopes(db *kv.DB) *repoScopes {
	return &repoScopes{db: db, got: map[domain.RepoName]scopedRepo{}}
}

// scope returns the scope of the repository, or domain.ErrNotFound when it
// does not exist or is being deleted (repoFenceKey).
func (r *repoScopes) scope(ctx context.Context, repo domain.RepoName) (repoScope, error) {
	if s, ok := r.got[repo]; ok {
		return s.sc, nil
	}
	item, ok := r.db.Get(ctx, repoKey(repo))
	if !ok {
		return "", domain.ErrNotFound
	}
	rec, err := decodeRepo(item.Value)
	if err != nil {
		return "", err
	}
	if rec.ID == "" {
		return "", fmt.Errorf("%w: repository %s has no ID", domain.ErrInvalid, repo)
	}
	sc := scopeOf(rec.ID)
	if repoFenced(ctx, r.db, sc) {
		return "", domain.ErrNotFound
	}
	r.got[repo] = scopedRepo{sc: sc, id: rec.ID, item: item}
	return sc, nil
}

// read reads the repository for its deletion fence (fence), for a write whose
// keys are not named by its scope (a job, an annotation). A missing repository
// is domain.ErrNotFound only when required: a key stored already of a
// repository whose record is gone was left by no Delete, which removes the
// record last, and its own preconditions decide.
func (r *repoScopes) read(ctx context.Context, repo domain.RepoName, required bool) error {
	_, err := r.scope(ctx, repo)
	if !required && errors.Is(err, domain.ErrNotFound) {
		if _, ok := r.db.Get(ctx, repoKey(repo)); !ok {
			return nil
		}
	}
	return err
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

// id returns the ID of the repository, read with its scope.
func (r *repoScopes) id(ctx context.Context, repo domain.RepoName) (domain.RepoID, error) {
	if _, err := r.scope(ctx, repo); err != nil {
		return "", err
	}
	return r.got[repo].id, nil
}

// guard stages the guard of the repository (guardRepoScope) on the record its
// scope was read from.
func (r *repoScopes) guard(ctx context.Context, b *kv.Batch, repo domain.RepoName) error {
	if _, err := r.scope(ctx, repo); err != nil {
		return err
	}
	s := r.got[repo]
	guardRepoItem(b, repo, s.sc, s.item)
	return nil
}

// onlyRecordsMoved tells, after a batch guarded on repos failed, whether the
// guarded records explain it: every one of them is still there with the ID
// read, and at least one has another version (a metadata write). It is false
// when a repository is gone or has another ID, or when none of them moved, so
// that the conflict came from another precondition of the batch.
func (r *repoScopes) onlyRecordsMoved(ctx context.Context, repos map[domain.RepoName]bool) bool {
	moved := false
	for repo := range repos {
		was, ok := r.got[repo]
		if !ok {
			return false
		}
		item, ok := r.db.Get(ctx, repoKey(repo))
		if !ok {
			return false
		}
		rec, err := decodeRepo(item.Value)
		if err != nil || rec.ID != was.id {
			return false
		}
		if item.Version != was.item.Version {
			moved = true
		}
	}
	return moved
}

// scopePin holds the scope a write resolved first, across the attempts of its
// retry loop: an attempt that resolves the name to another scope (the
// repository was deleted and created again under its name) must not write the
// work meant for the first one under the new one.
type scopePin struct{ sc repoScope }

// hold pins sc on the first call and reports whether sc is the pinned scope.
func (p *scopePin) hold(sc repoScope) bool {
	if p.sc == "" {
		p.sc = sc
	}
	return p.sc == sc
}

// writePinnedRepo is the retry loop of a write keyed by the scope of one
// repository: each attempt guards the repository record (guardRepoScope),
// lets stage add the writes under its scope and applies the batch, up to
// tries attempts. A conflict is retried while the name still names the ID the
// first attempt read (scopePin): a metadata write to the repository is
// retried, but once the name names another repository the write is
// domain.ErrConflict, so it never lands on a repository created again under
// the name. A missing repository is domain.ErrNotFound; what prefixes the
// errors.
func writePinnedRepo(ctx context.Context, db *kv.DB, repo domain.RepoName, tries int, what string, stage func(b *kv.Batch, sc repoScope) error) error {
	var pin scopePin
	for range tries {
		var b kv.Batch
		sc, err := guardRepoScope(ctx, db, &b, repo)
		if err != nil {
			return err
		}
		if !pin.hold(sc) {
			return fmt.Errorf("%s of %q: %w", what, repo, domain.ErrConflict)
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

// writePinnedRepoID is writePinnedRepo for a write authorized on the
// repository of ID id: every attempt guards that ID (guardRepoIDScope), so the
// write is domain.ErrNotFound once the name names another repository, on the
// first attempt as on a retry. A conflict is retried up to tries attempts,
// then domain.ErrConflict; what prefixes the errors.
func writePinnedRepoID(ctx context.Context, db *kv.DB, repo domain.RepoName, id domain.RepoID, tries int, what string, stage func(b *kv.Batch, sc repoScope) error) error {
	for range tries {
		var b kv.Batch
		sc, err := guardRepoIDScope(ctx, db, &b, repo, id)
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
