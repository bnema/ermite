// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// journalIDsKey marks that every journal entry written before the entries
// recorded their repository ID went through FillRepoIDs.
const journalIDsKey = "meta/journal-ids"

// journalFillChunk bounds the entries one batch of FillRepoIDs rewrites.
const journalFillChunk = 1000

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

// FillRepoIDs reads the journal from one snapshot and rewrites, journalFillChunk
// per batch, each entry without a repository ID that resolve gives one to.
// Each rewrite requires the entry at the version read: an entry pruned
// meanwhile is not written back (the batch conflicts and the pass fails, to
// be run again). Only the ID changes; the other fields, unknown ones
// included, are kept as stored.
func (j *Journal) FillRepoIDs(ctx context.Context, resolve func(name domain.RepoName, at time.Time) domain.RepoID) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("fill journal repository IDs: %w", err)
	}
	done := 0
	var b kv.Batch
	flush := func() error {
		if b.Len() == 0 {
			return nil
		}
		n := b.Len() / 2 // a precondition and a put per entry
		if _, err := j.db.Apply(ctx, &b); err != nil {
			if errors.Is(err, kv.ErrConflict) {
				err = domain.ErrConflict
			}
			return fmt.Errorf("fill journal repository IDs: %w", err)
		}
		done += n
		b.Reset()
		return nil
	}
	read := 0
	for key, item := range j.db.Snapshot(ctx).Prefix(ctx, []byte(journalPrefix)) {
		if read++; read%journalCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return done, fmt.Errorf("fill journal repository IDs: %w", err)
			}
		}
		val, ok, err := filledJournalEntry(item.Value, resolve)
		if err != nil {
			return done, fmt.Errorf("fill journal repository IDs: decode %s: %w", key, err)
		}
		if !ok {
			continue
		}
		b.RequireVersion(key, item.Version)
		b.Put(key, val)
		if b.Len()/2 == journalFillChunk {
			if err := flush(); err != nil {
				return done, err
			}
		}
	}
	if err := flush(); err != nil {
		return done, err
	}
	return done, errors.Join(ctx.Err(), j.db.Err())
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
