// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

// putLegacyJournalEntry stores, as an older build did, an entry without a
// repository ID and with a summary of summary bytes: encodeJournalEntry
// would bound it.
func putLegacyJournalEntry(t *testing.T, s *Store, at time.Time, seq uint64, repo string, summary int) []byte {
	t.Helper()
	key := journalKey(at, seq, mustRepoName(t, repo))
	var b kv.Batch
	b.Put(key, mustMarshal(&storagepb.JournalEntry{At: encodeTime(at), Repo: repo, Kind: string(domain.JournalDefaultBranchPush), Summary: strings.Repeat("s", summary)}))
	_, err := s.db.Apply(context.Background(), &b)
	require.NoError(t, err)
	return key
}

func openJournalTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

func journalRepoIDOf(t *testing.T, s *Store, key []byte) domain.RepoID {
	t.Helper()
	item, ok := s.db.Get(context.Background(), key)
	require.True(t, ok)
	e, err := decodeJournalEntry(item.Value)
	require.NoError(t, err)
	return e.RepoID
}

// GO-008: twenty entries of 1 MiB each do not fit one batch of the store
// (16 MiB): the fill sizes its batches by bytes, and an entry larger than the
// budget goes alone in its batch.
func TestJournalFillSizesBatchesByBytes(t *testing.T) {
	s := openJournalTestStore(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	id := domain.NewRepoID()
	var keys [][]byte
	for i := range 20 {
		keys = append(keys, putLegacyJournalEntry(t, s, at.Add(time.Duration(i)*time.Second), uint64(i+1), "proj", 1<<20))
	}
	n, err := s.Journal().FillRepoIDs(context.Background(), func(domain.RepoName, time.Time) domain.RepoID { return id })
	require.NoError(t, err)
	assert.Equal(t, 20, n)
	for _, k := range keys {
		assert.Equal(t, id, journalRepoIDOf(t, s, k))
	}
}

// An entry that, filled, would not fit a batch of the store alone is left
// without an ID and logged; the others are filled and the pass completes.
func TestJournalFillSkipsAnEntryLargerThanABatch(t *testing.T) {
	t.Cleanup(SetUpgradeLimitsForTest(64<<10, 16<<10))
	logs := new(bytes.Buffer)
	ctx := zerowrap.WithCtx(context.Background(), zerowrap.New(zerowrap.Config{Level: "warn", Format: "json", Output: logs}))
	s := openJournalTestStore(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	id := domain.NewRepoID()
	small := putLegacyJournalEntry(t, s, at, 1, "proj", 10)
	big := putLegacyJournalEntry(t, s, at.Add(time.Second), 2, "proj", 40<<10)
	fits := putLegacyJournalEntry(t, s, at.Add(2*time.Second), 3, "proj", 20<<10)
	// The store was opened with a 64 KiB limit; the fill reads the limit a
	// store opens with, now 32 KiB: big, filled, no longer fits a batch.
	kvOptions = kv.Options{MaxBatchBytes: 32 << 10}
	n, err := s.Journal().FillRepoIDs(ctx, func(domain.RepoName, time.Time) domain.RepoID { return id })
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, id, journalRepoIDOf(t, s, small))
	assert.Equal(t, id, journalRepoIDOf(t, s, fits))
	assert.Empty(t, journalRepoIDOf(t, s, big))
	assert.Contains(t, logs.String(), "journal entry too large to rewrite")
}

// GO-009: a write between the snapshot of the fill and its batch makes the
// batch conflict; the fill takes a new snapshot and fills the entry. A write
// at every pass ends with domain.ErrConflict after journalFillTries passes.
func TestJournalFillRetriesOnAConflict(t *testing.T) {
	ctx := context.Background()
	s := openJournalTestStore(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	id := domain.NewRepoID()
	key := putLegacyJournalEntry(t, s, at, 1, "proj", 10)
	touch := func() { // the same value, a new version
		item, ok := s.db.Get(ctx, key)
		require.True(t, ok)
		var b kv.Batch
		b.Put(key, item.Value)
		_, err := s.db.Apply(ctx, &b)
		require.NoError(t, err)
	}
	passes := 0
	n, err := s.Journal().FillRepoIDs(ctx, func(domain.RepoName, time.Time) domain.RepoID {
		if passes++; passes == 1 {
			touch()
		}
		return id
	})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 2, passes)
	assert.Equal(t, id, journalRepoIDOf(t, s, key))

	other := putLegacyJournalEntry(t, s, at.Add(time.Second), 2, "other", 10)
	passes = 0
	_, err = s.Journal().FillRepoIDs(ctx, func(domain.RepoName, time.Time) domain.RepoID {
		passes++
		key = other
		touch()
		return id
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	assert.Equal(t, journalFillTries, passes)
	assert.Empty(t, journalRepoIDOf(t, s, other))
}
