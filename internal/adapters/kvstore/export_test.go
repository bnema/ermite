// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"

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

// SchemaDirsPendingForTest is the schema an upgraded store has after Open,
// until FinishRepoDirs.
const SchemaDirsPendingForTest = schemaDirsPending

// ApplyTriesForTest is how many times CI.Apply stages a batch at most.
const ApplyTriesForTest = applyTries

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

// ScopePrefixForTest is <prefix>@<id>/: where the keys of the repository with
// that ID are under prefix.
func ScopePrefixForTest(prefix string, id domain.RepoID) string { return scopeOf(id).prefix(prefix) }

// RepoPrefixForTest is <prefix><scope>/ for the repository that has the name
// now: where its keys are under prefix.
func (s *Store) RepoPrefixForTest(ctx context.Context, prefix string, repo domain.RepoName) (string, error) {
	sc, _, err := repoScopeOf(ctx, s.db.Snapshot(ctx), repo)
	if err != nil {
		return "", err
	}
	return sc.prefix(prefix), nil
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
	sc, _, err := repoScopeOf(ctx, i.db.Snapshot(ctx), repo)
	if err != nil {
		return err
	}
	var b kv.Batch
	b.Delete(issueKey(sc, n))
	_, err = i.db.Apply(ctx, &b)
	return err
}

// DropMRRecordForTest is DropIssueRecordForTest for a merge request.
func (m *MergeRequests) DropMRRecordForTest(ctx context.Context, repo domain.RepoName, n int64) error {
	sc, _, err := repoScopeOf(ctx, m.db.Snapshot(ctx), repo)
	if err != nil {
		return err
	}
	var b kv.Batch
	b.Delete(mrKey(sc, n))
	_, err = m.db.Apply(ctx, &b)
	return err
}

// PutRawIssueForTest stores value as the issue record, bypassing the codec.
func (i *Issues) PutRawIssueForTest(ctx context.Context, repo domain.RepoName, n int64, value []byte) error {
	sc, _, err := repoScopeOf(ctx, i.db.Snapshot(ctx), repo)
	if err != nil {
		return err
	}
	var b kv.Batch
	b.Put(issueKey(sc, n), value)
	_, err = i.db.Apply(ctx, &b)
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

// RepoIDForTest returns the ID of the repository named repo, for the calls
// that are pinned to it (CreateRun) and the reads by ID; "" when none has it.
func (c *CI) RepoIDForTest(t testing.TB, repo domain.RepoName) domain.RepoID {
	t.Helper()
	return repoIDForTest(t, c.db, repo)
}

// RepoIDForTest is CI.RepoIDForTest for the dependency records.
func (d *Deps) RepoIDForTest(t testing.TB, repo domain.RepoName) domain.RepoID {
	t.Helper()
	return repoIDForTest(t, d.db, repo)
}

// RepoIDForTest is CI.RepoIDForTest for the CI settings.
func (s *Settings) RepoIDForTest(t testing.TB, repo domain.RepoName) domain.RepoID {
	t.Helper()
	return repoIDForTest(t, s.db, repo)
}

// RepoIDForTest is CI.RepoIDForTest for the artifacts.
func (c *CIArtifacts) RepoIDForTest(t testing.TB, repo domain.RepoName) domain.RepoID {
	t.Helper()
	return repoIDForTest(t, c.db, repo)
}

func repoIDForTest(t testing.TB, db *kv.DB, repo domain.RepoName) domain.RepoID {
	t.Helper()
	item, ok := db.Get(context.Background(), repoKey(repo))
	if !ok {
		return ""
	}
	rec, err := decodeRepo(item.Value)
	if err != nil {
		t.Fatalf("decode repository %s: %v", repo, err)
	}
	return rec.ID
}

// repoIDOfName is the ID of the repository named name, or "" when there is
// none.
func (s *Store) repoIDOfName(ctx context.Context, name domain.RepoName) (domain.RepoID, error) {
	item, ok := s.db.Get(ctx, repoKey(name))
	if !ok {
		return "", nil
	}
	rec, err := decodeRepo(item.Value)
	if err != nil {
		return "", err
	}
	return rec.ID, nil
}

// DeleteNamedForTest deletes the repository that name names now (Delete
// pinned to its current ID); a missing one is not an error.
func (s *Store) DeleteNamedForTest(ctx context.Context, name domain.RepoName) error {
	id, err := s.repoIDOfName(ctx, name)
	if err != nil || id == "" {
		return err
	}
	return s.Delete(ctx, name, id)
}

// MutateNamedForTest is MutateForRepo on the repository that name names now.
func (s *Store) MutateNamedForTest(ctx context.Context, name domain.RepoName, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
	id, err := s.repoIDOfName(ctx, name)
	if err != nil {
		return domain.Repo{}, err
	}
	if id == "" {
		return domain.Repo{}, domain.ErrNotFound
	}
	return s.MutateForRepo(ctx, name, id, fn)
}
