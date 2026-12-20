// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"
	"google.golang.org/protobuf/encoding/protowire"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

// The re-key moves the per-repository keys from the repository name to its
// ID (issue #137), so that a rename only rewrites the repo/<name> index:
//
//	<prefix><name>[/<rest>]  →  <prefix><scope>[/<rest>]
//
// It runs in four steps, each safe to run again after a crash:
//
//  1. The schema key goes to schemaRekeyStarted before any key moves. A
//     schema 16 build refuses it (ErrSchemaTooNew), so no build that reads by
//     name ever sees a partly moved store.
//  2. Every key of every registered family moves in chunks (upgradeChunks):
//     a chunk requires each source at the version read and its destination
//     absent, puts the destination and deletes the source. A crash leaves
//     whole chunks; the next start lists the keys still under a name.
//  3. The records named by a global ID get the ID of their repository, from
//     the scope of their parent key (rekeyBackfill, in rekey_stamp.go).
//  4. The last batch writes schemaRekeyed, once nothing is left to move.
//
// A destination that already holds a key stops the re-key with an error
// (nothing is overwritten); a source written meanwhile fails its chunk with
// kv.ErrConflict, and checkSchema reads the schema again and resumes.
//
// Before step 1, the re-key checks the whole store and writes nothing when it
// cannot finish: the repo/ index (validateRepoIndex) and every move, which
// must fit ermite-kv's key and batch limits alone (rekeyPreflight). Step 2
// also reserves the ID of every repository (repoIDKey), with its name: the
// reverse index from the ID to the name.
//
// Every family registers in rekeyFamilies, which the adapter reads and writes
// by scope; the next schema, schemaDirsPending, moves the Git directories
// (TestRekeyRegistryMatchesSchema).
// The re-key ships as one release. schemaRekeyed means "every family moved":
// every per-repository prefix of repoDataFamilies is registered here or named
// by a global ID (TestRekeyOwnsEveryDeclaredPrefix), so no build that writes
// schemaRekeyed leaves a family under the name.
const (
	// schemaRekeyStarted marks a store whose keys may be partly moved.
	schemaRekeyStarted = 17
	// schemaRekeyed marks a store whose registered families are all by scope.
	schemaRekeyed = 18
)

// rekeyFamily is a family of per-repository keys that moves from the name to
// the scope. prefixes are the repoDataFamilies prefixes it owns; moves yields
// each key of the repository still under its name in snap, with the key it
// moves to and its item. Most families are plain prefixes: see prefixFamily.
type rekeyFamily struct {
	name     string
	prefixes []string
	moves    func(ctx context.Context, snap *kv.Snapshot, name domain.RepoName, scope repoScope) iter.Seq2[rekeyMove, kv.Item]
}

// rekeyMove is one key of the re-key: src, under the name, moves to dst,
// under the scope.
type rekeyMove struct{ src, dst []byte }

// prefixFamily is the family of the keys <prefix><name> and
// <prefix><name>/<rest>, for each prefix, which move to <prefix><scope> and
// <prefix><scope>/<rest>. The shape of the prefix in repoDataFamilies tells
// which of the two it holds; a prefix it does not declare is looked up both
// ways.
func prefixFamily(name string, prefixes ...string) rekeyFamily {
	return rekeyFamily{
		name:     name,
		prefixes: prefixes,
		moves: func(ctx context.Context, snap *kv.Snapshot, repo domain.RepoName, scope repoScope) iter.Seq2[rekeyMove, kv.Item] {
			return func(yield func(rekeyMove, kv.Item) bool) {
				for _, p := range prefixes {
					alone, nested := prefixShapes(p)
					from, to := p+repo.String(), p+string(scope)
					if alone {
						if item, ok := snap.Get(ctx, []byte(from)); ok && !yield(rekeyMove{src: []byte(from), dst: []byte(to)}, item) {
							return
						}
					}
					if !nested {
						continue
					}
					for key, item := range snap.Prefix(ctx, []byte(from+"/")) {
						dst := append([]byte(to), key[len(from):]...)
						if !yield(rekeyMove{src: key, dst: dst}, item) {
							return
						}
					}
				}
			}
		},
	}
}

// prefixShapes tells whether the keys of prefix are <prefix><name> (alone),
// <prefix><name>/<rest> (nested), from its shape in repoDataFamilies; both for
// a prefix it does not declare.
func prefixShapes(prefix string) (alone, nested bool) {
	for _, f := range repoDataFamilies {
		if f.prefix == prefix {
			return f.shape == repoKeyAlone, f.shape == repoKeyNested
		}
	}
	return true, true
}

// rekeyFamilies are the families the re-key moves; see the package comment
// above schemaRekeyStarted. Each one is read and written by scope by its
// adapter, and declared byScope in repoDataFamilies.
var rekeyFamilies = []rekeyFamily{
	prefixFamily("merge requests", mrPrefix, commentPrefix, readPrefix, mrOpenPrefix, mrTargetPrefix, mergePrefix, seqPrefix, mrRefPrefix),
	prefixFamily("issues", issuePrefix, issueCommentPrefix, issueOpenPrefix, issueEventPrefix, mrEventPrefix, issueRefPrefix),
	prefixFamily("pending issues", pendingPrefix),
	prefixFamily("CI runs", runPrefix, checkPrefix, runNumPrefix, refTipPrefix, workflowOffPrefix),
	prefixFamily("CI concurrency", concurPrefix, concurMarkPrefixAll, implicitConcurPrefix, implicitMarkPrefix),
	prefixFamily("CI repository tokens", repoTokenRepoPrefix),
	prefixFamily("CI artifacts", artifactPrefix, artifactUsePrefix),
	prefixFamily("CI settings", secretPrefix+"r/", variablePrefix+"r/", secretPrefix+"e/", variablePrefix+"e/", envPrefix),
	prefixFamily("mirror", mirrorRepoPrefix, mirrorStatePrefix, mirrorSnapshotPrefix),
	prefixFamily("dependencies", depsPendPrefix, depsIgnPrefix),
	prefixFamily("languages", languagesPrefix),
	prefixFamily("traffic", trafficUniquePrefix, trafficAggPrefix),
	prefixFamily("attachments", attachmentPrefix, attachmentUsagePrefix),
	prefixFamily("releases", relUsePrefix, relLatestPrefix, relPrefix, relTagPrefix, relAssetsPrefix),
}

// repoScopeMarker starts the scope segment (domain.RepoScopeMarker). Names
// never contain it, so a scope never equals a name, not even one that looks
// like an ID, and the two key spaces cannot collide while a family is partly
// moved.
const repoScopeMarker = domain.RepoScopeMarker

// repoScope is the segment that names one repository in a per-repository key:
// its immutable ID. Build it with scopeOf or repoScopeOf only.
type repoScope string

// scopeOf returns the scope of the repository with that ID.
func scopeOf(id domain.RepoID) repoScope { return repoScope(id.Scope()) }

// id is the repository ID of a scope, or empty for the instance scope.
func (s repoScope) id() domain.RepoID {
	return domain.RepoID(strings.TrimPrefix(string(s), repoScopeMarker))
}

// key is <prefix><scope>: a key that is alone in its family.
func (s repoScope) key(prefix string) []byte { return []byte(prefix + string(s)) }

// prefix is <prefix><scope>/: the start of every key of the repository in a
// family of several keys.
func (s repoScope) prefix(prefix string) string { return prefix + string(s) + "/" }

// repoScopeOf resolves the name to its scope through the repo/<name> index of
// snap. It also returns the index item, for the callers that guard on its
// version. It returns domain.ErrNotFound when no repository has that name.
func repoScopeOf(ctx context.Context, snap *kv.Snapshot, name domain.RepoName) (repoScope, kv.Item, error) {
	item, ok := snap.Get(ctx, repoKey(name))
	if !ok {
		return "", kv.Item{}, domain.ErrNotFound
	}
	sc, err := scopeOfItem(name, item)
	if err != nil {
		return "", kv.Item{}, err
	}
	return sc, item, nil
}

// scopeOfItem returns the scope of the repository whose repo/<name> record is
// item.
func scopeOfItem(name domain.RepoName, item kv.Item) (repoScope, error) {
	repo, err := decodeRepo(item.Value)
	if err != nil {
		return "", err
	}
	if repo.ID == "" {
		return "", fmt.Errorf("%w: repository %s has no ID", domain.ErrInvalid, name)
	}
	return scopeOf(repo.ID), nil
}

// badRepoRecord is a repo/ record that names no scope: it does not decode, or
// has no ID.
type badRepoRecord struct {
	key string
	err error
}

// repoNamesByScope maps the scope of every repository of snap to its name: the
// scans over every repository (BuildOpenIndex, ListOpenAll, the global pending
// listing) name the repository of a key through it, from the same snapshot as
// the keys. listed are the prefixes the caller scans: when snap holds no key
// under any of them, the repo/ index is not read at all.
//
// A repo/ record that does not decode, or has no ID, names no scope: it is
// returned in bad, so that the caller reports it, and the keys of its
// repository are skipped by those scans (the reads of that one repository
// report it too). Two records with the same ID name no scope either: both are
// returned in bad, and the keys of that scope are skipped, since they cannot
// be told apart (Create and the re-key reserve each ID, so this takes a store
// written around them). A key whose scope no record names is skipped
// silently: its repository is gone. The error is that of ctx, checked every
// repoScanCheck records.
func repoNamesByScope(ctx context.Context, snap *kv.Snapshot, listed ...string) (names map[repoScope]domain.RepoName, bad []badRepoRecord, err error) {
	names = map[repoScope]domain.RepoName{}
	if !holdsAny(ctx, snap, listed) {
		return names, nil, nil
	}
	first := map[repoScope]string{} // the key of the record that named each scope
	dup := map[repoScope]bool{}
	n := 0
	for key, item := range snap.Prefix(ctx, []byte(repoPrefix)) {
		if n++; n%repoScanCheck == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
		}
		name, id, err := decodeRepoNameID(item.Value)
		if err == nil && id == "" {
			err = fmt.Errorf("%w: repository %s has no ID", domain.ErrInvalid, name)
		}
		if err != nil {
			bad = append(bad, badRepoRecord{key: string(key), err: err})
			continue
		}
		sc := scopeOf(id)
		if other, seen := first[sc]; seen {
			err := fmt.Errorf("%w: repository ID %s is also the ID of %s", domain.ErrInvalid, id, other)
			bad = append(bad, badRepoRecord{key: string(key), err: err})
			if !dup[sc] {
				dup[sc] = true
				err := fmt.Errorf("%w: repository ID %s is also the ID of %s", domain.ErrInvalid, id, key)
				bad = append(bad, badRepoRecord{key: other, err: err})
			}
			delete(names, sc)
			continue
		}
		first[sc] = string(key)
		names[sc] = name
	}
	return names, bad, nil
}

// repoScanCheck is how many repo/ records repoNamesByScope reads between two
// checks of its context.
const repoScanCheck = 256

// holdsAny tells whether snap holds a key under one of prefixes.
func holdsAny(ctx context.Context, snap *kv.Snapshot, prefixes []string) bool {
	for _, p := range prefixes {
		for range snap.Prefix(ctx, []byte(p)) {
			return true
		}
	}
	return false
}

// decodeRepoNameID reads the name and the ID of a repo/ record, and skips its
// other fields: the light decodeRepo of the scans that only name scopes.
func decodeRepoNameID(val []byte) (domain.RepoName, domain.RepoID, error) {
	const nameField, idField = 1, 10 // storagepb.Repo
	var name, id string
	for len(val) > 0 {
		num, typ, n := protowire.ConsumeTag(val)
		if n < 0 {
			return domain.RepoName{}, "", fmt.Errorf("decode repository: %w", protowire.ParseError(n))
		}
		val = val[n:]
		if typ == protowire.BytesType && (num == nameField || num == idField) {
			v, n := protowire.ConsumeBytes(val)
			if n < 0 {
				return domain.RepoName{}, "", fmt.Errorf("decode repository: %w", protowire.ParseError(n))
			}
			if num == nameField {
				name = string(v)
			} else {
				id = string(v)
			}
			val = val[n:]
			continue
		}
		n = protowire.ConsumeFieldValue(num, typ, val)
		if n < 0 {
			return domain.RepoName{}, "", fmt.Errorf("decode repository: %w", protowire.ParseError(n))
		}
		val = val[n:]
	}
	rn, err := domain.ParseRepoName(name)
	if err != nil {
		return domain.RepoName{}, "", fmt.Errorf("decode repository: %w", err)
	}
	return rn, domain.RepoID(id), nil
}

// warnBadRepoRecords logs each record of bad, which a scan over every
// repository skipped.
func warnBadRepoRecords(ctx context.Context, scan string, bad []badRepoRecord) {
	for _, r := range bad {
		warn(ctx, "repository record skipped: it does not decode", "scan", scan, "key", r.key, "error", r.err.Error())
	}
}

// warn logs a warning through the logger of ctx (the store's logger), or
// through slog.Default() when that logger is disabled: when ctx carries none
// (zerowrap.FromCtx gives a disabled logger then) and also when ctx carries
// one set to the disabled level. A logger of ctx at any other level that
// filters warnings out keeps them out. args are key/value pairs.
func warn(ctx context.Context, msg string, args ...any) {
	if lg := zerowrap.FromCtx(ctx); lg.GetLevel().String() != "disabled" {
		lg.Warn().Fields(args).Msg(msg)
		return
	}
	slog.Default().WarnContext(ctx, msg, args...)
}

// validRepoID tells whether id can name a scope: not empty, and made of
// [0-9A-Za-z_-] only (NewRepoID gives lowercase hex), so that the scope is one
// segment of a key and holds no '/' nor a second scope marker.
func validRepoID(id domain.RepoID) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		ok := r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || r == '-'
		if !ok {
			return false
		}
	}
	return true
}

// validateRepoIndex checks the whole repo/ index of snap before the re-key
// moves anything: every record decodes, is stored under its own name and has
// an ID that can name a scope, and no two records share an ID (their keys
// would move to the same scope and mix).
func validateRepoIndex(ctx context.Context, snap *kv.Snapshot) error {
	seen := map[domain.RepoID]string{}
	for key, item := range snap.Prefix(ctx, []byte(repoPrefix)) {
		repo, err := decodeRepo(item.Value)
		if err != nil {
			return fmt.Errorf("re-key: %s: %w", key, err)
		}
		if string(key) != string(repoKey(repo.Name)) {
			return fmt.Errorf("re-key: %s: %w: it holds repository %s", key, domain.ErrInvalid, repo.Name)
		}
		if !validRepoID(repo.ID) {
			return fmt.Errorf("re-key: %s: %w: repository ID %q cannot name a key", key, domain.ErrInvalid, repo.ID)
		}
		if other, dup := seen[repo.ID]; dup {
			return fmt.Errorf("re-key: %s and %s: %w: both have the repository ID %s", other, key, domain.ErrInvalid, repo.ID)
		}
		seen[repo.ID] = string(key)
	}
	return nil
}

// rekeyOrphan is the number of keys under a registered prefix that are still
// under a name no repository has.
type rekeyOrphan struct {
	prefix string
	keys   int
}

// rekeyOrphans counts, per prefix of the registered families, the keys of snap
// under a name that no repo/ record of snap has. The re-key does not move
// them: no repository reads them, and they never collide with a key by scope,
// which starts with the scope marker. It also counts the global records the
// backfill left without the ID of a repository (rekeyUnbound).
func rekeyOrphans(ctx context.Context, snap *kv.Snapshot) []rekeyOrphan {
	names := map[string]bool{}
	for _, item := range snap.Prefix(ctx, []byte(repoPrefix)) {
		if repo, err := decodeRepo(item.Value); err == nil {
			names[repo.Name.String()] = true
		}
	}
	var out []rekeyOrphan
	for _, f := range rekeyFamilies {
		for _, p := range f.prefixes {
			n := 0
			for key := range snap.Prefix(ctx, []byte(p)) {
				rest := strings.TrimPrefix(string(key), p)
				if strings.HasPrefix(rest, repoScopeMarker) {
					continue
				}
				if seg, _, _ := strings.Cut(rest, "/"); names[seg] {
					continue
				}
				n++
			}
			if n > 0 {
				out = append(out, rekeyOrphan{prefix: p, keys: n})
			}
		}
	}
	return append(out, rekeyUnbound(ctx, snap)...)
}

// warnRekeyOrphans logs one warning per registered prefix that holds keys of
// no repository (see rekeyOrphans), and leaves them in place.
func warnRekeyOrphans(ctx context.Context, snap *kv.Snapshot) {
	for _, o := range rekeyOrphans(ctx, snap) {
		warn(ctx, "keys of no repository left under their name", "prefix", o.prefix, "keys", o.keys)
	}
}

// parseScope reads a scope stored as a value (<scope>, as the ciopen/ index
// holds it). ok is false for a value that names no scope: a repository name,
// which never contains the scope marker, or an invalid ID.
func parseScope(v string) (repoScope, bool) {
	id, ok := strings.CutPrefix(v, repoScopeMarker)
	if !ok || !validRepoID(domain.RepoID(id)) {
		return "", false
	}
	return repoScope(v), true
}

// cutScope cuts a key <prefix><scope>/<rest> of a family of several keys into
// its scope and rest. ok is false when the key has no '/' after the scope.
func cutScope(key []byte, prefix string) (sc repoScope, rest string, ok bool) {
	seg, rest, ok := strings.Cut(strings.TrimPrefix(string(key), prefix), "/")
	return repoScope(seg), rest, ok
}

// moveSize is the encoded size of the ops that move a value of valueLen bytes
// from src to dst: a put of dst and a delete of src (see putSize).
func moveSize(src, dst []byte, valueLen int) int {
	return putSize(len(dst), valueLen) + 1 + uvarintSize(len(src)) + len(src)
}

// fit commits the pending chunk when adding n bytes would take it over its
// budget: upgradeChunkBytes, or less when ermite-kv's batch limit is lower
// (rekeyChunkBudget). A chunk crosses the budget only with its first op,
// which rekeyPreflight keeps under that limit.
func (c *upgradeChunks) fit(ctx context.Context, n int) error {
	if c.b.Len() > 0 && c.size+n > rekeyChunkBudget() {
		return c.flush(ctx)
	}
	return nil
}

// move moves value from src, read at version, to dst, which must be absent,
// in the pending chunk or, when it would not fit, in the next one (fit).
func (c *upgradeChunks) move(ctx context.Context, src []byte, version uint64, dst, value []byte) error {
	n := moveSize(src, dst, len(value))
	if err := c.fit(ctx, n); err != nil {
		return err
	}
	c.b.RequireVersion(src, version)
	c.b.RequireAbsent(dst)
	c.b.Put(dst, value)
	c.b.Delete(src)
	c.size += n
	return nil
}

// rekeyMaxKey and rekeyMaxBatch are ermite-kv's limits: the longest key, and
// the encoded size of a batch under its default MaxBatchBytes (kvOptions, read
// by Open, may lower it). rekeyBatchHeader is the op count of a batch.
const (
	rekeyMaxKey      = 64 << 10
	rekeyMaxBatch    = 16 << 20
	rekeyBatchHeader = 4
)

// rekeyBatchLimit is ermite-kv's batch limit for the database Open opens.
func rekeyBatchLimit() int {
	if kvOptions.MaxBatchBytes > 0 {
		return kvOptions.MaxBatchBytes
	}
	return rekeyMaxBatch
}

// rekeyChunkBudget is the size a chunk of the re-key stays within:
// upgradeChunkBytes, but no more than what a batch holds after its header.
func rekeyChunkBudget() int {
	return min(upgradeChunkBytes, rekeyBatchLimit()-rekeyBatchHeader)
}

// rekeyMoves yields every move of the re-key in snap, repository by
// repository: its ID reservation (repoIDKey; src is nil) when it lacks one or
// does not hold the name of the repository, with the item to write (the name,
// and the version of the reservation read, 0 when absent), then the keys of
// every registered family.
func rekeyMoves(ctx context.Context, snap *kv.Snapshot) iter.Seq2[rekeyMove, kv.Item] {
	return func(yield func(rekeyMove, kv.Item) bool) {
		for _, item := range snap.Prefix(ctx, []byte(repoPrefix)) {
			repo, err := decodeRepo(item.Value)
			if err != nil {
				continue // validateRepoIndex refuses it first
			}
			scope := scopeOf(repo.ID)
			name := repo.Name.String()
			// A reservation written empty (by Create before it named the
			// repository) or under another name is named again.
			if res, ok := snap.Get(ctx, repoIDKey(scope)); (!ok || string(res.Value) != name) &&
				!yield(rekeyMove{dst: repoIDKey(scope)}, kv.Item{Value: []byte(name), Version: res.Version}) {
				return
			}
			for _, f := range rekeyFamilies {
				for m, it := range f.moves(ctx, snap, repo.Name, scope) {
					if !yield(m, it) {
						return
					}
				}
			}
		}
	}
}

// rekeyPreflight checks, before the re-key writes anything, that every move
// of snap fits ermite-kv: its destination key is no longer than its key limit,
// and the move alone fits a batch; so does every rewrite of the backfill
// (stampPreflight). A move that does not would stop the re-key half way, at
// schemaRekeyStarted, which only this build can open.
func rekeyPreflight(ctx context.Context, snap *kv.Snapshot) error {
	maxBatch := rekeyBatchLimit()
	for m, it := range rekeyMoves(ctx, snap) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(m.dst) > rekeyMaxKey {
			return fmt.Errorf("re-key %s: destination key is %d bytes, over the %d bytes ermite-kv takes", m.src, len(m.dst), rekeyMaxKey)
		}
		if n := rekeyBatchHeader + moveSize(m.src, m.dst, len(it.Value)); n > maxBatch {
			return fmt.Errorf("re-key %s: moving it takes %d bytes (value %d bytes), over the %d bytes of an ermite-kv batch", m.src, n, len(it.Value), maxBatch)
		}
	}
	return stampPreflight(ctx, snap, maxBatch)
}

// rekeyRepos runs the re-key from schema (the schema key, at version from:
// schemaTokenRepoIDs or schemaRekeyStarted) to schemaRekeyed. A kv.ErrConflict
// means the store changed meanwhile: read the schema again and resume.
func (s *Store) rekeyRepos(ctx context.Context, schema kv.Item, from uint32) error {
	if len(rekeyFamilies) == 0 {
		return errors.New("re-key repositories: no family registered")
	}
	// Checked first, before the schema moves to schemaRekeyStarted: a store
	// that cannot be re-keyed stays readable by the build it came from.
	if err := validateRepoIndex(ctx, s.db.Snapshot(ctx)); err != nil {
		return err
	}
	if err := rekeyPreflight(ctx, s.db.Snapshot(ctx)); err != nil {
		return err
	}
	log := zerowrap.FromCtx(ctx)
	key := []byte(schemaKey)
	if from < schemaRekeyStarted {
		var b kv.Batch
		b.RequireVersion(key, schema.Version)
		b.Put(key, mustMarshal(&storagepb.SchemaVersion{Version: schemaRekeyStarted}))
		v, err := s.db.Apply(ctx, &b)
		if err != nil {
			return fmt.Errorf("start re-key: %w", err)
		}
		schema.Version = v
		log.Info().Uint32("from", from).Uint32("schema", schemaRekeyStarted).Msg("storage schema upgraded")
	}
	// The keys and values of snap are passed to the batch, which copies them:
	// snap stays reachable until the last chunk is committed.
	snap := s.db.Snapshot(ctx)
	c := upgradeChunks{db: s.db}
	moved := 0
	for m, it := range rekeyMoves(ctx, snap) {
		if m.src == nil {
			if err := c.reserve(ctx, m.dst, it); err != nil {
				return err
			}
			continue
		}
		if _, taken := snap.Get(ctx, m.dst); taken {
			return fmt.Errorf("re-key %s: destination %s already exists", m.src, m.dst)
		}
		if err := c.move(ctx, m.src, it.Version, m.dst, it.Value); err != nil {
			return err
		}
		moved++
	}
	if err := c.flush(ctx); err != nil {
		return err
	}
	stamped, err := s.rekeyBackfill(ctx)
	if err != nil {
		return err
	}
	warnRekeyOrphans(ctx, s.db.Snapshot(ctx))
	var b kv.Batch
	b.RequireVersion(key, schema.Version)
	b.Put(key, mustMarshal(&storagepb.SchemaVersion{Version: schemaRekeyed}))
	if _, err := s.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("finish re-key: %w", err)
	}
	log.Info().Int("keys", moved).Int("stamped", stamped).Uint32("schema", schemaRekeyed).Msg("storage schema upgraded")
	return nil
}

// reserve writes the ID reservation key (repoIDKey) with the name of the
// repository, it.Value. The reservation must be absent when it.Version is 0,
// else at it.Version.
func (c *upgradeChunks) reserve(ctx context.Context, key []byte, it kv.Item) error {
	if it.Version == 0 {
		n := putSize(len(key), len(it.Value))
		if err := c.fit(ctx, n); err != nil {
			return err
		}
		c.b.RequireAbsent(key)
		c.b.Put(key, it.Value)
		c.size += n
		return nil
	}
	return c.rewrite(ctx, key, it.Version, it.Value)
}

// rewrite puts value over key, which must still be at version, in the pending
// chunk or, when it would not fit, in the next one (fit).
func (c *upgradeChunks) rewrite(ctx context.Context, key []byte, version uint64, value []byte) error {
	n := putSize(len(key), len(value))
	if err := c.fit(ctx, n); err != nil {
		return err
	}
	c.b.RequireVersion(key, version)
	c.b.Put(key, value)
	c.size += n
	return nil
}
