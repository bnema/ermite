// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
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
// The re-key ships as one release. schemaRekeyed means "every family moved",
// but a store re-keyed by an intermediate build of the branch that registers
// only some families would also read 18, and a later build would never move
// the others. So the intermediate commits that register some families are
// not deployable to a persistent store; the task that registers the last
// family also removes the rekeyPending allowlist of the tests.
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

// repoNamesByScope maps the scope of every repository of snap to its name: the
// scans over every repository (BuildOpenIndex, ListOpenAll, the global pending
// listing) name the repository of a key through it, from the same snapshot as
// the keys. A repo/ record that does not decode, or has no ID, names no scope:
// its keys are skipped by those scans, as they were before the re-key when
// its name did not parse, and the reads of that one repository report it.
func repoNamesByScope(ctx context.Context, snap *kv.Snapshot) map[repoScope]domain.RepoName {
	names := map[repoScope]domain.RepoName{}
	for _, item := range snap.Prefix(ctx, []byte(repoPrefix)) {
		repo, err := decodeRepo(item.Value)
		if err != nil || repo.ID == "" {
			continue
		}
		names[scopeOf(repo.ID)] = repo.Name
	}
	return names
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

// rekeyRepos runs the re-key from schema (the schema key, at version from:
// schemaTokenRepoIDs or schemaRekeyStarted) to schemaRekeyed. A kv.ErrConflict
// means the store changed meanwhile: read the schema again and resume.
func (s *Store) rekeyRepos(ctx context.Context, schema kv.Item, from uint32) error {
	if len(rekeyFamilies) == 0 {
		return errors.New("re-key repositories: no family registered")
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
	var b kv.Batch
	b.RequireVersion(key, schema.Version)
	b.Put(key, mustMarshal(&storagepb.SchemaVersion{Version: schemaRekeyed}))
	if _, err := s.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("finish re-key: %w", err)
	}
	log.Info().Int("keys", moved).Uint32("schema", schemaRekeyed).Msg("storage schema upgraded")
	return nil
}
