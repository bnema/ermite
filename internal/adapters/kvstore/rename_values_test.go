// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"slices"
	"strings"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// simulateRename renames the repository from → to as a rename would: only
// its repo/<name> record and the name in its ID reservation (the reverse
// index) change; no other key is rewritten.
func simulateRename(t *testing.T, s *Store, from, to domain.RepoName) {
	t.Helper()
	ctx := context.Background()
	rec, err := s.Get(ctx, from)
	require.NoError(t, err)
	rec.Name = to
	val, err := encodeRepo(rec)
	require.NoError(t, err)
	var b kv.Batch
	b.Delete(repoKey(from))
	b.RequireAbsent(repoKey(to))
	b.Put(repoKey(to), val)
	b.Put(repoIDKey(scopeOf(rec.ID)), []byte(to.String()))
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
}

// existingKeys is the subset of keys that snap holds, as strings.
func existingKeys(ctx context.Context, snap *kv.Snapshot, keys [][]byte) []string {
	var out []string
	for _, k := range keys {
		if _, ok := snap.Get(ctx, k); ok {
			out = append(out, string(k))
		}
	}
	slices.Sort(out)
	return out
}

// The records named by a global ID reach their repository by its ID: after a
// rename that rewrites only repo/<name> and the reverse index, the runner
// path (run source, then the run), the open runs, the jobs, the artifacts,
// the release assets and the repository tokens all still resolve, under the
// new name where they return one. Delete of the renamed repository removes
// every key of it, and none of the other repository's.
func TestGlobalRecordsSurviveARename(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	proj, proj2, renamed := mustRepoName(t, "proj"), mustRepoName(t, "proj-2"), mustRepoName(t, "proj-renamed")
	reader := fillEveryFamilyWith(t, s, proj, "foreign")
	fillEveryFamilyWith(t, s, proj2, "foreign-2")

	snap := s.db.Snapshot(ctx)
	sc, _, err := repoScopeOf(ctx, snap, proj)
	require.NoError(t, err)
	keys, err := repoDataKeys(ctx, snap, proj)
	require.NoError(t, err)
	inventory := existingKeys(ctx, snap, keys)
	keys2, err := repoDataKeys(ctx, snap, proj2)
	require.NoError(t, err)
	inventory2 := existingKeys(ctx, snap, keys2)
	require.NotEmpty(t, inventory)

	simulateRename(t, s, proj, renamed)
	ci, arts, rels := s.CI(), s.Artifacts(), s.Releases()

	// The runner path: the run source names the repository, the run is read
	// under it (CI.loadRun).
	runIDs, err := ci.RunIDs(ctx, renamed)
	require.NoError(t, err)
	require.Len(t, runIDs, 1)
	runID := runIDs[0]
	src, err := ci.GetRunSource(ctx, runID)
	require.NoError(t, err)
	assert.Equal(t, renamed, src.Repo)
	_, err = ci.GetRun(ctx, src.Repo, runID)
	require.NoError(t, err)
	_, err = ci.GetRun(ctx, proj, runID)
	require.ErrorIs(t, err, domain.ErrNotFound, "the old name names nothing")

	open, err := ci.ListOpenRuns(ctx)
	require.NoError(t, err)
	var openIDs []int64
	for _, r := range open {
		openIDs = append(openIDs, r.ID)
	}
	assert.Contains(t, openIDs, runID)

	// The jobs, by every reader.
	jobs, err := ci.ListJobs(ctx, runID, 1)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	for _, j := range jobs {
		assert.Equal(t, renamed, j.Repo)
		got, err := ci.GetJob(ctx, runID, 1, j.ID)
		require.NoError(t, err)
		assert.Equal(t, renamed, got.Repo)
	}
	byToken, err := ci.FindJobByToken(ctx, domain.HashTokenSecret("ermitejob_proj"), rekeyCreated)
	require.NoError(t, err)
	assert.Equal(t, renamed, byToken.Repo)
	ready, err := ci.ListReadyJobs(ctx, 0)
	require.NoError(t, err)
	active, err := ci.ListActiveJobs(ctx)
	require.NoError(t, err)
	seen := 0
	for _, j := range append(ready, active...) {
		if j.RunID == runID {
			assert.Equal(t, renamed, j.Repo)
			seen++
		}
	}
	assert.Equal(t, 2, seen, "one ready job, one active job")

	// The artifacts, through their id index.
	listed, err := arts.RunArtifacts(ctx, renamed, runID)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	got, err := arts.GetArtifact(ctx, listed[0].ID)
	require.NoError(t, err)
	assert.Equal(t, listed[0].ID, got.ID)
	assert.Equal(t, renamed, got.Repo, "an artifact names the current repository")

	// The release assets.
	releases, err := rels.ListReleases(ctx, renamed)
	require.NoError(t, err)
	require.Len(t, releases, 1)
	assets, err := rels.ListAssets(ctx, renamed, releases[0].ID)
	require.NoError(t, err)
	require.Len(t, assets, 1)
	assert.Equal(t, renamed, assets[0].Repo)
	asset, err := rels.GetAsset(ctx, assets[0].ID)
	require.NoError(t, err)
	assert.Equal(t, renamed, asset.Repo)
	byName, err := rels.GetAssetByName(ctx, renamed, releases[0].ID, asset.Name)
	require.NoError(t, err)
	assert.Equal(t, renamed, byName.Repo)
	all, err := rels.AllAssets(ctx)
	require.NoError(t, err)
	owners := map[int64]domain.RepoName{}
	for _, a := range all {
		owners[a.ID] = a.Repo
	}
	assert.Equal(t, renamed, owners[asset.ID])

	// The repository tokens: the job's own, and the archive token of another
	// repository's job that reads it.
	for _, h := range []domain.TokenHash{domain.HashTokenSecret("ermitegh_proj"), reader.token.Hash} {
		tok, err := ci.FindRepoTokenByHash(ctx, h)
		require.NoError(t, err)
		assert.Equal(t, renamed, tok.Repo)
		byID, err := ci.GetRepoToken(ctx, tok.ID)
		require.NoError(t, err)
		assert.Equal(t, renamed, byID.Repo)
	}

	// The other repository is untouched.
	ids2, err := ci.RunIDs(ctx, proj2)
	require.NoError(t, err)
	require.Len(t, ids2, 1)
	src2, err := ci.GetRunSource(ctx, ids2[0])
	require.NoError(t, err)
	assert.Equal(t, proj2, src2.Repo)
	tok2, err := ci.FindRepoTokenByHash(ctx, domain.HashTokenSecret("ermitegh_proj-2"))
	require.NoError(t, err)
	assert.Equal(t, proj2, tok2.Repo)

	// Delete of the renamed repository finds the same keys as under the old
	// name, removes all of them and its own records, and nothing of proj-2.
	snap = s.db.Snapshot(ctx)
	keys, err = repoDataKeys(ctx, snap, renamed)
	require.NoError(t, err)
	assert.Equal(t, inventory, existingKeys(ctx, snap, keys), "the inventory does not depend on the name")
	require.NoError(t, s.Delete(ctx, renamed))
	snap = s.db.Snapshot(ctx)
	for _, k := range inventory {
		_, ok := snap.Get(ctx, []byte(k))
		assert.False(t, ok, "Delete leaves %q", k)
	}
	for k := range snap.Prefix(ctx, nil) {
		ks := string(k)
		if strings.HasPrefix(ks, journalPrefix) {
			continue
		}
		assert.NotContains(t, ks, string(sc), "Delete leaves a key of the renamed repository")
	}
	for _, k := range repoRecordKeys(renamed, sc) {
		_, ok := snap.Get(ctx, k)
		assert.False(t, ok, "Delete leaves %q", k)
	}
	assert.Equal(t, inventory2, existingKeys(ctx, snap, keys2), "proj-2 keeps every key")
}
