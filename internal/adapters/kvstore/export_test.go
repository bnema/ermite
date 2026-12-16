// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"

	kv "bnema.dev/ermite-kv"

	"bnema.dev/ermite/internal/domain"
)

// SetAfterSettingsSnapshot installs the hook that runs between the snapshot of
// DeleteEnvironment and its batch, and returns the function that removes it.
func SetAfterSettingsSnapshot(f func()) (restore func()) {
	afterSettingsSnapshot = f
	return func() { afterSettingsSnapshot = nil }
}

// SetAfterRepoTokenSnapshot installs the hook that runs after the snapshot of
// stageRepoTokens, and returns the function that removes it.
func SetAfterRepoTokenSnapshot(f func()) (restore func()) {
	afterRepoTokenSnapshot = f
	return func() { afterRepoTokenSnapshot = nil }
}

// SetUpgradeLimitsForTest lowers ermite-kv's batch limit and the upgrade chunk
// size of Open, and returns the function that restores them.
func SetUpgradeLimitsForTest(maxBatchBytes, chunkBytes int) (restore func()) {
	oldOpts, oldChunk := kvOptions, upgradeChunkBytes
	kvOptions = kv.Options{MaxBatchBytes: maxBatchBytes}
	upgradeChunkBytes = chunkBytes
	return func() { kvOptions, upgradeChunkBytes = oldOpts, oldChunk }
}

// DecodeConcurrencyRecord, EncodeConcurrencyRecord and EncodeConcurrencyMark
// expose the stored layout of a concurrency group to the tests.
var (
	DecodeConcurrencyRecord = decodeConcurrencyRecord
	EncodeConcurrencyRecord = encodeConcurrencyRecord
	EncodeConcurrencyMark   = encodeConcurrencyMark
)

// DecodeDepsJob and EncodeDepsJob expose the stored layout of a dependency job
// to the tests.
var (
	DecodeDepsJob = decodeDepsJob
	EncodeDepsJob = encodeDepsJob
)

// RawVersionForTest is the kv version of a runner record: it moves on every
// write.
func (c *CI) RawVersionForTest(ctx context.Context, id string) (uint64, bool) {
	item, ok := c.db.Get(ctx, runnerKey(id))
	return item.Version, ok
}

// CountKeysForTest counts the keys of the database under prefix.
func (s *Store) CountKeysForTest(ctx context.Context, prefix string) int {
	n := 0
	for range s.db.Snapshot(ctx).Prefix(ctx, []byte(prefix)) {
		n++
	}
	return n
}

// DropIssueRecordForTest deletes the issue record and leaves its open index
// entry: the state of an index that is stale.
func (i *Issues) DropIssueRecordForTest(ctx context.Context, repo domain.RepoName, n int64) error {
	var b kv.Batch
	b.Delete(issueKey(repo, n))
	_, err := i.db.Apply(ctx, &b)
	return err
}

// DropMRRecordForTest is DropIssueRecordForTest for a merge request.
func (m *MergeRequests) DropMRRecordForTest(ctx context.Context, repo domain.RepoName, n int64) error {
	var b kv.Batch
	b.Delete(mrKey(repo, n))
	_, err := m.db.Apply(ctx, &b)
	return err
}

// PutRawIssueForTest stores value as the issue record, bypassing the codec.
func (i *Issues) PutRawIssueForTest(ctx context.Context, repo domain.RepoName, n int64, value []byte) error {
	var b kv.Batch
	b.Put(issueKey(repo, n), value)
	_, err := i.db.Apply(ctx, &b)
	return err
}

// RawMirrorKey is the stored protobuf of the mirror key, for encryption-at-rest tests.
func (s *Store) RawMirrorKey(ctx context.Context) ([]byte, bool) {
	item, ok := s.db.Get(ctx, []byte(domain.MirrorKeyPath))
	return item.Value, ok
}

// PutRawForTest stores value under key, bypassing every codec and guard.
func (s *Store) PutRawForTest(ctx context.Context, key string, value []byte) error {
	var b kv.Batch
	b.Put([]byte(key), value)
	_, err := s.db.Apply(ctx, &b)
	return err
}
