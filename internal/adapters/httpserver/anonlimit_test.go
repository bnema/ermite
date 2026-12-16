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
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/httpserver"
	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/httpauth"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

const (
	goodToken   = "ermite_good"
	goodSession = "session-good"
	brokenToken = "ermite_store_down"
)

type anonServer struct {
	h        http.Handler
	creds    *mocks.CredentialChecker
	failures *clientlimit.Limiter
	logs     *syncBuffer
	ctx      context.Context
}

// newAnonServer serves 200 on "/" and "/{repo}/info/refs" behind a limit of
// burst anonymous requests and a refill of one per hour.
func newAnonServer(t *testing.T, burst int, trusted ...netip.Prefix) *anonServer {
	t.Helper()
	clock := func() time.Time { return time.Unix(1000, 0) }
	s := &anonServer{creds: mocks.NewCredentialChecker(t), failures: clientlimit.NewLimiter(clock), logs: &syncBuffer{}}
	s.ctx = zerowrap.WithCtx(context.Background(), zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: s.logs}))
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	s.h = httpserver.New(httpserver.Config{
		Routes: []httpserver.Route{{Pattern: "/", Handler: ok}, {Pattern: "GET /{repo}/info/refs", Handler: ok}},
		AnonLimit: httpserver.AnonLimit{
			Limiter:        clientlimit.NewRateLimiter(1.0/3600, burst, clock),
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
	for line := range strings.SplitSeq(s.logs.String(), "\n") {
		if strings.Contains(line, "anonymous requests over the rate limit refused") {
			assert.NotContains(t, line, "198.51.100.7")
			assert.Contains(t, line, `"refused":1`)
		}
	}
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
	s.creds.EXPECT().Authenticate(mock.Anything, goodToken).Return(domain.Root(), nil).Times(3)
	s.creds.EXPECT().Authenticate(mock.Anything, "ermite_nope").Return(domain.Anonymous(), domain.ErrUnauthenticated).Once()
	s.creds.EXPECT().VerifySession(mock.Anything, goodSession).Return(ports.VerifiedSession{Principal: domain.Owner()}, nil).Twice()
	for name, edit := range cases {
		assert.Equal(t, http.StatusOK, s.get("/repo/info/refs", "198.51.100.7", edit).Code, name)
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
			switch name {
			case "cookie":
				s.creds.EXPECT().VerifySession(mock.Anything, "forged").Return(ports.VerifiedSession{}, domain.ErrUnauthenticated).Times(3)
			default:
				secret := map[string]string{"bearer": "ermite_made_up", "basic": "made-up", "check fails": brokenToken}[name]
				err := domain.ErrUnauthenticated
				if secret == brokenToken {
					err = errors.New("store down")
				}
				s.creds.EXPECT().Authenticate(mock.Anything, secret).Return(domain.Anonymous(), err).Times(3)
			}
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
	s.creds.EXPECT().Authenticate(mock.Anything, "ermite_guess").Return(domain.Anonymous(), domain.ErrUnauthenticated).Times(clientlimit.MaxFailures)
	for range clientlimit.MaxFailures + 1 {
		s.get("/", "203.0.113.9", bearerAuth("ermite_guess"))
	}
	blocked, _ := s.failures.Blocked(context.Background(), "203.0.113.9")
	require.True(t, blocked, "refused bad tokens count as failures")
	s.creds.AssertNumberOfCalls(t, "Authenticate", clientlimit.MaxFailures)
	assert.Equal(t, http.StatusTooManyRequests, s.get("/", "203.0.113.9", bearerAuth(goodToken)).Code,
		"a blocked client is anonymous, even with a good token")
	s.creds.AssertNumberOfCalls(t, "Authenticate", clientlimit.MaxFailures)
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
	for range 2 {
		assert.Equal(t, http.StatusNotFound, do(t, h, http.MethodGet, "/x").Code)
	}
}

func TestCredentialFailureCount(t *testing.T) {
	storeErr := errors.New("store unavailable")
	for _, tc := range []struct {
		name, header, secret, cookie string
		tokenErr, sessionErr         error
		fail                         bool
	}{
		{name: "bearer", header: "Bearer bad", secret: "bad", tokenErr: domain.ErrUnauthenticated, fail: true},
		{name: "basic", header: "Basic dTpiYWQ=", secret: "bad", tokenErr: domain.ErrUnauthenticated, fail: true},
		{name: "github token", header: "token bad", secret: "bad", tokenErr: domain.ErrUnauthenticated, fail: true},
		{name: "cookie", cookie: "forged", sessionErr: domain.ErrUnauthenticated, fail: true},
		{name: "mixed invalid", header: "Bearer bad", secret: "bad", tokenErr: domain.ErrUnauthenticated, cookie: "forged", sessionErr: domain.ErrUnauthenticated, fail: true},
		{name: "mixed valid token", header: "Bearer good", secret: "good", cookie: "forged", sessionErr: domain.ErrUnauthenticated, fail: true},
		{name: "token store error", header: "Bearer bad", secret: "bad", tokenErr: storeErr},
		{name: "session store error", cookie: "unknown", sessionErr: storeErr},
	} {
		for _, mode := range []string{"admitted", "refused", "exempt"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				creds := mocks.NewCredentialChecker(t)
				failures := mocks.NewFailureLimiter(t)
				if tc.header != "" || (tc.cookie != "" && mode != "exempt") {
					failures.EXPECT().Blocked(mock.Anything, "192.0.2.1").Return(false, time.Duration(0)).Once()
				}
				if tc.header != "" {
					creds.EXPECT().Authenticate(mock.Anything, tc.secret).Return(domain.Root(), tc.tokenErr).Once()
				}
				if tc.cookie != "" && mode != "exempt" {
					creds.EXPECT().VerifySession(mock.Anything, tc.cookie).Return(ports.VerifiedSession{}, tc.sessionErr).Once()
				}
				if tc.fail && (mode != "exempt" || errors.Is(tc.tokenErr, domain.ErrUnauthenticated)) {
					failures.EXPECT().Fail(mock.Anything, "192.0.2.1").Once()
				}
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.fail && r.Header.Get("Authorization")+r.Header.Get("Cookie") != "" {
						httpauth.RecordFailure(r.Context(), func() { t.Error("downstream recorded a failure twice") })
					}
					w.WriteHeader(http.StatusNoContent)
				})
				srv := httpserver.New(httpserver.Config{Routes: []httpserver.Route{{Pattern: "/", Handler: handler}}, AnonLimit: httpserver.AnonLimit{
					Limiter: clientlimit.NewRateLimiter(0.001, 1, nil), Credentials: creds, Failures: failures, SessionCookie: "session",
				}}).Handler()
				path := "/"
				if mode != "admitted" {
					srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
				}
				if mode == "exempt" {
					path = "/robots.txt"
				}
				req := httptest.NewRequest("GET", path, nil)
				req.Header.Set("Authorization", tc.header)
				if tc.cookie != "" {
					req.AddCookie(&http.Cookie{Name: "session", Value: tc.cookie})
				}
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, req)
				want := http.StatusNoContent
				if mode == "exempt" {
					want = http.StatusOK
				}
				if mode == "refused" && (tc.header == "" || tc.tokenErr != nil) {
					want = http.StatusTooManyRequests
				}
				assert.Equal(t, want, w.Code)
			})
		}
	}
}

func TestBlockedClientCookiesDoNotExtendBlock(t *testing.T) {
	now := time.Unix(1000, 0)
	limiter := clientlimit.NewLimiter(func() time.Time { return now })
	const addr = "192.0.2.1"
	for range clientlimit.MaxFailures {
		limiter.Fail(t.Context(), addr)
	}
	creds := mocks.NewCredentialChecker(t)
	creds.EXPECT().VerifySession(mock.Anything, "forged").Return(ports.VerifiedSession{}, domain.ErrUnauthenticated).Times(3)
	h := httpserver.New(httpserver.Config{AnonLimit: httpserver.AnonLimit{Credentials: creds, Failures: limiter, SessionCookie: "session"}}).Handler()
	for range 3 {
		now = now.Add(clientlimit.Window / 4)
		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: "session", Value: "forged"})
		h.ServeHTTP(httptest.NewRecorder(), req)
		blocked, wait := limiter.Blocked(t.Context(), addr)
		require.True(t, blocked)
		assert.Equal(t, time.Unix(1000, 0).Add(clientlimit.Window).Sub(now), wait)
	}
	now = now.Add(clientlimit.Window/4 + time.Second)
	blocked, _ := limiter.Blocked(t.Context(), addr)
	assert.False(t, blocked)
}
