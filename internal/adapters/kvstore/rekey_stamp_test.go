// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"fmt"
	"strings"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

// legacyGlobals rewrites the global records of snap as a schema 16 build
// wrote them: the run sources, jobs and release assets without the ID of
// their repository, the open runs and the artifact id index naming it by
// name, and a relid/ index for every release. names maps each scope to its
// repository name.
func legacyGlobals(t *testing.T, ctx context.Context, snap *kv.Snapshot, names map[repoScope]domain.RepoName, b *kv.Batch) {
	t.Helper()
	strip := func(prefix string, m proto.Message, clear func()) {
		for key, item := range snap.Prefix(ctx, []byte(prefix)) {
			require.NoError(t, proto.Unmarshal(item.Value, m))
			clear()
			b.Put(key, mustMarshal(m))
		}
	}
	var src storagepb.CIRunSource
	strip(runSrcPrefix, &src, func() { require.NotEmpty(t, src.RepoId); src.RepoId = "" })
	var job storagepb.CIJob
	strip(jobPrefix, &job, func() { require.NotEmpty(t, job.RepoId); job.RepoId = "" })
	var asset storagepb.ReleaseAsset
	strip(relAssetPrefix, &asset, func() { require.NotEmpty(t, asset.RepoId); asset.RepoId = "" })
	for key, item := range snap.Prefix(ctx, []byte(openPrefix)) {
		b.Put(key, []byte(names[repoScope(item.Value)].String()))
	}
	for key, item := range snap.Prefix(ctx, []byte(artifactIDPrefix)) {
		seg, run, _ := strings.Cut(string(item.Value), "/")
		b.Put(key, []byte(names[repoScope(seg)].String()+"/"+run))
	}
	for key := range snap.Prefix(ctx, []byte(relPrefix)) {
		sc, rest, ok := cutScope(key, relPrefix)
		require.True(t, ok)
		b.Put([]byte(relIDPrefix+rest), []byte(names[sc].String()))
	}
}

// legacyOrphans are global records of schema 16 that name "proj" but whose
// parent key is gone: what a delete of an older "proj" missed. The "proj" of
// the store is a repository created again under the name, which they must
// never be bound to.
func legacyOrphans(t *testing.T) map[string][]byte {
	t.Helper()
	const run, artifact, asset = 99, 77, 88
	return map[string][]byte{
		string(runSrcKey(run)):                 mustMarshal(&storagepb.CIRunSource{RunId: run, Repo: "proj", WorkflowYaml: "on: push"}),
		string(jobKey(run, 1, "build")):        mustMarshal(&storagepb.CIJob{Id: "build", RunId: run, RunAttempt: 1, Attempt: 1, Repo: "proj"}),
		string(openKey(run)):                   []byte("proj"),
		string(artifactIDKey(artifact)):        []byte("proj/" + fmt.Sprintf(idFormat, run)),
		string(relAssetKey(asset)):             mustMarshal(&storagepb.ReleaseAsset{Id: asset, ReleaseId: 1, Repo: "proj", Name: "old.bin", State: string(domain.ReleaseAssetUploaded)}),
		relIDPrefix + fmt.Sprintf(idFormat, 1): []byte("proj"),
	}
}

// A schema 16 store, proj and proj-2 with every global record named by name
// and their per-repository keys under the name, opens at schema 18 with the
// global records bound to the ID of their repository, taken from the scope of
// their parent key: the run sources, jobs and open runs from their run, the
// artifact index from its artifact, the release assets from their name index.
// The ID reservations, missing or empty, name their repository; relid/ is
// gone. The orphans of an older proj, whose parent keys are gone, are left
// as they were, never bound to the proj of the store, and counted as orphans.
func TestRekeyBackfillsTheRepositoryIDFromTheScopedSide(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	repos := []domain.RepoName{mustRepoName(t, "proj"), mustRepoName(t, "proj-2")}
	ids := map[domain.RepoName]domain.RepoID{}
	ci := map[domain.RepoName]ciFixture{}
	rel := map[domain.RepoName]releaseFixture{}
	for _, r := range repos {
		ids[r] = domain.NewRepoID()
		require.NoError(t, s.Create(ctx, domain.Repo{ID: ids[r], Name: r, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
		ci[r] = fillRepoCI(t, s, r)
		rel[r] = fillReleases(t, s, r)
	}
	snap := s.db.Snapshot(ctx)
	names := map[repoScope]domain.RepoName{}
	for r, id := range ids {
		names[scopeOf(id)] = r
	}
	var b kv.Batch
	legacyGlobals(t, ctx, snap, names, &b)
	b.Put(repoIDKey(scopeOf(ids[repos[0]])), nil) // reserved empty by an earlier commit
	b.Delete(repoIDKey(scopeOf(ids[repos[1]])))   // never reserved
	orphans := legacyOrphans(t)
	for k, v := range orphans {
		b.Put([]byte(k), v)
	}
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	unrekeyPrefixes(t, s, append(ciPrefixes(t), releasePrefixes(t)...))
	_, named := rawValue(t, s, "run/proj/"+fmt.Sprintf(idFormat, ci[repos[0]].run))
	require.True(t, named, "the fixture holds the runs by name")
	require.NoError(t, s.Close(ctx))

	s, err = Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	v, _ := readSchemaInternal(t, s)
	require.Equal(t, uint32(schemaDirsPending), v)

	for _, r := range repos {
		sc, id := scopeOf(ids[r]), string(ids[r])
		name, err := nameOfScope(ctx, s.db, sc)
		require.NoError(t, err)
		assert.Equal(t, r, name, "the reservation names %s", r)

		run := ci[r].run
		item, ok := s.db.Get(ctx, runSrcKey(run))
		require.True(t, ok)
		var src storagepb.CIRunSource
		require.NoError(t, proto.Unmarshal(item.Value, &src))
		assert.Equal(t, id, src.GetRepoId(), "the source of the run of %s", r)
		n := 0
		for _, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(jobsPrefix(run))) {
			var job storagepb.CIJob
			require.NoError(t, proto.Unmarshal(item.Value, &job))
			assert.Equal(t, id, job.GetRepoId(), "a job of %s", r)
			n++
		}
		assert.Equal(t, 1, n)
		open, _ := rawValue(t, s, string(openKey(run)))
		assert.Equal(t, string(sc), open)
		idx, _ := rawValue(t, s, string(artifactIDKey(ci[r].artifact)))
		assert.Equal(t, string(sc)+"/"+fmt.Sprintf(idFormat, run), idx)
		item, ok = s.db.Get(ctx, relAssetKey(rel[r].asset))
		require.True(t, ok)
		var asset storagepb.ReleaseAsset
		require.NoError(t, proto.Unmarshal(item.Value, &asset))
		assert.Equal(t, id, asset.GetRepoId(), "the asset of %s", r)

		// The readers reach every record.
		got, err := s.CI().GetRunSource(ctx, run)
		require.NoError(t, err)
		assert.Equal(t, r, got.Repo)
		assert.Equal(t, domain.RepoID(id), got.RepoID)
		_, err = s.CI().GetRun(ctx, got.RepoID, run)
		require.NoError(t, err)
		_, err = s.Artifacts().GetArtifact(ctx, ci[r].artifact)
		require.NoError(t, err)
		a, err := s.Releases().GetAsset(ctx, rel[r].asset)
		require.NoError(t, err)
		assert.Equal(t, r, a.Repo)
		tok, err := s.CI().FindRepoTokenByHash(ctx, ci[r].token.Hash)
		require.NoError(t, err)
		assert.Equal(t, r, tok.Repo)
	}
	assert.Zero(t, s.CountKeysForTest(ctx, relIDPrefix), "relid/ is dropped")

	// The orphans stay as they were, bound to nothing, and no reader finds
	// them under the proj of the store.
	for k, v := range orphans {
		if strings.HasPrefix(k, relIDPrefix) {
			continue
		}
		got, ok := rawValue(t, s, k)
		require.True(t, ok, "orphan %q is left", k)
		assert.Equal(t, string(v), got, "orphan %q is not stamped", k)
	}
	_, err = s.CI().GetRunSource(ctx, 99)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.CI().GetJob(ctx, 99, 1, "build")
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Artifacts().GetArtifact(ctx, 77)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Releases().GetAsset(ctx, 88)
	require.ErrorIs(t, err, domain.ErrNotFound)
	open, err := s.CI().ListOpenRuns(ctx)
	require.NoError(t, err)
	for _, r := range open {
		assert.NotEqual(t, int64(99), r.ID)
	}
	all, err := s.Releases().AllAssets(ctx)
	require.NoError(t, err)
	for _, a := range all {
		assert.NotEqual(t, int64(88), a.ID)
	}
	counted := map[string]int{}
	for _, o := range rekeyOrphans(ctx, s.db.Snapshot(ctx)) {
		counted[o.prefix] = o.keys
	}
	assert.Equal(t, map[string]int{runSrcPrefix: 1, openPrefix: 1, jobPrefix: 1, artifactIDPrefix: 1, relAssetPrefix: 1}, counted)

	// The backfill runs again with nothing left to do.
	n, err := s.rekeyBackfill(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
}

// A rewrite of the backfill that cannot fit one batch is refused before the
// re-key starts, like a move: Open fails naming the key, and the schema
// stays where it was.
func TestRekeyPreflightRefusesAStampOverTheBatchLimit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "proj"), Visibility: domain.VisibilityPrivate}))
	var b kv.Batch
	b.Put([]byte(schemaKey), mustMarshal(&storagepb.SchemaVersion{Version: schemaTokenRepoIDs}))
	b.Put([]byte(runPrefix+"proj/"+fmt.Sprintf(idFormat, 1)), []byte("run"))
	b.Put(runSrcKey(1), mustMarshal(&storagepb.CIRunSource{RunId: 1, Repo: "proj", WorkflowYaml: strings.Repeat("y", 5000)}))
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))

	oldOpts := kvOptions
	t.Cleanup(func() { kvOptions = oldOpts })
	kvOptions = kv.Options{MaxBatchBytes: 4 << 10}
	_, err = Open(ctx, dir)
	require.Error(t, err)
	assert.ErrorContains(t, err, string(runSrcKey(1)))
	assert.ErrorContains(t, err, "4096 bytes")

	kvOptions = oldOpts
	s, err = Open(ctx, dir)
	require.NoError(t, err, "with room for it, the re-key runs")
	t.Cleanup(func() { _ = s.Close(ctx) })
	src, err := s.CI().GetRunSource(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, "proj", src.Repo.String())
}
