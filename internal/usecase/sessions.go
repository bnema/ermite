// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"bnema.dev/zerowrap"
	"github.com/golang-jwt/jwt/v5"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Web login (ADR 0018). The owner asks for a one-time link with the API, opens
// it in a browser and confirms; the confirmation trades the link for a signed
// session token that the web keeps in an HttpOnly cookie.
const (
	// LoginLinkTTL is how long a login link works.
	LoginLinkTTL = 60 * time.Second
	// MaxPendingLoginLinks bounds the links that wait to be used, so that a
	// loop of CreateLoginLink cannot grow the memory.
	MaxPendingLoginLinks = 16
	// SessionIdleTTL is how long a session lasts without a visit: each
	// renewal pushes its expiry to now plus SessionIdleTTL.
	SessionIdleTTL = 7 * 24 * time.Hour
	// SessionMaxTTL is the longest a session lasts from its sign-in, renewed
	// or not.
	SessionMaxTTL = 30 * 24 * time.Hour
	// SessionRenewAfter is the age a session token must reach before a visit
	// renews it, so that not every request signs a new one.
	SessionRenewAfter = time.Hour

	// loginNonceBytes is the size of the secret in a link: 256 bits.
	loginNonceBytes = 32
	// sessionSubject is the "sub" claim of every session: there is one owner.
	sessionSubject = "owner"
	// LoginPath is the path prefix of login links on the public URL.
	LoginPath = "/-/login/"
)

// Sessions are the use cases of the owner's browser sessions: login links,
// session tokens and signing out everywhere. Login links live in memory only,
// so a restart voids them; the signing key and the epoch are in the store.
type Sessions struct {
	store     ports.SessionStore
	tokens    ports.TokenStore
	clock     ports.Clock
	publicURL string
	key       []byte

	mu    sync.Mutex
	links map[[sha256.Size]byte]pendingLink // by hash of the nonce
}

var _ ports.SessionService = (*Sessions)(nil)

// pendingLink is a login link that waits to be used.
type pendingLink struct {
	expires time.Time
	// sessionCap is the latest moment the session it opens may last until: the
	// expiry of the token that created the link. Zero means no cap.
	sessionCap time.Time
	// epoch is the session epoch when the link was made: a sign-out
	// everywhere, or revoking the token that made it, voids the link.
	epoch uint64
}

// NewSessions builds the session use cases and loads the signing key, which
// the store generates on first start. tokens is where the API tokens that
// create login links are checked again; publicURL is the base URL the login
// links are built on.
func NewSessions(ctx context.Context, store ports.SessionStore, tokens ports.TokenStore, clock ports.Clock, publicURL string) (*Sessions, error) {
	if tokens == nil {
		return nil, errors.New("sessions need a token store")
	}
	key, err := store.Key(ctx)
	if err != nil {
		return nil, fmt.Errorf("load session key: %w", err)
	}
	return &Sessions{store: store, tokens: tokens, clock: clock, publicURL: publicURL, key: key, links: map[[sha256.Size]byte]pendingLink{}}, nil
}

// requireOwner is the access rule of the session API: root, or a stored token
// with every scope, no repository list and no branch prefixes.
func requireOwner(p domain.Principal) error { return requireOwnerFor(p, "managing web sessions") }

// requireOwnerFor is the owner rule; action names what was refused in the
// error ("managing web sessions").
func requireOwnerFor(p domain.Principal, action string) error {
	switch {
	case p.IsAnonymous():
		return domain.ErrUnauthenticated
	case !p.HasOwnerRights():
		return fmt.Errorf("%w: %s needs the admin token or a token with every scope, no repository list and no branch prefixes", domain.ErrForbidden, action)
	}
	return nil
}

// CreateLoginLink makes a link valid for LoginLinkTTL and usable once. Only
// the owner may. The session the link opens never outlives the token that
// created it: it is capped at that token's expiry (no cap for root, or a token
// that never expires). It gives domain.ErrResourceExhausted when MaxPendingLoginLinks
// links wait. The nonce is never logged.
//
// The link records the session epoch, read before the token that asks is
// checked again in the store: a token revoked before that check gets no link,
// and one revoked after it bumps the epoch past the link's, which voids it.
func (s *Sessions) CreateLoginLink(ctx context.Context, p domain.Principal) (ports.LoginLink, error) {
	if err := requireOwner(p); err != nil {
		return ports.LoginLink{}, err
	}
	var raw [loginNonceBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ports.LoginLink{}, fmt.Errorf("generate login link: %w", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(raw[:])
	epoch, err := s.store.Epoch(ctx)
	if err != nil {
		return ports.LoginLink{}, fmt.Errorf("read session epoch: %w", err)
	}
	now := s.clock.Now()
	if id := p.TokenID(); id != "" {
		tok, err := s.tokens.Get(ctx, id)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			return ports.LoginLink{}, domain.ErrUnauthenticated
		case err != nil:
			return ports.LoginLink{}, fmt.Errorf("check token: %w", err)
		case !tok.ExpiresAt.IsZero() && !now.Before(tok.ExpiresAt):
			return ports.LoginLink{}, domain.ErrUnauthenticated
		}
	}
	exp := now.Add(LoginLinkTTL)

	s.mu.Lock()
	for h, l := range s.links {
		// Expired links go, and so do those of an older epoch: a sign-out
		// everywhere voided them. A link of a newer epoch (made while this
		// call raced a bump) stays.
		if !now.Before(l.expires) || l.epoch < epoch {
			delete(s.links, h)
		}
	}
	if len(s.links) >= MaxPendingLoginLinks {
		s.mu.Unlock()
		return ports.LoginLink{}, fmt.Errorf("%w: %d login links are already pending, use one or wait a minute", domain.ErrResourceExhausted, MaxPendingLoginLinks)
	}
	s.links[sha256.Sum256([]byte(nonce))] = pendingLink{expires: exp, sessionCap: p.ExpiresAt(), epoch: epoch}
	s.mu.Unlock()

	log := zerowrap.FromCtx(ctx)
	log.Info().Str("created_by", p.Label()).Str("created_by_token", p.TokenID()).Time("expires_at", exp).Msg("login link created")
	return ports.LoginLink{URL: s.publicURL + LoginPath + nonce, ExpiresAt: exp.UTC()}, nil
}

// LoginLinkValid reports whether the nonce is a pending link, without using
// it: opening a link shows a confirmation, only confirming consumes it. It
// does not read the epoch: a link a sign-out everywhere voided still shows
// the confirmation, and Login refuses it.
func (s *Sessions) LoginLinkValid(nonce string) bool {
	h := sha256.Sum256([]byte(nonce))
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.links[h]
	return ok && s.clock.Now().Before(l.expires)
}

// Login consumes the link and opens a session: it returns the signed session
// token, for the cookie, and when it expires. A link that is unknown, expired
// or already used gives domain.ErrUnauthenticated, whatever the reason. The
// nonce and the token are never logged. The session lasts SessionIdleTTL and
// is renewed by visits (Refresh) up to SessionMaxTTL, or up to the expiry of
// the token that created the link when that comes first. A link whose token
// has expired since, or made before a sign-out everywhere, gives
// domain.ErrUnauthenticated.
func (s *Sessions) Login(ctx context.Context, nonce string) (token string, expiresAt time.Time, err error) {
	h := sha256.Sum256([]byte(nonce))
	s.mu.Lock()
	l, ok := s.links[h]
	delete(s.links, h) // single use, also when expired
	s.mu.Unlock()
	if !ok || !s.clock.Now().Before(l.expires) {
		return "", time.Time{}, domain.ErrUnauthenticated
	}
	epoch, err := s.store.Epoch(ctx)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read session epoch: %w", err)
	}
	if epoch != l.epoch {
		return "", time.Time{}, domain.ErrUnauthenticated
	}
	token, expiresAt, deadline, err := s.sign(epoch, s.clock.Now().UTC(), s.deadline(l.sessionCap))
	if err != nil {
		return "", time.Time{}, err
	}
	log := zerowrap.FromCtx(ctx)
	log.Info().Time("expires_at", expiresAt).Time("deadline", deadline).Msg("owner signed in on the web")
	return token, expiresAt, nil
}

// sessionClaims are the claims of a session token. The epoch and the deadline
// are pointers so that a token without one is refused, not taken for zero.
// The deadline is the moment the session ends whatever the visits: renewals
// carry it unchanged.
type sessionClaims struct {
	Epoch    *uint64          `json:"epoch"`
	Deadline *jwt.NumericDate `json:"deadline"`
	jwt.RegisteredClaims
}

// deadline is the end of a session that opens now: SessionMaxTTL from now,
// cut at capAt unless that is zero.
func (s *Sessions) deadline(capAt time.Time) time.Time {
	deadline := s.clock.Now().UTC().Add(SessionMaxTTL)
	if !capAt.IsZero() && capAt.Before(deadline) {
		deadline = capAt.UTC()
	}
	return deadline
}

// sign signs a session token of the epoch, issued now, that expires after
// SessionIdleTTL or at the deadline when that comes first. Both are truncated
// to the second, as the token stores them, and returned so. A token whose
// expiry is not after now gives domain.ErrUnauthenticated.
func (s *Sessions) sign(epoch uint64, now, deadline time.Time) (token string, expiresAt, end time.Time, err error) {
	deadline = deadline.UTC().Truncate(time.Second)
	exp := now.Add(SessionIdleTTL).Truncate(time.Second)
	if deadline.Before(exp) {
		exp = deadline
	}
	if !exp.After(now) {
		return "", time.Time{}, time.Time{}, domain.ErrUnauthenticated
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, sessionClaims{
		Epoch:    &epoch,
		Deadline: jwt.NewNumericDate(deadline),
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   sessionSubject,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
		},
	}).SignedString(s.key)
	if err != nil {
		return "", time.Time{}, time.Time{}, fmt.Errorf("sign session: %w", err)
	}
	return tok, exp, deadline, nil
}

// issueOwner opens a session for the owner (a passkey login): the same token
// a link made by root gives, its deadline SessionMaxTTL from now.
func (s *Sessions) issueOwner(ctx context.Context) (string, time.Time, error) {
	epoch, err := s.store.Epoch(ctx)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read session epoch: %w", err)
	}
	tok, exp, _, err := s.sign(epoch, s.clock.Now().UTC(), s.deadline(time.Time{}))
	return tok, exp, err
}

// bumpEpoch ends every session and returns the new epoch.
func (s *Sessions) bumpEpoch(ctx context.Context) (uint64, error) {
	return s.store.BumpEpoch(ctx)
}

// Verify checks a session token and returns the owner. The signature must be
// HS256 with the session key (the algorithm is pinned, so "none" and any other
// are refused), the token must not be expired or issued in the future, and its
// epoch must be the current one. Any such failure gives
// domain.ErrUnauthenticated; a store failure is returned as it is, so that the
// caller fails closed.
func (s *Sessions) Verify(ctx context.Context, token string) (domain.Principal, error) {
	if _, err := s.verify(ctx, token); err != nil {
		return domain.Principal{}, err
	}
	return domain.Owner(), nil
}

// RenewedSession is a session token Refresh signed in place of the one it was
// given, and when it expires.
type RenewedSession struct {
	Token     string
	ExpiresAt time.Time
}

// Refresh verifies a session token like Verify and, when the token is at least
// SessionRenewAfter old, still valid now and its expiry has not reached the
// session deadline, renews it: the new token expires SessionIdleTTL from now,
// never past the deadline, and keeps the epoch of the token it replaces, so that a sign-out
// everywhere that lands meanwhile ends it too. renewed is nil when there is
// nothing to renew. A renewal that fails is logged and leaves the session as
// it is: the token given is still valid.
func (s *Sessions) Refresh(ctx context.Context, token string) (owner domain.Principal, renewed *RenewedSession, err error) {
	c, err := s.verify(ctx, token)
	if err != nil {
		return domain.Principal{}, nil, err
	}
	return domain.Owner(), s.renew(ctx, c), nil
}

// VerifyForRequest checks the session once and returns a renewal operation
// bound to the verified claims. The caller chooses whether to renew.
func (s *Sessions) VerifyForRequest(ctx context.Context, token string) (domain.Principal, func(context.Context) *RenewedSession, error) {
	c, err := s.verify(ctx, token)
	if err != nil {
		return domain.Anonymous(), nil, err
	}
	return domain.Owner(), func(ctx context.Context) *RenewedSession { return s.renew(ctx, c) }, nil
}

func (s *Sessions) renew(ctx context.Context, c sessionClaims) *RenewedSession {
	now := s.clock.Now().UTC()
	if now.Sub(c.IssuedAt.Time) < SessionRenewAfter || !now.Before(c.ExpiresAt.Time) || !c.ExpiresAt.Before(c.Deadline.Time) {
		return nil
	}
	tok, exp, _, err := s.sign(*c.Epoch, now, c.Deadline.Time)
	if err != nil {
		if !errors.Is(err, domain.ErrUnauthenticated) {
			log := zerowrap.FromCtx(ctx)
			log.Error().Err(err).Msg("renew web session")
		}
		return nil
	}
	return &RenewedSession{Token: tok, ExpiresAt: exp}
}

// verify checks a session token and returns its claims; see Verify.
func (s *Sessions) verify(ctx context.Context, token string) (sessionClaims, error) {
	var c sessionClaims
	_, err := jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return s.key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithSubject(sessionSubject),
		jwt.WithTimeFunc(s.clock.Now),
	)
	if err != nil || c.Epoch == nil || c.Deadline == nil || c.IssuedAt == nil || c.ExpiresAt.After(c.Deadline.Time) {
		return sessionClaims{}, domain.ErrUnauthenticated
	}
	epoch, err := s.store.Epoch(ctx)
	if err != nil {
		return sessionClaims{}, fmt.Errorf("read session epoch: %w", err)
	}
	if *c.Epoch != epoch {
		return sessionClaims{}, domain.ErrUnauthenticated
	}
	return c, nil
}

// SignOutEverywhere ends every session by incrementing the epoch, which also
// voids the pending login links. Only the owner may.
func (s *Sessions) SignOutEverywhere(ctx context.Context, p domain.Principal) error {
	if err := requireOwner(p); err != nil {
		return err
	}
	epoch, err := s.store.BumpEpoch(ctx)
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return err
		}
		return fmt.Errorf("sign out everywhere: %w", err)
	}
	log := zerowrap.FromCtx(ctx)
	log.Info().Str("by", p.Label()).Str("by_token", p.TokenID()).Uint64("epoch", epoch).Msg("every web session signed out")
	return nil
}
