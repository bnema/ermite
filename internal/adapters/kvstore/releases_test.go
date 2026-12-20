// SPDX-License-Identifier: AGPL-3.0-or-later
package kvstore_test

import (
	"context"
	"sync"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

func TestReleaseStorage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openStore(t, dir)
	repo := name(t, "release-test")
	repoID := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: repoID, Name: repo, Visibility: domain.VisibilityPublic, CreatedAt: created, Settings: domain.DefaultRepoSettings()}))
	st := s.Releases()
	id, err := st.NextReleaseID(ctx)
	require.NoError(t, err)
	r := domain.Release{ID: id, Repo: repo, Tag: "v1", Title: "title", Notes: "notes", MakeLatest: true, TargetCommitish: "abc", Author: "owner", CreatedAt: created, PublishedAt: created, UpdatedAt: created, EverPublished: true}
	assetID, err := st.NextReleaseID(ctx)
	require.NoError(t, err)
	a := domain.ReleaseAsset{ID: assetID, ReleaseID: id, RepoID: repoID, Repo: repo, Name: "binary", Label: "label", ContentType: "application/octet-stream", Size: 3, Digest: "sha256:abc", State: domain.ReleaseAssetUploading, Uploader: "owner", Charged: 3, MultipartID: "multipart", CreatedAt: created, UpdatedAt: created}
	w := ports.ReleaseWrite{Repo: repo, RepoID: repoID, Used: 3, PutReleases: []domain.Release{r}, PutAssets: []domain.ReleaseAsset{a}}
	require.NoError(t, st.ApplyReleases(ctx, w))
	got, err := st.GetReleaseByTag(ctx, repoID, "v1")
	require.NoError(t, err)
	r.Version = got.Version
	require.Equal(t, r, got)
	ar, err := st.GetAssetByName(ctx, repoID, id, "binary")
	require.NoError(t, err)
	a.Version = ar.Version
	require.Equal(t, a, ar)
	byID, err := st.GetAsset(ctx, assetID)
	require.NoError(t, err)
	require.Equal(t, a, byID)
	rs, err := st.ListReleases(ctx, repoID)
	require.NoError(t, err)
	require.Equal(t, []domain.Release{r}, rs)
	as, err := st.ListAssets(ctx, repoID, id)
	require.NoError(t, err)
	require.Equal(t, []domain.ReleaseAsset{a}, as)
	all, err := st.AllAssets(ctx)
	require.NoError(t, err)
	require.Equal(t, as, all)
	require.ErrorIs(t, st.ApplyReleases(ctx, w), domain.ErrConflict)
	used, version, err := st.ReleaseUsage(ctx, repoID)
	require.NoError(t, err)
	require.EqualValues(t, 3, used)
	duplicate := r
	duplicate.ID += 10
	duplicate.Version = 0
	require.ErrorIs(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, UsageVersion: version, PutReleases: []domain.Release{duplicate}}), domain.ErrAlreadyExists)
	da := a
	da.ID += 10
	da.Version = 0
	require.ErrorIs(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, UsageVersion: version, PutAssets: []domain.ReleaseAsset{da}}), domain.ErrAlreadyExists)
	stale := r
	stale.Version++
	require.ErrorIs(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, UsageVersion: version, PutReleases: []domain.Release{stale}}), domain.ErrConflict)
	staleAsset := a
	staleAsset.Version++
	require.ErrorIs(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, UsageVersion: version, DeleteAssets: []domain.ReleaseAsset{staleAsset}}), domain.ErrConflict)
	r.Tag = "v2"
	a.Name = "renamed"
	require.NoError(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, UsageVersion: version, Used: 3, PutReleases: []domain.Release{r}, PutAssets: []domain.ReleaseAsset{a}}))
	_, err = st.GetReleaseByTag(ctx, repoID, "v1")
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = st.GetAssetByName(ctx, repoID, id, "binary")
	require.ErrorIs(t, err, domain.ErrNotFound)
	renamedRelease, err := st.GetReleaseByTag(ctx, repoID, "v2")
	require.NoError(t, err)
	renamedAsset, err := st.GetAssetByName(ctx, repoID, id, "renamed")
	require.NoError(t, err)
	_, version, err = st.ReleaseUsage(ctx, repoID)
	require.NoError(t, err)
	require.NoError(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, UsageVersion: version, DeleteReleases: []domain.Release{renamedRelease}, DeleteAssets: []domain.ReleaseAsset{renamedAsset}}))
	_, err = st.GetRelease(ctx, repoID, id)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = st.GetAsset(ctx, a.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, version, err = st.ReleaseUsage(ctx, repoID)
	require.NoError(t, err)
	r.Version, a.Version = 0, 0
	require.NoError(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, UsageVersion: version, Used: 3, PutReleases: []domain.Release{r}, PutAssets: []domain.ReleaseAsset{a}}))
	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	_, err = st.GetRelease(ctx, repoID, id)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = st.GetAsset(ctx, a.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	all, err = st.AllAssets(ctx)
	require.NoError(t, err)
	require.Empty(t, all)
	used, version, err = st.ReleaseUsage(ctx, repoID)
	require.NoError(t, err)
	require.Zero(t, used)
	require.Zero(t, version)
	require.ErrorIs(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID}), domain.ErrNotFound)
	require.NoError(t, s.Close(ctx))
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	defer func() { _ = db.Close(ctx) }()
	for _, prefix := range []string{"rel/", "reltag/", "relid/", "relasset/", "relassets/", "reluse/"} {
		for key := range db.Snapshot(ctx).Prefix(ctx, []byte(prefix)) {
			t.Errorf("repository deletion left release key %q", key)
		}
	}
}
func TestConcurrentReleaseIDs(t *testing.T) {
	st := openStore(t, t.TempDir()).Releases()
	var wg sync.WaitGroup
	ids := make(chan int64, 32)
	for range 32 {
		wg.Go(func() { id, err := st.NextReleaseID(context.Background()); require.NoError(t, err); ids <- id })
	}
	wg.Wait()
	close(ids)
	seen := map[int64]bool{}
	for id := range ids {
		require.False(t, seen[id])
		seen[id] = true
	}
	require.Len(t, seen, 32)
}

// A release write names the ID of the repository it was authorized on: none is
// invalid, and another ID under the name is not found, never a conflict to
// retry, and writes nothing.
func TestApplyReleasesPinsTheRepositoryID(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	repo := name(t, "pinned")
	repoID := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: repoID, Name: repo, Visibility: domain.VisibilityPublic, CreatedAt: created}))
	st := s.Releases()
	r := domain.Release{ID: 1, Repo: repo, Tag: "v1"}
	require.ErrorIs(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, PutReleases: []domain.Release{r}}), domain.ErrInvalid)
	err := st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: domain.NewRepoID(), Used: 1, SetLatest: true, LatestID: 1, PutReleases: []domain.Release{r}})
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.NotErrorIs(t, err, domain.ErrConflict)
	list, err := st.ListReleases(ctx, repoID)
	require.NoError(t, err)
	require.Empty(t, list)
	_, err = st.GetLatestRelease(ctx, repoID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, version, err := st.ReleaseUsage(ctx, repoID)
	require.NoError(t, err)
	require.Zero(t, version)
}

// DeleteAssets of a write of one repository naming the asset of another, at
// its current version, is refused, and both repositories keep their records
// and name indexes.
func TestApplyReleasesRefusesAForeignAssetDelete(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	st := s.Releases()
	type fixture struct {
		repo  domain.RepoName
		id    domain.RepoID
		asset domain.ReleaseAsset
	}
	var fx []fixture
	for _, n := range []string{"alpha", "beta"} {
		f := fixture{repo: name(t, n), id: domain.NewRepoID()}
		require.NoError(t, s.Create(ctx, domain.Repo{ID: f.id, Name: f.repo, Visibility: domain.VisibilityPublic, CreatedAt: created}))
		rid, err := st.NextReleaseID(ctx)
		require.NoError(t, err)
		aid, err := st.NextReleaseID(ctx)
		require.NoError(t, err)
		r := domain.Release{ID: rid, Repo: f.repo, Tag: "v1"}
		a := domain.ReleaseAsset{ID: aid, ReleaseID: rid, RepoID: f.id, Repo: f.repo, Name: "bin", State: domain.ReleaseAssetUploaded, Charged: 1}
		require.NoError(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: f.repo, RepoID: f.id, Used: 1, PutReleases: []domain.Release{r}, PutAssets: []domain.ReleaseAsset{a}}))
		f.asset, err = st.GetAsset(ctx, aid)
		require.NoError(t, err)
		fx = append(fx, f)
	}
	alpha, beta := fx[0], fx[1]
	// Beta's asset, relabelled as alpha's, at its true version.
	foreign := beta.asset
	foreign.Repo = alpha.repo
	foreign.ReleaseID = alpha.asset.ReleaseID
	foreign.Name = alpha.asset.Name
	_, version, err := st.ReleaseUsage(ctx, alpha.id)
	require.NoError(t, err)
	err = st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: alpha.repo, RepoID: alpha.id, UsageVersion: version, DeleteAssets: []domain.ReleaseAsset{foreign}})
	require.ErrorIs(t, err, domain.ErrInvalid)
	for _, f := range fx {
		got, err := st.GetAsset(ctx, f.asset.ID)
		require.NoError(t, err)
		require.Equal(t, f.asset, got)
		byName, err := st.GetAssetByName(ctx, f.id, f.asset.ReleaseID, f.asset.Name)
		require.NoError(t, err)
		require.Equal(t, f.asset, byName)
		used, _, err := st.ReleaseUsage(ctx, f.id)
		require.NoError(t, err)
		require.EqualValues(t, 1, used)
	}
	// An absent or stale asset stays a conflict.
	stale := alpha.asset
	stale.Version++
	require.ErrorIs(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: alpha.repo, RepoID: alpha.id, UsageVersion: version, DeleteAssets: []domain.ReleaseAsset{stale}}), domain.ErrConflict)
	gone := alpha.asset
	gone.ID = 999
	require.ErrorIs(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: alpha.repo, RepoID: alpha.id, UsageVersion: version, DeleteAssets: []domain.ReleaseAsset{gone}}), domain.ErrConflict)
}

// An asset put under a write of the right repository must carry the ID of
// that repository: one without an ID, or with the ID of another repository,
// is refused and nothing is written.
func TestApplyReleasesRefusesAnAssetOfAnotherRepositoryID(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	st := s.Releases()
	repo := name(t, "owned")
	repoID := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: repoID, Name: repo, Visibility: domain.VisibilityPublic, CreatedAt: created}))
	rid, err := st.NextReleaseID(ctx)
	require.NoError(t, err)
	require.NoError(t, st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, PutReleases: []domain.Release{{ID: rid, Repo: repo, Tag: "v1"}}}))
	for label, id := range map[string]domain.RepoID{"empty": "", "another": domain.NewRepoID()} {
		aid, err := st.NextReleaseID(ctx)
		require.NoError(t, err)
		_, version, err := st.ReleaseUsage(ctx, repoID)
		require.NoError(t, err)
		a := domain.ReleaseAsset{ID: aid, ReleaseID: rid, RepoID: id, Repo: repo, Name: "bin", State: domain.ReleaseAssetUploaded, Charged: 1}
		err = st.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, UsageVersion: version, Used: 1, PutAssets: []domain.ReleaseAsset{a}})
		require.ErrorIs(t, err, domain.ErrInvalid, label)
		_, err = st.GetAsset(ctx, aid)
		require.ErrorIs(t, err, domain.ErrNotFound, label)
		_, err = st.GetAssetByName(ctx, repoID, rid, "bin")
		require.ErrorIs(t, err, domain.ErrNotFound, label)
		used, after, err := st.ReleaseUsage(ctx, repoID)
		require.NoError(t, err)
		require.Zero(t, used, label)
		require.Equal(t, version, after, label)
	}
	all, err := st.AllAssets(ctx)
	require.NoError(t, err)
	require.Empty(t, all)
}
