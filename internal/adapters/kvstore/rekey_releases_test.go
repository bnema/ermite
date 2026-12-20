// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"strings"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// releasePrefixes are the prefixes of the releases family.
func releasePrefixes(t *testing.T) []string {
	t.Helper()
	for _, f := range rekeyFamilies {
		if f.name == "releases" {
			require.Len(t, f.prefixes, 5)
			return f.prefixes
		}
	}
	t.Fatal("no releases family")
	return nil
}

// releaseFixture is what fillReleases stored for one repository.
type releaseFixture struct{ release, asset int64 }

// fillReleases stores, through ApplyReleases, a release of the repository
// marked latest, with a tag, an asset and its name index, and the usage gate;
// the titles and names name the repository.
func fillReleases(t *testing.T, s *Store, repo domain.RepoName) releaseFixture {
	t.Helper()
	ctx := context.Background()
	rels := s.Releases()
	meta, err := s.Get(ctx, repo)
	require.NoError(t, err)
	rid, err := rels.NextReleaseID(ctx)
	require.NoError(t, err)
	aid, err := rels.NextReleaseID(ctx)
	require.NoError(t, err)
	at := rekeyCreated
	r := domain.Release{ID: rid, Repo: repo, Tag: "v1", Title: repo.String(), MakeLatest: true, TargetCommitish: "main", Author: "a", CreatedAt: at, PublishedAt: at, UpdatedAt: at, EverPublished: true}
	a := domain.ReleaseAsset{ID: aid, ReleaseID: rid, RepoID: meta.ID, Repo: repo, Name: repo.String() + ".bin", ContentType: "application/octet-stream", Size: 1, State: domain.ReleaseAssetUploading, Uploader: "a", Charged: 1, CreatedAt: at, UpdatedAt: at}
	require.NoError(t, rels.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: meta.ID, SetLatest: true, LatestID: rid, Used: 7, PutReleases: []domain.Release{r}, PutAssets: []domain.ReleaseAsset{a}}))
	return releaseFixture{release: rid, asset: aid}
}

// A schema 16 store, the release keys of proj and proj-2 by name, opens
// re-keyed: every key is back under its scope with its value unchanged, none
// is left under a name, the release store reads everything back, and Delete
// removes proj's release keys, its global ones included, and only those.
func TestRekeyMovesReleases(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	repos := []domain.RepoName{mustRepoName(t, "proj"), mustRepoName(t, "proj-2")}
	fix := map[domain.RepoName]releaseFixture{}
	for _, r := range repos {
		require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: r, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
		fix[r] = fillReleases(t, s, r)
	}
	scoped := unrekeyPrefixes(t, s, releasePrefixes(t))
	for _, k := range []string{"rel/proj/", "reltag/proj-2/v1", "relassets/proj/", "rellatest/proj-2", "reluse/proj"} {
		n := 0
		for range s.db.Snapshot(ctx).Prefix(ctx, []byte(k)) {
			n++
		}
		require.Positive(t, n, "the fixture holds %q by name", k)
	}
	require.NoError(t, s.Close(ctx))

	s, err = Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	v, _ := readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaDirsPending), v)
	got := map[string]string{}
	for _, p := range releasePrefixes(t) {
		for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(p)) {
			got[string(key)] = string(item.Value)
			assert.True(t, strings.HasPrefix(string(key), p+repoScopeMarker), "key %q is still under a name", key)
		}
	}
	assert.Equal(t, scoped, got, "every key moved back to its scope, its value unchanged")

	rels := s.Releases()
	for _, r := range repos {
		f := fix[r]
		rel, err := rels.GetRelease(ctx, scopeOfRepo(t, s, r).id(), f.release)
		require.NoError(t, err)
		assert.Equal(t, r.String(), rel.Title)
		byTag, err := rels.GetReleaseByTag(ctx, scopeOfRepo(t, s, r).id(), "v1")
		require.NoError(t, err)
		assert.Equal(t, f.release, byTag.ID)
		latest, err := rels.GetLatestRelease(ctx, scopeOfRepo(t, s, r).id())
		require.NoError(t, err)
		assert.Equal(t, f.release, latest.ID)
		list, err := rels.ListReleases(ctx, scopeOfRepo(t, s, r).id())
		require.NoError(t, err)
		assert.Len(t, list, 1)
		used, version, err := rels.ReleaseUsage(ctx, scopeOfRepo(t, s, r).id())
		require.NoError(t, err)
		assert.Equal(t, int64(7), used)
		assert.NotZero(t, version)
		asset, err := rels.GetAssetByName(ctx, scopeOfRepo(t, s, r).id(), f.release, r.String()+".bin")
		require.NoError(t, err)
		assert.Equal(t, f.asset, asset.ID)
		assets, err := rels.ListAssets(ctx, scopeOfRepo(t, s, r).id(), f.release)
		require.NoError(t, err)
		assert.Len(t, assets, 1)
		byID, err := rels.GetAsset(ctx, f.asset)
		require.NoError(t, err)
		assert.Equal(t, r, byID.Repo)
	}

	// Delete removes every release key of proj by its scope, with its
	// relasset/ keys, and leaves proj-2's.
	gone, kept := scopeOfRepo(t, s, repos[0]), scopeOfRepo(t, s, repos[1])
	require.NoError(t, s.DeleteNamedForTest(ctx, repos[0]))
	for _, p := range releasePrefixes(t) {
		for key := range s.db.Snapshot(ctx).Prefix(ctx, []byte(p)) {
			assert.NotContains(t, string(key), string(gone), "proj keeps %q", key)
		}
		assert.Positive(t, s.CountKeysForTest(ctx, p+string(kept)), "proj-2 keeps its keys under %q", p)
	}
	_, ok := s.db.Get(ctx, relAssetKey(fix[repos[0]].asset))
	assert.False(t, ok)
	_, ok = s.db.Get(ctx, relAssetKey(fix[repos[1]].asset))
	assert.True(t, ok)
}

// A repository created again under a name reads none of the release keys of
// the one deleted before it, even when they were left behind, and the latest
// index rebuild skips a key left under a name.
func TestReleasesOfARecreatedRepository(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	oldID := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: oldID, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	f := fillReleases(t, s, repo)
	// The repository record replaced without Delete's cleanup.
	newID := domain.NewRepoID()
	rec, err := encodeRepo(domain.Repo{ID: newID, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated})
	require.NoError(t, err)
	require.NoError(t, s.PutRawForTest(ctx, string(repoKey(repo)), rec))
	rels := s.Releases()
	_, err = rels.GetRelease(ctx, scopeOfRepo(t, s, repo).id(), f.release)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = rels.GetReleaseByTag(ctx, scopeOfRepo(t, s, repo).id(), "v1")
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = rels.GetLatestRelease(ctx, scopeOfRepo(t, s, repo).id())
	require.ErrorIs(t, err, domain.ErrNotFound)
	list, err := rels.ListReleases(ctx, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)
	assert.Empty(t, list)
	used, version, err := rels.ReleaseUsage(ctx, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)
	assert.Zero(t, used)
	assert.Zero(t, version)
	// The old ID, whose reservation still names the name, reads nothing
	// either: the name holds another repository.
	_, err = rels.GetRelease(ctx, oldID, f.release)
	require.ErrorIs(t, err, domain.ErrNotFound)
	list, err = rels.ListReleases(ctx, oldID)
	require.NoError(t, err)
	assert.Empty(t, list)
	// The new repository, once reserved as Create reserves it, writes its
	// own usage gate from scratch.
	require.NoError(t, s.PutRawForTest(ctx, string(repoIDKey(scopeOf(newID))), []byte(repo.String())))
	require.NoError(t, rels.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: newID, Used: 1}))

	// A release left under a name: the rebuild of the latest index skips it.
	require.NoError(t, s.PutRawForTest(ctx, "rel/gone/00000000000000000099", encodeRelease(domain.Release{ID: 99, Repo: mustRepoName(t, "gone"), Tag: "x"})))
	var b kv.Batch
	b.Delete([]byte(releaseLatestIndexMarker))
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, s.buildReleaseLatestIndex(ctx))
	_, ok := s.db.Get(ctx, []byte("rellatest/gone"))
	assert.False(t, ok)
}
