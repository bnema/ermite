// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"iter"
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

// Create stores repo with an "absent" precondition: a repository with that
// name, or a concurrent Create that commits first, yields domain.ErrAlreadyExists.
func (s *Store) Create(ctx context.Context, repo domain.Repo) error {
	val, err := encodeRepo(repo)
	if err != nil {
		return err
	}
	key := repoKey(repo.Name)
	var b kv.Batch
	b.RequireAbsent(key)
	b.Put(key, val)
	if _, err := s.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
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

// Mutate applies a retry-safe mutation under the version it read.
func (s *Store) Mutate(ctx context.Context, name domain.RepoName, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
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
		id := repo.ID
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

// guardRepoKey makes the batch depend on the repository: it requires the
// repository key to be at the version just read and rewrites it, which gives it
// a new version. Every write that adds a key under the repository (a merge
// request, a comment, a read position, a CI run, job or check) goes through it,
// so that
//
//   - such a write fails with domain.ErrNotFound once the repository is deleted,
//     and leaves no key that a repository created again under the name would
//     inherit;
//   - Store.Delete, which requires the version of the repository key it listed
//     the keys at, notices a write that got in after the listing and lists again.
//
// It returns domain.ErrNotFound when the repository does not exist.
func guardRepoKey(ctx context.Context, db *kv.DB, b *kv.Batch, repo domain.RepoName) error {
	item, ok := db.Get(ctx, repoKey(repo))
	if !ok {
		return domain.ErrNotFound
	}
	b.RequireVersion(repoKey(repo), item.Version)
	b.Put(repoKey(repo), item.Value)
	return nil
}

// guardRepoScope is guardRepoKey for the writes keyed by the repository's
// scope: it also returns the scope of the repository record it guards on, so
// that the keys of the batch name the repository the batch requires.
func guardRepoScope(ctx context.Context, db *kv.DB, b *kv.Batch, repo domain.RepoName) (repoScope, error) {
	item, ok := db.Get(ctx, repoKey(repo))
	if !ok {
		return "", domain.ErrNotFound
	}
	sc, err := scopeOfItem(repo, item)
	if err != nil {
		return "", err
	}
	b.RequireVersion(repoKey(repo), item.Version)
	b.Put(repoKey(repo), item.Value)
	return sc, nil
}

// deleteChunk is how many merge request keys one batch deletes before the
// last one, which also removes the repository.
const deleteChunk = 1000

// deleteTries bounds the listings of Delete: a listing is repeated when a merge
// request write got in after it.
const deleteTries = 32

// Delete removes the repository and everything keyed to it: its merge
// requests, their comments and read positions, and its number sequence, and
// its CI runs, jobs, checks, run numbers and artifacts. The
// Git data is moved to the trash by the caller; the merge requests are not
// kept anywhere, like the repository metadata, so a repository created again
// under the same name starts clean, with its numbers starting at 1. A missing
// repository is not an error.
//
// The merge request keys go first, in chunks, and the repository key goes with
// the last chunk: a delete that fails half way leaves the repository, which
// the caller can delete again. The last batch requires the repository key to
// be at the version the keys were listed at. Every write of a merge request key
// rewrites the repository key (see guardRepoKey), so a write that
// got in after the listing makes the batch fail and the keys are listed again,
// and a write after the batch finds no repository: no key outlives the
// repository to attach itself to a repository created again.
func (s *Store) Delete(ctx context.Context, name domain.RepoName) error {
	for range deleteTries {
		snap := s.db.Snapshot(ctx)
		repoItem, repoOK := snap.Get(ctx, repoKey(name))
		keys, err := repoDataKeys(ctx, snap, name)
		if err != nil {
			return fmt.Errorf("delete repository %q: %w", name, err)
		}
		for len(keys) > deleteChunk {
			var b kv.Batch
			for _, k := range keys[:deleteChunk] {
				b.Delete(k)
			}
			if _, err := s.db.Apply(ctx, &b); err != nil {
				return fmt.Errorf("delete merge requests of %q: %w", name, err)
			}
			keys = keys[deleteChunk:]
		}
		var b kv.Batch
		if repoOK {
			b.RequireVersion(repoKey(name), repoItem.Version)
		} else {
			b.RequireAbsent(repoKey(name))
		}
		for _, k := range keys {
			b.Delete(k)
		}
		b.Delete(repoKey(name))
		_, err = s.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("delete repository %q: %w", name, err)
		}
		return nil
	}
	return fmt.Errorf("delete repository %q: %w", name, domain.ErrConflict)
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
// their repository in the value only: Delete scans it whole.
type repoDataScan struct {
	prefix string
	owns   func(item kv.Item, name domain.RepoName) bool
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
	{prefix: "reluse/", shape: repoKeyAlone},
	{prefix: "rellatest/", shape: repoKeyAlone},
	{prefix: "rel/", shape: repoKeyNested, globals: []string{"relid/"}, dependents: releaseDependents},
	{prefix: "reltag/", shape: repoKeyNested},
	{prefix: "relassets/", shape: repoKeyNested},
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
	{prefix: "relasset/", owns: releaseAssetOf},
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
			keys = append(keys, slices.Clone(key))
		}
	}
	for _, sc := range repoDataScans {
		for key, item := range snap.Prefix(ctx, []byte(sc.prefix)) {
			if sc.owns(item, name) {
				keys = append(keys, slices.Clone(key))
			}
		}
	}
	return keys, nil
}

func encodeRepo(r domain.Repo) ([]byte, error) {
	if r.Name.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	if r.ID == "" {
		return nil, fmt.Errorf("%w: repository %s has no ID", domain.ErrInvalid, r.Name)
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
// record at the version read (see guardRepoKey), so a batch never writes under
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
// does not exist.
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
	r.got[repo] = scopedRepo{sc: scopeOf(rec.ID), id: rec.ID, item: item}
	return scopeOf(rec.ID), nil
}

// id returns the ID of the repository, read with its scope.
func (r *repoScopes) id(ctx context.Context, repo domain.RepoName) (domain.RepoID, error) {
	if _, err := r.scope(ctx, repo); err != nil {
		return "", err
	}
	return r.got[repo].id, nil
}

// guard stages the guard of the repository (guardRepoKey) on the record its
// scope was read from.
func (r *repoScopes) guard(ctx context.Context, b *kv.Batch, repo domain.RepoName) error {
	if _, err := r.scope(ctx, repo); err != nil {
		return err
	}
	item := r.got[repo].item
	b.RequireVersion(repoKey(repo), item.Version)
	b.Put(repoKey(repo), item.Value)
	return nil
}

// ids returns the ID of every repository read so far.
func (r *repoScopes) ids() map[domain.RepoName]domain.RepoID {
	out := make(map[domain.RepoName]domain.RepoID, len(r.got))
	for repo, s := range r.got {
		out[repo] = s.id
	}
	return out
}

// sameIDs tells whether every repository read so far that ids also names has
// the ID ids gives it.
func (r *repoScopes) sameIDs(ids map[domain.RepoName]domain.RepoID) bool {
	for repo, s := range r.got {
		if id, ok := ids[repo]; ok && id != s.id {
			return false
		}
	}
	return true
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
