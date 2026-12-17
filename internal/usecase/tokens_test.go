// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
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

type tokenFixture struct {
	store    *mocks.TokenStore
	meta     *mocks.RepoMetaStore
	clock    *mocks.Clock
	sessions *mocks.SessionStore
	tokens   *usecase.Tokens
	auth     *usecase.Auth
}

var rootSecret = "root-secret-0123456789abcdef0123456789"

func newTokenFixture(t *testing.T) *tokenFixture {
	t.Helper()
	f := &tokenFixture{store: mocks.NewTokenStore(t), clock: mocks.NewClock(t), sessions: mocks.NewSessionStore(t)}
	f.clock.EXPECT().Now().Return(now).Maybe()
	f.meta = mocks.NewRepoMetaStore(t)
	f.tokens = usecase.NewTokens(f.store, f.clock, f.sessions, f.meta)
	f.auth = usecase.NewAuth(domain.HashTokenSecret(rootSecret), f.store, f.clock)
	return f
}

func (f *tokenFixture) expectRepo(t *testing.T, ctx context.Context, n domain.RepoName) {
	t.Helper()
	f.meta.EXPECT().Get(ctx, n).Return(domain.Repo{ID: testRepoID(n.String()), Name: n}, nil).Once()
}

func scopes(s ...domain.Scope) []domain.Scope { return s }

// idsOf returns the IDs the unit tests give the named repositories (testRepoID).
func idsOf(repos []domain.RepoName) []domain.RepoID {
	var ids []domain.RepoID
	for _, n := range repos {
		ids = append(ids, testRepoID(n.String()))
	}
	return ids
}

func names(t *testing.T, ss ...string) []domain.RepoName {
	t.Helper()
	var out []domain.RepoName
	for _, s := range ss {
		out = append(out, name(t, s))
	}
	return out
}

// Labels that only contain a reserved word are fine.
func TestTokensCreateAllowsLabelsNearReserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct{ name, label string }{
		{"digit suffix", "owner2"},
		{"prefixed with a word", "my owner"},
		{"plural", "roots"},
		{"split word", "ow ner"},
		{"hyphenated", "root-ci"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTokenFixture(t)
			f.store.EXPECT().Create(ctx, mock.Anything).Return(nil)
			_, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{Label: tt.label, Scopes: scopes(domain.ScopeRepoRead)})
			assert.NoError(t, err)
		})
	}
}

func TestTokensCreate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("root creates a token with a well-formed secret", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		var stored domain.Token
		f.store.EXPECT().Create(ctx, mock.Anything).Run(func(_ context.Context, tok domain.Token) { stored = tok }).Return(nil)

		for _, n := range names(t, "a", "b") {
			f.expectRepo(t, ctx, n)
		}
		exp := now.Add(48 * time.Hour)
		got, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{
			Label:     "ci",
			Scopes:    scopes(domain.ScopeRepoWrite, domain.ScopeRepoRead, domain.ScopeRepoRead),
			Repos:     names(t, "b", "a", "b"),
			ExpiresAt: exp,
		})
		require.NoError(t, err)

		assert.True(t, strings.HasPrefix(got.Secret, "ermite_"))
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(got.Secret, "ermite_"))
		require.NoError(t, err)
		assert.Len(t, raw, 32)

		assert.Equal(t, stored, got.Token)
		assert.Equal(t, domain.HashTokenSecret(got.Secret), got.Token.Hash)
		assert.Len(t, got.Token.ID, 16)
		assert.Equal(t, scopes(domain.ScopeRepoRead, domain.ScopeRepoWrite), got.Token.Scopes, "canonical order, deduplicated")
		assert.Equal(t, names(t, "a", "b"), got.Token.Repos, "sorted, deduplicated")
		assert.Equal(t, now, got.Token.CreatedAt)
		assert.True(t, exp.Equal(got.Token.ExpiresAt))
		assert.NotContains(t, got.Token.Label, got.Secret)
	})

	t.Run("an unknown repository is not found", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		missing := names(t, "missing")[0]
		f.meta.EXPECT().Get(ctx, missing).Return(domain.Repo{}, domain.ErrNotFound).Once()
		_, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), Repos: []domain.RepoName{missing}})
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})

	t.Run("a limited creator gets forbidden for an unknown repository, as for one outside its grant", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		missing := names(t, "missing")[0]
		f.meta.EXPECT().Get(ctx, missing).Return(domain.Repo{}, domain.ErrNotFound).Once()
		creator := domain.TokenPrincipal(domain.Token{
			ID: "creator", Scopes: scopes(domain.ScopeTokenAdmin, domain.ScopeRepoRead), RepoIDs: []domain.RepoID{testRepoID("a")}, ReposRestricted: true,
		})
		_, err := f.tokens.Create(ctx, creator, ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), Repos: []domain.RepoName{missing}})
		assert.ErrorIs(t, err, domain.ErrForbidden)
	})

	t.Run("a creator that cannot read a private repository gets not found, as for an unknown one", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		secret := names(t, "secret")[0]
		f.meta.EXPECT().Get(ctx, secret).Return(domain.Repo{ID: testRepoID("secret"), Name: secret, Visibility: domain.VisibilityPrivate}, nil).Once()
		creator := domain.TokenPrincipal(domain.Token{ID: "adm", Scopes: scopes(domain.ScopeTokenAdmin)})
		_, err := f.tokens.Create(ctx, creator, ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeTokenAdmin), Repos: []domain.RepoName{secret}})
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})

	t.Run("limits are stored as repository IDs", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.expectRepo(t, ctx, names(t, "a")[0])
		var stored domain.Token
		f.store.EXPECT().Create(ctx, mock.Anything).Run(func(_ context.Context, tok domain.Token) { stored = tok }).Return(nil)
		_, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), Repos: names(t, "a")})
		require.NoError(t, err)
		assert.Equal(t, []domain.RepoID{testRepoID("a")}, stored.RepoIDs)
		assert.True(t, stored.ReposRestricted)
	})

	t.Run("secrets are unique", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Create(ctx, mock.Anything).Return(nil)
		a, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{Label: "a", Scopes: scopes(domain.ScopeRepoRead)})
		require.NoError(t, err)
		b, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{Label: "a", Scopes: scopes(domain.ScopeRepoRead)})
		require.NoError(t, err)
		assert.NotEqual(t, a.Secret, b.Secret)
		assert.NotEqual(t, a.Token.ID, b.Token.ID)
	})

	t.Run("retries on a collision", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Create(ctx, mock.Anything).Return(domain.ErrAlreadyExists).Once()
		f.store.EXPECT().Create(ctx, mock.Anything).Return(nil).Once()
		_, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{Label: "a", Scopes: scopes(domain.ScopeRepoRead)})
		require.NoError(t, err)
	})

	t.Run("store failure", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		boom := errors.New("boom")
		f.store.EXPECT().Create(ctx, mock.Anything).Return(boom)
		_, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{Label: "a", Scopes: scopes(domain.ScopeRepoRead)})
		assert.ErrorIs(t, err, boom)
	})

	invalid := []struct {
		name   string
		params ports.CreateTokenParams
		want   error
	}{
		{"empty label", ports.CreateTokenParams{Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrInvalidToken},
		{"long label", ports.CreateTokenParams{Label: strings.Repeat("x", 101), Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrInvalidToken},
		{"bad utf8 label", ports.CreateTokenParams{Label: "\xff", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrInvalidToken},
		{"reserved owner", ports.CreateTokenParams{Label: "owner", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrInvalidToken},
		{"reserved root", ports.CreateTokenParams{Label: "root", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrInvalidToken},
		{"reserved, upper case", ports.CreateTokenParams{Label: "OWNER", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrInvalidToken},
		{"reserved, mixed case", ports.CreateTokenParams{Label: "Root", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrInvalidToken},
		{"reserved, padded", ports.CreateTokenParams{Label: " \towner \n", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrInvalidToken},
		{"no scopes", ports.CreateTokenParams{Label: "x"}, domain.ErrInvalidToken},
		{"unknown scope", ports.CreateTokenParams{Label: "x", Scopes: scopes("nope")}, domain.ErrInvalidScope},
		{"past expiry", ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), ExpiresAt: now}, domain.ErrInvalidToken},
		{"zero repo name", ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), Repos: []domain.RepoName{{}}}, domain.ErrInvalidToken},
	}
	for _, tt := range invalid {
		t.Run("invalid/"+tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTokenFixture(t)
			_, err := f.tokens.Create(ctx, domain.Root(), tt.params)
			assert.ErrorIs(t, err, tt.want)
		})
	}
}

func TestTokensCreateNoEscalation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	exp := now.Add(time.Hour)
	admin := func(repos []domain.RepoName, expires time.Time, extra ...domain.Scope) domain.Principal {
		return domain.TokenPrincipal(domain.Token{
			ID:        "creator",
			Scopes:    append(scopes(domain.ScopeTokenAdmin, domain.ScopeRepoRead, domain.ScopeRepoWrite), extra...),
			RepoIDs:   idsOf(repos),
			ExpiresAt: expires,
		})
	}

	adminOn := func(prefixes []string) domain.Principal {
		return domain.TokenPrincipal(domain.Token{
			ID:             "creator",
			Scopes:         scopes(domain.ScopeTokenAdmin, domain.ScopeRepoRead, domain.ScopeRepoWrite),
			BranchPrefixes: prefixes,
		})
	}

	tests := []struct {
		name      string
		principal domain.Principal
		params    ports.CreateTokenParams
		want      error // nil = allowed
	}{
		{"anonymous", domain.Anonymous(), ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrUnauthenticated},
		{"token without token:admin",
			domain.TokenPrincipal(domain.Token{Scopes: scopes(domain.ScopeRepoWrite)}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrForbidden},
		{"subset of scopes", admin(nil, time.Time{}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead)}, nil},
		{"same scopes incl. token:admin", admin(nil, time.Time{}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeTokenAdmin, domain.ScopeRepoWrite)}, nil},
		{"release:write covers release:draft", admin(nil, time.Time{}, domain.ScopeReleaseWrite),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead, domain.ScopeReleaseDraft)}, nil},
		{"release:draft does not cover release:write", admin(nil, time.Time{}, domain.ScopeReleaseDraft),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeReleaseWrite)}, domain.ErrForbidden},
		{"scope it lacks", admin(nil, time.Time{}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead, domain.ScopeRepoAdmin)}, domain.ErrForbidden},
		{"limited creator, same repos", admin(names(t, "a", "b"), time.Time{}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), Repos: names(t, "a")}, nil},
		{"limited creator, repo outside its list", admin(names(t, "a"), time.Time{}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), Repos: names(t, "a", "z")}, domain.ErrForbidden},
		{"limited creator, unlimited child", admin(names(t, "a"), time.Time{}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrForbidden},
		{"unlimited creator may limit", admin(nil, time.Time{}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), Repos: names(t, "z")}, nil},
		{"expiring creator, child never expires", admin(nil, exp),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrForbidden},
		{"expiring creator, child outlasts", admin(nil, exp),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), ExpiresAt: exp.Add(time.Second)}, domain.ErrForbidden},
		{"expiring creator, child within", admin(nil, exp),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), ExpiresAt: exp.Add(-time.Second)}, nil},
		{"expiring creator, child same expiry", admin(nil, exp),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), ExpiresAt: exp}, nil},
		{"root: everything", domain.Root(),
			ports.CreateTokenParams{Label: "x", Scopes: domain.AllScopes()}, nil},
		{"branch-limited creator, child within its prefix", adminOn([]string{"agent/claude/"}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claude/sub/"}}, nil},
		{"branch-limited creator, child with the same prefix", adminOn([]string{"agent/claude/"}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claude/"}}, nil},
		{"branch-limited creator, child with one of two prefixes", adminOn([]string{"a/", "b/"}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"b/x/", "a/"}}, nil},
		{"branch-limited creator, child without prefixes", adminOn([]string{"agent/claude/"}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead)}, domain.ErrForbidden},
		{"branch-limited creator, child with a wider prefix", adminOn([]string{"agent/claude/"}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/"}}, domain.ErrForbidden},
		{"branch-limited creator, child with a sibling prefix", adminOn([]string{"agent/claude/"}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claudex/"}}, domain.ErrForbidden},
		{"branch-limited creator, one prefix of two outside", adminOn([]string{"agent/claude/"}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claude/a/", "main/"}}, domain.ErrForbidden},
		{"unlimited creator may limit branches", admin(nil, time.Time{}),
			ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"z/"}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTokenFixture(t)
			for _, n := range tt.params.Repos {
				f.expectRepo(t, ctx, n)
			}
			if tt.want == nil {
				f.store.EXPECT().Create(ctx, mock.Anything).Return(nil)
			}
			got, err := f.tokens.Create(ctx, tt.principal, tt.params)
			if tt.want != nil {
				assert.ErrorIs(t, err, tt.want)
				assert.Empty(t, got.Secret)
				return
			}
			require.NoError(t, err)
			assert.NotEmpty(t, got.Secret)
		})
	}
}

func TestTokensListRevoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tokenAdmin := domain.TokenPrincipal(domain.Token{ID: "adm", Scopes: scopes(domain.ScopeTokenAdmin)})
	writer := domain.TokenPrincipal(domain.Token{Scopes: scopes(domain.ScopeRepoWrite)})

	t.Run("list for the admin token and root", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		want := []domain.Token{{ID: "a", Scopes: scopes(domain.ScopeTokenAdmin)}}
		f.store.EXPECT().List(ctx).Return(want, nil).Twice()
		for _, p := range []domain.Principal{domain.Root(), tokenAdmin} {
			got, err := f.tokens.List(ctx, p)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		}
		_, err := f.tokens.List(ctx, writer)
		assert.ErrorIs(t, err, domain.ErrForbidden)
		_, err = f.tokens.List(ctx, domain.Anonymous())
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	})

	t.Run("revoke", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Get(ctx, "a").Return(domain.Token{ID: "a", Scopes: scopes(domain.ScopeTokenAdmin)}, nil).Twice()
		f.store.EXPECT().Get(ctx, "zz").Return(domain.Token{}, domain.ErrNotFound).Once()
		f.store.EXPECT().Revoke(ctx, "a").Return(nil).Twice()
		require.NoError(t, f.tokens.Revoke(ctx, tokenAdmin, "a"))
		require.NoError(t, f.tokens.Revoke(ctx, domain.Root(), "a"))
		assert.ErrorIs(t, f.tokens.Revoke(ctx, domain.Root(), "zz"), domain.ErrNotFound)
		assert.ErrorIs(t, f.tokens.Revoke(ctx, writer, "a"), domain.ErrForbidden)
		assert.ErrorIs(t, f.tokens.Revoke(ctx, domain.Anonymous(), "a"), domain.ErrUnauthenticated)
	})
}

// GO-003b: revoking a token with owner rights signs every browser out (the
// session epoch is bumped); revoking any other token does not.
func TestTokensRevokeOwnerRightsEndsWebSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ownerTok := domain.Token{ID: "own", Scopes: domain.AllScopes()}

	for name, tc := range map[string]struct {
		tok    domain.Token
		by     domain.Principal
		bumped bool
	}{
		"every scope, by root":         {ownerTok, domain.Root(), true},
		"every scope, by an owner key": {ownerTok, domain.TokenPrincipal(domain.Token{ID: "adm", Scopes: domain.AllScopes()}), true},
		"one scope short":              {domain.Token{ID: "p", Scopes: domain.AllScopes()[1:]}, domain.Root(), false},
		"repo list":                    {domain.Token{ID: "l", Scopes: domain.AllScopes(), RepoIDs: idsOf(names(t, "a"))}, domain.Root(), false},
		"branch prefixes":              {domain.Token{ID: "b", Scopes: domain.AllScopes(), BranchPrefixes: []string{"agent/"}}, domain.Root(), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTokenFixture(t)
			f.store.EXPECT().Get(ctx, tc.tok.ID).Return(tc.tok, nil)
			f.store.EXPECT().Revoke(ctx, tc.tok.ID).Return(nil)
			if tc.bumped {
				f.sessions.EXPECT().BumpEpoch(ctx).Return(1, nil).Once()
			}
			require.NoError(t, f.tokens.Revoke(ctx, tc.by, tc.tok.ID))
		})
	}

	t.Run("a revoke that fails bumps nothing", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Get(ctx, "own").Return(ownerTok, nil)
		f.store.EXPECT().Revoke(ctx, "own").Return(errors.New("kv down"))
		assert.Error(t, f.tokens.Revoke(ctx, domain.Root(), "own"))
	})

	t.Run("a token out of reach is not revoked and bumps nothing", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		limited := domain.TokenPrincipal(domain.Token{ID: "adm", Scopes: scopes(domain.ScopeTokenAdmin)})
		f.store.EXPECT().Get(ctx, "own").Return(ownerTok, nil)
		assert.ErrorIs(t, f.tokens.Revoke(ctx, limited, "own"), domain.ErrNotFound)
	})

	t.Run("a failure to sign out is reported once the token is revoked", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Get(ctx, "own").Return(ownerTok, nil)
		f.store.EXPECT().Revoke(ctx, "own").Return(nil)
		f.sessions.EXPECT().BumpEpoch(ctx).Return(0, errors.New("kv down"))
		assert.ErrorContains(t, f.tokens.Revoke(ctx, domain.Root(), "own"), "signing out")
	})
}

// A token admin sees and revokes only the tokens it could have created: the
// no-escalation rule of Create, applied to scopes, repositories and expiry.
func TestTokensAdminReach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	exp := now.Add(48 * time.Hour)
	admin := func(repos []domain.RepoName, expires time.Time, extra ...domain.Scope) domain.Principal {
		return domain.TokenPrincipal(domain.Token{
			ID:        "caller",
			Scopes:    append(scopes(domain.ScopeTokenAdmin, domain.ScopeRepoRead, domain.ScopeRepoWrite), extra...),
			RepoIDs:   idsOf(repos),
			ExpiresAt: expires,
		})
	}
	tok := func(id string, sc []domain.Scope, repos []domain.RepoName, expires time.Time) domain.Token {
		return domain.Token{ID: id, Scopes: sc, Repos: repos, RepoIDs: idsOf(repos), ReposRestricted: len(repos) > 0, ExpiresAt: expires}
	}
	rw := scopes(domain.ScopeRepoRead, domain.ScopeRepoWrite)
	ab, a := names(t, "a", "b"), names(t, "a")

	tests := []struct {
		name   string
		caller domain.Principal
		target domain.Token
		within bool
	}{
		{"fewer scopes", admin(nil, time.Time{}), tok("t", scopes(domain.ScopeRepoRead), nil, time.Time{}), true},
		{"the same rights", admin(ab, exp), tok("t", rw, ab, exp), true},
		{"a scope the caller lacks", admin(nil, time.Time{}), tok("t", scopes(domain.ScopeRepoRead, domain.ScopeRepoAdmin), nil, time.Time{}), false},
		{"root-only reach: a token:admin caller cannot reach a mr:merge token", admin(nil, time.Time{}), tok("t", scopes(domain.ScopeMRMerge), nil, time.Time{}), false},
		{"unlimited token, limited caller", admin(a, time.Time{}), tok("t", rw, nil, time.Time{}), false},
		{"repo outside the caller's list", admin(a, time.Time{}), tok("t", rw, ab, time.Time{}), false},
		{"repo inside the caller's list", admin(ab, time.Time{}), tok("t", rw, a, time.Time{}), true},
		{"limited token, unlimited caller", admin(nil, time.Time{}), tok("t", rw, ab, time.Time{}), true},
		{"never expires, caller expires", admin(nil, exp), tok("t", rw, nil, time.Time{}), false},
		{"expires later than the caller", admin(nil, exp), tok("t", rw, nil, exp.Add(time.Hour)), false},
		{"expires sooner than the caller", admin(nil, exp), tok("t", rw, nil, exp.Add(-time.Hour)), true},
		{"expiring token, caller never expires", admin(nil, time.Time{}), tok("t", rw, nil, exp), true},
	}
	for _, tt := range tests {
		t.Run("list: "+tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTokenFixture(t)
			other := tok("other", scopes(domain.ScopeRepoRead), nil, time.Time{})
			f.store.EXPECT().List(ctx).Return([]domain.Token{tt.target, other}, nil)
			got, err := f.tokens.List(ctx, tt.caller)
			require.NoError(t, err)
			if !tt.within {
				// Only the token that is within reach of every caller shows.
				assert.NotContains(t, got, tt.target)
				return
			}
			assert.Contains(t, got, tt.target)
		})
		t.Run("revoke: "+tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTokenFixture(t)
			f.store.EXPECT().Get(ctx, "t").Return(tt.target, nil)
			if tt.within {
				f.store.EXPECT().Revoke(ctx, "t").Return(nil)
				require.NoError(t, f.tokens.Revoke(ctx, tt.caller, "t"))
				return
			}
			// Not leaked: the same answer as for a token that does not exist, and nothing is deleted.
			assert.ErrorIs(t, f.tokens.Revoke(ctx, tt.caller, "t"), domain.ErrNotFound)
		})
	}

	t.Run("root lists and revokes everything", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		all := []domain.Token{tok("x", domain.AllScopes(), nil, time.Time{}), tok("y", scopes(domain.ScopeMRMerge), a, exp)}
		f.store.EXPECT().List(ctx).Return(all, nil)
		got, err := f.tokens.List(ctx, domain.Root())
		require.NoError(t, err)
		assert.Equal(t, all, got)
		f.store.EXPECT().Get(ctx, "x").Return(all[0], nil)
		f.store.EXPECT().Revoke(ctx, "x").Return(nil)     // root has no limits
		f.sessions.EXPECT().BumpEpoch(ctx).Return(1, nil) // "x" has owner rights
		require.NoError(t, f.tokens.Revoke(ctx, domain.Root(), "x"))
	})

	t.Run("an unknown id is not found for everyone", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Get(ctx, "nope").Return(domain.Token{}, domain.ErrNotFound)
		assert.ErrorIs(t, f.tokens.Revoke(ctx, admin(nil, time.Time{}), "nope"), domain.ErrNotFound)
	})

	t.Run("a store failure on the lookup is returned", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		boom := errors.New("boom")
		f.store.EXPECT().Get(ctx, "t").Return(domain.Token{}, boom)
		assert.ErrorIs(t, f.tokens.Revoke(ctx, admin(nil, time.Time{}), "t"), boom)
	})
}

func TestAuthRevalidate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := domain.TokenPrincipal(domain.Token{ID: "t1", Scopes: scopes(domain.ScopeRepoWrite)})

	t.Run("root is always valid", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		require.NoError(t, f.auth.Revalidate(ctx, domain.Root()))
	})
	t.Run("anonymous is not", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		assert.ErrorIs(t, f.auth.Revalidate(ctx, domain.Anonymous()), domain.ErrUnauthenticated)
	})
	t.Run("a stored token that exists", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Get(ctx, "t1").Return(domain.Token{ID: "t1", ExpiresAt: now.Add(time.Hour)}, nil)
		require.NoError(t, f.auth.Revalidate(ctx, p))
	})
	t.Run("revoked", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Get(ctx, "t1").Return(domain.Token{}, domain.ErrNotFound)
		assert.ErrorIs(t, f.auth.Revalidate(ctx, p), domain.ErrUnauthenticated)
	})
	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Get(ctx, "t1").Return(domain.Token{ID: "t1", ExpiresAt: now}, nil)
		assert.ErrorIs(t, f.auth.Revalidate(ctx, p), domain.ErrUnauthenticated)
	})
	t.Run("a store failure is an error, not a pass", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		boom := errors.New("boom")
		f.store.EXPECT().Get(ctx, "t1").Return(domain.Token{}, boom)
		err := f.auth.Revalidate(ctx, p)
		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrUnauthenticated)
	})
}

func TestAuthenticate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	secret := "ermite_stored-secret"
	hash := domain.HashTokenSecret(secret)
	tok := domain.Token{
		ID: "t1", Hash: hash, Scopes: scopes(domain.ScopeRepoWrite), RepoIDs: []domain.RepoID{testRepoID("a")},
		ExpiresAt: now.Add(time.Hour),
	}

	t.Run("root", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		p, err := f.auth.Authenticate(ctx, rootSecret)
		require.NoError(t, err)
		assert.True(t, p.IsRoot())
	})

	t.Run("empty and unknown secrets", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		_, err := f.auth.Authenticate(ctx, "")
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
		f.store.EXPECT().FindByHash(ctx, domain.HashTokenSecret("nope")).Return(domain.Token{}, domain.ErrNotFound)
		_, err = f.auth.Authenticate(ctx, "nope")
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	})

	t.Run("stored token first use touches", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().FindByHash(ctx, hash).Return(tok, nil)
		f.store.EXPECT().Touch(ctx, "t1", now).Return(nil)
		p, err := f.auth.Authenticate(ctx, secret)
		require.NoError(t, err)
		assert.Equal(t, "t1", p.TokenID())
		assert.True(t, p.Allows(domain.ScopeRepoWrite, name(t, "a"), testRepoID("a")))
		assert.False(t, p.Allows(domain.ScopeRepoWrite, name(t, "b"), testRepoID("b")))
	})

	t.Run("touch at most once a minute", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		recent := tok
		recent.LastUsedAt = now.Add(-30 * time.Second)
		f.store.EXPECT().FindByHash(ctx, hash).Return(recent, nil)
		_, err := f.auth.Authenticate(ctx, secret) // no Touch expected
		require.NoError(t, err)

		f2 := newTokenFixture(t)
		old := tok
		old.LastUsedAt = now.Add(-time.Minute)
		f2.store.EXPECT().FindByHash(ctx, hash).Return(old, nil)
		f2.store.EXPECT().Touch(ctx, "t1", now).Return(nil)
		_, err = f2.auth.Authenticate(ctx, secret)
		require.NoError(t, err)
	})

	t.Run("touch failure does not fail authentication", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().FindByHash(ctx, hash).Return(tok, nil)
		f.store.EXPECT().Touch(ctx, "t1", now).Return(errors.New("disk"))
		_, err := f.auth.Authenticate(ctx, secret)
		require.NoError(t, err)
	})

	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		exp := tok
		exp.ExpiresAt = now
		f.store.EXPECT().FindByHash(ctx, hash).Return(exp, nil)
		_, err := f.auth.Authenticate(ctx, secret)
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	})

	t.Run("store error is not an authentication failure", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		boom := errors.New("boom")
		f.store.EXPECT().FindByHash(ctx, hash).Return(domain.Token{}, boom)
		_, err := f.auth.Authenticate(ctx, secret)
		assert.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrUnauthenticated)
	})
}

func TestTokensCreateBranchPrefixes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("stored in canonical form: duplicates dropped, order kept", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Create(ctx, mock.MatchedBy(func(tok domain.Token) bool {
			return assert.ObjectsAreEqual([]string{"b/", "a/c/"}, tok.BranchPrefixes)
		})).Return(nil)
		got, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{
			Label: "x", Scopes: scopes(domain.ScopeRepoWrite), BranchPrefixes: []string{"b/", "a/c/", "b/"},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"b/", "a/c/"}, got.Token.BranchPrefixes)
	})

	t.Run("no prefixes stays unlimited", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		f.store.EXPECT().Create(ctx, mock.Anything).Return(nil)
		got, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{Label: "x", Scopes: scopes(domain.ScopeRepoWrite)})
		require.NoError(t, err)
		assert.Empty(t, got.Token.BranchPrefixes)
	})

	t.Run("invalid prefixes are refused with ErrInvalidToken", func(t *testing.T) {
		t.Parallel()
		nine := []string{"a/", "b/", "c/", "d/", "e/", "f/", "g/", "h/", "i/"}
		for _, bad := range [][]string{{"agent"}, {"/"}, {""}, {"a b/"}, {"../"}, {"refs/heads/a/"}, {strings.Repeat("a", 100) + "/"}, {"a/", "bad"}, nine} {
			f := newTokenFixture(t) // the store expects no Create
			_, err := f.tokens.Create(ctx, domain.Root(), ports.CreateTokenParams{
				Label: "x", Scopes: scopes(domain.ScopeRepoWrite), BranchPrefixes: bad,
			})
			assert.ErrorIs(t, err, domain.ErrInvalidToken, "%q", bad)
		}
	})

	t.Run("a corrupt empty creator prefix does not cover every child prefix", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t) // the store expects no Create
		corrupt := domain.TokenPrincipal(domain.Token{
			ID: "c", Scopes: scopes(domain.ScopeTokenAdmin, domain.ScopeRepoWrite), BranchPrefixes: []string{""},
		})
		_, err := f.tokens.Create(ctx, corrupt, ports.CreateTokenParams{
			Label: "x", Scopes: scopes(domain.ScopeRepoWrite), BranchPrefixes: []string{"main/"},
		})
		assert.ErrorIs(t, err, domain.ErrForbidden)
	})

	t.Run("revoking is bounded by the prefixes of a limited token", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		creator := domain.TokenPrincipal(domain.Token{
			ID: "c", Scopes: scopes(domain.ScopeTokenAdmin, domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claude/"},
		})
		inside := domain.Token{ID: "in", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claude/x/"}}
		wide := domain.Token{ID: "wide", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/"}}
		sibling := domain.Token{ID: "sib", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claudex/"}}
		free := domain.Token{ID: "free", Scopes: scopes(domain.ScopeRepoRead)}

		f := newTokenFixture(t)
		for _, tok := range []domain.Token{wide, sibling, free} {
			f.store.EXPECT().Get(ctx, tok.ID).Return(tok, nil).Once()
		}
		// Out of reach: not found, like an unknown id, and nothing is revoked.
		for _, id := range []string{"wide", "sib", "free"} {
			assert.ErrorIs(t, f.tokens.Revoke(ctx, creator, id), domain.ErrNotFound, id)
		}
		// Within its prefixes it revokes, and no web session is signed out.
		f.store.EXPECT().Get(ctx, "in").Return(inside, nil).Once()
		f.store.EXPECT().Revoke(ctx, "in").Return(nil).Once()
		require.NoError(t, f.tokens.Revoke(ctx, creator, "in"))
	})

	t.Run("listing hides tokens a limited creator could not have made", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		mine := domain.Token{ID: "mine", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claude/x/"}}
		wide := domain.Token{ID: "wide", Scopes: scopes(domain.ScopeRepoRead), BranchPrefixes: []string{"agent/"}}
		free := domain.Token{ID: "free", Scopes: scopes(domain.ScopeRepoRead)}
		f.store.EXPECT().List(ctx).Return([]domain.Token{mine, wide, free}, nil)
		p := domain.TokenPrincipal(domain.Token{
			ID: "c", Scopes: scopes(domain.ScopeTokenAdmin, domain.ScopeRepoRead), BranchPrefixes: []string{"agent/claude/"},
		})
		got, err := f.tokens.List(ctx, p)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "mine", got[0].ID)
	})
}

// The job repository tokens of CI: Authenticate resolves them to a principal
// shaped like a stored token, and only while they exist and have not expired.
func TestAuthRepoTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	secret := domain.RepoTokenPrefix + strings.Repeat("a", domain.CITokenRandomLen)
	h := domain.HashTokenSecret(secret)
	repo := name(t, "proj")
	tok := domain.CIRepoToken{ID: "id1", Hash: h, Repo: repo, RepoID: "rid", ExpiresAt: now.Add(time.Minute)}

	t.Run("a live token reads its repository", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		rt := mocks.NewCIRepoTokenStore(t)
		rt.EXPECT().FindRepoTokenByHash(ctx, h).Return(tok, nil)
		f.auth.WithRepoTokens(rt)
		p, err := f.auth.Authenticate(ctx, secret)
		require.NoError(t, err)
		assert.True(t, p.Allows(domain.ScopeRepoRead, repo, "rid"))
		assert.False(t, p.Allows(domain.ScopeRepoWrite, repo, "rid"))
		assert.False(t, p.Allows(domain.ScopeTokenAdmin, repo, "rid"))
	})
	t.Run("the stored tokens are never asked", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t) // its TokenStore mock fails on any call
		rt := mocks.NewCIRepoTokenStore(t)
		rt.EXPECT().FindRepoTokenByHash(ctx, h).Return(domain.CIRepoToken{}, domain.ErrNotFound)
		f.auth.WithRepoTokens(rt)
		_, err := f.auth.Authenticate(ctx, secret)
		assert.ErrorIs(t, err, domain.ErrUnauthenticated, "a revoked or unknown token")
	})
	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		rt := mocks.NewCIRepoTokenStore(t)
		old := tok
		old.ExpiresAt = now
		rt.EXPECT().FindRepoTokenByHash(ctx, h).Return(old, nil)
		f.auth.WithRepoTokens(rt)
		_, err := f.auth.Authenticate(ctx, secret)
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	})
	t.Run("a store failure is not unauthenticated", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		rt := mocks.NewCIRepoTokenStore(t)
		boom := errors.New("disk")
		rt.EXPECT().FindRepoTokenByHash(ctx, h).Return(domain.CIRepoToken{}, boom)
		f.auth.WithRepoTokens(rt)
		_, err := f.auth.Authenticate(ctx, secret)
		assert.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrUnauthenticated)
	})
	t.Run("without CI wired the shape is refused", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		_, err := f.auth.Authenticate(ctx, secret)
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	})
	t.Run("revalidate follows the token, not the stored tokens", func(t *testing.T) {
		t.Parallel()
		f := newTokenFixture(t)
		rt := mocks.NewCIRepoTokenStore(t)
		rt.EXPECT().GetRepoToken(ctx, "id1").Return(tok, nil).Once()
		rt.EXPECT().GetRepoToken(ctx, "id1").Return(domain.CIRepoToken{}, domain.ErrNotFound).Once()
		f.auth.WithRepoTokens(rt)
		p := domain.RepoTokenPrincipal(tok)
		assert.NoError(t, f.auth.Revalidate(ctx, p))
		assert.ErrorIs(t, f.auth.Revalidate(ctx, p), domain.ErrUnauthenticated, "revoked since")
	})
}
