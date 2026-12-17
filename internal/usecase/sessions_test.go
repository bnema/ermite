// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

type sessionFixture struct {
	store    *mocks.SessionStore
	tokens   *mocks.TokenStore
	clock    *mocks.Clock
	at       atomic.Pointer[time.Time] // what the clock reads; the test moves it
	sessions *usecase.Sessions
	key      []byte
}

// advance moves the clock forward by d.
func (f *sessionFixture) advance(d time.Duration) {
	next := f.at.Load().Add(d)
	f.at.Store(&next)
}

func newSessionFixture(t *testing.T) *sessionFixture {
	t.Helper()
	f := &sessionFixture{
		store:  mocks.NewSessionStore(t),
		tokens: mocks.NewTokenStore(t),
		clock:  mocks.NewClock(t),
		key:    []byte("0123456789abcdef0123456789abcdef"),
	}
	start := time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)
	f.at.Store(&start)
	f.clock.EXPECT().Now().RunAndReturn(func() time.Time { return *f.at.Load() }).Maybe()

	var epoch atomic.Uint64
	f.store.EXPECT().Key(mock.Anything).Return(f.key, nil).Maybe()
	f.store.EXPECT().Epoch(mock.Anything).RunAndReturn(func(context.Context) (uint64, error) { return epoch.Load(), nil }).Maybe()
	f.store.EXPECT().BumpEpoch(mock.Anything).RunAndReturn(func(context.Context) (uint64, error) { return epoch.Add(1), nil }).Maybe()
	// Every stored token exists, unless a test says otherwise first.
	f.tokens.EXPECT().Get(mock.Anything, mock.Anything).Return(domain.Token{}, nil).Maybe()

	s, err := usecase.NewSessions(context.Background(), f.store, f.tokens, f.clock, "https://forge.example")
	require.NoError(t, err)
	f.sessions = s
	return f
}

func (f *sessionFixture) nonce(t *testing.T) string {
	t.Helper()
	link, err := f.sessions.CreateLoginLink(context.Background(), domain.Root())
	require.NoError(t, err)
	n, ok := strings.CutPrefix(link.URL, "https://forge.example/-/login/")
	require.True(t, ok, link.URL)
	return n
}

func allScopeToken(repos ...domain.RepoName) domain.Principal {
	return domain.TokenPrincipal(domain.Token{ID: "t", Scopes: domain.AllScopes(), Repos: repos})
}

// Only the owner creates a link: root, or a token with every scope and no
// repository list.
func TestLoginLinkIsOwnerOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	partial := domain.TokenPrincipal(domain.Token{ID: "p", Scopes: domain.AllScopes()[:8]})
	limited := allScopeToken(mustRepo(t, "a"))

	for name, tc := range map[string]struct {
		p   domain.Principal
		err error
	}{
		"root":            {domain.Root(), nil},
		"owner session":   {domain.Owner(), nil},
		"every scope":     {allScopeToken(), nil},
		"one scope short": {partial, domain.ErrForbidden},
		"repo list":       {limited, domain.ErrForbidden},
		"anonymous":       {domain.Anonymous(), domain.ErrUnauthenticated},
	} {
		_, err := f.sessions.CreateLoginLink(ctx, tc.p)
		if tc.err == nil {
			assert.NoError(t, err, name)
		} else {
			assert.ErrorIs(t, err, tc.err, name)
		}
		err = f.sessions.SignOutEverywhere(ctx, tc.p)
		if tc.err == nil {
			assert.NoError(t, err, name)
		} else {
			assert.ErrorIs(t, err, tc.err, name)
		}
	}
}

func mustRepo(t *testing.T, s string) domain.RepoName {
	t.Helper()
	n, err := domain.ParseRepoName(s)
	require.NoError(t, err)
	return n
}

// AC1: checking a link does not use it; logging in uses it once; an expired or
// replayed link fails.
func TestLoginLinkLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)

	link, err := f.sessions.CreateLoginLink(ctx, domain.Root())
	require.NoError(t, err)
	assert.Equal(t, f.clock.Now().Add(usecase.LoginLinkTTL), link.ExpiresAt)
	nonce := strings.TrimPrefix(link.URL, "https://forge.example/-/login/")
	assert.Len(t, nonce, 43, "256 bits")

	for range 3 {
		assert.True(t, f.sessions.LoginLinkValid(nonce), "looking never consumes")
	}
	token, exp, err := f.sessions.Login(ctx, nonce)
	require.NoError(t, err)
	assert.NotEmpty(t, token)
	assert.Equal(t, f.clock.Now().Add(usecase.SessionIdleTTL), exp)
	assert.False(t, f.sessions.LoginLinkValid(nonce))
	_, _, err = f.sessions.Login(ctx, nonce)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated, "replay")

	// Expired.
	nonce = f.nonce(t)
	f.advance(usecase.LoginLinkTTL)
	assert.False(t, f.sessions.LoginLinkValid(nonce))
	_, _, err = f.sessions.Login(ctx, nonce)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated, "expired")

	// Unknown.
	_, _, err = f.sessions.Login(ctx, strings.Repeat("a", 43))
	assert.ErrorIs(t, err, domain.ErrUnauthenticated)

	// Two links are independent.
	a, b := f.nonce(t), f.nonce(t)
	assert.NotEqual(t, a, b)
	_, _, err = f.sessions.Login(ctx, a)
	require.NoError(t, err)
	assert.True(t, f.sessions.LoginLinkValid(b))
}

// GO-003a: the session of a link made with a token never outlives that token;
// root and a token that never expires leave its deadline at SessionMaxTTL. The
// first token expires after SessionIdleTTL, or at the deadline when sooner.
func TestSessionIsCappedByTheTokenThatMadeTheLink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	tokenExpiring := func(in time.Duration) domain.Principal {
		return domain.TokenPrincipal(domain.Token{ID: "t", Scopes: domain.AllScopes(), ExpiresAt: f.clock.Now().Add(in)})
	}
	login := func(p domain.Principal) (string, time.Time, error) {
		link, err := f.sessions.CreateLoginLink(ctx, p)
		require.NoError(t, err)
		return f.sessions.Login(ctx, strings.TrimPrefix(link.URL, "https://forge.example/-/login/"))
	}
	start := f.clock.Now()

	idle, maxAt := start.Add(usecase.SessionIdleTTL), start.Add(usecase.SessionMaxTTL)
	for name, tc := range map[string]struct {
		p        domain.Principal
		want     time.Time
		deadline time.Time
	}{
		"root":                {domain.Root(), idle, maxAt},
		"owner session":       {domain.Owner(), idle, maxAt},
		"never expires":       {allScopeToken(), idle, maxAt},
		"expires sooner":      {tokenExpiring(2 * time.Hour), start.Add(2 * time.Hour), start.Add(2 * time.Hour)},
		"expires in 10 days":  {tokenExpiring(240 * time.Hour), idle, start.Add(240 * time.Hour)},
		"expires later":       {tokenExpiring(90 * 24 * time.Hour), idle, maxAt},
		"expires exactly max": {tokenExpiring(usecase.SessionMaxTTL), idle, maxAt},
	} {
		tok, exp, err := login(tc.p)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, exp, name)
		_, err = f.sessions.Verify(ctx, tok)
		assert.NoError(t, err, name)
		// The session token itself carries its expiry and the deadline.
		var c claims
		_, _, err = jwt.NewParser().ParseUnverified(tok, &c)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, c.ExpiresAt.UTC(), name)
		assert.Equal(t, tc.deadline, c.Deadline.UTC(), name)
	}

	// It stops working when the token would have.
	tok, _, err := login(tokenExpiring(2 * time.Hour))
	require.NoError(t, err)
	f.advance(2*time.Hour - time.Second)
	_, err = f.sessions.Verify(ctx, tok)
	assert.NoError(t, err)
	f.advance(time.Second)
	_, err = f.sessions.Verify(ctx, tok)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated, "the token expired, so did the session")

	// A token that expires before the link is used opens nothing.
	link, err := f.sessions.CreateLoginLink(ctx, tokenExpiring(30*time.Second))
	require.NoError(t, err)
	f.advance(31 * time.Second)
	_, _, err = f.sessions.Login(ctx, strings.TrimPrefix(link.URL, "https://forge.example/-/login/"))
	assert.ErrorIs(t, err, domain.ErrUnauthenticated)
}

// A single use also holds under concurrent confirmations.
func TestLoginLinkConsumedOnceConcurrently(t *testing.T) {
	t.Parallel()
	f := newSessionFixture(t)
	nonce := f.nonce(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := f.sessions.Login(context.Background(), nonce); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, won)
}

func TestLoginLinksAreBounded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	for range usecase.MaxPendingLoginLinks {
		f.nonce(t)
	}
	_, err := f.sessions.CreateLoginLink(ctx, domain.Root())
	assert.ErrorIs(t, err, domain.ErrResourceExhausted)

	f.advance(usecase.LoginLinkTTL)
	_, err = f.sessions.CreateLoginLink(ctx, domain.Root())
	assert.NoError(t, err, "expired links make room")
}

func sign(t *testing.T, m jwt.SigningMethod, key any, claims jwt.Claims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(m, claims).SignedString(key)
	require.NoError(t, err)
	return s
}

type claims struct {
	Epoch    *uint64          `json:"epoch"`
	Deadline *jwt.NumericDate `json:"deadline,omitempty"`
	jwt.RegisteredClaims
}

// AC1: a valid session is the owner; none, alg none, another algorithm, another
// key, an old epoch, expiry, a missing claim and garbage are rejected.
func TestSessionTokenVerification(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	now := f.clock.Now()
	zero, one := uint64(0), uint64(1)
	reg := func(sub string, iat, exp time.Time) jwt.RegisteredClaims {
		return jwt.RegisteredClaims{Subject: sub, IssuedAt: jwt.NewNumericDate(iat), ExpiresAt: jwt.NewNumericDate(exp)}
	}
	good := reg("owner", now, now.Add(time.Hour))
	dl := jwt.NewNumericDate(now.Add(usecase.SessionMaxTTL))

	token, _, err := f.sessions.Login(ctx, f.nonce(t))
	require.NoError(t, err)
	p, err := f.sessions.Verify(ctx, token)
	require.NoError(t, err)
	assert.True(t, p.IsOwner())
	assert.Equal(t, "owner", p.Label())

	cases := map[string]string{
		"alg none":       sign(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, claims{&zero, dl, good}),
		"hs384":          sign(t, jwt.SigningMethodHS384, f.key, claims{&zero, dl, good}),
		"hs512":          sign(t, jwt.SigningMethodHS512, f.key, claims{&zero, dl, good}),
		"wrong key":      sign(t, jwt.SigningMethodHS256, []byte("another key of 32 bytes.........."), claims{&zero, dl, good}),
		"old epoch":      sign(t, jwt.SigningMethodHS256, f.key, claims{&one, dl, good}),
		"no epoch":       sign(t, jwt.SigningMethodHS256, f.key, claims{nil, dl, good}),
		"no deadline":    sign(t, jwt.SigningMethodHS256, f.key, claims{&zero, nil, good}),
		"no iat":         sign(t, jwt.SigningMethodHS256, f.key, claims{&zero, dl, jwt.RegisteredClaims{Subject: "owner", ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour))}}),
		"expired":        sign(t, jwt.SigningMethodHS256, f.key, claims{&zero, dl, reg("owner", now.Add(-2*time.Hour), now.Add(-time.Hour))}),
		"no expiry":      sign(t, jwt.SigningMethodHS256, f.key, claims{&zero, dl, jwt.RegisteredClaims{Subject: "owner", IssuedAt: jwt.NewNumericDate(now)}}),
		"future iat":     sign(t, jwt.SigningMethodHS256, f.key, claims{&zero, dl, reg("owner", now.Add(time.Hour), now.Add(2*time.Hour))}),
		"other subject":  sign(t, jwt.SigningMethodHS256, f.key, claims{&zero, dl, reg("someone", now, now.Add(time.Hour))}),
		"empty":          "",
		"garbage":        "not.a.jwt",
		"truncated":      token[:len(token)-3],
		"signature swap": token[:strings.LastIndex(token, ".")] + ".AAAA",
		"payload only":   strings.Split(token, ".")[1],
		"three empty":    "..",
	}
	for name, tok := range cases {
		_, err := f.sessions.Verify(ctx, tok)
		assert.ErrorIs(t, err, domain.ErrUnauthenticated, name)
	}
	// The control: the same claims signed right are accepted.
	_, err = f.sessions.Verify(ctx, sign(t, jwt.SigningMethodHS256, f.key, claims{&zero, dl, good}))
	assert.NoError(t, err)

	// Expiry after the session lifetime; and the epoch ends every session.
	f.advance(usecase.SessionIdleTTL)
	_, err = f.sessions.Verify(ctx, token)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated, "expired after 7 days without a visit")
}

// renewedClaims reads the claims of a session token without checking it.
func renewedClaims(t *testing.T, tok string) claims {
	t.Helper()
	var c claims
	_, _, err := jwt.NewParser().ParseUnverified(tok, &c)
	require.NoError(t, err)
	return c
}

// A visit renews a session to SessionIdleTTL from now once its token is
// SessionRenewAfter old, never past the deadline set at sign-in; the session
// ends at that deadline whatever the visits.
func TestSessionRefreshSlides(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	start := f.clock.Now()
	token, _, err := f.sessions.Login(ctx, f.nonce(t))
	require.NoError(t, err)

	// Too young: valid, not renewed.
	f.advance(usecase.SessionRenewAfter - time.Second)
	p, renewed, err := f.sessions.Refresh(ctx, token)
	require.NoError(t, err)
	assert.True(t, p.IsOwner())
	assert.Nil(t, renewed)

	// Old enough: renewed to now + idle, same deadline.
	f.advance(time.Second)
	_, renewed, err = f.sessions.Refresh(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, renewed)
	assert.Equal(t, f.clock.Now().Add(usecase.SessionIdleTTL), renewed.ExpiresAt)
	c := renewedClaims(t, renewed.Token)
	assert.Equal(t, start.Add(usecase.SessionMaxTTL), c.Deadline.UTC())
	assert.Equal(t, uint64(0), *c.Epoch)

	// A visit every 6 days keeps it alive until the deadline, and no further.
	token = renewed.Token
	for f.clock.Now().Add(6 * 24 * time.Hour).Before(start.Add(usecase.SessionMaxTTL)) {
		f.advance(6 * 24 * time.Hour)
		_, renewed, err = f.sessions.Refresh(ctx, token)
		require.NoError(t, err, "alive at %s", f.clock.Now())
		require.NotNil(t, renewed)
		assert.False(t, renewed.ExpiresAt.After(start.Add(usecase.SessionMaxTTL)), "never past the deadline")
		token = renewed.Token
	}
	// The last token expires at the deadline: no renewal past it.
	assert.Equal(t, start.Add(usecase.SessionMaxTTL), renewed.ExpiresAt)
	f.advance(2 * time.Hour)
	_, renewed, err = f.sessions.Refresh(ctx, token)
	require.NoError(t, err)
	assert.Nil(t, renewed, "expiry already at the deadline")
	f.advance(start.Add(usecase.SessionMaxTTL).Sub(f.clock.Now()))
	_, _, err = f.sessions.Refresh(ctx, token)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated, "over at the deadline")
}

// Without a visit for SessionIdleTTL the session ends, even before its deadline.
func TestSessionRefreshIdleExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	token, _, err := f.sessions.Login(ctx, f.nonce(t))
	require.NoError(t, err)
	f.advance(usecase.SessionIdleTTL)
	_, renewed, err := f.sessions.Refresh(ctx, token)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	assert.Nil(t, renewed)
}

// The session of a link made with an expiring token is never renewed past it.
func TestSessionRefreshKeepsTheTokenCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	capAt := f.clock.Now().Add(10 * 24 * time.Hour)
	link, err := f.sessions.CreateLoginLink(ctx, domain.TokenPrincipal(domain.Token{ID: "t", Scopes: domain.AllScopes(), ExpiresAt: capAt}))
	require.NoError(t, err)
	token, _, err := f.sessions.Login(ctx, strings.TrimPrefix(link.URL, "https://forge.example/-/login/"))
	require.NoError(t, err)
	f.advance(5 * 24 * time.Hour)
	_, renewed, err := f.sessions.Refresh(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, renewed)
	assert.Equal(t, capAt, renewed.ExpiresAt)
}

// A renewal keeps the epoch of the token it replaces: a sign-out everywhere
// ends the renewed session too.
func TestSessionRefreshKeepsTheEpoch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	token, _, err := f.sessions.Login(ctx, f.nonce(t))
	require.NoError(t, err)
	f.advance(2 * time.Hour)
	_, renewed, err := f.sessions.Refresh(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, renewed)
	require.NoError(t, f.sessions.SignOutEverywhere(ctx, domain.Root()))
	for _, tok := range []string{token, renewed.Token} {
		_, _, err = f.sessions.Refresh(ctx, tok)
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	}
}

// A sign-out everywhere that lands between the check of a token and the
// signing of its renewal still ends the renewed session: the renewal is signed
// with the epoch of the token it replaces, never one read again.
func TestSessionRefreshRacingASignOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	key := []byte("0123456789abcdef0123456789abcdef")
	at := time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().RunAndReturn(func() time.Time { return at }).Maybe()
	store := mocks.NewSessionStore(t)
	store.EXPECT().Key(mock.Anything).Return(key, nil)
	// The link, the login and the check in Refresh read epoch 5; every later
	// read answers 6, as if a sign-out everywhere had just landed.
	var reads atomic.Int32
	store.EXPECT().Epoch(mock.Anything).RunAndReturn(func(context.Context) (uint64, error) {
		if reads.Add(1) <= 3 {
			return 5, nil
		}
		return 6, nil
	})
	s, err := usecase.NewSessions(ctx, store, mocks.NewTokenStore(t), clock, "https://forge.example")
	require.NoError(t, err)
	link, err := s.CreateLoginLink(ctx, domain.Root())
	require.NoError(t, err)
	token, _, err := s.Login(ctx, strings.TrimPrefix(link.URL, "https://forge.example/-/login/"))
	require.NoError(t, err)

	at = at.Add(2 * time.Hour)
	_, renewed, err := s.Refresh(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, renewed)
	assert.Equal(t, int32(3), reads.Load(), "the renewal reads no epoch")
	assert.Equal(t, uint64(5), *renewedClaims(t, renewed.Token).Epoch)
	_, err = s.Verify(ctx, renewed.Token)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated)
}

// A token that expires while its epoch is read is valid for this request but
// never renewed: a renewal would revive a session that just ended.
func TestSessionRefreshDoesNotReviveAnExpiredToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	at := time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().RunAndReturn(func() time.Time { return at }).Maybe()
	store := mocks.NewSessionStore(t)
	store.EXPECT().Key(mock.Anything).Return([]byte("0123456789abcdef0123456789abcdef"), nil)
	var reads atomic.Int32
	store.EXPECT().Epoch(mock.Anything).RunAndReturn(func(context.Context) (uint64, error) {
		// The third read is the check in Refresh: the token expires during it.
		if reads.Add(1) == 3 {
			at = at.Add(time.Minute)
		}
		return 0, nil
	})
	s, err := usecase.NewSessions(ctx, store, mocks.NewTokenStore(t), clock, "https://forge.example")
	require.NoError(t, err)
	link, err := s.CreateLoginLink(ctx, domain.Root())
	require.NoError(t, err)
	token, exp, err := s.Login(ctx, strings.TrimPrefix(link.URL, "https://forge.example/-/login/"))
	require.NoError(t, err)

	at = exp.Add(-30 * time.Second)
	p, renewed, err := s.Refresh(ctx, token)
	require.NoError(t, err)
	assert.True(t, p.IsOwner(), "valid when the request was checked")
	assert.Nil(t, renewed)
}

// The token store is required: it is what checks the token asking for a link.
func TestNewSessionsNeedsATokenStore(t *testing.T) {
	t.Parallel()
	_, err := usecase.NewSessions(context.Background(), mocks.NewSessionStore(t), nil, mocks.NewClock(t), "https://forge.example")
	assert.Error(t, err)
}

// A renewal is a new token: issued now, so the next visit within
// SessionRenewAfter does not renew it again; it works like the first.
func TestSessionRefreshIssuesAFreshToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	token, _, err := f.sessions.Login(ctx, f.nonce(t))
	require.NoError(t, err)
	f.advance(3 * time.Hour)
	_, renewed, err := f.sessions.Refresh(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, renewed)
	assert.Equal(t, f.clock.Now(), renewedClaims(t, renewed.Token).IssuedAt.UTC())
	f.advance(time.Minute)
	p, again, err := f.sessions.Refresh(ctx, renewed.Token)
	require.NoError(t, err)
	assert.True(t, p.IsOwner())
	assert.Nil(t, again)
}

// A token whose expiry passes the deadline it carries is refused, signature
// right or not: the signer never makes one.
func TestSessionExpiryPastTheDeadlineIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	now, zero := f.clock.Now(), uint64(0)
	tok := sign(t, jwt.SigningMethodHS256, f.key, claims{&zero, jwt.NewNumericDate(now.Add(time.Hour)), jwt.RegisteredClaims{
		Subject: "owner", IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(2 * time.Hour)),
	}})
	_, err := f.sessions.Verify(ctx, tok)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated)
}

// A token revoked while it asks for a link gets none: revoked before the
// check, the store no longer has it; revoked after, the epoch bump voids the
// link it got.
func TestLoginLinkOfARevokedToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner := domain.TokenPrincipal(domain.Token{ID: "gone", Scopes: domain.AllScopes()})

	// Revoked before the check.
	f := newSessionFixture(t)
	f.tokens = mocks.NewTokenStore(t)
	f.tokens.EXPECT().Get(mock.Anything, "gone").Return(domain.Token{}, domain.ErrNotFound)
	s, err := usecase.NewSessions(ctx, f.store, f.tokens, f.clock, "https://forge.example")
	require.NoError(t, err)
	_, err = s.CreateLoginLink(ctx, owner)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated)

	// Revoked right after the check: the revocation bumps the epoch.
	f = newSessionFixture(t)
	f.tokens = mocks.NewTokenStore(t)
	f.tokens.EXPECT().Get(mock.Anything, "gone").RunAndReturn(func(ctx context.Context, _ string) (domain.Token, error) {
		_, err := f.store.BumpEpoch(ctx)
		return domain.Token{}, err
	})
	s, err = usecase.NewSessions(ctx, f.store, f.tokens, f.clock, "https://forge.example")
	require.NoError(t, err)
	link, err := s.CreateLoginLink(ctx, owner)
	require.NoError(t, err)
	_, _, err = s.Login(ctx, strings.TrimPrefix(link.URL, "https://forge.example/-/login/"))
	assert.ErrorIs(t, err, domain.ErrUnauthenticated)

	// Expired since it authenticated.
	f = newSessionFixture(t)
	f.tokens = mocks.NewTokenStore(t)
	f.tokens.EXPECT().Get(mock.Anything, "gone").Return(domain.Token{ID: "gone", ExpiresAt: f.clock.Now()}, nil)
	s, err = usecase.NewSessions(ctx, f.store, f.tokens, f.clock, "https://forge.example")
	require.NoError(t, err)
	_, err = s.CreateLoginLink(ctx, owner)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated)

	// A store failure is not a revocation.
	f = newSessionFixture(t)
	f.tokens = mocks.NewTokenStore(t)
	boom := errors.New("kv down")
	f.tokens.EXPECT().Get(mock.Anything, "gone").Return(domain.Token{}, boom)
	s, err = usecase.NewSessions(ctx, f.store, f.tokens, f.clock, "https://forge.example")
	require.NoError(t, err)
	_, err = s.CreateLoginLink(ctx, owner)
	require.ErrorIs(t, err, boom)
}

// Links voided by a sign-out everywhere free their place in the queue.
func TestVoidedLinksLeaveTheQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	for range usecase.MaxPendingLoginLinks {
		f.nonce(t)
	}
	_, err := f.sessions.CreateLoginLink(ctx, domain.Root())
	require.ErrorIs(t, err, domain.ErrResourceExhausted)
	require.NoError(t, f.sessions.SignOutEverywhere(ctx, domain.Root()))
	_, err = f.sessions.CreateLoginLink(ctx, domain.Root())
	assert.NoError(t, err)
}

func TestSignOutEverywhereEndsSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSessionFixture(t)
	a, _, err := f.sessions.Login(ctx, f.nonce(t))
	require.NoError(t, err)
	b, _, err := f.sessions.Login(ctx, f.nonce(t))
	require.NoError(t, err)
	pending := f.nonce(t)

	require.NoError(t, f.sessions.SignOutEverywhere(ctx, domain.Root()))
	for _, tok := range []string{a, b} {
		_, err := f.sessions.Verify(ctx, tok)
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
	}
	_, _, err = f.sessions.Login(ctx, pending)
	assert.ErrorIs(t, err, domain.ErrUnauthenticated, "a link made before is void")
	c, _, err := f.sessions.Login(ctx, f.nonce(t))
	require.NoError(t, err)
	_, err = f.sessions.Verify(ctx, c)
	assert.NoError(t, err, "a new session works")
}

func TestVerifyForRequestRenewal(t *testing.T) {
	for _, expire := range []bool{false, true} {
		name := "epoch changes before renewal"
		if expire {
			name = "expires before renewal"
		}
		t.Run(name, func(t *testing.T) {
			f := newSessionFixture(t)
			ctx := t.Context()
			token, _, err := f.sessions.Login(ctx, f.nonce(t))
			require.NoError(t, err)
			f.advance(2 * time.Hour)
			p, renew, err := f.sessions.VerifyForRequest(ctx, token)
			require.NoError(t, err)
			require.True(t, p.IsOwner())
			if expire {
				f.advance(usecase.SessionIdleTTL)
				assert.Nil(t, renew(ctx))
			} else {
				bumped := make(chan error, 1)
				go func() { bumped <- f.sessions.SignOutEverywhere(ctx, domain.Owner()) }()
				require.NoError(t, <-bumped)
				renewed := renew(ctx)
				require.NotNil(t, renewed)
				assert.Equal(t, uint64(0), *renewedClaims(t, renewed.Token).Epoch)
				_, err := f.sessions.Verify(ctx, renewed.Token)
				assert.ErrorIs(t, err, domain.ErrUnauthenticated)
			}
			reads := 3
			if !expire {
				reads++
			}
			f.store.AssertNumberOfCalls(t, "Epoch", reads)
		})
	}
}
