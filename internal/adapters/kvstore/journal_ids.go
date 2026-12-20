// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// journalIDsKey marks that every journal entry written before the entries
// recorded their repository ID went through FillRepoIDs.
const journalIDsKey = "meta/journal-ids"

// journalFillTries bounds the passes FillRepoIDs makes when a write
// conflicts with its snapshot.
const journalFillTries = 8

var (
	_ ports.JournalIDFillStore = (*Journal)(nil)
	_ ports.RenameReadiness    = (*Store)(nil)
)

// SecretsBoundToID reports whether the startup re-seal pass of the CI
// secrets completed (Settings.SecretsBoundToID).
func (s *Store) SecretsBoundToID(ctx context.Context) (bool, error) {
	return s.Settings().SecretsBoundToID(ctx)
}

// JournalIDsFilled reports whether the startup pass that fills in the
// repository ID of the older journal entries completed.
func (s *Store) JournalIDsFilled(ctx context.Context) (bool, error) {
	return s.Journal().JournalIDsFilled(ctx)
}

// JournalIDsFilled reports whether FillRepoIDs ran to its end and the marker
// was written.
func (j *Journal) JournalIDsFilled(ctx context.Context) (bool, error) {
	_, ok := j.db.Get(ctx, []byte(journalIDsKey))
	return ok, errors.Join(ctx.Err(), j.db.Err())
}

// MarkJournalIDsFilled writes the marker of the completed pass.
func (j *Journal) MarkJournalIDsFilled(ctx context.Context) error {
	var b kv.Batch
	b.Put([]byte(journalIDsKey), nil)
	if _, err := j.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("mark the journal entries filled: %w", err)
	}
	return nil
}

// FillRepoIDs rewrites each entry without a repository ID that resolve
// gives one to, in batches of at most rekeyChunkBudget encoded bytes, each
// requiring its entries at the versions read. A batch that conflicts (an
// entry pruned or rewritten since the snapshot) ends the pass, and a new one
// starts from a new snapshot, at most journalFillTries times: the entries
// already filled are skipped. Only the ID changes; the other fields, unknown
// ones included, are kept as stored.
func (j *Journal) FillRepoIDs(ctx context.Context, resolve func(name domain.RepoName, at time.Time) domain.RepoID) (int, error) {
	done := 0
	for range journalFillTries {
		if err := ctx.Err(); err != nil {
			return done, fmt.Errorf("fill journal repository IDs: %w", err)
		}
		n, err := j.fillOnce(ctx, resolve)
		done += n
		if !errors.Is(err, kv.ErrConflict) {
			if err != nil {
				return done, fmt.Errorf("fill journal repository IDs: %w", err)
			}
			return done, nil
		}
	}
	return done, fmt.Errorf("fill journal repository IDs: %w", domain.ErrConflict)
}

// journalFill is the pending batch of one pass of FillRepoIDs and its
// encoded size.
type journalFill struct {
	db   *kv.DB
	b    kv.Batch
	size int
	done int
}

// add stages the rewrite of key, read at version, with val, committing the
// pending batch first when the rewrite would take it over the budget: a
// rewrite larger than the budget goes alone in its batch.
func (f *journalFill) add(ctx context.Context, key []byte, version uint64, val []byte) error {
	n := putSize(len(key), len(val)) + len(key) // the put, and the precondition's key
	if f.b.Len() > 0 && f.size+n > rekeyChunkBudget() {
		if err := f.flush(ctx); err != nil {
			return err
		}
	}
	f.b.RequireVersion(key, version)
	f.b.Put(key, val)
	f.size += n
	return nil
}

func (f *journalFill) flush(ctx context.Context) error {
	if f.b.Len() == 0 {
		return nil
	}
	n := f.b.Len() / 2 // a precondition and a put per entry
	if _, err := f.db.Apply(ctx, &f.b); err != nil {
		return err
	}
	f.done += n
	f.b.Reset()
	f.size = 0
	return nil
}

// fillOnce is one pass of FillRepoIDs over one snapshot. An entry that,
// filled, would not fit a batch of the store on its own is left without an
// ID and logged: it could never be written, and it must not keep the server
// from starting; it then matches no repository, like an entry whose
// repository is unknown. Since encodeJournalEntry bounds the text of an
// entry, only an entry written before that bound can be that large.
func (j *Journal) fillOnce(ctx context.Context, resolve func(domain.RepoName, time.Time) domain.RepoID) (int, error) {
	f := journalFill{db: j.db}
	limit := rekeyBatchLimit() - rekeyBatchHeader
	read := 0
	for key, item := range j.db.Snapshot(ctx).Prefix(ctx, []byte(journalPrefix)) {
		if read++; read%journalCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return f.done, err
			}
		}
		val, ok, err := filledJournalEntry(item.Value, resolve)
		if err != nil {
			return f.done, fmt.Errorf("decode %s: %w", key, err)
		}
		if !ok {
			continue
		}
		if putSize(len(key), len(val)) > limit {
			log := zerowrap.FromCtx(ctx)
			log.Warn().Str("key", string(key)).Int("bytes", len(val)).Msg("journal entry too large to rewrite: left without a repository ID")
			continue
		}
		if err := f.add(ctx, key, item.Version, val); err != nil {
			return f.done, err
		}
	}
	if err := f.flush(ctx); err != nil {
		return f.done, err
	}
	return f.done, errors.Join(ctx.Err(), j.db.Err())
}

// filledJournalEntry is the stored entry val with the ID resolve gives it,
// and ok true; ok is false for an entry that has an ID already or that
// resolve gives none.
func filledJournalEntry(val []byte, resolve func(domain.RepoName, time.Time) domain.RepoID) ([]byte, bool, error) {
	var pb storagepb.JournalEntry
	if err := proto.Unmarshal(val, &pb); err != nil {
		return nil, false, err
	}
	if pb.GetRepoId() != "" {
		return nil, false, nil
	}
	name, err := domain.ParseRepoName(pb.GetRepo())
	if err != nil {
		return nil, false, err
	}
	id := resolve(name, decodeTime(pb.GetAt()))
	if id == "" {
		return nil, false, nil
	}
	pb.RepoId = string(id)
	return mustMarshal(&pb), true, nil
}
