// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// replaceRepo deletes the rig's repository and creates another one, of
// another ID, under its name.
func (r *releaseRig) replaceRepo(t *testing.T) {
	t.Helper()
	ctx := context.WithoutCancel(r.ctx)
	require.NoError(t, r.store.Delete(ctx, r.repo))
	require.NoError(t, r.store.Create(ctx, domain.Repo{ID: testRepoID("replacement"), Name: r.repo, Visibility: domain.VisibilityPublic, CreatedAt: now}))
}

// requireNoReleases checks that the repository now under the rig's name has no
// release, tag index, latest index nor usage gate.
func (r *releaseRig) requireNoReleases(t *testing.T) {
	t.Helper()
	meta, err := r.store.Get(r.ctx, r.repo)
	require.NoError(t, err)
	require.Equal(t, testRepoID("replacement"), meta.ID)
	rels := r.store.Releases()
	list, err := rels.ListReleases(r.ctx, r.repo)
	require.NoError(t, err)
	require.Empty(t, list)
	_, err = rels.GetReleaseByTag(r.ctx, r.repo, "v1")
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = rels.GetLatestRelease(r.ctx, r.repo)
	require.ErrorIs(t, err, domain.ErrNotFound)
	used, version, err := rels.ReleaseUsage(r.ctx, r.repo)
	require.NoError(t, err)
	require.Zero(t, used)
	require.Zero(t, version)
}

// A repository replaced under its name after the release was authorized, and
// before its first write, gets nothing: the GitHub-compatible create (which
// delegates to CreateRelease) fails as not found.
func TestCreateReleaseOnAReplacedRepository(t *testing.T) {
	r := newReleaseRig(t, ports.ReleaseLimits{})
	v, err := domain.ParseRevision("refs/tags/v1")
	require.NoError(t, err)
	// The tag lookup runs after the authorization and before the write.
	r.reader.EXPECT().ResolveRevision(mock.Anything, r.repo, v).RunAndReturn(func(context.Context, domain.RepoName, domain.Revision) (domain.ResolvedRevision, error) {
		r.replaceRepo(t)
		return domain.ResolvedRevision{}, domain.ErrNotFound
	}).Once()
	_, err = releaseGitHub(t, r).CreateRelease(r.ctx, domain.Root(), "acme", r.repo.String(), []byte(`{"tag_name":"v1","draft":true}`))
	require.ErrorIs(t, err, domain.ErrNotFound)
	r.requireNoReleases(t)
}

// A repository replaced between two attempts of a release write, the first
// one lost to a concurrent change, gets nothing: the retry is not moved to the
// replacement, and the write is not tried again.
func TestCreateReleaseRetryOnAReplacedRepository(t *testing.T) {
	r := newReleaseRig(t, ports.ReleaseLimits{})
	r.resolve(t, "v1", nil)
	real := r.store.Releases()
	store := mocks.NewReleaseStore(t)
	store.EXPECT().GetReleaseByTag(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(real.GetReleaseByTag).Maybe()
	store.EXPECT().NextReleaseID(mock.Anything).RunAndReturn(real.NextReleaseID).Maybe()
	store.EXPECT().ReleaseUsage(mock.Anything, mock.Anything).RunAndReturn(real.ReleaseUsage).Maybe()
	store.EXPECT().ListReleases(mock.Anything, mock.Anything).RunAndReturn(real.ListReleases).Maybe()
	store.EXPECT().GetRelease(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(real.GetRelease).Maybe()
	// The first attempt loses to a concurrent change, and the repository is
	// replaced before the second one.
	store.EXPECT().ApplyReleases(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, ports.ReleaseWrite) error {
		r.replaceRepo(t)
		return domain.ErrConflict
	}).Once()
	store.EXPECT().ApplyReleases(mock.Anything, mock.MatchedBy(func(w ports.ReleaseWrite) bool { return w.RepoID == r.repoID })).RunAndReturn(real.ApplyReleases).Once()
	svc := usecase.NewReleases(store, r.blobs, r.store, r.reader, r.tags, r.pushes, nil, r.clock, ports.ReleaseLimits{})
	_, err := svc.CreateRelease(r.ctx, domain.Root(), r.repo, ports.CreateReleaseParams{Tag: "v1", MakeLatest: true})
	require.ErrorIs(t, err, domain.ErrNotFound)
	r.requireNoReleases(t)
}
