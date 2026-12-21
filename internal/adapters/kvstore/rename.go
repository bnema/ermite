// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	kv "bnema.dev/ermite-kv"

	"bnema.dev/ermite/internal/domain"
)

// formerNamePrefix holds the rename records, rename/<former name>, whose
// value is the ID of the repository that last had that name. A former name
// always resolves to the current repository: after A→B→C, rename/A and
// rename/B both hold the ID. A rename removes the record of the name it takes
// in its own batch (reclaimFormerName); a created repository removes it after
// its Git directory is published (ClaimName). Until then, or if that claim
// fails, the live name wins: LookupFormerName ignores a live name.
const formerNamePrefix = "rename/"

func formerNameKey(name string) []byte { return []byte(formerNamePrefix + name) }

// formerNamesPrefix holds the reverse index of the rename records,
// renamedfrom/<scope>: the former names of the repository whose record points
// to it, oldest first, one per line. Delete removes those records through it.
// The text format is intentional: a repository name cannot hold "\n" (see
// domain.ParseRepoName), so the names split back unambiguously.
// It keeps at most maxFormerNames names: a rename past the cap drops the
// oldest name and its record.
const formerNamesPrefix = "renamedfrom/"

func formerNamesKey(sc repoScope) []byte { return sc.key(formerNamesPrefix) }

// maxFormerNames bounds the former names kept for one repository.
const maxFormerNames = 32

// formerNames is the reverse index of one repository as read from a snapshot,
// staged into a batch at the version read.
type formerNames struct {
	key   []byte
	item  kv.Item
	found bool
	names []string
}

func readFormerNames(ctx context.Context, r kvReader, sc repoScope) formerNames {
	f := formerNames{key: formerNamesKey(sc)}
	f.item, f.found = r.Get(ctx, f.key)
	if f.found && len(f.item.Value) > 0 {
		f.names = strings.Split(string(f.item.Value), "\n")
	}
	return f
}

// guard requires the index at the version read, or still absent.
func (f *formerNames) guard(b *kv.Batch) {
	if f.found {
		b.RequireVersion(f.key, f.item.Version)
	} else {
		b.RequireAbsent(f.key)
	}
}

// write stages the index as it is now: deleted once empty.
func (f *formerNames) write(b *kv.Batch) {
	switch {
	case len(f.names) > 0:
		b.Put(f.key, []byte(strings.Join(f.names, "\n")))
	case f.found:
		b.Delete(f.key)
	}
}

func (f *formerNames) remove(name string) {
	f.names = slices.DeleteFunc(f.names, func(n string) bool { return n == name })
}

// add appends name as the newest former name and returns the names dropped
// past maxFormerNames, oldest first.
func (f *formerNames) add(name string) []string {
	f.remove(name)
	f.names = append(f.names, name)
	if over := len(f.names) - maxFormerNames; over > 0 {
		dropped := slices.Clone(f.names[:over])
		f.names = f.names[over:]
		return dropped
	}
	return nil
}

// otherHistories holds, for one batch, the reverse indexes of other
// repositories that the batch edits, each read and guarded once.
type otherHistories map[domain.RepoID]*formerNames

// write stages every edited reverse index.
func (o otherHistories) write(b *kv.Batch) {
	for _, h := range o {
		h.write(b)
	}
}

// reclaimFormerName stages, for a batch that gives name to a repository, the
// removal of the rename record of name and of its entry in the reverse index
// of the repository it points to, each at the version read from snap; an
// absent record is required still absent. When the record points to own's
// repository (a rename back, or to an older former name), the entry is
// removed from own, which the caller stages; others are staged by the caller
// through others.write.
func reclaimFormerName(ctx context.Context, snap *kv.Snapshot, b *kv.Batch, name domain.RepoName, own *formerNames, ownID domain.RepoID, others otherHistories) {
	if releaseFormerName(ctx, snap, b, name, own, ownID, others) {
		b.Delete(formerNameKey(name.String()))
	}
}

// releaseFormerName stages the guard of the rename record of name and removes
// its entry from the reverse index of the repository it points to, without
// touching the record itself. It reports whether a record exists.
func releaseFormerName(ctx context.Context, snap *kv.Snapshot, b *kv.Batch, name domain.RepoName, own *formerNames, ownID domain.RepoID, others otherHistories) bool {
	key := formerNameKey(name.String())
	item, ok := snap.Get(ctx, key)
	if !ok {
		b.RequireAbsent(key)
		return false
	}
	b.RequireVersion(key, item.Version)
	owner := domain.RepoID(item.Value)
	if own != nil && owner == ownID {
		own.remove(name.String())
		return true
	}
	if !validRepoID(owner) {
		return true
	}
	h, read := others[owner]
	if !read {
		got := readFormerNames(ctx, snap, scopeOf(owner))
		got.guard(b)
		h = &got
		others[owner] = h
	}
	h.remove(name.String())
	return true
}

// dropFormerName stages the removal of the rename record of a name dropped
// from the reverse index of the repository of ID id: only a record that
// still points to it, at the version read.
func dropFormerName(ctx context.Context, snap *kv.Snapshot, b *kv.Batch, name string, id domain.RepoID) {
	key := formerNameKey(name)
	if item, ok := snap.Get(ctx, key); ok && domain.RepoID(item.Value) == id {
		b.RequireVersion(key, item.Version)
		b.Delete(key)
	}
}

// Rename gives the repository of ID id, named oldName, the name newName, in one batch built
// from one snapshot: repo/<old> moves to repo/<new>, the ID reservation names
// newName, rename/<old> points to the ID, and the reverse index lists old.
// The batch requires the old record and the reservation at the versions read,
// no deletion fence, and newName free (no record, and its rename record as
// read, which it removes: see reclaimFormerName). A different current name is
// domain.ErrNotFound. The same name is a no-op.
// A name held by another repository is domain.ErrAlreadyExists; a repository
// missing or being deleted is domain.ErrNotFound. Concurrent writes retry up
// to repoMutationTries attempts, then domain.ErrConflict.
func (s *Store) Rename(ctx context.Context, id domain.RepoID, oldName, newName domain.RepoName) (domain.Repo, error) {
	if newName.IsZero() {
		return domain.Repo{}, fmt.Errorf("rename repository: %w: empty name", domain.ErrInvalidName)
	}
	for range repoMutationTries {
		if err := ctx.Err(); err != nil {
			return domain.Repo{}, err
		}
		repo, err := s.renameOnce(ctx, s.db.Snapshot(ctx), id, oldName, newName)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		return repo, err
	}
	return domain.Repo{}, fmt.Errorf("rename repository to %q: %w", newName, domain.ErrConflict)
}

// renameOnce is one attempt of Rename, built from snap: kv.ErrConflict means
// a write committed since snap, and the caller tries again.
func (s *Store) renameOnce(ctx context.Context, snap *kv.Snapshot, id domain.RepoID, oldName, newName domain.RepoName) (domain.Repo, error) {
	sc, old, item, err := repoRecordOf(ctx, snap, id)
	if err != nil {
		return domain.Repo{}, err
	}
	if old != oldName {
		return domain.Repo{}, domain.ErrNotFound
	}
	repo, err := decodeRepo(item.Value)
	if err != nil {
		return domain.Repo{}, err
	}
	if old == newName {
		return repo, nil
	}
	if _, taken := snap.Get(ctx, repoKey(newName)); taken {
		return domain.Repo{}, domain.ErrAlreadyExists
	}
	reservation, ok := snap.Get(ctx, repoIDKey(sc))
	if !ok {
		return domain.Repo{}, domain.ErrNotFound // repoRecordOf read it: not reached
	}
	repo.Name = newName
	val, err := encodeRepo(repo)
	if err != nil {
		return domain.Repo{}, err
	}
	var b kv.Batch
	b.RequireVersion(repoKey(old), item.Version)
	b.RequireVersion(repoIDKey(sc), reservation.Version)
	b.RequireAbsent(repoFenceKey(sc))
	b.RequireAbsent(repoKey(newName))
	hist := readFormerNames(ctx, snap, sc)
	hist.guard(&b)
	others := otherHistories{}
	reclaimFormerName(ctx, snap, &b, newName, &hist, id, others)
	// An unclaimed record of the old name (a created repository renamed before
	// ClaimName) belongs to another repository's history: release it there,
	// since the record now points here.
	releaseFormerName(ctx, snap, &b, old, &hist, id, others)
	others.write(&b)
	for _, n := range hist.add(old.String()) {
		dropFormerName(ctx, snap, &b, n, id)
	}
	hist.write(&b)
	b.Delete(repoKey(old))
	b.Put(repoKey(newName), val)
	b.Put(repoIDKey(sc), []byte(newName.String()))
	b.Put(formerNameKey(old.String()), []byte(id))
	if _, err := s.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			return domain.Repo{}, err
		}
		return domain.Repo{}, fmt.Errorf("rename repository %q to %q: %w", old, newName, err)
	}
	return repo, nil
}

// LookupFormerName returns the ID of the repository that name is a former
// name of, read in one snapshot. It is domain.ErrNotFound when name has no
// rename record, names a repository now, its repository is gone or being
// deleted, or the name is not in that repository's reverse index: a record
// left behind (by an older build) resolves to nothing.
func (s *Store) LookupFormerName(ctx context.Context, name domain.RepoName) (domain.RepoID, error) {
	snap := s.db.Snapshot(ctx)
	item, ok := snap.Get(ctx, formerNameKey(name.String()))
	if !ok {
		return "", domain.ErrNotFound
	}
	if _, live := snap.Get(ctx, repoKey(name)); live {
		return "", domain.ErrNotFound
	}
	id := domain.RepoID(item.Value)
	sc, _, _, err := repoRecordOf(ctx, snap, id)
	if err != nil {
		return "", err
	}
	if !slices.Contains(readFormerNames(ctx, snap, sc).names, name.String()) {
		return "", domain.ErrNotFound
	}
	return id, nil
}

// stageFormerNamesDelete stages, in the last batch of Delete, the removal of
// the rename records that point to the repository of scope sc, listed by its
// reverse index read from snap. The batch requires the index at the version
// read, so that a ClaimName or Rename that took one of the names meanwhile makes it
// conflict; the index itself goes with repoRecordKeys.
func stageFormerNamesDelete(ctx context.Context, snap *kv.Snapshot, b *kv.Batch, sc repoScope) {
	hist := readFormerNames(ctx, snap, sc)
	hist.guard(b)
	for _, n := range hist.names {
		dropFormerName(ctx, snap, b, n, sc.id())
	}
}
