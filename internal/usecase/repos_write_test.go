// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

func ptr[T any](v T) *T { return &v }

func TestUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	priv := domain.Repo{ID: testRepoID("tools"), Name: n, Visibility: domain.VisibilityPrivate, Description: "old"}
	admin := tokenPrincipal(domain.ScopeRepoAdmin, "tools")

	t.Run("auto-merge setting is stored and kicks evaluator", func(t *testing.T) {
		f := newFixture(t)
		trigger := mocks.NewAutoMergeTrigger(t)
		f.repos.WithAutoMerge(trigger)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil).Once()
		want := priv
		want.Settings = domain.DefaultRepoSettings()
		want.Settings.AllowAutoMerge = true
		expectRepoMutation(t, f.meta, priv, want)
		trigger.EXPECT().OnRepoChanged(ctx, priv.ID).Return().Once()
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()
		got, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{AllowAutoMerge: ptr(true)})
		require.NoError(t, err)
		assert.True(t, got.EffectiveSettings().AllowAutoMerge)
	})

	t.Run("description and visibility are stored and RepoUpdated is published", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil).Once()
		want := domain.Repo{ID: priv.ID, Name: n, Visibility: domain.VisibilityPublic, Description: "new", Settings: domain.DefaultRepoSettings()}
		expectRepoMutation(t, f.meta, priv, want)
		f.bus.EXPECT().Publish(ctx, domain.RepoUpdated{
			Repo: n, RepoID: priv.ID, At: now, Visibility: domain.VisibilityPublic, Previous: domain.VisibilityPrivate,
		}).Return().Once()

		got, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{
			Description: ptr("new"), Visibility: ptr(domain.VisibilityPublic),
		})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("topics are normalized and stored, and RepoUpdated is published", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil).Once()
		want := priv
		want.Topics = []string{"cli", "go"}
		want.Settings = domain.DefaultRepoSettings()
		expectRepoMutation(t, f.meta, priv, want)
		f.bus.EXPECT().Publish(ctx, domain.RepoUpdated{
			Repo: n, RepoID: priv.ID, At: now, Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPrivate,
		}).Return().Once()

		got, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{Topics: &[]string{"Go", "cli", "go"}})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("an empty list clears the topics", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		withTopics := priv
		withTopics.Topics = []string{"go"}
		f.meta.EXPECT().Get(ctx, n).Return(withTopics, nil).Once()
		want := priv
		want.Settings = domain.DefaultRepoSettings()
		expectRepoMutation(t, f.meta, withTopics, want)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()

		got, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{Topics: &[]string{}})
		require.NoError(t, err)
		assert.Nil(t, got.Topics)
	})

	t.Run("exhausted mutation conflicts are returned", func(t *testing.T) {
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		f.meta.EXPECT().MutateForRepo(ctx, n, priv.ID, mock.Anything).Return(domain.Repo{}, domain.ErrConflict).Once()
		_, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{Description: ptr("x")})
		require.ErrorIs(t, err, domain.ErrConflict)
	})

	t.Run("the default branch is checked, then HEAD moves", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		f.git.EXPECT().HasBranch(ctx, testRepoID(n.String()), "dev").Return(true, nil)
		f.git.EXPECT().SetDefaultBranch(ctx, testRepoID(n.String()), "dev").Return(nil)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()
		got, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{DefaultBranch: ptr("dev")})
		require.NoError(t, err)
		assert.Equal(t, priv, got)
	})

	t.Run("metadata is written before HEAD moves, and the event follows both", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		var order []string
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		f.git.EXPECT().HasBranch(ctx, testRepoID(n.String()), "dev").Return(true, nil)
		f.meta.EXPECT().MutateForRepo(ctx, n, priv.ID, mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoName, _ domain.RepoID, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
			order = append(order, "meta")
			repo := priv
			_, err := fn(&repo)
			return repo, err
		})
		f.git.EXPECT().SetDefaultBranch(ctx, testRepoID(n.String()), "dev").RunAndReturn(func(context.Context, domain.RepoID, string) error {
			order = append(order, "head")
			return nil
		})
		f.bus.EXPECT().Publish(ctx, mock.Anything).Run(func(context.Context, domain.Event) { order = append(order, "event") }).Return().Once()
		_, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{Description: ptr("x"), DefaultBranch: ptr("dev")})
		require.NoError(t, err)
		assert.Equal(t, []string{"meta", "head", "event"}, order)
	})

	t.Run("a HEAD that cannot move after the metadata was stored still publishes, then fails", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		boom := errors.New("boom")
		pub := domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: domain.VisibilityPublic, Description: "old"}
		f.meta.EXPECT().Get(ctx, n).Return(pub, nil)
		f.git.EXPECT().HasBranch(ctx, testRepoID(n.String()), "dev").Return(true, nil)
		expectRepoMutation(t, f.meta, pub, mock.Anything)
		f.git.EXPECT().SetDefaultBranch(ctx, testRepoID(n.String()), "dev").Return(boom)
		f.bus.EXPECT().Publish(ctx, domain.RepoUpdated{
			Repo: n, RepoID: pub.ID, At: now, Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPublic,
		}).Return().Once()
		_, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{Visibility: ptr(domain.VisibilityPrivate), DefaultBranch: ptr("dev")})
		assert.ErrorIs(t, err, boom)
	})

	t.Run("a HEAD that cannot move with no metadata change publishes nothing", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		boom := errors.New("boom")
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		f.git.EXPECT().HasBranch(ctx, testRepoID(n.String()), "dev").Return(true, nil)
		f.git.EXPECT().SetDefaultBranch(ctx, testRepoID(n.String()), "dev").Return(boom)
		_, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{DefaultBranch: ptr("dev")})
		assert.ErrorIs(t, err, boom)
	})

	t.Run("a missing branch is a failed precondition and HEAD stays", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		f.git.EXPECT().HasBranch(ctx, testRepoID(n.String()), "nope").Return(false, nil)
		_, err := f.repos.Update(ctx, admin, n, ports.UpdateRepoParams{Description: ptr("x"), DefaultBranch: ptr("nope")})
		assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
	})

	t.Run("invalid input changes nothing", func(t *testing.T) {
		tooMany := make([]string, 0, domain.MaxTopics+1)
		for i := range domain.MaxTopics + 1 {
			tooMany = append(tooMany, fmt.Sprintf("t%d", i))
		}
		for name, params := range map[string]ports.UpdateRepoParams{
			"empty":             {},
			"empty branch":      {DefaultBranch: ptr("")},
			"multi-line":        {Description: ptr("a\nb")},
			"too long":          {Description: ptr(strings.Repeat("x", usecase.MaxDescriptionLen+1))},
			"bad utf-8":         {Description: ptr("\xff")},
			"bad topic":         {Topics: &[]string{"Bad_Topic"}},
			"empty topic":       {Topics: &[]string{""}},
			"too many topics":   {Topics: &tooMany},
			"unknown visiblity": {Visibility: ptr(domain.Visibility("secret"))},
		} {
			f := newFixture(t)
			f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
			_, err := f.repos.Update(ctx, admin, n, params)
			require.Error(t, err, name)
			assert.True(t, errors.Is(err, domain.ErrInvalid) || errors.Is(err, domain.ErrInvalidVisibility), "%s: %v", name, err)
		}
	})

	access := []struct {
		name string
		p    domain.Principal
		repo domain.Repo
		want error
	}{
		{"anonymous on a private repository sees nothing", domain.Anonymous(), priv, domain.ErrNotFound},
		{"anonymous on a public repository must log in", domain.Anonymous(), domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: domain.VisibilityPublic}, domain.ErrUnauthenticated},
		{"reader of a private repository is forbidden", tokenPrincipal(domain.ScopeRepoRead), priv, domain.ErrForbidden},
		{"writer of a private repository is hidden", tokenPrincipal(domain.ScopeRepoWrite), priv, domain.ErrNotFound},
		{"admin of another repository is hidden", tokenPrincipal(domain.ScopeRepoAdmin, "other"), priv, domain.ErrNotFound},
		{"writer of a public repository is forbidden", tokenPrincipal(domain.ScopeRepoWrite), domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: domain.VisibilityPublic}, domain.ErrForbidden},
	}
	for _, tt := range access {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.meta.EXPECT().Get(ctx, n).Return(tt.repo, nil)
			_, err := f.repos.Update(ctx, tt.p, n, ports.UpdateRepoParams{Description: ptr("x")})
			assert.ErrorIs(t, err, tt.want)
			err = f.repos.Delete(ctx, tt.p, n)
			assert.ErrorIs(t, err, tt.want)
		})
	}

	t.Run("a token limited to branches may not change any setting", func(t *testing.T) {
		t.Parallel()
		modes := []domain.MergeMode{domain.MergeModeSquash}
		for name, params := range map[string]ports.UpdateRepoParams{
			"default branch": {DefaultBranch: ptr("dev")},
			"visibility":     {Visibility: ptr(domain.VisibilityPublic)},
			"description":    {Description: ptr("x")},
			"merge modes":    {AllowedMergeModes: &modes},
			"issues":         {Issues: ptr(domain.IssuesOwner)},
		} {
			f := newFixture(t) // no HasBranch, no Update, no SetDefaultBranch, no Publish
			f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
			_, err := f.repos.Update(ctx, branchLimited(domain.ScopeRepoAdmin), n, params)
			assert.ErrorIs(t, err, domain.ErrForbidden, name)
		}
	})

	t.Run("a token limited to branches may not delete a repository", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t) // no Trash, no Delete
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		err := f.repos.Delete(ctx, branchLimited(domain.ScopeRepoAdmin), n)
		assert.ErrorIs(t, err, domain.ErrForbidden)
	})

	t.Run("a missing repository is not found", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{}, domain.ErrNotFound)
		_, err := f.repos.Update(ctx, domain.Root(), n, ports.UpdateRepoParams{Description: ptr("x")})
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
}

func TestUpdateIssuesMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	priv := domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: domain.VisibilityPrivate, Settings: domain.DefaultRepoSettings()}

	t.Run("public is stored and published", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil).Once()
		expectRepoMutation(t, f.meta, priv, mock.MatchedBy(func(r domain.Repo) bool {
			return r.Settings.Issues == domain.IssuesPublic
		}))
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()
		repo, err := f.repos.Update(ctx, domain.Root(), n, ports.UpdateRepoParams{Issues: ptr(domain.IssuesPublic)})
		require.NoError(t, err)
		assert.Equal(t, domain.IssuesPublic, repo.Settings.Issues)
	})

	t.Run("an unknown mode is invalid", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		_, err := f.repos.Update(ctx, domain.Root(), n, ports.UpdateRepoParams{Issues: ptr(domain.IssuesMode("all"))})
		assert.ErrorIs(t, err, domain.ErrInvalid)
	})

	t.Run("owner is stored and published", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil).Once()
		expectRepoMutation(t, f.meta, priv, mock.MatchedBy(func(r domain.Repo) bool {
			return r.Settings.Issues == domain.IssuesOwner
		}))
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()
		repo, err := f.repos.Update(ctx, domain.Root(), n, ports.UpdateRepoParams{Issues: ptr(domain.IssuesOwner)})
		require.NoError(t, err)
		assert.Equal(t, domain.IssuesOwner, repo.Settings.Issues)
	})
}

func TestDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	priv := domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: domain.VisibilityPrivate}

	t.Run("trash, forget the metadata, publish RepoDeleted with the visibility", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		f.git.EXPECT().Trash(ctx, testRepoID(n.String())).Return(nil)
		f.meta.EXPECT().Delete(ctx, n, priv.ID).Return(nil)
		f.bus.EXPECT().Publish(ctx, domain.RepoDeleted{RepoID: priv.ID, Repo: n, Visibility: domain.VisibilityPrivate, At: now}).Return().Once()
		require.NoError(t, f.repos.Delete(ctx, tokenPrincipal(domain.ScopeRepoAdmin, "tools"), n))
	})

	t.Run("a directory already gone still loses its metadata", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		f.git.EXPECT().Trash(ctx, testRepoID(n.String())).Return(domain.ErrNotFound)
		f.meta.EXPECT().Delete(ctx, n, priv.ID).Return(nil)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()
		require.NoError(t, f.repos.Delete(ctx, domain.Root(), n))
	})

	t.Run("a failed move keeps the metadata", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		boom := errors.New("boom")
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil)
		f.git.EXPECT().Trash(ctx, testRepoID(n.String())).Return(boom)
		assert.ErrorIs(t, f.repos.Delete(ctx, domain.Root(), n), boom)
	})
}

func TestView(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	repo := domain.Repo{ID: testRepoID(n.String()), Name: n}

	f := newFixture(t)
	f.git.EXPECT().HeadBranch(ctx, testRepoID(n.String())).Return("main", nil).Once()
	v, err := f.repos.View(ctx, repo)
	require.NoError(t, err)
	assert.Equal(t, "main", v.DefaultBranch)

	f.git.EXPECT().HeadBranch(ctx, testRepoID(n.String())).Return("", domain.ErrNotFound).Once()
	v, err = f.repos.View(ctx, repo)
	require.NoError(t, err, "a missing directory has no default branch")
	assert.Empty(t, v.DefaultBranch)
}

func TestListPageSizes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var all []domain.Repo
	for i := range usecase.MaxRepoPageSize + 10 {
		all = append(all, domain.Repo{Name: name(t, fmt.Sprintf("r%04d", i)), Visibility: domain.VisibilityPublic})
	}
	for _, tt := range []struct {
		name string
		size int
		want int
		more bool
	}{
		{"default", 0, usecase.DefaultPageSize, true},
		{"within the maximum", 500, 500, true},
		{"the maximum", usecase.MaxRepoPageSize, usecase.MaxRepoPageSize, true},
		{"lowered to the maximum", usecase.MaxRepoPageSize * 10, usecase.MaxRepoPageSize, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.meta.EXPECT().List(ctx).Return(all, nil)
			page, err := f.repos.ListPage(ctx, domain.Anonymous(), tt.size, "")
			require.NoError(t, err)
			assert.Len(t, page.Repos, tt.want)
			assert.Equal(t, tt.more, page.NextPageToken != "")
		})
	}
}

func TestListPage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var all []domain.Repo
	for _, s := range []string{"a", "b", "c", "d", "e"} {
		all = append(all, domain.Repo{Name: name(t, s), Visibility: domain.VisibilityPublic})
	}
	priv := domain.Repo{ID: testRepoID("bb"), Name: name(t, "bb"), Visibility: domain.VisibilityPrivate}
	all = append(all[:2], append([]domain.Repo{priv}, all[2:]...)...)

	f := newFixture(t)
	f.meta.EXPECT().List(ctx).Return(all, nil)
	var got []string
	token := ""
	for pages := 0; ; pages++ {
		require.Less(t, pages, 10)
		page, err := f.repos.ListPage(ctx, domain.Anonymous(), 2, token)
		require.NoError(t, err)
		for _, r := range page.Repos {
			got = append(got, r.Name.String())
		}
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	assert.Equal(t, []string{"a", "b", "c", "d", "e"}, got, "private repositories never show, pages do not overlap")

	_, err := f.repos.ListPage(ctx, domain.Root(), 0, "garbage")
	assert.ErrorIs(t, err, domain.ErrInvalidPageToken)
	_, err = f.repos.ListPage(ctx, domain.Root(), -1, "")
	assert.ErrorIs(t, err, domain.ErrInvalidPageSize)
}

func TestUpdateArchived(t *testing.T) {
	for _, tc := range []struct {
		name     string
		archived bool
		params   ports.UpdateRepoParams
		reject   bool
	}{
		{"archive", false, ports.UpdateRepoParams{Archived: ptr(true)}, false},
		{"unarchive", true, ports.UpdateRepoParams{Archived: ptr(false)}, false},
		{"edit archived", true, ports.UpdateRepoParams{Description: ptr("new")}, true},
		{"archive again", true, ports.UpdateRepoParams{Archived: ptr(true)}, true},
		{"unarchive and edit", true, ports.UpdateRepoParams{Archived: ptr(false), Description: ptr("new")}, false},
		{"change branch while archived", true, ports.UpdateRepoParams{DefaultBranch: ptr("dev")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t)
			repo := domain.Repo{ID: testRepoID("tools"), Name: name(t, "tools"), Visibility: domain.VisibilityPrivate, Archived: tc.archived}
			f.meta.EXPECT().Get(ctx, repo.Name).Return(repo, nil).Once()
			if !tc.reject {
				want := repo
				want.Archived = *tc.params.Archived
				want.Settings = domain.DefaultRepoSettings()
				if tc.params.Description != nil {
					want.Description = *tc.params.Description
				}
				expectRepoMutation(t, f.meta, repo, want)
				f.bus.EXPECT().Publish(ctx, mock.MatchedBy(func(ev domain.Event) bool { _, ok := ev.(domain.RepoUpdated); return ok })).Return().Once()
			}
			got, err := f.repos.Update(ctx, domain.Owner(), repo.Name, tc.params)
			if tc.reject {
				require.ErrorIs(t, err, domain.ErrPreconditionFailed)
				require.ErrorContains(t, err, "repository is archived")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, *tc.params.Archived, got.Archived)
			if tc.params.Description != nil {
				assert.Equal(t, *tc.params.Description, got.Description)
			}
		})
	}
}

func TestUpdateRejectsConcurrentArchive(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	repo := domain.Repo{ID: testRepoID("tools"), Name: name(t, "tools"), Visibility: domain.VisibilityPrivate}
	f.meta.EXPECT().Get(ctx, repo.Name).Return(repo, nil).Once()
	f.meta.EXPECT().MutateForRepo(ctx, repo.Name, repo.ID, mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoName, _ domain.RepoID, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
		repo.Archived = true
		changed, err := fn(&repo)
		require.False(t, changed)
		require.Empty(t, repo.Description)
		return repo, err
	}).Once()
	_, err := f.repos.Update(ctx, domain.Owner(), repo.Name, ports.UpdateRepoParams{Description: ptr("new")})
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	require.ErrorContains(t, err, "repository is archived")
}

func TestDeleteRemovesAttachmentBlobs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	blobs := mocks.NewBlobStore(t)
	f.repos.WithAttachmentBlobs(blobs)
	n := name(t, "tools")
	repo := domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: domain.VisibilityPrivate}
	a := domain.Attachment{RepoID: repo.ID, ID: "image"}
	f.meta.EXPECT().Get(ctx, n).Return(repo, nil).Once()
	f.git.EXPECT().Trash(ctx, testRepoID(n.String())).Return(nil).Once()
	deleted := f.meta.EXPECT().Delete(ctx, n, repo.ID).Return(nil).Once()
	blobs.EXPECT().List(mock.Anything, "attachments/"+string(repo.ID)+"/", mock.Anything).
		RunAndReturn(func(_ context.Context, _ string, visit func(ports.BlobInfo) error) error {
			return visit(ports.BlobInfo{Key: a.BlobKey()})
		}).NotBefore(deleted).Once()
	blobs.EXPECT().Delete(mock.Anything, a.BlobKey()).Return(nil).Once()
	f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()
	require.NoError(t, f.repos.Delete(ctx, domain.Root(), n))
}

// A repository replaced under its name after the authorization of Delete is
// domain.ErrNotFound at the store delete, which is pinned to the ID
// authorized: no CI log, release or attachment blob is removed and RepoDeleted
// is not published. The fixture's bus, CI, release and blob mocks fail on any
// unexpected call. The directory trashed is the one of the ID authorized.
func TestDeleteRefusesAReplacedRepository(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n := name(t, "tools")
	authorized := domain.Repo{ID: "id-authorized", Name: n, Visibility: domain.VisibilityPrivate}
	f := newFixture(t)
	ci, rel, blobs := mocks.NewCIRunCleaner(t), mocks.NewReleaseRepoCleaner(t), mocks.NewBlobStore(t)
	f.repos.WithCIRunCleaner(ci).WithReleases(rel).WithAttachmentBlobs(blobs)
	f.meta.EXPECT().Get(ctx, n).Return(authorized, nil).Once()
	f.git.EXPECT().Trash(ctx, authorized.ID).Return(nil).Once()
	ci.EXPECT().RunIDs(ctx, authorized.ID).Return([]int64{7}, nil).Once()
	rel.EXPECT().AssetsOf(ctx, authorized.ID).Return([]domain.ReleaseAsset{{ID: 1, Repo: n}}, nil).Once()
	f.meta.EXPECT().Delete(ctx, n, authorized.ID).Return(domain.ErrNotFound).Once()
	err := f.repos.Delete(ctx, domain.Root(), n)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// A delete that trashed the directory and then failed to remove the metadata
// (a transient store error) leaves the repository listed; a second Delete
// finds the directory gone, removes the metadata and publishes RepoDeleted
// once.
func TestDeleteRetriesAHalfFailedDelete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n := name(t, "tools")
	repo := domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: domain.VisibilityPrivate}
	f := newFixture(t)
	transient := errors.New("store unavailable")
	f.meta.EXPECT().Get(ctx, n).Return(repo, nil).Twice()
	first := f.git.EXPECT().Trash(ctx, testRepoID(n.String())).Return(nil).Once()
	f.meta.EXPECT().Delete(ctx, n, repo.ID).Return(transient).Once().NotBefore(first)
	err := f.repos.Delete(ctx, domain.Root(), n)
	require.ErrorIs(t, err, transient)

	second := f.git.EXPECT().Trash(ctx, testRepoID(n.String())).Return(domain.ErrNotFound).Once()
	f.meta.EXPECT().Delete(ctx, n, repo.ID).Return(nil).Once().NotBefore(second)
	f.bus.EXPECT().Publish(ctx, domain.RepoDeleted{RepoID: repo.ID, Repo: n, Visibility: domain.VisibilityPrivate, At: now}).Return().Once()
	require.NoError(t, f.repos.Delete(ctx, domain.Root(), n))
}
