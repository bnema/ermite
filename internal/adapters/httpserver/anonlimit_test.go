// SPDX-License-Identifier: AGPL-3.0-or-later

package httpserver_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/httpserver"
	"bnema.dev/ermite/internal/clientlimit"
)

const (
	goodToken   = "ermite_good"
	goodSession = "session-good"
	brokenToken = "ermite_store_down"
)

// fakeCredentials accepts goodToken and goodSession, and fails to check
// brokenToken.
type fakeCredentials struct{ calls int }

func (f *fakeCredentials) ValidToken(_ context.Context, secret string) (bool, error) {
	f.calls++
	if secret == brokenToken {
		return false, errors.New("store down")
	}
	return secret == goodToken, nil
}

func (f *fakeCredentials) ValidSession(_ context.Context, token string) (bool, error) {
	f.calls++
	return token == goodSession, nil
}

type anonServer struct {
	h        http.Handler
	creds    *fakeCredentials
	failures *clientlimit.Limiter
	logs     *syncBuffer
	ctx      context.Context
}

// newAnonServer serves 200 on "/" and "/{repo}/info/refs" behind a limit of
// burst anonymous requests and a refill of one per hour.
func newAnonServer(t *testing.T, burst int, trusted ...netip.Prefix) *anonServer {
	t.Helper()
	s := &anonServer{creds: &fakeCredentials{}, failures: clientlimit.NewLimiter(nil), logs: &syncBuffer{}}
	s.ctx = zerowrap.WithCtx(context.Background(), zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: s.logs}))
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	s.h = httpserver.New(httpserver.Config{
		Routes: []httpserver.Route{{Pattern: "/", Handler: ok}, {Pattern: "GET /{repo}/info/refs", Handler: ok}},
		AnonLimit: httpserver.AnonLimit{
			Limiter:        clientlimit.NewRateLimiter(1.0/3600, burst, nil),
			Credentials:    s.creds,
			Failures:       s.failures,
			SessionCookie:  "__Host-ermite",
			TrustedProxies: trusted,
		},
	}).Handler()
	return s
}

// get sends a GET from peer, which edit may change.
func (s *anonServer) get(target, peer string, edit func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(s.ctx, http.MethodGet, target, nil)
	req.RemoteAddr = peer + ":40000"
	if edit != nil {
		edit(req)
	}
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	return rec
}

func bearerAuth(tok string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

func TestAnonLimitThrottlesAnonymousRequests(t *testing.T) {
	s := newAnonServer(t, 3)
	for range 3 {
		assert.Equal(t, http.StatusOK, s.get("/repo/blob/main/x", "198.51.100.7", nil).Code)
	}
	rec := s.get("/repo/commits", "198.51.100.7", nil)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "3600", rec.Header().Get("Retry-After"))
	assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "too many requests: sign in or retry later\n", rec.Body.String())
	for k, v := range securityHeaders {
		assert.Equal(t, v, rec.Header().Get(k), "the 429 carries %s", k)
	}
	assert.Equal(t, http.StatusOK, s.get("/repo", "198.51.100.8", nil).Code, "another client is not affected")

	// One log line for the burst of refusals, not one per request.
	for range 20 {
		s.get("/repo", "198.51.100.7", nil)
	}
	assert.Equal(t, 1, strings.Count(s.logs.String(), "anonymous requests over the rate limit refused"))
	assert.Contains(t, s.logs.String(), `"client":"198.51.100.7"`)
}

func TestAnonLimitLetsValidCredentialsThrough(t *testing.T) {
	s := newAnonServer(t, 1)
	assert.Equal(t, http.StatusOK, s.get("/", "198.51.100.7", nil).Code)
	require.Equal(t, http.StatusTooManyRequests, s.get("/", "198.51.100.7", nil).Code, "the anonymous budget is spent")

	cases := map[string]func(*http.Request){
		"bearer":       bearerAuth(goodToken),
		"token scheme": func(r *http.Request) { r.Header.Set("Authorization", "token "+goodToken) },
		"git basic":    func(r *http.Request) { r.SetBasicAuth("x-access-token", goodToken) },
		"session":      func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "__Host-ermite", Value: goodSession}) },
		"bad token, good session": func(r *http.Request) {
			bearerAuth("ermite_nope")(r)
			r.AddCookie(&http.Cookie{Name: "__Host-ermite", Value: goodSession})
		},
	}
	for name, edit := range cases {
		for range 5 {
			assert.Equal(t, http.StatusOK, s.get("/repo/info/refs", "198.51.100.7", edit).Code, name)
		}
	}
}

// A made-up credential does not get past the limit, and once refused it
// counts as a failed authentication.
func TestAnonLimitFakeCredentialsAreAnonymous(t *testing.T) {
	cases := map[string]func(*http.Request){
		"bearer":         bearerAuth("ermite_made_up"),
		"empty bearer":   func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") },
		"unknown scheme": func(r *http.Request) { r.Header.Set("Authorization", "Digest abc") },
		"basic":          func(r *http.Request) { r.SetBasicAuth("u", "made-up") },
		"cookie":         func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "__Host-ermite", Value: "forged"}) },
		"check fails":    bearerAuth(brokenToken),
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			s := newAnonServer(t, 2)
			assert.Equal(t, http.StatusOK, s.get("/", "203.0.113.9", edit).Code)
			assert.Equal(t, http.StatusOK, s.get("/", "203.0.113.9", edit).Code)
			assert.Equal(t, http.StatusTooManyRequests, s.get("/", "203.0.113.9", edit).Code)
			assert.Equal(t, http.StatusTooManyRequests, s.get("/", "203.0.113.9", nil).Code, "one budget with or without the header")
		})
	}
}

// A client that sprays tokens is soon blocked for failed authentications;
// after that its tokens are not even checked.
func TestAnonLimitStopsCheckingABlockedClient(t *testing.T) {
	s := newAnonServer(t, 1)
	for range clientlimit.MaxFailures + 1 {
		s.get("/", "203.0.113.9", bearerAuth("ermite_guess"))
	}
	blocked, _ := s.failures.Blocked(context.Background(), "203.0.113.9")
	require.True(t, blocked, "refused bad tokens count as failures")
	calls := s.creds.calls
	assert.Equal(t, http.StatusTooManyRequests, s.get("/", "203.0.113.9", bearerAuth(goodToken)).Code,
		"a blocked client is anonymous, even with a good token")
	assert.Equal(t, calls, s.creds.calls, "no store lookup for a blocked client")
}

func TestAnonLimitExemptPaths(t *testing.T) {
	s := newAnonServer(t, 1)
	assert.Equal(t, http.StatusOK, s.get("/", "198.51.100.7", nil).Code)
	for _, target := range []string{"/-/health", "/-/static/css/site.css", "/-/static/js/htmx.min.js", "/robots.txt"} {
		for range 3 {
			assert.NotEqual(t, http.StatusTooManyRequests, s.get(target, "198.51.100.7", nil).Code, target)
		}
	}
	for _, target := range []string{"/", "/-/static/../repo", "/-/healthz", "/robots.txt/x", "/x/-/static/a"} {
		assert.Equal(t, http.StatusTooManyRequests, s.get(target, "198.51.100.7", nil).Code, target)
	}
}

func TestAnonLimitKeysTheClientBehindTrustedProxies(t *testing.T) {
	proxy := netip.MustParsePrefix("10.0.0.0/8")
	s := newAnonServer(t, 1, proxy)
	via := func(client string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("X-Forwarded-For", client) }
	}
	assert.Equal(t, http.StatusOK, s.get("/", "10.0.0.2", via("198.51.100.1")).Code)
	assert.Equal(t, http.StatusOK, s.get("/", "10.0.0.2", via("198.51.100.2")).Code, "two clients behind one proxy")
	assert.Equal(t, http.StatusTooManyRequests, s.get("/", "10.0.0.3", via("198.51.100.1")).Code, "same client, other proxy")

	// An untrusted peer cannot choose its key.
	assert.Equal(t, http.StatusOK, s.get("/", "203.0.113.5", via("198.51.100.50")).Code)
	assert.Equal(t, http.StatusTooManyRequests, s.get("/", "203.0.113.5", via("198.51.100.51")).Code)
}

func TestAnonLimitZeroValueLimitsNothing(t *testing.T) {
	h := httpserver.New(httpserver.Config{Routes: []httpserver.Route{{Pattern: "/", Handler: http.NotFoundHandler()}}}).Handler()
	for range 200 {
		assert.Equal(t, http.StatusNotFound, do(t, h, http.MethodGet, "/x").Code)
	}
}
