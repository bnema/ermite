// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"fmt"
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
	require.NoError(t, deleteNamed(ctx, r.store, r.repo))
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
	list, err := rels.ListReleases(r.ctx, meta.ID)
	require.NoError(t, err)
	require.Empty(t, list)
	_, err = rels.GetReleaseByTag(r.ctx, meta.ID, "v1")
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = rels.GetLatestRelease(r.ctx, meta.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	used, version, err := rels.ReleaseUsage(r.ctx, meta.ID)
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
	r.reader.EXPECT().ResolveRevision(mock.Anything, testRepoID(r.repo.String()), v).RunAndReturn(func(context.Context, domain.RepoID, domain.Revision) (domain.ResolvedRevision, error) {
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

// A tag deleted by a push of a repository replaced under its name before the
// release hook runs leaves the replacement's published release alone.
func TestTagDeletionSparesAReplacedRepository(t *testing.T) {
	r := newReleaseRig(t, ports.ReleaseLimits{})
	r.resolve(t, "v1", nil)
	r.resolveIn(t, testRepoID("replacement"), "v1", nil) // the replacement's own release
	git := mocks.NewGitRepos(t)
	bus := mocks.NewEventBus(t)
	bus.EXPECT().Publish(mock.Anything, mock.Anything).Return().Maybe()
	sched := mocks.NewMaintenanceScheduler(t)
	sched.EXPECT().Schedule(mock.Anything, testRepoID(r.repo.String())).Return().Once()
	repos := usecase.NewRepos(r.store, git, bus, r.clock)
	pushes := usecase.NewPushes(r.store, repos, git, bus, r.clock, sched, mocks.NewRevalidator(t)).WithReleases(r.svc)
	var published domain.Release
	// The default branch is read after the push is recorded on the repository
	// and before the release hook: the repository is replaced there, and the
	// replacement publishes its own v1.
	git.EXPECT().DefaultBranch(mock.Anything, testRepoID(r.repo.String())).RunAndReturn(func(context.Context, domain.RepoID) (string, bool, error) {
		r.replaceRepo(t)
		var err error
		published, err = r.svc.CreateRelease(context.WithoutCancel(r.ctx), domain.Root(), r.repo, ports.CreateReleaseParams{Tag: "v1"})
		require.NoError(t, err)
		return "main", true, nil
	}).Once()
	require.NoError(t, pushes.Record(r.ctx, domain.Root(), r.repo, r.repoID, []domain.RefUpdate{{Ref: "refs/tags/v1", Old: oidA, New: domain.ZeroOID}}))
	got, err := r.svc.GetRelease(r.ctx, domain.Root(), r.repo, ports.ReleaseRef{ID: published.ID})
	require.NoError(t, err)
	require.False(t, got.Draft)
	require.Equal(t, oidA, got.TargetCommitish)
	require.Equal(t, published.PublishedAt, got.PublishedAt)
}

// Publishing a release of a missing tag creates the tag only in the
// repository authorized: one replaced under its name during the target's
// resolution, or during the ref rules, gets neither the tag nor a push record.
func TestReleaseTagCreationOnAReplacedRepository(t *testing.T) {
	for _, during := range []string{"target resolution", "ref rules"} {
		t.Run(during, func(t *testing.T) {
			r := newReleaseRig(t, ports.ReleaseLimits{})
			r.resolve(t, "v1", domain.ErrNotFound)
			rev, err := domain.ParseRevision("main")
			require.NoError(t, err)
			oid, err := domain.ParseObjectID(oidA)
			require.NoError(t, err)
			resolved := r.reader.EXPECT().ResolveRevision(mock.Anything, testRepoID(r.repo.String()), rev)
			if during == "target resolution" {
				resolved.RunAndReturn(func(context.Context, domain.RepoID, domain.Revision) (domain.ResolvedRevision, error) {
					r.replaceRepo(t)
					return domain.ResolvedRevision{CommitID: oid}, nil
				}).Once()
			} else {
				resolved.Return(domain.ResolvedRevision{CommitID: oid}, nil).Once()
				r.pushes.EXPECT().CheckRefRules(mock.Anything, domain.Root(), r.repo, r.repoID, mock.Anything, ports.PushObjects{}).RunAndReturn(func(context.Context, domain.Principal, domain.RepoName, domain.RepoID, []domain.RefUpdate, ports.PushObjects) error {
					r.replaceRepo(t)
					return nil
				}).Once()
			}
			// No CreateTag nor Record expectation: the strict mocks fail on either.
			_, err = r.svc.CreateRelease(r.ctx, domain.Root(), r.repo, ports.CreateReleaseParams{Tag: "v1", TargetCommitish: "main"})
			require.ErrorIs(t, err, domain.ErrNotFound)
			r.requireNoReleases(t)
		})
	}
}

// A tag deleted by a push whose pushed_at record keeps losing to concurrent
// writes still unpublishes its release: the hook runs on the repository the
// record observed, not on none.
func TestTagDeletionUnpublishesWhenThePushRecordFails(t *testing.T) {
	r := newReleaseRig(t, ports.ReleaseLimits{})
	published := r.create(t, "v1", false)
	meta := mocks.NewRepoMetaStore(t)
	meta.EXPECT().MutateForRepo(mock.Anything, r.repo, r.repoID, mock.Anything).RunAndReturn(func(ctx context.Context, name domain.RepoName, _ domain.RepoID, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
		repo, err := r.store.Get(ctx, name)
		require.NoError(t, err)
		_, err = fn(&repo)
		require.NoError(t, err)
		return domain.Repo{}, domain.ErrConflict
	}).Once()
	git := mocks.NewGitRepos(t)
	git.EXPECT().DefaultBranch(mock.Anything, testRepoID(r.repo.String())).Return("main", true, nil).Once()
	bus := mocks.NewEventBus(t)
	bus.EXPECT().Publish(mock.Anything, mock.Anything).Return().Maybe()
	sched := mocks.NewMaintenanceScheduler(t)
	sched.EXPECT().Schedule(mock.Anything, testRepoID(r.repo.String())).Return().Once()
	repos := usecase.NewRepos(meta, git, bus, r.clock)
	pushes := usecase.NewPushes(meta, repos, git, bus, r.clock, sched, mocks.NewRevalidator(t)).WithReleases(r.svc)
	err := pushes.Record(r.ctx, domain.Root(), r.repo, r.repoID, []domain.RefUpdate{{Ref: "refs/tags/v1", Old: oidA, New: domain.ZeroOID}})
	require.ErrorIs(t, err, domain.ErrConflict)
	got, err := r.svc.GetRelease(r.ctx, domain.Root(), r.repo, ports.ReleaseRef{ID: published.ID})
	require.NoError(t, err)
	require.True(t, got.Draft)
	require.Empty(t, got.TargetCommitish)
}

// A release created on a repository replaced under its name after the
// authorization gets NotFound, not the replacement's validation result: its
// release of the same tag (already exists), its missing tag (precondition) or
// its missing target (invalid) are not reported.
func TestCreateReleaseValidationOnAReplacedRepository(t *testing.T) {
	tag, err := domain.ParseRevision("refs/tags/v1")
	require.NoError(t, err)
	main, err := domain.ParseRevision("main")
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		params ports.CreateReleaseParams
		before error // the error before the replacement check
		setup  func(t *testing.T, r *releaseRig) *usecase.Releases
	}{
		{
			name: "the replacement has the tag", params: ports.CreateReleaseParams{Tag: "v1", Draft: true}, before: domain.ErrAlreadyExists,
			setup: func(t *testing.T, r *releaseRig) *usecase.Releases {
				r.resolve(t, "v1", nil)
				r.resolveIn(t, testRepoID("replacement"), "v1", nil) // the replacement's own release
				real := r.store.Releases()
				store := mocks.NewReleaseStore(t)
				// The tag lookup is the first read of the releases: the
				// repository is replaced there, and the replacement has a v1.
				// The lookup is by the authorized ID, which reads nothing of
				// the replacement; the write that follows is refused.
				store.EXPECT().GetReleaseByTag(mock.Anything, r.repoID, "v1").RunAndReturn(func(ctx context.Context, id domain.RepoID, tag string) (domain.Release, error) {
					r.replaceRepo(t)
					_, err := r.svc.CreateRelease(context.WithoutCancel(ctx), domain.Root(), r.repo, ports.CreateReleaseParams{Tag: "v1", Draft: true})
					require.NoError(t, err)
					return real.GetReleaseByTag(ctx, id, tag)
				}).Once()
				store.EXPECT().NextReleaseID(mock.Anything).RunAndReturn(real.NextReleaseID).Maybe()
				store.EXPECT().ReleaseUsage(mock.Anything, mock.Anything).RunAndReturn(real.ReleaseUsage).Maybe()
				store.EXPECT().ListReleases(mock.Anything, mock.Anything).RunAndReturn(real.ListReleases).Maybe()
				store.EXPECT().ApplyReleases(mock.Anything, mock.Anything).RunAndReturn(real.ApplyReleases).Maybe()
				return usecase.NewReleases(store, r.blobs, r.store, r.reader, r.tags, r.pushes, nil, r.clock, ports.ReleaseLimits{})
			},
		},
		{
			name: "the replacement lacks the tag", params: ports.CreateReleaseParams{Tag: "v1"}, before: domain.ErrPreconditionFailed,
			setup: func(t *testing.T, r *releaseRig) *usecase.Releases {
				r.reader.EXPECT().ResolveRevision(mock.Anything, testRepoID(r.repo.String()), tag).RunAndReturn(func(context.Context, domain.RepoID, domain.Revision) (domain.ResolvedRevision, error) {
					r.replaceRepo(t)
					return domain.ResolvedRevision{}, domain.ErrNotFound
				}).Once()
				return r.svc
			},
		},
		{
			name: "the replacement lacks the target", params: ports.CreateReleaseParams{Tag: "v1", Draft: true, TargetCommitish: "main"}, before: domain.ErrInvalid,
			setup: func(t *testing.T, r *releaseRig) *usecase.Releases {
				r.resolve(t, "v1", domain.ErrNotFound)
				r.reader.EXPECT().ResolveRevision(mock.Anything, testRepoID(r.repo.String()), main).RunAndReturn(func(context.Context, domain.RepoID, domain.Revision) (domain.ResolvedRevision, error) {
					r.replaceRepo(t)
					return domain.ResolvedRevision{}, domain.ErrNotFound
				}).Once()
				return r.svc
			},
		},
		{
			name: "the replacement's ref rules refuse the tag", params: ports.CreateReleaseParams{Tag: "v1", TargetCommitish: "main"}, before: domain.ErrRejected,
			setup: func(t *testing.T, r *releaseRig) *usecase.Releases {
				r.resolve(t, "v1", domain.ErrNotFound)
				oid, err := domain.ParseObjectID(oidA)
				require.NoError(t, err)
				r.reader.EXPECT().ResolveRevision(mock.Anything, testRepoID(r.repo.String()), main).Return(domain.ResolvedRevision{CommitID: oid}, nil).Once()
				r.pushes.EXPECT().CheckRefRules(mock.Anything, domain.Root(), r.repo, r.repoID, mock.Anything, ports.PushObjects{}).RunAndReturn(func(context.Context, domain.Principal, domain.RepoName, domain.RepoID, []domain.RefUpdate, ports.PushObjects) error {
					r.replaceRepo(t)
					return fmt.Errorf("%w: protected tag", domain.ErrRejected)
				}).Once()
				return r.svc
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReleaseRig(t, ports.ReleaseLimits{})
			svc := tc.setup(t, r)
			_, err := svc.CreateRelease(r.ctx, domain.Root(), r.repo, tc.params)
			require.ErrorIs(t, err, domain.ErrNotFound)
			require.NotErrorIs(t, err, tc.before)
		})
	}
}

// The assets listed for the deletion of a repository are those of its ID: a
// repository deleted and created again under the same name is another ID, and
// the assets still stored for the old one are not the new one's.
func TestAssetsOfARecreatedRepositoryAreByID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	old, fresh := testRepoID("old"), testRepoID("fresh")
	store := mocks.NewReleaseStore(t)
	// Each read is a new slice, like the store's.
	store.EXPECT().AllAssets(mock.Anything).RunAndReturn(func(context.Context) ([]domain.ReleaseAsset, error) {
		return []domain.ReleaseAsset{
			{ID: 1, RepoID: old, Repo: n},
			{ID: 2, RepoID: fresh, Repo: n},
			{ID: 3, RepoID: old, Repo: n},
		}, nil
	}).Twice()
	svc := usecase.NewReleases(store, nil, nil, nil, nil, nil, nil, nil, ports.ReleaseLimits{})

	got, err := svc.AssetsOf(ctx, fresh)
	require.NoError(t, err)
	require.Equal(t, []domain.ReleaseAsset{{ID: 2, RepoID: fresh, Repo: n}}, got)
	got, err = svc.AssetsOf(ctx, old)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, []int64{1, 3}, []int64{got[0].ID, got[1].ID})
}
