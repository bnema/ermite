// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

// The re-key moves the per-repository keys from the repository name to its
// ID (issue #137), so that a rename only rewrites the repo/<name> index:
//
//	<prefix><name>[/<rest>]  →  <prefix><scope>[/<rest>]
//
// It runs in three steps, each safe to run again after a crash:
//
//  1. The schema key goes to schemaRekeyStarted before any key moves. A
//     schema 16 build refuses it (ErrSchemaTooNew), so no build that reads by
//     name ever sees a partly moved store.
//  2. Every key of every registered family moves in chunks (upgradeChunks):
//     a chunk requires each source at the version read and its destination
//     absent, puts the destination and deletes the source. A crash leaves
//     whole chunks; the next start lists the keys still under a name.
//  3. The last batch writes schemaRekeyed, once nothing is left to move.
//
// A destination that already holds a key stops the re-key with an error
// (nothing is overwritten); a source written meanwhile fails its chunk with
// kv.ErrConflict, and checkSchema reads the schema again and resumes.
//
// Families move one at a time: each one registers in rekeyFamilies together
// with the adapter change that reads and writes it by scope. While
// rekeyFamilies is empty the step is dormant and SchemaVersion stays
// schemaTokenRepoIDs; the first registered family raises SchemaVersion to
// schemaRekeyed (TestRekeyRegistryMatchesSchema).
//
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
// the scope. prefixes are the repoDataFamilies prefixes it owns; keys lists
// the keys of the repository that are still under its name in snap; rekey
// returns the key one of them moves to. Most families are plain prefixes: see
// prefixFamily.
type rekeyFamily struct {
	name     string
	prefixes []string
	keys     func(ctx context.Context, snap *kv.Snapshot, name domain.RepoName) iter.Seq2[[]byte, kv.Item]
	rekey    func(key []byte, name domain.RepoName, scope repoScope) ([]byte, error)
}

// prefixFamily is the family of the keys <prefix><name> and
// <prefix><name>/<rest>, for each prefix, which move to <prefix><scope> and
// <prefix><scope>/<rest>.
func prefixFamily(name string, prefixes ...string) rekeyFamily {
	return rekeyFamily{
		name:     name,
		prefixes: prefixes,
		keys: func(ctx context.Context, snap *kv.Snapshot, repo domain.RepoName) iter.Seq2[[]byte, kv.Item] {
			return func(yield func([]byte, kv.Item) bool) {
				for _, p := range prefixes {
					for k, it := range rekeyKeys(ctx, snap, p, repo) {
						if !yield(k, it) {
							return
						}
					}
				}
			}
		},
		rekey: func(key []byte, repo domain.RepoName, scope repoScope) ([]byte, error) {
			for _, p := range prefixes {
				if k, err := rekeyedKey(key, p, repo, scope); err == nil {
					return k, nil
				}
			}
			return nil, fmt.Errorf("re-key %s: not a key of %s in family %s", key, repo, name)
		},
	}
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
	prefixFamily("releases", relUsePrefix, relLatestPrefix, relPrefix, relTagPrefix, relAssetsPrefix),
}

// repoScopeMarker starts the scope segment. Names never contain it, so a
// scope never equals a name, not even one that looks like an ID, and the two
// key spaces cannot collide while a family is partly moved.
const repoScopeMarker = "@"

// repoScope is the segment that names one repository in a per-repository key:
// its immutable ID. Build it with scopeOf or repoScopeOf only.
type repoScope string

// scopeOf returns the scope of the repository with that ID.
func scopeOf(id domain.RepoID) repoScope { return repoScope(repoScopeMarker + string(id)) }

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
// the keys. A repo/ record that does not decode, or has no ID, names no scope:
// it is returned in bad, so that the caller reports it, and the keys of its
// repository are skipped by those scans (the reads of that one repository
// report it too). Two records with the same ID name no scope either: both are
// returned in bad, and the keys of that scope are skipped, since they cannot
// be told apart (Create and the re-key reserve each ID, so this takes a store
// written around them). A key whose scope no record names is skipped
// silently: its repository is gone.
func repoNamesByScope(ctx context.Context, snap *kv.Snapshot) (names map[repoScope]domain.RepoName, bad []badRepoRecord) {
	names = map[repoScope]domain.RepoName{}
	first := map[repoScope]string{} // the key of the record that named each scope
	dup := map[repoScope]bool{}
	for key, item := range snap.Prefix(ctx, []byte(repoPrefix)) {
		repo, err := decodeRepo(item.Value)
		if err == nil && repo.ID == "" {
			err = fmt.Errorf("%w: repository %s has no ID", domain.ErrInvalid, repo.Name)
		}
		if err != nil {
			bad = append(bad, badRepoRecord{key: string(key), err: err})
			continue
		}
		sc := scopeOf(repo.ID)
		if other, seen := first[sc]; seen {
			err := fmt.Errorf("%w: repository ID %s is also the ID of %s", domain.ErrInvalid, repo.ID, other)
			bad = append(bad, badRepoRecord{key: string(key), err: err})
			if !dup[sc] {
				dup[sc] = true
				err := fmt.Errorf("%w: repository ID %s is also the ID of %s", domain.ErrInvalid, repo.ID, key)
				bad = append(bad, badRepoRecord{key: other, err: err})
			}
			delete(names, sc)
			continue
		}
		first[sc] = string(key)
		names[sc] = repo.Name
	}
	return names, bad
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
// which starts with the scope marker.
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
	return out
}

// warnRekeyOrphans logs one warning per registered prefix that holds keys of
// no repository (see rekeyOrphans), and leaves them in place.
func warnRekeyOrphans(ctx context.Context, snap *kv.Snapshot) {
	for _, o := range rekeyOrphans(ctx, snap) {
		warn(ctx, "keys of no repository left under their name", "prefix", o.prefix, "keys", o.keys)
	}
}

// cutScope cuts a key <prefix><scope>/<rest> of a family of several keys into
// its scope and rest. ok is false when the key has no '/' after the scope.
func cutScope(key []byte, prefix string) (sc repoScope, rest string, ok bool) {
	seg, rest, ok := strings.Cut(strings.TrimPrefix(string(key), prefix), "/")
	return repoScope(seg), rest, ok
}

// rekeyKeys yields the keys of snap under prefix that belong to the name:
// <prefix><name> and <prefix><name>/..., never those of a name that only
// starts like it.
func rekeyKeys(ctx context.Context, snap *kv.Snapshot, prefix string, name domain.RepoName) iter.Seq2[[]byte, kv.Item] {
	return func(yield func([]byte, kv.Item) bool) {
		exact := []byte(prefix + name.String())
		if item, ok := snap.Get(ctx, exact); ok && !yield(exact, item) {
			return
		}
		for key, item := range snap.Prefix(ctx, []byte(prefix+name.String()+"/")) {
			if !yield(key, item) {
				return
			}
		}
	}
}

// rekeyedKey rewrites a key of rekeyKeys from the name to the scope.
func rekeyedKey(key []byte, prefix string, name domain.RepoName, scope repoScope) ([]byte, error) {
	rest, ok := bytes.CutPrefix(key, []byte(prefix+name.String()))
	if !ok || (len(rest) > 0 && rest[0] != '/') {
		return nil, fmt.Errorf("re-key %s: not a key of %s under %s", key, name, prefix)
	}
	return append([]byte(prefix+string(scope)), rest...), nil
}

// move moves value from src, read at version, to dst, which must be absent.
func (c *upgradeChunks) move(src []byte, version uint64, dst, value []byte) {
	c.b.RequireVersion(src, version)
	c.b.RequireAbsent(dst)
	c.b.Put(dst, value)
	c.b.Delete(src)
	c.size += len(src) + len(dst) + len(value) + 2*upgradeOpOverhead
}

// reserve writes the ID reservation key (repoIDKey), which must be absent.
func (c *upgradeChunks) reserve(key []byte) {
	c.b.RequireAbsent(key)
	c.b.Put(key, nil)
	c.size += len(key) + upgradeOpOverhead
}

// rekeyRepos runs the re-key from schema (the schema key, at version from:
// schemaTokenRepoIDs or schemaRekeyStarted) to schemaRekeyed. A kv.ErrConflict
// means the store changed meanwhile: read the schema again and resume.
func (s *Store) rekeyRepos(ctx context.Context, schema kv.Item, from uint32) error {
	if len(rekeyFamilies) == 0 {
		return errors.New("re-key repositories: no family registered")
	}
	// Validated first, before the schema moves to schemaRekeyStarted: a store
	// that cannot be re-keyed stays readable by the build it came from.
	if err := validateRepoIndex(ctx, s.db.Snapshot(ctx)); err != nil {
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
	snap := s.db.Snapshot(ctx)
	c := upgradeChunks{db: s.db}
	moved := 0
	for rk, item := range snap.Prefix(ctx, []byte(repoPrefix)) {
		repo, err := decodeRepo(item.Value)
		if err != nil {
			return fmt.Errorf("decode %s for re-key: %w", rk, err)
		}
		if repo.ID == "" {
			return fmt.Errorf("re-key %s: %w: no repository ID", rk, domain.ErrInvalid)
		}
		scope := scopeOf(repo.ID)
		if _, ok := snap.Get(ctx, repoIDKey(scope)); !ok {
			c.reserve(repoIDKey(scope))
			if err := c.next(ctx); err != nil {
				return err
			}
		}
		for _, f := range rekeyFamilies {
			for src, it := range f.keys(ctx, snap, repo.Name) {
				dst, err := f.rekey(src, repo.Name, scope)
				if err != nil {
					return err
				}
				if _, taken := snap.Get(ctx, dst); taken {
					return fmt.Errorf("re-key %s: destination %s already exists", src, dst)
				}
				c.move(slices.Clone(src), it.Version, dst, it.Value)
				moved++
				if err := c.next(ctx); err != nil {
					return err
				}
			}
		}
	}
	if err := c.flush(ctx); err != nil {
		return err
	}
	warnRekeyOrphans(ctx, snap)
	var b kv.Batch
	b.RequireVersion(key, schema.Version)
	b.Put(key, mustMarshal(&storagepb.SchemaVersion{Version: schemaRekeyed}))
	if _, err := s.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("finish re-key: %w", err)
	}
	log.Info().Int("keys", moved).Uint32("schema", schemaRekeyed).Msg("storage schema upgraded")
	return nil
}
