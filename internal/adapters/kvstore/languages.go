// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Languages is the ermite-kv backed ports.LanguageStore. It shares the
// database of the Store it comes from. The record lives under lang/<scope>
// (repoScope: the repository's ID), apart from the repository record: it is derived data that a background
// writer rewrites.
type Languages struct {
	db *kv.DB
}

var _ ports.LanguageStore = (*Languages)(nil)

// Languages returns the language store over the same database. It is valid
// until the Store is closed.
func (s *Store) Languages() *Languages { return &Languages{db: s.db} }

const languagesPrefix = "lang/"

func languagesKey(sc repoScope) []byte { return sc.key(languagesPrefix) }

// Get returns the record of the repository of ID id, named by its current
// name; ok is false when there is none, or no repository has that ID (unknown,
// deleted, or being deleted).
func (l *Languages) Get(ctx context.Context, id domain.RepoID) (domain.RepoLanguages, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.RepoLanguages{}, false, err
	}
	snap := l.db.Snapshot(ctx)
	sc, name, found, err := liveScope(ctx, snap, id)
	if err != nil || !found {
		return domain.RepoLanguages{}, false, err
	}
	item, ok := snap.Get(ctx, languagesKey(sc))
	if !ok {
		return domain.RepoLanguages{}, false, nil
	}
	rec, err := decodeRepoLanguages(item.Value, name)
	if err != nil {
		return domain.RepoLanguages{}, false, err
	}
	return rec, true, nil
}

// Put stores rec for the repository of ID id (rec.Repo only names it). Every
// attempt finds the repository by that ID and guards it in its batch
// (writePinnedRepoID): it returns domain.ErrNotFound, and writes nothing,
// when no repository has the ID (missing, being deleted, or deleted, even
// when created again under the name).
func (l *Languages) Put(ctx context.Context, id domain.RepoID, rec domain.RepoLanguages) error {
	val, err := encodeRepoLanguages(rec)
	if err != nil {
		return err
	}
	return writePinnedRepoID(ctx, l.db, rec.Repo, id, repoMutationTries, "store languages", stagePutLanguages(val))
}

// stagePutLanguages stages the put of the encoded record val under the scope
// of the batch.
func stagePutLanguages(val []byte) func(b *kv.Batch, sc repoScope) error {
	return func(b *kv.Batch, sc repoScope) error {
		b.Put(languagesKey(sc), val)
		return nil
	}
}

// Delete removes the record of the repository of ID id named repo. A missing
// record is not an error, nor is a name that names no repository of that ID:
// the record of another repository created under the name is never removed.
func (l *Languages) Delete(ctx context.Context, repo domain.RepoName, id domain.RepoID) error {
	err := writePinnedRepoID(ctx, l.db, repo, id, repoMutationTries, "delete languages", stageDeleteLanguages)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}

// stageDeleteLanguages stages the delete of the record under the scope of the
// batch.
func stageDeleteLanguages(b *kv.Batch, sc repoScope) error {
	b.Delete(languagesKey(sc))
	return nil
}

func encodeRepoLanguages(r domain.RepoLanguages) ([]byte, error) {
	if r.Repo.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	pb := &storagepb.RepoLanguages{
		Repo:          r.Repo.String(),
		RepoCreatedAt: encodeTime(r.RepoCreatedAt),
		Commit:        r.Commit.String(),
		Version:       uint32(r.Version),
		ComputedAt:    encodeTime(r.ComputedAt),
		Truncated:     r.Truncated,
	}
	for _, l := range r.Languages {
		pb.Languages = append(pb.Languages, &storagepb.LanguageBytes{Name: l.Name, Bytes: l.Bytes})
	}
	val, err := proto.MarshalOptions{Deterministic: true}.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("%w: language record is not valid UTF-8", domain.ErrInvalid)
	}
	return val, nil
}

func decodeRepoLanguages(val []byte, repo domain.RepoName) (domain.RepoLanguages, error) {
	var pb storagepb.RepoLanguages
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.RepoLanguages{}, fmt.Errorf("decode languages record: %w", err)
	}
	var commit domain.ObjectID
	if pb.GetCommit() != "" {
		var err error
		if commit, err = domain.ParseObjectID(pb.GetCommit()); err != nil {
			return domain.RepoLanguages{}, fmt.Errorf("decode languages record: %w", err)
		}
	}
	rec := domain.RepoLanguages{
		Repo:          repo,
		RepoCreatedAt: decodeTime(pb.GetRepoCreatedAt()),
		Commit:        commit,
		Version:       int(pb.GetVersion()),
		ComputedAt:    decodeTime(pb.GetComputedAt()),
		Truncated:     pb.GetTruncated(),
	}
	for _, l := range pb.GetLanguages() {
		rec.Languages = append(rec.Languages, domain.LanguageBytes{Name: l.GetName(), Bytes: l.GetBytes()})
	}
	return rec, nil
}
