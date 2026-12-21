// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

const fixtureRepoID domain.RepoID = "0123456789abcdef0123456789abcdef"

func fixedRepoID() domain.RepoID { return fixtureRepoID }

var now = time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)

type fixture struct {
	meta  *mocks.RepoMetaStore
	git   *mocks.GitRepos
	clock *mocks.Clock
	bus   *mocks.EventBus
	repos *usecase.Repos
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		meta:  mocks.NewRepoMetaStore(t),
		git:   mocks.NewGitRepos(t),
		clock: mocks.NewClock(t),
		bus:   mocks.NewEventBus(t),
	}
	f.clock.EXPECT().Now().Return(now).Maybe()
	f.repos = usecase.NewRepos(f.meta, f.git, f.bus, f.clock).WithRepoIDSource(fixedRepoID)
	return f
}

func name(t *testing.T, s string) domain.RepoName {
	t.Helper()
	n, err := domain.ParseRepoName(s)
	require.NoError(t, err)
	return n
}

func TestCreateGeneratesDistinctRepoIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	repos := usecase.NewRepos(f.meta, f.git, f.bus, f.clock)
	ids := make(map[domain.RepoID]bool)
	for _, n := range []domain.RepoName{name(t, "tools"), name(t, "docs")} {
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil).Once()
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), mock.Anything).Return(nil).Once()
		f.meta.EXPECT().ClaimName(mock.Anything, mock.Anything).Return(nil).Once()
		var stored domain.RepoID
		f.meta.EXPECT().Create(ctx, mock.Anything).Run(func(_ context.Context, repo domain.Repo) {
			stored = repo.ID
		}).Return(nil).Once()
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()

		got, err := repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
		require.NoError(t, err)
		assert.Regexp(t, `^[0-9a-f]{32}$`, string(got.ID))
		assert.Equal(t, stored, got.ID)
		assert.False(t, ids[got.ID], "each creation gets a different ID")
		ids[got.ID] = true
	}
}

func TestCreate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	errBoom := errors.New("boom")

	t.Run("success is private by default", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		want := domain.Repo{ID: fixtureRepoID, Name: n, Description: "d", Visibility: domain.VisibilityPrivate, CreatedAt: now, Settings: domain.DefaultRepoSettings()}
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, want).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().ClaimName(mock.Anything, fixtureRepoID).Return(nil)
		f.bus.EXPECT().Publish(ctx, domain.RepoCreated{Repo: n, RepoID: fixtureRepoID, Visibility: domain.VisibilityPrivate, At: now}).Return().Once()

		got, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n, Description: "d"})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("topics are normalized and stored", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		want := domain.Repo{ID: fixtureRepoID, Name: n, Topics: []string{"cli", "go"}, Visibility: domain.VisibilityPrivate, CreatedAt: now, Settings: domain.DefaultRepoSettings()}
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, want).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().ClaimName(mock.Anything, fixtureRepoID).Return(nil)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()

		got, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n, Topics: []string{"Go", "cli", "go"}})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("an invalid topic is refused before anything runs", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: name(t, "tools"), Topics: []string{"bad topic"}})
		assert.ErrorIs(t, err, domain.ErrInvalid)
	})

	t.Run("anonymous is refused before anything runs", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		_, err := f.repos.Create(ctx, domain.Anonymous(), ports.CreateRepoParams{Name: name(t, "tools")})
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	})

	t.Run("token without repo:write or outside its list is forbidden", func(t *testing.T) {
		for _, p := range []domain.Principal{
			tokenPrincipal(domain.ScopeRepoRead),
			tokenPrincipal(domain.ScopeRepoWrite, "other"),
		} {
			f := newFixture(t)
			_, err := f.repos.Create(ctx, p, ports.CreateRepoParams{Name: name(t, "tools")})
			assert.ErrorIs(t, err, domain.ErrForbidden)
		}
	})

	t.Run("a token limited to branches may not create a repository", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t) // the mocks expect no call: nothing is staged
		for _, p := range []domain.Principal{
			branchLimited(domain.ScopeRepoWrite),
			branchLimited(domain.ScopeRepoWrite, "tools"),
		} {
			_, err := f.repos.Create(ctx, p, ports.CreateRepoParams{Name: name(t, "tools")})
			assert.ErrorIs(t, err, domain.ErrForbidden)
		}
	})

	t.Run("token with repo:write creates", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().ClaimName(mock.Anything, fixtureRepoID).Return(nil)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().Once()
		_, err := f.repos.Create(ctx, tokenPrincipal(domain.ScopeRepoWrite), ports.CreateRepoParams{Name: n})
		require.NoError(t, err)
	})

	t.Run("zero name is invalid", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{})
		assert.ErrorIs(t, err, domain.ErrInvalidName)
	})

	t.Run("unknown visibility is invalid", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: name(t, "tools"), Visibility: "secret"})
		assert.ErrorIs(t, err, domain.ErrInvalidVisibility)
	})

	t.Run("stage failure stores nothing", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.git.EXPECT().Stage(ctx).Return("", errBoom)
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: name(t, "tools")})
		assert.ErrorIs(t, err, errBoom)
	})

	t.Run("existing name discards the staged repository", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, mock.Anything).Return(domain.ErrAlreadyExists)
		f.git.EXPECT().Discard(mock.Anything, ports.StagedID("s1")).Return(nil)
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: name(t, "tools")})
		assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	})

	t.Run("publish conflict removes metadata and staging", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(domain.ErrAlreadyExists)
		f.meta.EXPECT().Delete(mock.Anything, n, mock.Anything).Return(nil)
		f.git.EXPECT().Discard(mock.Anything, ports.StagedID("s1")).Return(nil)
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
		assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	})

	t.Run("failed publish removes metadata and staging", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(errBoom)
		f.meta.EXPECT().Delete(mock.Anything, n, mock.Anything).Return(nil)
		f.git.EXPECT().Discard(mock.Anything, ports.StagedID("s1")).Return(nil)
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
		assert.ErrorIs(t, err, errBoom)
	})

	t.Run("metadata deleted before publish trashes the directory and announces nothing", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t) // bus.Publish is not expected: no RepoCreated
		n := name(t, "tools")
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().ClaimName(mock.Anything, fixtureRepoID).Return(domain.ErrNotFound)
		f.git.EXPECT().Trash(mock.Anything, fixtureRepoID).Return(nil).Once()
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
		assert.ErrorIs(t, err, domain.ErrConflict)
	})

	t.Run("a trash that finds no directory after a concurrent delete is a conflict", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().ClaimName(mock.Anything, fixtureRepoID).Return(domain.ErrNotFound)
		f.git.EXPECT().Trash(mock.Anything, fixtureRepoID).Return(domain.ErrNotFound).Once()
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
		assert.ErrorIs(t, err, domain.ErrConflict)
	})

	t.Run("a failed metadata check after publish still creates", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().ClaimName(mock.Anything, fixtureRepoID).Return(errBoom)
		f.bus.EXPECT().Publish(ctx, domain.RepoCreated{Repo: n, RepoID: fixtureRepoID, Visibility: domain.VisibilityPrivate, At: now}).Return().Once()
		got, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
		require.NoError(t, err)
		assert.Equal(t, fixtureRepoID, got.ID)
	})

	t.Run("a failed trash after a concurrent delete is still a conflict", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(ctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().ClaimName(mock.Anything, fixtureRepoID).Return(domain.ErrNotFound)
		f.git.EXPECT().Trash(mock.Anything, fixtureRepoID).Return(errBoom).Once()
		_, err := f.repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
		assert.ErrorIs(t, err, domain.ErrConflict)
		assert.NotErrorIs(t, err, errBoom)
	})

	t.Run("cleanup survives a canceled context", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := name(t, "tools")
		cctx, cancel := context.WithCancel(ctx)
		f.git.EXPECT().Stage(cctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().Create(cctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(cctx, ports.StagedID("s1"), fixtureRepoID).
			RunAndReturn(func(context.Context, ports.StagedID, domain.RepoID) error {
				cancel()
				return errBoom
			})
		f.meta.EXPECT().Delete(mock.Anything, n, mock.Anything).RunAndReturn(func(c context.Context, _ domain.RepoName, _ domain.RepoID) error {
			return c.Err()
		})
		f.git.EXPECT().Discard(mock.Anything, ports.StagedID("s1")).RunAndReturn(func(c context.Context, _ ports.StagedID) error {
			return c.Err()
		})
		_, err := f.repos.Create(cctx, domain.Root(), ports.CreateRepoParams{Name: n})
		assert.ErrorIs(t, err, errBoom)
	})
}

// scopedToken is the principal of a token with one scope, limited to the
// repositories and to the branch prefixes given (none means no limit).
func scopedToken(s domain.Scope, prefixes []string, repos ...string) domain.Principal {
	tok := domain.Token{ID: "t", Scopes: []domain.Scope{s}, BranchPrefixes: prefixes}
	for _, r := range repos {
		if _, err := domain.ParseRepoName(r); err != nil {
			panic(err)
		}
		tok.RepoIDs = append(tok.RepoIDs, testRepoID(r))
	}
	return domain.TokenPrincipal(tok)
}

// testRepoID is the deterministic hex ID the unit tests give the repository
// named n, so that a token limited by name in a test reaches the repository of
// that name.
func testRepoID(n string) domain.RepoID {
	sum := sha256.Sum256([]byte(n))
	return domain.RepoID(hex.EncodeToString(sum[:16]))
}

func tokenPrincipal(s domain.Scope, repos ...string) domain.Principal {
	return scopedToken(s, nil, repos...)
}

// branchLimited is a token with one scope, optionally limited to repositories,
// and limited to the branches under "agent/".
func branchLimited(s domain.Scope, repos ...string) domain.Principal {
	return scopedToken(s, []string{"agent/"}, repos...)
}

func TestGetAndListAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pub := domain.Repo{ID: testRepoID("pub"), Name: name(t, "pub"), Visibility: domain.VisibilityPublic}
	priv := domain.Repo{ID: testRepoID("priv"), Name: name(t, "priv"), Visibility: domain.VisibilityPrivate}

	tests := []struct {
		name      string
		principal domain.Principal
		get       domain.Repo
		wantErr   error
	}{
		{"anonymous reads public", domain.Anonymous(), pub, nil},
		{"anonymous cannot see private", domain.Anonymous(), priv, domain.ErrNotFound},
		{"root reads public", domain.Root(), pub, nil},
		{"root reads private", domain.Root(), priv, nil},
		{"token with repo:read reads private", tokenPrincipal(domain.ScopeRepoRead), priv, nil},
		{"token limited to the repo reads private", tokenPrincipal(domain.ScopeRepoRead, "priv"), priv, nil},
		{"token limited to another repo cannot see private", tokenPrincipal(domain.ScopeRepoRead, "other"), priv, domain.ErrNotFound},
		{"token without repo:read cannot see private", tokenPrincipal(domain.ScopeRepoWrite), priv, domain.ErrNotFound},
		{"token without repo:read reads public", tokenPrincipal(domain.ScopeRepoWrite), pub, nil},
		{"token limited to another repo reads public", tokenPrincipal(domain.ScopeRepoRead, "other"), pub, nil},
	}
	for _, tt := range tests {
		t.Run("get/"+tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.meta.EXPECT().Get(ctx, tt.get.Name).Return(tt.get, nil)
			got, err := f.repos.Get(ctx, tt.principal, tt.get.Name)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.get, got)
		})
	}

	t.Run("get missing is not found", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, pub.Name).Return(domain.Repo{}, domain.ErrNotFound)
		_, err := f.repos.Get(ctx, domain.Root(), pub.Name)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})

	t.Run("private missing and hidden look the same", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().Get(ctx, priv.Name).Return(priv, nil)
		_, errHidden := f.repos.Get(ctx, domain.Anonymous(), priv.Name)
		f.meta.EXPECT().Get(ctx, name(t, "gone")).Return(domain.Repo{}, domain.ErrNotFound)
		_, errMissing := f.repos.Get(ctx, domain.Anonymous(), name(t, "gone"))
		assert.Equal(t, errMissing, errHidden)
	})

	listTests := []struct {
		name      string
		principal domain.Principal
		want      []domain.Repo
	}{
		{"anonymous lists public only", domain.Anonymous(), []domain.Repo{pub}},
		{"root lists all", domain.Root(), []domain.Repo{priv, pub}},
	}
	for _, tt := range listTests {
		t.Run("list/"+tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.meta.EXPECT().List(ctx).Return([]domain.Repo{priv, pub}, nil)
			got, err := f.repos.List(ctx, tt.principal)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("list error", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		boom := errors.New("boom")
		f.meta.EXPECT().List(ctx).Return(nil, boom)
		_, err := f.repos.List(ctx, domain.Root())
		assert.ErrorIs(t, err, boom)
	})
}

func TestMoveNamedDirs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const a, b, c = domain.RepoID("0000000000000000000000000000000a"), domain.RepoID("0000000000000000000000000000000b"), domain.RepoID("0000000000000000000000000000000c")

	t.Run("moves every repository with metadata, counts the moves", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.meta.EXPECT().List(ctx).Return([]domain.Repo{{ID: a, Name: name(t, "alpha")}, {ID: b, Name: name(t, "beta")}}, nil)
		f.git.EXPECT().MoveNamedDir(ctx, name(t, "alpha"), a).Return(true, nil)
		f.git.EXPECT().MoveNamedDir(ctx, name(t, "beta"), b).Return(false, nil) // moved before a crash
		moved, err := f.repos.MoveNamedDirs(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, moved)
	})

	t.Run("conflicts do not stop the other moves and are all returned", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		bothA, bothC := errors.New("alpha: both exist"), errors.New("gamma: both exist")
		f.meta.EXPECT().List(ctx).Return([]domain.Repo{{ID: a, Name: name(t, "alpha")}, {ID: b, Name: name(t, "beta")}, {ID: c, Name: name(t, "gamma")}}, nil)
		f.git.EXPECT().MoveNamedDir(ctx, name(t, "alpha"), a).Return(false, bothA).Once()
		f.git.EXPECT().MoveNamedDir(ctx, name(t, "beta"), b).Return(true, nil).Once()
		f.git.EXPECT().MoveNamedDir(ctx, name(t, "gamma"), c).Return(false, bothC).Once()
		moved, err := f.repos.MoveNamedDirs(ctx)
		require.ErrorIs(t, err, bothA)
		require.ErrorIs(t, err, bothC)
		assert.Equal(t, 1, moved, "beta moved")
	})

	t.Run("a move whose sync failed counts and is still an error", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		syncErr := errors.New("sync repos")
		f.meta.EXPECT().List(ctx).Return([]domain.Repo{{ID: a, Name: name(t, "alpha")}, {ID: b, Name: name(t, "beta")}}, nil)
		f.git.EXPECT().MoveNamedDir(ctx, name(t, "alpha"), a).Return(true, syncErr).Once()
		f.git.EXPECT().MoveNamedDir(ctx, name(t, "beta"), b).Return(true, nil).Once()
		moved, err := f.repos.MoveNamedDirs(ctx)
		require.ErrorIs(t, err, syncErr)
		assert.Equal(t, 2, moved)
	})

	t.Run("metadata failure moves nothing", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		boom := errors.New("boom")
		f.meta.EXPECT().List(ctx).Return(nil, boom)
		_, err := f.repos.MoveNamedDirs(ctx)
		require.ErrorIs(t, err, boom)
	})
}

func TestReconcile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("reports orphan, missing and invalid dirs, touches nothing", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t) // mockery: any Create, Trash or other call fails the test
		const orphan, kept, ghost = domain.RepoID("0000000000000000000000000000000a"), domain.RepoID("0000000000000000000000000000000b"), domain.RepoID("0000000000000000000000000000000c")
		f.git.EXPECT().PurgeStaging(ctx).Return(nil)
		f.git.EXPECT().List(ctx).Return(ports.RepoDirs{
			IDs:     []domain.RepoID{orphan, kept},
			Invalid: []string{"tools.git"},
		}, nil)
		f.meta.EXPECT().List(ctx).Return([]domain.Repo{
			{ID: ghost, Name: name(t, "ghost"), Visibility: domain.VisibilityPublic},
			{ID: kept, Name: name(t, "kept"), Visibility: domain.VisibilityPublic},
		}, nil)

		rep, err := f.repos.Reconcile(ctx)
		require.NoError(t, err)
		assert.Equal(t, []domain.RepoID{orphan}, rep.Orphans)
		assert.Equal(t, []domain.RepoName{name(t, "ghost")}, rep.MissingDirs)
		assert.Equal(t, []string{"tools.git"}, rep.InvalidDirs)
	})

	t.Run("a directory matches metadata by ID, not by name", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		const dirID, metaID = domain.RepoID("0000000000000000000000000000000a"), domain.RepoID("0000000000000000000000000000000b")
		f.git.EXPECT().PurgeStaging(ctx).Return(nil)
		f.git.EXPECT().List(ctx).Return(ports.RepoDirs{IDs: []domain.RepoID{dirID}}, nil)
		f.meta.EXPECT().List(ctx).Return([]domain.Repo{{ID: metaID, Name: name(t, "tools")}}, nil)

		rep, err := f.repos.Reconcile(ctx)
		require.NoError(t, err)
		assert.Equal(t, []domain.RepoID{dirID}, rep.Orphans)
		assert.Equal(t, []domain.RepoName{name(t, "tools")}, rep.MissingDirs)
	})

	t.Run("purge failure stops", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		boom := errors.New("boom")
		f.git.EXPECT().PurgeStaging(ctx).Return(boom)
		_, err := f.repos.Reconcile(ctx)
		assert.ErrorIs(t, err, boom)
	})

	t.Run("list failure stops", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		boom := errors.New("boom")
		f.git.EXPECT().PurgeStaging(ctx).Return(nil)
		f.git.EXPECT().List(ctx).Return(ports.RepoDirs{}, boom)
		_, err := f.repos.Reconcile(ctx)
		assert.ErrorIs(t, err, boom)
	})
}
