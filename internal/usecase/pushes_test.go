// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"
	"fmt"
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

type pushFixture struct {
	meta   *mocks.RepoMetaStore
	git    *mocks.GitRepos
	bus    *mocks.EventBus
	clock  *mocks.Clock
	tokens *mocks.TokenStore
	cirepo *mocks.CIRepoTokenStore
	sched  *mocks.MaintenanceScheduler
	pushes *usecase.Pushes
}

func newPushFixture(t *testing.T) *pushFixture {
	t.Helper()
	f := &pushFixture{
		meta:   mocks.NewRepoMetaStore(t),
		git:    mocks.NewGitRepos(t),
		bus:    mocks.NewEventBus(t),
		clock:  mocks.NewClock(t),
		tokens: mocks.NewTokenStore(t),
		cirepo: mocks.NewCIRepoTokenStore(t),
		sched:  mocks.NewMaintenanceScheduler(t),
	}
	f.clock.EXPECT().Now().Return(now).Maybe()
	repos := usecase.NewRepos(f.meta, f.git, f.bus, f.clock).WithRepoIDSource(fixedRepoID)
	auth := usecase.NewAuth(domain.HashTokenSecret(rootSecret), f.tokens, f.clock).WithRepoTokens(f.cirepo)
	f.pushes = usecase.NewPushes(f.meta, repos, f.git, f.bus, f.clock, f.sched, auth)
	return f
}

const (
	oidA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oidB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestPushesOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	priv := domain.Repo{ID: testRepoID("tools"), Name: n, Visibility: domain.VisibilityPrivate}
	pub := domain.Repo{ID: testRepoID("tools"), Name: n, Visibility: domain.VisibilityPublic}

	tests := []struct {
		name   string
		p      domain.Principal
		repo   *domain.Repo // nil: missing
		create bool
		want   error
	}{
		{"anonymous", domain.Anonymous(), &pub, false, domain.ErrUnauthenticated},
		{"root, existing", domain.Root(), &priv, false, nil},
		{"writer, existing", tokenPrincipal(domain.ScopeRepoWrite), &priv, false, nil},
		{"writer limited to the repo", tokenPrincipal(domain.ScopeRepoWrite, "tools"), &priv, false, nil},
		{"writer limited to another repo, private", tokenPrincipal(domain.ScopeRepoWrite, "other"), &priv, false, domain.ErrNotFound},
		{"writer limited to another repo, public", tokenPrincipal(domain.ScopeRepoWrite, "other"), &pub, false, domain.ErrForbidden},
		{"reader of a private repo", tokenPrincipal(domain.ScopeRepoRead), &priv, false, domain.ErrForbidden},
		{"reader of a public repo", tokenPrincipal(domain.ScopeRepoRead), &pub, false, domain.ErrForbidden},
		{"token with no relevant scope, private", tokenPrincipal(domain.ScopeMRWrite), &priv, false, domain.ErrNotFound},
		{"missing, no create", domain.Root(), nil, false, domain.ErrNotFound},
		{"missing, reader may not create", tokenPrincipal(domain.ScopeRepoRead), nil, true, domain.ErrNotFound},
		{"missing, writer limited elsewhere", tokenPrincipal(domain.ScopeRepoWrite, "other"), nil, true, domain.ErrNotFound},
		{"existing, writer limited to branches", branchLimited(domain.ScopeRepoWrite), &priv, false, nil},
		{"missing, writer limited to branches may not create", branchLimited(domain.ScopeRepoWrite), nil, true, domain.ErrNotFound},
		{"missing, writer limited to branches and to the repo may not create", branchLimited(domain.ScopeRepoWrite, "tools"), nil, true, domain.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newPushFixture(t)
			if !tt.p.IsAnonymous() {
				if tt.repo != nil {
					f.meta.EXPECT().Get(ctx, n).Return(*tt.repo, nil)
				} else {
					f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{}, domain.ErrNotFound)
				}
			}
			// The bus mock expects no Publish: nothing is created here.
			_, err := f.pushes.Open(ctx, tt.p, n, tt.create)
			if tt.want != nil {
				assert.ErrorIs(t, err, tt.want)
				return
			}
			require.NoError(t, err)
		})
	}

	t.Run("creates a private repository and publishes RepoCreated", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{}, domain.ErrNotFound)
		f.meta.EXPECT().LookupFormerName(ctx, n).Return("", domain.ErrNotFound)
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		want := domain.Repo{ID: fixtureRepoID, Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: now, Settings: domain.DefaultRepoSettings()}
		f.meta.EXPECT().CreateOnPush(ctx, want).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().GetByID(mock.Anything, fixtureRepoID).Return(domain.Repo{}, nil)
		f.bus.EXPECT().Publish(ctx, domain.RepoCreated{Repo: n, RepoID: fixtureRepoID, Visibility: domain.VisibilityPrivate, At: now}).Return()

		_, err := f.pushes.Open(ctx, tokenPrincipal(domain.ScopeRepoWrite), n, true)
		require.NoError(t, err)
	})

	t.Run("a concurrent first push wins: this one pushes to its repository", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{}, domain.ErrNotFound).Once()
		f.meta.EXPECT().LookupFormerName(ctx, n).Return("", domain.ErrNotFound)
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().CreateOnPush(ctx, mock.Anything).Return(domain.ErrAlreadyExists)
		f.git.EXPECT().Discard(mock.Anything, ports.StagedID("s1")).Return(nil)
		f.meta.EXPECT().Get(ctx, n).Return(priv, nil).Once()

		// The bus mock expects no Publish: the repository was not created here.
		_, err := f.pushes.Open(ctx, domain.Root(), n, true)
		require.NoError(t, err)
	})

	t.Run("a repository deleted during its first push is not found", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t) // the bus mock expects no Publish
		f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{}, domain.ErrNotFound).Once()
		f.meta.EXPECT().LookupFormerName(ctx, n).Return("", domain.ErrNotFound)
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID("s1"), nil)
		f.meta.EXPECT().CreateOnPush(ctx, mock.Anything).Return(nil)
		f.git.EXPECT().Publish(ctx, ports.StagedID("s1"), fixtureRepoID).Return(nil)
		f.meta.EXPECT().GetByID(mock.Anything, fixtureRepoID).Return(domain.Repo{}, domain.ErrNotFound)
		f.git.EXPECT().Trash(mock.Anything, fixtureRepoID).Return(nil).Once()

		_, err := f.pushes.Open(ctx, domain.Root(), n, true)
		require.ErrorIs(t, err, domain.ErrNotFound)
		assert.NotErrorIs(t, err, domain.ErrConflict)
	})

	t.Run("store failure", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		boom := errors.New("boom")
		f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{}, boom)
		_, err := f.pushes.Open(ctx, domain.Root(), n, true)
		assert.ErrorIs(t, err, boom)
	})

	t.Run("create failure is returned and nothing is published", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		boom := errors.New("boom")
		f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{}, domain.ErrNotFound)
		f.meta.EXPECT().LookupFormerName(ctx, n).Return("", domain.ErrNotFound)
		f.git.EXPECT().Stage(ctx).Return(ports.StagedID(""), boom)
		_, err := f.pushes.Open(ctx, domain.Root(), n, true)
		assert.ErrorIs(t, err, boom)
	})
}

func TestPushesCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	ups := []domain.RefUpdate{{Old: domain.ZeroOID, New: oidA, Ref: "refs/heads/main"}}
	writer := domain.TokenPrincipal(domain.Token{ID: "w1", Scopes: scopes(domain.ScopeRepoWrite), RepoIDs: idsOf(names(t, "tools"))})
	reader := domain.TokenPrincipal(domain.Token{ID: "r1", Scopes: scopes(domain.ScopeRepoRead)})

	t.Run("root is always valid and needs no lookup", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t) // the token store mock expects no call
		require.NoError(t, f.check(ctx, domain.Root(), n, ups))
	})

	t.Run("a writer whose token still exists", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.tokens.EXPECT().Get(ctx, "w1").Return(domain.Token{ID: "w1", Scopes: scopes(domain.ScopeRepoWrite)}, nil)
		require.NoError(t, f.check(ctx, writer, n, ups))
	})

	t.Run("a token revoked during the push is rejected", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.tokens.EXPECT().Get(ctx, "w1").Return(domain.Token{}, domain.ErrNotFound)
		assert.ErrorIs(t, f.check(ctx, writer, n, ups), domain.ErrRejected)
	})

	t.Run("a token that expired during the push is rejected", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.tokens.EXPECT().Get(ctx, "w1").Return(domain.Token{ID: "w1", Scopes: scopes(domain.ScopeRepoWrite), ExpiresAt: now.Add(-time.Second)}, nil)
		assert.ErrorIs(t, f.check(ctx, writer, n, ups), domain.ErrRejected)
	})

	t.Run("a store failure fails closed", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		boom := errors.New("boom")
		f.tokens.EXPECT().Get(ctx, "w1").Return(domain.Token{}, boom)
		err := f.check(ctx, writer, n, ups)
		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrRejected, "an internal failure, not a refusal")
	})

	t.Run("a token without write access is rejected", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.tokens.EXPECT().Get(ctx, "r1").Return(domain.Token{ID: "r1", Scopes: scopes(domain.ScopeRepoRead)}, nil)
		assert.ErrorIs(t, f.check(ctx, reader, n, ups), domain.ErrRejected)
	})

	t.Run("anonymous is rejected", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		assert.ErrorIs(t, f.check(ctx, domain.Anonymous(), n, ups), domain.ErrRejected)
	})
}

// AC5: a token limited to branch prefixes pushes only under them.
func TestPushesCheckBranchPrefixes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	limited := domain.TokenPrincipal(domain.Token{
		ID: "b1", Scopes: scopes(domain.ScopeRepoWrite), BranchPrefixes: []string{"agent/claude/", "bot/"},
	})
	up := func(old, new, ref string) domain.RefUpdate { return domain.RefUpdate{Old: old, New: new, Ref: ref} }

	tests := []struct {
		name    string
		updates []domain.RefUpdate
		refused string // the ref named by the error; "" = accepted
	}{
		{"create under the prefix", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/heads/agent/claude/x")}, ""},
		{"force-push under the prefix", []domain.RefUpdate{up(oidA, oidB, "refs/heads/agent/claude/x")}, ""},
		{"delete under the prefix", []domain.RefUpdate{up(oidA, domain.ZeroOID, "refs/heads/agent/claude/x")}, ""},
		{"second prefix", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/heads/bot/y")}, ""},
		{"several under the prefixes", []domain.RefUpdate{
			up(domain.ZeroOID, oidA, "refs/heads/agent/claude/a"), up(domain.ZeroOID, oidA, "refs/heads/bot/b"),
		}, ""},
		{"main", []domain.RefUpdate{up(oidA, oidB, "refs/heads/main")}, "refs/heads/main"},
		{"delete main", []domain.RefUpdate{up(oidA, domain.ZeroOID, "refs/heads/main")}, "refs/heads/main"},
		{"the prefix itself without a name", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/heads/agent/claude")}, "refs/heads/agent/claude"},
		{"a sibling that shares the text", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/heads/agent/claudex/y")}, "refs/heads/agent/claudex/y"},
		{"a tag", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/tags/v1")}, "refs/tags/v1"},
		{"a tag named like the prefix", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/tags/agent/claude/v1")}, "refs/tags/agent/claude/v1"},
		{"a notes ref", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/notes/commits")}, "refs/notes/commits"},
		{"a ref outside refs/heads", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/agent/claude/x")}, "refs/agent/claude/x"},
		{"a path trick", []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/heads/agent/claude/../main")}, "refs/heads/agent/claude/../main"},
		{"mixed push: one allowed, one forbidden", []domain.RefUpdate{
			up(domain.ZeroOID, oidA, "refs/heads/agent/claude/ok"), up(oidA, oidB, "refs/heads/main"),
		}, "refs/heads/main"},
		{"mixed push, forbidden first", []domain.RefUpdate{
			up(oidA, oidB, "refs/heads/main"), up(domain.ZeroOID, oidA, "refs/heads/agent/claude/ok"),
		}, "refs/heads/main"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newPushFixture(t)
			f.tokens.EXPECT().Get(ctx, "b1").Return(domain.Token{ID: "b1", Scopes: scopes(domain.ScopeRepoWrite)}, nil)
			err := f.check(ctx, limited, n, tt.updates)
			if tt.refused == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, domain.ErrRejected)
			assert.Contains(t, err.Error(), tt.refused+" is outside the branches this token may push (agent/claude/, bot/)")
		})
	}

	t.Run("a token without limit pushes anywhere", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.tokens.EXPECT().Get(ctx, "w1").Return(domain.Token{ID: "w1", Scopes: scopes(domain.ScopeRepoWrite)}, nil)
		free := domain.TokenPrincipal(domain.Token{ID: "w1", Scopes: scopes(domain.ScopeRepoWrite)})
		require.NoError(t, f.check(ctx, free, n, []domain.RefUpdate{
			up(domain.ZeroOID, oidA, "refs/tags/v1"), up(oidA, oidB, "refs/heads/main"),
		}))
	})

	t.Run("root pushes anywhere", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		require.NoError(t, f.check(ctx, domain.Root(), n, []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/tags/v1")}))
	})

	t.Run("a limited token without repo:write is rejected for the repository first", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.tokens.EXPECT().Get(ctx, "b2").Return(domain.Token{ID: "b2", Scopes: scopes(domain.ScopeRepoRead)}, nil)
		p := domain.TokenPrincipal(domain.Token{ID: "b2", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"a/"}})
		err := f.check(ctx, p, n, []domain.RefUpdate{up(domain.ZeroOID, oidA, "refs/heads/a/x")})
		require.ErrorIs(t, err, domain.ErrRejected)
		assert.Contains(t, err.Error(), "no write access")
	})
}

func TestPushesRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	p := tokenPrincipal(domain.ScopeRepoWrite)
	ups := []domain.RefUpdate{
		{Old: domain.ZeroOID, New: oidA, Ref: "refs/heads/dev"},
		{Old: domain.ZeroOID, New: oidB, Ref: "refs/heads/main"},
		{Old: domain.ZeroOID, New: oidB, Ref: "refs/tags/v1"},
	}

	t.Run("sets pushed_at, publishes the exact updates, schedules maintenance", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		repo := domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: now.Add(-time.Hour)}
		expectRepoMutation(t, f.meta, repo, domain.Repo{ID: testRepoID(n.String()), Name: n, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt, PushedAt: now, ActiveAt: now}).Once()
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("main", true, nil)
		f.bus.EXPECT().Publish(ctx, domain.PushEvent{Repo: n, RepoID: repo.ID, Updates: ups, At: now, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt}).Return()

		require.NoError(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), ups))
	})

	t.Run("tells the reader that the repository changed", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		fresh := mocks.NewRepoFreshener(t)
		fresh.EXPECT().Refresh(ctx, testRepoID(n.String())).Return().Once()
		f.pushes.WithFreshener(fresh)
		expectPushMutation(t, f.meta, domain.Repo{ID: testRepoID(n.String()), Name: n}, nil)
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("main", true, nil)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return()
		require.NoError(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), ups))
	})

	t.Run("tells the refs observer before publishing", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		refs := mocks.NewRefsObserver(t)
		told := refs.EXPECT().RefsChanged(testRepoID(n.String())).Return().Once()
		f.pushes.WithRefsObserver(refs)
		expectPushMutation(t, f.meta, domain.Repo{ID: testRepoID(n.String()), Name: n}, nil)
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("main", true, nil)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return().NotBefore(told)
		require.NoError(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), ups))
	})

	t.Run("pushed_at preserves a later push", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		later := domain.Repo{ID: testRepoID(n.String()), Name: n, PushedAt: now.Add(time.Second), ActiveAt: now.Add(time.Second)}
		expectPushMutation(t, f.meta, later, nil) // a later push recorded meanwhile
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("main", true, nil)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return()
		require.NoError(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), ups))
	})

	t.Run("a deleted repository is not an error", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		expectPushMutation(t, f.meta, domain.Repo{}, domain.ErrNotFound)
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("main", true, nil)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return()
		require.NoError(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), ups))
	})

	t.Run("a repository deleted before the default branch step is not an error", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		expectPushMutation(t, f.meta, domain.Repo{}, domain.ErrNotFound)
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("", false, domain.ErrNotFound)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return()
		require.NoError(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), ups))
	})

	t.Run("a repository deleted before HEAD is set is not an error", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		expectPushMutation(t, f.meta, domain.Repo{}, domain.ErrNotFound)
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("trunk", false, nil)
		f.git.EXPECT().SetDefaultBranch(ctx, testRepoID(n.String()), "main").Return(domain.ErrNotFound)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return()
		require.NoError(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), ups))
	})

	t.Run("every step runs when one fails", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		boom := errors.New("boom")
		expectPushMutation(t, f.meta, domain.Repo{}, boom)
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("", false, boom)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return()
		err := f.pushes.Record(ctx, p, n, testRepoID(n.String()), ups)
		assert.ErrorIs(t, err, boom)
	})
}

func TestPushesDefaultBranchRule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	p := domain.Root()
	up := func(ref string) domain.RefUpdate { return domain.RefUpdate{Old: domain.ZeroOID, New: oidA, Ref: ref} }
	del := func(ref string) domain.RefUpdate { return domain.RefUpdate{Old: oidA, New: domain.ZeroOID, Ref: ref} }

	tests := []struct {
		name    string
		head    string
		exists  bool
		updates []domain.RefUpdate
		want    string // "" = HEAD untouched
	}{
		{"HEAD already valid", "main", true, []domain.RefUpdate{up("refs/heads/dev")}, ""},
		{"main preferred", "trunk", false, []domain.RefUpdate{up("refs/heads/dev"), up("refs/heads/main")}, "main"},
		{"first pushed branch", "main", false, []domain.RefUpdate{up("refs/tags/v1"), up("refs/heads/dev"), up("refs/heads/feature")}, "dev"},
		{"HEAD names another missing branch", "trunk", false, []domain.RefUpdate{up("refs/heads/dev")}, "dev"},
		{"only tags pushed", "main", false, []domain.RefUpdate{up("refs/tags/v1")}, ""},
		{"deleted branches never become HEAD", "main", false, []domain.RefUpdate{del("refs/heads/old"), up("refs/heads/dev")}, "dev"},
		{"only deletions", "main", false, []domain.RefUpdate{del("refs/heads/old")}, ""},
		{"HEAD already points to the only candidate", "dev", false, []domain.RefUpdate{up("refs/heads/dev")}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newPushFixture(t)
			f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
			expectPushMutation(t, f.meta, domain.Repo{ID: testRepoID(n.String()), Name: n, PushedAt: now, ActiveAt: now}, nil)
			f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return(tt.head, tt.exists, nil)
			if tt.want != "" {
				f.git.EXPECT().SetDefaultBranch(ctx, testRepoID(n.String()), tt.want).Return(nil)
			}
			f.bus.EXPECT().Publish(ctx, mock.Anything).Return()
			require.NoError(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), tt.updates))
		})
	}

	t.Run("set failure is reported", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.sched.EXPECT().Schedule(ctx, testRepoID(n.String())).Return().Once()
		boom := errors.New("boom")
		expectPushMutation(t, f.meta, domain.Repo{ID: testRepoID(n.String()), Name: n, PushedAt: now, ActiveAt: now}, nil)
		f.git.EXPECT().DefaultBranch(ctx, testRepoID(n.String())).Return("main", false, nil)
		f.git.EXPECT().SetDefaultBranch(ctx, testRepoID(n.String()), "dev").Return(boom)
		f.bus.EXPECT().Publish(ctx, mock.Anything).Return()
		assert.ErrorIs(t, f.pushes.Record(ctx, p, n, testRepoID(n.String()), []domain.RefUpdate{up("refs/heads/dev")}), boom)
	})
}

// mockAny matches any argument of a mocked call.
var mockAny = mock.Anything

// check is Pushes.Check for a push with nothing in quarantine.
func (f *pushFixture) check(ctx context.Context, p domain.Principal, n domain.RepoName, ups []domain.RefUpdate) error {
	f.meta.EXPECT().GetByID(ctx, testRepoID(n.String())).Return(domain.Repo{ID: testRepoID(n.String()), Name: n}, nil).Maybe()
	return f.pushes.Check(ctx, p, n, testRepoID(n.String()), ups, ports.PushObjects{})
}

// pushSubtrees is what PushSubtrees reads of ups: every end a commit, and,
// when entry is set, a workflow directory in each new end.
func pushSubtrees(ups []domain.RefUpdate, entry bool) domain.PushSubtrees {
	t := domain.PushSubtrees{Ends: map[string]domain.PushObjectType{}, Subtrees: map[string]domain.Subtree{}}
	for _, up := range ups {
		t.Ends[up.Old] = domain.PushObjectCommit
		t.Ends[up.New] = domain.PushObjectCommit
		if entry {
			id, _ := domain.ParseObjectID(up.New)
			t.Subtrees[up.New] = domain.Subtree{Kind: domain.EntryDirectory, ID: id}
		}
	}
	return t
}

// A push by the token of a job is judged on the workflows it changes, and by it
// alone: every other principal is not asked.
func TestPushesCheckRefusesWorkflowChangesOfJobTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := name(t, "tools")
	id := testRepoID("tools")
	ups := []domain.RefUpdate{{Old: oidA, New: oidB, Ref: "refs/heads/main"}, {Old: domain.ZeroOID, New: oidB, Ref: "refs/tags/v1"}}
	objs := ports.PushObjects{Dir: "/d/repos/tools.git/objects/incoming-1"}
	newEnd, err := domain.ParseObjectID(oidB)
	require.NoError(t, err)
	exp := now.Add(time.Hour)
	job := domain.RepoTokenPrincipal(domain.CIRepoToken{ID: "j1", Repo: n, RepoID: id, ExpiresAt: exp, Permissions: map[string]string{"contents": "write"}})
	readOnlyJob := domain.RepoTokenPrincipal(domain.CIRepoToken{ID: "j2", Repo: n, RepoID: id, ExpiresAt: exp})

	build := func(t *testing.T, g *mocks.PushTreeReader) *pushFixture {
		f := newPushFixture(t)
		f.meta.EXPECT().GetByID(ctx, id).Return(domain.Repo{ID: id, Name: n}, nil).Maybe()
		if g != nil {
			f.pushes.WithPushTreeReader(g)
		}
		f.cirepo.EXPECT().GetRepoToken(ctx, mock.Anything).Return(domain.CIRepoToken{ID: "j1", ExpiresAt: exp}, nil).Maybe()
		return f
	}
	// trees reads the push by the ID of the repository checked: every ref,
	// from the objects in quarantine, the workflow directory, the default
	// bounds.
	trees := func(t *testing.T, read domain.PushSubtrees, err error) *mocks.PushTreeReader {
		g := mocks.NewPushTreeReader(t)
		g.EXPECT().PushSubtrees(mock.Anything, id, ups, objs, domain.WorkflowDir, domain.DefaultPushWalkBounds()).Return(read, err).Once()
		return g
	}
	// diff expects the one comparison of the pair the domain chose: the tag
	// created from nothing to the new end.
	diff := func(g *mocks.PushTreeReader, entry string, err error) {
		g.EXPECT().FirstDifferentEntry(mock.Anything, id, objs, domain.ObjectID{}, newEnd).Return(entry, err).Once()
	}

	t.Run("no workflow touched", func(t *testing.T) {
		t.Parallel()
		f := build(t, trees(t, pushSubtrees(ups, false), nil)) // no FirstDifferentEntry
		require.NoError(t, f.pushes.Check(ctx, job, n, id, ups, objs))
	})
	t.Run("a workflow touched refuses the whole push with GitHub's text", func(t *testing.T) {
		t.Parallel()
		g := trees(t, pushSubtrees(ups, true), nil)
		diff(g, "ci.yml", nil)
		f := build(t, g)
		err := f.pushes.Check(ctx, job, n, id, ups, objs)
		require.ErrorIs(t, err, domain.ErrRejected)
		assert.Contains(t, err.Error(), "refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission")
	})
	t.Run("empty differing entry reports the directory and uses the domain pair once", func(t *testing.T) {
		g := trees(t, pushSubtrees(ups, true), nil)
		diff(g, "", nil)
		f := build(t, g)
		err := f.pushes.Check(ctx, job, n, id, ups, objs)
		require.ErrorIs(t, err, domain.ErrRejected)
		assert.Contains(t, err.Error(), "workflow `.github/workflows`")
	})
	t.Run("diff invalid is rejected with reason", func(t *testing.T) {
		g := trees(t, pushSubtrees(ups, true), nil)
		diff(g, "", fmt.Errorf("%w: path too long", domain.ErrInvalid))
		f := build(t, g)
		err := f.pushes.Check(ctx, job, n, id, ups, objs)
		require.ErrorIs(t, err, domain.ErrRejected)
		assert.Contains(t, err.Error(), "path too long")
	})
	t.Run("diff I/O failure retains its class", func(t *testing.T) {
		boom := errors.New("diff broke")
		g := trees(t, pushSubtrees(ups, true), nil)
		diff(g, "", boom)
		f := build(t, g)
		err := f.pushes.Check(ctx, job, n, id, ups, objs)
		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrRejected)
	})
	t.Run("missing endpoint is rejected before diff", func(t *testing.T) {
		f := build(t, trees(t, domain.PushSubtrees{}, nil)) // no FirstDifferentEntry
		err := f.pushes.Check(ctx, job, n, id, ups, objs)
		require.ErrorIs(t, err, domain.ErrRejected)
	})
	t.Run("a failure to tell refuses it, not as a policy", func(t *testing.T) {
		t.Parallel()
		f := build(t, trees(t, domain.PushSubtrees{}, errors.New("git broke")))
		err := f.pushes.Check(ctx, job, n, id, ups, objs)
		require.Error(t, err)
		assert.NotErrorIs(t, err, domain.ErrRejected)
	})
	t.Run("a push beyond the guard's bounds is refused as a policy, with the reason", func(t *testing.T) {
		t.Parallel()
		f := build(t, trees(t, domain.PushSubtrees{}, fmt.Errorf("%w: the push brings more than 10000 commits", domain.ErrInvalid)))
		err := f.pushes.Check(ctx, job, n, id, ups, objs)
		require.ErrorIs(t, err, domain.ErrRejected)
		assert.Contains(t, err.Error(), "more than 10000 commits")
	})
	t.Run("without a guard a job token cannot be judged: refused", func(t *testing.T) {
		t.Parallel()
		f := build(t, nil)
		assert.ErrorIs(t, f.pushes.Check(ctx, job, n, id, ups, objs), domain.ErrRejected)
	})
	t.Run("a job token without contents: write cannot push at all", func(t *testing.T) {
		t.Parallel()
		f := build(t, mocks.NewPushTreeReader(t)) // never read
		assert.ErrorIs(t, f.pushes.Check(ctx, readOnlyJob, n, id, ups, objs), domain.ErrRejected)
	})
	t.Run("the owner is not asked", func(t *testing.T) {
		t.Parallel()
		f := build(t, mocks.NewPushTreeReader(t)) // never read
		require.NoError(t, f.pushes.Check(ctx, domain.Root(), n, id, ups, objs))
	})
	t.Run("a job token never creates a repository on push", func(t *testing.T) {
		t.Parallel()
		f := newPushFixture(t)
		f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{}, domain.ErrNotFound)
		_, err := f.pushes.Open(ctx, job, n, true)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
}

func TestPushArchivedAnyRef(t *testing.T) {
	for _, ref := range []string{"refs/heads/main", "refs/tags/v1", "refs/notes/test"} {
		t.Run(ref, func(t *testing.T) {
			f := newPushFixture(t)
			n := name(t, "tools")
			f.meta.EXPECT().GetByID(mock.Anything, testRepoID(n.String())).Return(domain.Repo{ID: testRepoID(n.String()), Name: n, Archived: true}, nil).Once()
			err := f.pushes.Check(t.Context(), domain.Root(), n, testRepoID(n.String()), []domain.RefUpdate{{Ref: ref, Old: oidA, New: domain.ZeroOID}}, ports.PushObjects{})
			require.ErrorIs(t, err, domain.ErrArchived)
			require.ErrorIs(t, err, domain.ErrRejected)
			require.ErrorContains(t, err, "repository is archived")
		})
	}
}

func TestPushCheckRefusesARepositoryReplacedAfterOpen(t *testing.T) {
	ctx := t.Context()
	e := newSettings(t, 0)
	old, err := e.store.Get(ctx, e.repo)
	require.NoError(t, err)
	f := newPushFixture(t)
	f.meta.EXPECT().Get(ctx, e.repo).Return(old, nil).Once()
	id, err := f.pushes.Open(ctx, domain.Root(), e.repo, false)
	require.NoError(t, err)
	require.Equal(t, old.ID, id)
	replacement := old
	replacement.ID = replaceSettingsRepo(t, e, old)
	f.meta.EXPECT().GetByID(ctx, id).Return(domain.Repo{}, domain.ErrNotFound).Once() // the ID Open returned is gone
	f.pushes.WithRefTips(e.store.CI())
	const ref = "refs/heads/main"
	updates := []domain.RefUpdate{{Ref: ref, Old: domain.ZeroOID, New: oidA}}
	require.ErrorIs(t, f.pushes.Check(ctx, domain.Root(), e.repo, id, updates, ports.PushObjects{}), domain.ErrNotFound)
	_, err = e.store.CI().GetRefTip(ctx, replacement.ID, ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// The records of a push are one write: every branch and tag it moves or
// deletes, none of ermite's other refs.
func TestPushCheckRecordsEveryTipInOneWrite(t *testing.T) {
	ctx := t.Context()
	f := newPushFixture(t)
	n := name(t, "proj")
	id := testRepoID(n.String())
	f.meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{ID: id, Name: n}, nil).Once()
	tips := mocks.NewCIRefTipStore(t)
	f.pushes.WithRefTips(tips)
	root := domain.Root()
	want := []domain.CIRefTip{
		{Repo: n, RepoID: id, Ref: "refs/heads/main", Sha: oidB, Actor: domain.AuthorName(root), Pusher: domain.PusherOf(root), Trusted: true},
		{Repo: n, RepoID: id, Ref: "refs/tags/v1", Sha: oidA, Actor: domain.AuthorName(root), Pusher: domain.PusherOf(root), Trusted: true},
	}
	tips.EXPECT().WriteRefTips(mock.Anything, n, id, want, []string{"refs/heads/old"}).Return(nil).Once()
	updates := []domain.RefUpdate{
		{Ref: "refs/heads/main", Old: oidA, New: oidB},
		{Ref: "refs/notes/commits", Old: domain.ZeroOID, New: oidA},
		{Ref: "refs/tags/v1", Old: domain.ZeroOID, New: oidA},
		{Ref: "refs/heads/old", Old: oidA, New: domain.ZeroOID},
	}
	require.NoError(t, f.pushes.Check(ctx, root, n, id, updates, ports.PushObjects{}))
}

// A record that cannot be written refuses the push; a push of no branch or
// tag writes none.
func TestPushCheckRefusesWhenTheTipsCannotBeWritten(t *testing.T) {
	n := name(t, "proj")
	id := testRepoID(n.String())
	setup := func(t *testing.T) (*pushFixture, *mocks.CIRefTipStore) {
		t.Helper()
		f := newPushFixture(t)
		f.meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{ID: id, Name: n}, nil).Once()
		tips := mocks.NewCIRefTipStore(t)
		f.pushes.WithRefTips(tips)
		return f, tips
	}
	updates := []domain.RefUpdate{{Ref: "refs/heads/main", Old: oidA, New: oidB}, {Ref: "refs/heads/feat", Old: domain.ZeroOID, New: oidA}}
	t.Run("a failed write refuses the push", func(t *testing.T) {
		f, tips := setup(t)
		tips.EXPECT().WriteRefTips(mock.Anything, n, id, mock.Anything, mock.Anything).Return(domain.ErrConflict).Once()
		err := f.pushes.Check(t.Context(), domain.Root(), n, id, updates, ports.PushObjects{})
		require.ErrorIs(t, err, domain.ErrConflict)
		require.NotErrorIs(t, err, domain.ErrRejected, "a failure, not a policy refusal")
	})
	t.Run("a write too large is a refusal that asks to split the push", func(t *testing.T) {
		f, tips := setup(t)
		tips.EXPECT().WriteRefTips(mock.Anything, n, id, mock.Anything, mock.Anything).
			Return(fmt.Errorf("store 2 ref tips: %w", ports.ErrRefTipsTooLarge)).Once()
		err := f.pushes.Check(t.Context(), domain.Root(), n, id, updates, ports.PushObjects{})
		require.ErrorIs(t, err, domain.ErrRejected)
		require.ErrorContains(t, err, "push updates too many refs at once; split it")
	})
	t.Run("no branch or tag writes nothing", func(t *testing.T) {
		f, _ := setup(t)
		notes := []domain.RefUpdate{{Ref: "refs/notes/commits", Old: domain.ZeroOID, New: oidA}}
		require.NoError(t, f.pushes.Check(t.Context(), domain.Root(), n, id, notes, ports.PushObjects{}))
	})
}

// A push of several refs checked against a repository replaced since its
// metadata was read is refused, and leaves every record of the replacement as
// it was: none of its refs is recorded or removed.
func TestPushCheckOfAReplacedRepositoryLeavesEveryTip(t *testing.T) {
	ctx := t.Context()
	e := newSettings(t, 0)
	old, err := e.store.Get(ctx, e.repo)
	require.NoError(t, err)
	newID := replaceSettingsRepo(t, e, old)
	before := []domain.CIRefTip{
		{Repo: e.repo, RepoID: newID, Ref: "refs/heads/main", Sha: oidA, Actor: "root", Trusted: true},
		{Repo: e.repo, RepoID: newID, Ref: "refs/tags/v1", Sha: oidA, Actor: "root", Trusted: true},
	}
	require.NoError(t, e.store.CI().WriteRefTips(ctx, e.repo, newID, before, nil))
	f := newPushFixture(t)
	f.meta.EXPECT().GetByID(ctx, old.ID).Return(old, nil).Once() // read before the replacement
	f.pushes.WithRefTips(e.store.CI())
	updates := []domain.RefUpdate{
		{Ref: "refs/heads/feat", Old: domain.ZeroOID, New: oidB},
		{Ref: "refs/heads/main", Old: oidA, New: oidB},
		{Ref: "refs/tags/v1", Old: oidA, New: domain.ZeroOID},
	}
	require.ErrorIs(t, f.pushes.Check(ctx, domain.Root(), e.repo, old.ID, updates, ports.PushObjects{}), domain.ErrNotFound)
	for _, want := range before {
		got, err := e.store.CI().GetRefTip(ctx, newID, want.Ref)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	_, err = e.store.CI().GetRefTip(ctx, newID, "refs/heads/feat")
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// Check reads the repository by the ID Open authorized, never by name: a
// missing ID, or an ID no repository has any more, refuses the push as not
// found, before any record is written; the ID now under another name (a
// rename since Open) is still the repository pushed to.
func TestPushCheckReadsTheRepositoryByID(t *testing.T) {
	n := name(t, "proj")
	id := domain.RepoID("01JPROJID")
	updates := []domain.RefUpdate{{Ref: "refs/heads/main", Old: domain.ZeroOID, New: oidA}}
	t.Run("the repository of the ID", func(t *testing.T) {
		f := newPushFixture(t)
		f.meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{ID: id, Name: n}, nil).Once()
		tips := mocks.NewCIRefTipStore(t)
		tips.EXPECT().WriteRefTips(mock.Anything, n, id, mock.Anything, []string(nil)).Return(nil).Once()
		f.pushes.WithRefTips(tips)
		require.NoError(t, f.pushes.Check(t.Context(), domain.Root(), n, id, updates, ports.PushObjects{}))
	})
	t.Run("no ID", func(t *testing.T) {
		f := newPushFixture(t) // the metadata mock expects no call
		f.pushes.WithRefTips(mocks.NewCIRefTipStore(t))
		require.ErrorIs(t, f.pushes.Check(t.Context(), domain.Root(), n, "", updates, ports.PushObjects{}), domain.ErrNotFound)
	})
	t.Run("an ID no repository has", func(t *testing.T) {
		f := newPushFixture(t)
		f.meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{}, domain.ErrNotFound).Once()
		f.pushes.WithRefTips(mocks.NewCIRefTipStore(t))
		require.ErrorIs(t, f.pushes.Check(t.Context(), domain.Root(), n, id, updates, ports.PushObjects{}), domain.ErrNotFound)
	})
	t.Run("the ID under another name", func(t *testing.T) {
		f := newPushFixture(t)
		f.meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{ID: id, Name: name(t, "other")}, nil).Once()
		tips := mocks.NewCIRefTipStore(t)
		tips.EXPECT().WriteRefTips(mock.Anything, n, id, mock.Anything, []string(nil)).Return(nil).Once()
		f.pushes.WithRefTips(tips)
		require.NoError(t, f.pushes.Check(t.Context(), domain.Root(), n, id, updates, ports.PushObjects{}))
	})
	t.Run("a metadata failure is not a refusal", func(t *testing.T) {
		f := newPushFixture(t)
		boom := errors.New("kv down")
		f.meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{}, boom).Once()
		f.pushes.WithRefTips(mocks.NewCIRefTipStore(t))
		err := f.pushes.Check(t.Context(), domain.Root(), n, id, updates, ports.PushObjects{})
		require.ErrorIs(t, err, boom)
		require.NotErrorIs(t, err, domain.ErrRejected)
	})
}
