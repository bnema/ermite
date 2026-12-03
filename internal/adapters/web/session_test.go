// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// nonceA is the one valid login link of the mocks.
var nonceA = strings.Repeat("a", 43)

// newVerifier is a WebSessionService that accepts the session tokens valid
// and renewable (which Refresh renews), checked by verify when it is not nil,
// and that does not know any login link. A call that is not expected fails
// the test.
func newVerifier(t *testing.T, valid string, verify func(token string) (bool, error)) *mocks.WebSessionService {
	t.Helper()
	if verify == nil {
		verify = func(token string) (bool, error) { return token == valid || token == renewable, nil }
	}
	m := mocks.NewWebSessionService(t)
	m.EXPECT().Verify(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, token string) (domain.Principal, bool, error) {
			ok, err := verify(token)
			if !ok || err != nil {
				return domain.Anonymous(), false, err
			}
			return domain.Owner(), true, nil
		}).Maybe()
	m.EXPECT().Refresh(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, token string) (domain.Principal, bool, ports.SessionRenewal, error) {
			ok, err := verify(token)
			if !ok || err != nil {
				return domain.Anonymous(), false, ports.SessionRenewal{}, err
			}
			if token == renewable {
				return domain.Owner(), true, ports.SessionRenewal{Token: renewedToken, Lifetime: time.Hour}, nil
			}
			return domain.Owner(), true, ports.SessionRenewal{}, nil
		}).Maybe()
	return m
}

// renewable is the session token the mocks renew, into renewedToken.
const renewable, renewedToken = "due", "renewed"

// expectLogin makes nonceA the one link of m, answering with the token valid.
func expectLogin(m *mocks.WebSessionService, valid string) {
	m.EXPECT().LoginLinkValid(mock.Anything).RunAndReturn(func(n string) bool { return n == nonceA }).Maybe()
	m.EXPECT().Login(mock.Anything, nonceA).Return(valid, time.Hour, nil).Maybe()
	m.EXPECT().Login(mock.Anything, mock.Anything).Return("", time.Duration(0), ports.ErrLinkRejected).Maybe()
}

// newSessions is a WebSessionService with one session token and one login link.
func newSessions(t *testing.T, valid string) *mocks.WebSessionService {
	t.Helper()
	m := newVerifier(t, valid, nil)
	expectLogin(m, valid)
	return m
}

// newBrokenSessions is a WebSessionService whose check cannot be made.
func newBrokenSessions(t *testing.T, valid string) *mocks.WebSessionService {
	t.Helper()
	m := newVerifier(t, valid, func(string) (bool, error) { return false, errors.New("kv down") })
	expectLogin(m, valid)
	return m
}

type countingLimiter struct{ fails int }

func (*countingLimiter) Blocked(context.Context, string) (bool, time.Duration) { return false, 0 }
func (l *countingLimiter) Fail(context.Context, string)                        { l.fails++ }

func newSessionServer(t *testing.T, sess ports.WebSessionService, publicURL string) (*Server, *countingLimiter) {
	t.Helper()
	lim := &countingLimiter{}
	srv := newTestServer(t, Config{
		Repos: reposFailing(t, errors.New("x")), Browse: mocks.NewBrowseService(t),
		PublicURL: publicURL, Sessions: sess, Limiter: lim,
	})
	return srv, lim
}

func TestOriginOf(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://forge.example":         "https://forge.example",
		"https://Forge.Example/":        "https://forge.example",
		"https://forge.example:443":     "https://forge.example",
		"http://forge.example:80":       "http://forge.example",
		"http://forge.example:8080":     "http://forge.example:8080",
		"https://forge.example:8443":    "https://forge.example:8443",
		"http://127.0.0.1:3000":         "http://127.0.0.1:3000",
		"http://[::1]:3000":             "http://[::1]:3000",
		"https://forge.example/sub/dir": "https://forge.example",
	} {
		u, err := url.Parse(in)
		require.NoError(t, err)
		assert.Equal(t, want, originOf(u), in)
	}
}

func TestValidNonce(t *testing.T) {
	t.Parallel()
	assert.True(t, validNonce(strings.Repeat("aZ09-_", 7)+"a"))
	for _, n := range []string{"", "short", strings.Repeat("a", 44), strings.Repeat("a", 42) + "=", strings.Repeat("a", 42) + "/", strings.Repeat("é", 22)} {
		assert.False(t, validNonce(n), n)
	}
}

// The gate: a POST needs the Origin of the public URL, whatever Host says, and
// a session unless it is the login.
func TestGate(t *testing.T) {
	t.Parallel()
	srv, lim := newSessionServer(t, newSessions(t, "tok"), "https://forge.example")
	do := func(path, origin, cookie string) int {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Host = "forge.example"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: CookieName, Value: cookie})
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	link := "/-/login/" + strings.Repeat("a", 43)

	assert.Equal(t, 403, do("/-/logout", "", "tok"), "no Origin")
	assert.Equal(t, 403, do("/-/logout", "https://evil.example", "tok"))
	assert.Equal(t, 403, do("/-/logout", "https://forge.example.evil.example", "tok"))
	assert.Equal(t, 403, do("/-/logout", "http://forge.example", "tok"), "other scheme")
	assert.Equal(t, 403, do("/-/logout", "null", "tok"))
	assert.Equal(t, 403, do("/-/logout", "https://forge.example", ""), "no session")
	assert.Equal(t, 403, do("/-/logout", "https://forge.example", "stale"), "bad session")
	assert.Equal(t, 303, do("/-/logout", "https://forge.example", "tok"))
	assert.Equal(t, 403, do("/anything", "https://forge.example", ""), "every POST is gated")

	assert.Equal(t, 403, do(link, "", ""), "login without Origin")
	assert.Equal(t, 403, do(link, "https://evil.example", ""))
	assert.Equal(t, 303, do(link, "https://forge.example", ""), "login needs the link, not a session")
	assert.Equal(t, 404, do("/-/login/"+strings.Repeat("b", 43), "https://forge.example", ""))
	assert.Equal(t, 1, lim.fails, "one failed login counted")
	assert.Equal(t, 403, do("/-/login/x", "https://forge.example", ""), "a malformed link is not a login")
}

// GO-001: the exemption of the login POST is decided on the escaped path, the
// one the router matches, and on exactly loginPrefix + nonce. An encoded slash
// must not turn another route into a "login".
func TestGateLoginExemptionIsExact(t *testing.T) {
	t.Parallel()
	sess := newVerifier(t, "tok", nil) // no Login is expected until the last request
	lim := &countingLimiter{}
	srv := newTestServer(t, Config{
		Repos: reposFailing(t, errors.New("x")), Browse: mocks.NewBrowseService(t),
		MergeRequests: mocks.NewMergeRequestService(t),
		Sessions:      sess, Limiter: lim,
	})
	post := func(target, cookie string) int {
		req := httptest.NewRequest(http.MethodPost, target, nil)
		req.Header.Set("Origin", "https://forge.example")
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: CookieName, Value: cookie})
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	nonce := nonceA
	for _, target := range []string{
		"/-%2Flogin%2Fx/merge-requests/1/close",
		"/-%2flogin%2fx/merge-requests/1/close",
		"/-%2Flogin%2F" + nonce + "/merge-requests/1/close",
		"/-/login%2F" + nonce,
		"/-/login/" + nonce + "/merge-requests/1/close",
		"/-/login/" + nonce + "/",
		"/-/login/" + nonce + "%2Fx",
		"/-/login/" + nonce + "%2F..%2Fx",
		"/-/login/%2e%2e/x/merge-requests/1/close",
		"/-/login/x/../../x/merge-requests/1/close",
		"/-/login/",
		"/-/login/%61" + nonce[1:],
		"/-/login//" + nonce,
		"/%2D/login/" + nonce,
	} {
		assert.Equal(t, http.StatusForbidden, post(target, ""), target)
	}
	// No Login was expected so far: the mock fails the test on any call.
	sess.AssertNotCalled(t, "Login", mock.Anything, mock.Anything)

	sess.EXPECT().Login(mock.Anything, nonce).Return("tok", time.Hour, nil).Once()
	assert.Equal(t, http.StatusSeeOther, post("/-/login/"+nonce, ""), "a valid link still logs in")
}

// A session check that cannot be made fails closed (anonymous) and keeps the
// cookie; a check that says no clears it.
func TestWithSessionFailsClosed(t *testing.T) {
	t.Parallel()
	broken := newBrokenSessions(t, "tok")
	srv, _ := newSessionServer(t, broken, "https://forge.example")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
	rec := httptest.NewRecorder()
	r := srv.withSession(rec, req)
	assert.False(t, SignedIn(r.Context()))
	assert.Equal(t, domain.Anonymous(), principal(r.Context()))
	assert.Empty(t, rec.Header().Values("Set-Cookie"))

	srv, _ = newSessionServer(t, newSessions(t, "tok"), "https://forge.example")
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "bad"})
	rec = httptest.NewRecorder()
	r = srv.withSession(rec, req)
	assert.False(t, SignedIn(r.Context()))
	assert.Contains(t, rec.Header().Get("Set-Cookie"), "Max-Age=0")

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
	r = srv.withSession(httptest.NewRecorder(), req)
	assert.True(t, SignedIn(r.Context()))
	assert.Equal(t, domain.Owner(), principal(r.Context()), "a valid session is the owner")
	assert.Equal(t, domain.Anonymous(), principal(context.Background()), "no principal is anonymous")
}

// Only a visit renews: a top-level GET navigation or an owner navigation of
// the page script, never a prefetch, a fetch or a POST.
func TestRenewsSession(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		method  string
		headers map[string]string
		want    bool
	}{
		"navigation":           {http.MethodGet, map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, true},
		"frame navigation":     {http.MethodGet, map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, false},
		"owner navigation":     {http.MethodGet, map[string]string{"Sec-Fetch-Mode": "cors", "X-Ermite-Nav": "1"}, true},
		"no fetch metadata":    {http.MethodGet, nil, false},
		"fetch":                {http.MethodGet, map[string]string{"Sec-Fetch-Mode": "cors"}, false},
		"speculative prefetch": {http.MethodGet, map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Sec-Purpose": "prefetch;prerender"}, false},
		"legacy prefetch":      {http.MethodGet, map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Purpose": "prefetch"}, false},
		"nav prefetch":         {http.MethodGet, map[string]string{"X-Ermite-Nav": "1", "Sec-Purpose": "prefetch"}, false},
		"post navigation":      {http.MethodPost, map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, false},
		"head":                 {http.MethodHead, map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, false},
	} {
		req := httptest.NewRequest(tc.method, "/", nil)
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		assert.Equal(t, tc.want, renewsSession(req), name)
	}
}

// navigate marks req as a top-level navigation of a browser.
func navigate(req *http.Request) *http.Request {
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	return req
}

// A session due for renewal gets a new cookie on a visit, and the answer is
// then never cached; other requests keep the cookie as it is. Sign-in and
// sign-out answer only their own cookie.
func TestWithSessionRenewsTheCookie(t *testing.T) {
	t.Parallel()
	srv, _ := newSessionServer(t, newSessions(t, "tok"), "https://forge.example")

	// A fetch with a due cookie: signed in, nothing renewed.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: renewable})
	req.Header.Set("Sec-Fetch-Mode", "cors")
	rec := httptest.NewRecorder()
	assert.True(t, SignedIn(srv.withSession(rec, req).Context()))
	assert.Empty(t, rec.Header().Values("Set-Cookie"))

	navigate(req)
	rec = httptest.NewRecorder()
	r := srv.withSession(rec, req)
	assert.True(t, SignedIn(r.Context()))
	cookies := rec.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Equal(t, renewedToken, cookies[0].Value)
	assert.Equal(t, 3600, cookies[0].MaxAge)
	assert.True(t, cookies[0].HttpOnly)
	assert.True(t, cookies[0].Secure)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, []string{"Cookie"}, rec.Header().Values("Vary"))

	// A full page keeps no-store and the renewed cookie.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	assert.Contains(t, rec.Header().Get("Cache-Control"), "no-store")
	require.Len(t, rec.Result().Cookies(), 1)
	assert.Equal(t, renewedToken, rec.Result().Cookies()[0].Value)

	// An escaped spelling of a static path is a static path: the asset is
	// served, cacheable, and no session is renewed on it.
	name := strings.TrimPrefix(srv.assets.urls.FileNav, StaticPrefix)
	asset := navigate(httptest.NewRequest(http.MethodGet, "/%2D/static/"+name, nil))
	asset.AddCookie(&http.Cookie{Name: CookieName, Value: renewable})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, asset)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Header().Values("Set-Cookie"))
	assert.Contains(t, rec.Header().Get("Cache-Control"), "immutable")

	// Sign-out answers one cookie: the one that deletes the session.
	post := httptest.NewRequest(http.MethodPost, "/-/logout", nil)
	post.Header.Set("Origin", "https://forge.example")
	post.AddCookie(&http.Cookie{Name: CookieName, Value: renewable})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, post)
	cookies = rec.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Empty(t, cookies[0].Value)
	assert.Negative(t, cookies[0].MaxAge)

	// Sign-in answers one cookie: the new session's.
	post = httptest.NewRequest(http.MethodPost, "/-/login/"+nonceA, nil)
	post.Header.Set("Origin", "https://forge.example")
	post.AddCookie(&http.Cookie{Name: CookieName, Value: renewable})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, post)
	cookies = rec.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Equal(t, "tok", cookies[0].Value)

	// A session not due for renewal sets no cookie.
	req = navigate(httptest.NewRequest(http.MethodGet, "/", nil))
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
	rec = httptest.NewRecorder()
	srv.withSession(rec, req)
	assert.Empty(t, rec.Header().Values("Set-Cookie"))
}

// GO-006: the answer to a request with an invalid cookie is not cached and
// varies on Cookie, and nothing later in the request undoes it: the page
// writer, the raw file handler and the event stream keep it.
func TestInvalidCookieAnswerIsNotCached(t *testing.T) {
	t.Parallel()
	sess := newSessions(t, "tok")
	srv, _ := newSessionServer(t, sess, "https://forge.example")

	// withSession alone.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "bad"})
	rec := httptest.NewRecorder()
	srv.withSession(rec, req)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, []string{"Cookie"}, rec.Header().Values("Vary"))
	assert.Contains(t, rec.Header().Get("Set-Cookie"), "Max-Age=0")

	// A check that cannot be made keeps the cookie and the headers as they are.
	broken, _ := newSessionServer(t, newBrokenSessions(t, "tok"), "https://forge.example")
	rec = httptest.NewRecorder()
	broken.withSession(rec, req)
	assert.Empty(t, rec.Header().Values("Cache-Control"))
	assert.Empty(t, rec.Header().Values("Vary"))

	// No cookie, a valid cookie: untouched by withSession.
	rec = httptest.NewRecorder()
	srv.withSession(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Empty(t, rec.Header().Values("Cache-Control"))
	assert.Empty(t, rec.Header().Values("Vary"))

	// The page writer, a 404 and a 500 included, does not replace it.
	for _, target := range []string{"/", "/nope/refs", "/x/tree/main"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.AddCookie(&http.Cookie{Name: CookieName, Value: "bad"})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"), target)
		assert.Equal(t, []string{"Cookie", "Accept-Encoding"}, rec.Header().Values("Vary"), target)
		assert.Contains(t, rec.Header().Get("Set-Cookie"), "Max-Age=0", target)
	}

	// The shared helper keeps no-store for a visitor, and replaces it for the
	// owner (whose answer is private anyway).
	h := http.Header{"Cache-Control": {"no-store"}, "Vary": {"Accept, cookie"}}
	cacheHeaders(context.Background(), h, "no-cache", sessionCache)
	assert.Equal(t, []string{"no-store"}, h.Values("Cache-Control"))
	assert.Equal(t, []string{"Accept, cookie"}, h.Values("Vary"), "no second Vary: Cookie")
	owner := context.WithValue(context.Background(), signedInKey{}, struct{}{})
	cacheHeaders(owner, h, "no-cache", sessionCache)
	assert.Equal(t, []string{sessionCache}, h.Values("Cache-Control"))

	// Static assets are not touched by sessions at all, cookie or not.
	req = httptest.NewRequest(http.MethodGet, StaticPrefix+"nope", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "bad"})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	assert.Empty(t, rec.Header().Values("Set-Cookie"))
	assert.Empty(t, rec.Header().Values("Vary"))
}

// Without sessions configured there is no login route and no cookie is read.
func TestNoSessionsNoRoutes(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, Config{Repos: reposFailing(t, errors.New("x")), Browse: mocks.NewBrowseService(t)})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/-/login/"+strings.Repeat("a", 43), nil))
	assert.Equal(t, 404, rec.Code)

	_, err := New(Config{
		Repos: reposFailing(t, errors.New("x")), Browse: mocks.NewBrowseService(t),
		PublicURL: "https://forge.example", Sessions: mocks.NewWebSessionService(t),
	})
	assert.Error(t, err, "sessions need a limiter")
}

func TestLogPathHidesLinks(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "/-/login/…", logPath("/-/login/"+strings.Repeat("a", 43)))
	assert.Equal(t, "/demo/tree", logPath("/demo/tree"))
	for _, p := range []string{"//-/login/secret", "/x/../-/login/secret", "/-/login/secret/more", "/-/./login/secret"} {
		assert.Equal(t, "/-/login/…", logPath(p), p)
	}
}
