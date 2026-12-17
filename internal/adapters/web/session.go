// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"bnema.dev/zerowrap"
	"github.com/a-h/templ"

	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/httpauth"
	"bnema.dev/ermite/internal/ports"
)

// The owner's session on the web (ADR 0018).
//
// A browser signs in by opening the one-time link `ermite web login` printed:
// GET /-/login/<nonce> shows a page whose script posts the link at once and
// consumes nothing itself, so link previews and prefetchers, which run no
// script, cannot use it; POST /-/login/<nonce> consumes the link and sets the
// cookie. The cookie holds a signed token; every request
// that carries a valid one runs as the owner, every other as anonymous.
//
// State changes are POST only and pass one gate (ServeHTTP): an Origin equal to
// the origin of the public URL, and a valid session, except the login POST,
// which needs the link instead. The routes read the cookie and never the
// Authorization header except on release downloads; the API reads headers only.

// CookieName is the session cookie. The __Host- prefix makes browsers accept
// it only with Secure, Path=/ and no Domain, and refuse it from a sibling
// subdomain.
const CookieName = "__Host-ermite"

// loginPrefix is the path of login links, up to the nonce.
const loginPrefix = "/-/login/"

type signedInKey struct{}

// SignedIn reports whether the request carries a valid owner session. The
// page is then private: it was rendered for the owner and must not be cached
// by anyone else. Handlers of POST routes can rely on it: the gate refused
// the request otherwise.
func SignedIn(ctx context.Context) bool {
	_, ok := ctx.Value(signedInKey{}).(struct{})
	return ok
}

// sessionCache is the Cache-Control of a page rendered for the owner.
const sessionCache = "private, no-store"

// cacheHeaders sets Cache-Control: public for a visitor, and for the owner
// the private variant with Vary: Cookie.
//
// A response that already carries no-store is kept as it is: withSession sets
// it when it clears an invalid cookie, and a later public Cache-Control must
// not undo it.
func cacheHeaders(ctx context.Context, h http.Header, public, private string) {
	if SignedIn(ctx) {
		h.Set("Cache-Control", private)
		varyCookie(h)
		return
	}
	if h.Get("Cache-Control") == noStore {
		return
	}
	h.Set("Cache-Control", public)
}

// noStore is the Cache-Control of an answer no cache may keep.
const noStore = "no-store"

// varyCookie adds Vary: Cookie unless the header already says so.
func varyCookie(h http.Header) {
	for _, v := range h.Values("Vary") {
		for f := range strings.SplitSeq(v, ",") {
			if t := strings.TrimSpace(f); t == "*" || strings.EqualFold(t, "Cookie") {
				return
			}
		}
	}
	h.Add("Vary", "Cookie")
}

// logPath is the path of a request as the log may show it: a login link is
// a secret. The decoded path is given, so the check is wide on purpose: a
// path that only reaches the link after cleaning ("/x/../-/login/…",
// "//-/login/…") or that holds the prefix further in is cut too.
func logPath(p string) string {
	if strings.HasPrefix(path.Clean(p), loginPrefix) || strings.Contains(p, loginPrefix) {
		return loginPrefix + "…"
	}
	return p
}

// withSession resolves the session of the request: the cookie, when valid,
// makes the request the owner's. On a visit (renewsSession) a session due for
// it gets a renewed cookie, which keeps it alive. A cookie that is not valid
// is cleared. A request without a cookie is untouched. An answer that sets or
// clears the cookie is never cached.
func (s *Server) withSession(w http.ResponseWriter, r *http.Request) *http.Request {
	// The decoded path, as the mux routes on: an escaped spelling of the
	// static prefix reaches the assets too.
	if s.cfg.Sessions == nil || strings.HasPrefix(r.URL.Path, StaticPrefix) {
		return r
	}
	c, err := r.Cookie(CookieName)
	if err != nil {
		return r
	}
	ctx := r.Context()
	var owner domain.Principal
	var ok bool
	var renewal ports.SessionRenewal
	if verified, cachedErr, found := httpauth.Cached[ports.VerifiedSession](ctx, httpauth.Session, c.Value); found {
		owner, ok, err = verified.Principal, cachedErr == nil, cachedErr
		if errors.Is(err, domain.ErrUnauthenticated) {
			err = nil
		}
		if ok && verified.Renew != nil && renewsSession(r) {
			renewal = verified.Renew(ctx)
		}
	} else if renewsSession(r) {
		owner, ok, renewal, err = s.cfg.Sessions.Refresh(ctx, c.Value)
	} else {
		owner, ok, err = s.cfg.Sessions.Verify(ctx, c.Value)
	}
	switch {
	case err != nil:
		// Fail closed, and keep the cookie: the failure may be passing.
		log := zerowrap.FromCtx(ctx)
		log.Error().Err(err).Msg("check web session")
		return r
	case !ok:
		// The answer depends on a cookie that is gone now: no cache keeps it
		// for another visitor, and none serves it for a request with a cookie.
		http.SetCookie(w, s.cookie("", -1))
		h := w.Header()
		h.Set("Cache-Control", noStore)
		varyCookie(h)
		return r
	}
	if renewal.Token != "" {
		// Handlers that set their own session cookie (sign-in, sign-out)
		// drop this one first.
		http.SetCookie(w, s.cookie(renewal.Token, int(renewal.Lifetime.Seconds())))
		h := w.Header()
		h.Set("Cache-Control", noStore)
		varyCookie(h)
	}
	ctx = domain.ContextWithPrincipal(ctx, owner)
	return r.WithContext(context.WithValue(ctx, signedInKey{}, struct{}{}))
}

// renewsSession reports whether the request is a visit that may renew the
// session: a GET that is a top-level navigation (not a frame) or an owner
// navigation of the page script (X-Ermite-Nav), never a prefetch. Other
// fetches, event streams and background requests never renew, so that an
// open tab alone does not keep a session alive, and a request in flight while
// the owner signs out rarely sets the cookie back (a navigation in another
// tab still can: signing out one browser is best effort, logout --all is not).
// A browser that sends no fetch metadata renews only on owner navigations.
func renewsSession(r *http.Request) bool {
	h := r.Header
	return r.Method == http.MethodGet &&
		((h.Get("Sec-Fetch-Mode") == "navigate" && h.Get("Sec-Fetch-Dest") == "document") || h.Get("X-Ermite-Nav") == "1") &&
		!strings.Contains(h.Get("Sec-Purpose"), "prefetch") &&
		h.Get("Purpose") != "prefetch"
}

// principal is the caller of the request, the one every use case call carries:
// the owner when the request has a valid session (withSession), anonymous
// otherwise.
func principal(ctx context.Context) domain.Principal {
	p, ok := domain.PrincipalFromContext(ctx)
	if !ok {
		return domain.Anonymous()
	}
	return p
}

// sessionStillValid checks again the cookie a long-lived request started
// with. It fails closed: a check that cannot be made ends the session of the
// stream.
func (s *Server) sessionStillValid(ctx context.Context, r *http.Request) bool {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return false
	}
	_, ok, err := s.cfg.Sessions.Verify(ctx, c.Value)
	return err == nil && ok
}

// cookie builds the session cookie. maxAge < 0 deletes it.
func (s *Server) cookie(token string, maxAge int) *http.Cookie {
	// SameSite=Strict, as ADR 0018 says: the cookie is not sent when another
	// site links to a page (that first page shows as signed out, the next
	// navigation on the site is signed in), and not on any cross-site request,
	// on top of the Origin check of the POST gate.
	return &http.Cookie{
		Name: CookieName, Value: token, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
}

// gate refuses a state change that does not come from a page of this site
// with a session. It answers 403 and returns false. GET and HEAD pass: they
// never change anything.
func (s *Server) gate(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	// The Origin is compared with the configured public URL, never with the
	// Host header, which the client chooses. A missing header, "null" and any
	// other origin are refused.
	if r.Header.Get("Origin") != s.origin {
		s.denyMergeGate(w, r, "the request origin was not accepted. reload this page and try again.")
		return false
	}
	if !SignedIn(r.Context()) && !s.anonymousPost(r) {
		s.denyMergeGate(w, r, "your session has expired. sign in again and reload.")
		return false
	}
	return true
}

// anonymousPost tells whether a POST without a session may pass the gate: the
// requests that start a session. They are the confirmation of a login link and,
// when passkeys are on, the two endpoints of a passkey sign-in; each is matched
// exactly.
func (s *Server) anonymousPost(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	return isLoginPath(r.URL) || (s.passkeysOn() && isPasskeyLoginPath(r.URL.EscapedPath())) ||
		(s.cfg.IssueForm != nil && isIssueFormPath(r.URL))
}

// isIssueFormPath tells whether u is exactly /<repo>/issues/new for a valid
// repository name: the one write a visitor may make besides signing in. It
// looks at the escaped path, which is what the router matches, so that an
// encoded slash or a trailing segment never passes for it. The Origin check of
// the gate still applies.
func isIssueFormPath(u *url.URL) bool {
	repo, ok := strings.CutSuffix(strings.TrimPrefix(u.EscapedPath(), "/"), "/issues/new")
	if !ok || strings.Contains(repo, "/") || strings.HasSuffix(repo, ".git") {
		return false
	}
	_, err := domain.ParseRepoName(repo)
	return err == nil
}

// isLoginPath tells whether u is exactly a login link: loginPrefix, a nonce of
// the right shape and nothing after it. It looks at the escaped path, which is
// what the router matches: the decoded path would let "/-%2Flogin%2Fx/..." pass
// for a link while the router sends it to another route.
func isLoginPath(u *url.URL) bool {
	nonce, ok := strings.CutPrefix(u.EscapedPath(), loginPrefix)
	return ok && validNonce(nonce)
}

func denyForbidden(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "forbidden", http.StatusForbidden)
}

// validNonce tells whether s has the shape of a login link secret, so that
// anything else is refused before it reaches the store.
func validNonce(s string) bool {
	if len(s) != nonceLen {
		return false
	}
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// nonceLen is the length of the secret of a login link: 32 bytes in unpadded
// base64url.
const nonceLen = 43

// secretPage writes a page of the login flow: never cached, and its address,
// which holds the link, is never sent along: strict-origin sends only the
// origin. no-referrer would also turn the Origin of the sign-in POST into
// "null" in browsers, which the POST gate refuses.
func (s *Server) secretPage(w http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "strict-origin")
	s.write(r.Context(), w, r, status, c)
}

// loginConfirm is GET /-/login/<nonce>: it shows the page that signs in (its
// script posts the form, see Login) and does not use the link.
func (s *Server) loginConfirm(w http.ResponseWriter, r *http.Request) {
	nonce := r.PathValue("nonce")
	if !validNonce(nonce) || !s.cfg.Sessions.LoginLinkValid(nonce) {
		s.secretPage(w, r, http.StatusNotFound, s.loginRejectedPage())
		return
	}
	l := s.stateLayout("sign in", []Crumb{{Label: "sign in", Current: true}})
	s.secretPage(w, r, http.StatusOK, Login(l, LoginPage{
		Title:  "signing in as the owner…",
		Lines:  []string{"this browser stays signed in up to 7 days after each visit, 30 days at most, never past the token that made this link.", "if nothing happens, click the button."},
		Action: loginPrefix + nonce,
		Button: "Sign in",
	}))
}

// loginPost is POST /-/login/<nonce>: it uses the link, sets the cookie and
// goes home. A link that does not work answers the same page whatever the
// reason, and counts as a failed authentication of the client.
func (s *Server) loginPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	addr := clientlimit.ClientAddr(r, s.cfg.TrustedProxies)
	if blocked, wait := s.cfg.Limiter.Blocked(ctx, addr); blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.secretPage(w, r, http.StatusTooManyRequests, s.stateOnly("sign in", "429", "too many attempts",
			"too many failed sign-in attempts from this address.", "try again later."))
		return
	}
	nonce := r.PathValue("nonce")
	var token string
	var lifetime time.Duration
	err := ports.ErrLinkRejected
	if validNonce(nonce) {
		token, lifetime, err = s.cfg.Sessions.Login(ctx, nonce)
	}
	switch {
	case errors.Is(err, ports.ErrLinkRejected):
		httpauth.RecordFailure(ctx, func() { s.cfg.Limiter.Fail(ctx, addr) })
		s.secretPage(w, r, http.StatusNotFound, s.loginRejectedPage())
		return
	case err != nil:
		id := requestID()
		log := zerowrap.FromCtx(ctx)
		log.Error().Err(err).Str("request_id", id).Msg("web login failed")
		s.secretPage(w, r, http.StatusInternalServerError, s.errorPage(id))
		return
	}
	h := w.Header()
	h.Del("Set-Cookie") // a stale cookie cleared by withSession
	http.SetCookie(w, s.cookie(token, int(lifetime.Seconds())))
	h.Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// logout is POST /-/logout: it ends the session of this browser. The token
// itself stays valid, and renewable up to its session deadline, as a
// stateless token must; `ermite web logout --all` ends them all.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	w.Header().Del("Set-Cookie")
	http.SetCookie(w, s.cookie("", -1))
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// stateOnly is a state page with a title and two lines, for the login flow.
func (s *Server) stateOnly(crumb, code, title string, lines ...string) templ.Component {
	l := s.stateLayout(title, []Crumb{{Label: crumb, Current: true}})
	return State(l, StatePage{Code: code, Title: title, Lines: lines, Back: []Link{{Label: "home", Href: "/"}}})
}

// loginRejectedPage is the answer for a link that is unknown, expired or used.
func (s *Server) loginRejectedPage() templ.Component {
	return s.stateOnly("sign in", "404", "login link not valid",
		"this link has expired, was already used, or never existed.", "run `ermite web login` for a new one.")
}

// denyMergeGate keeps gate refusals visible to enhanced action forms.
func (s *Server) denyMergeGate(w http.ResponseWriter, r *http.Request, message string) {
	if !isHX(r) {
		denyForbidden(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.write(r.Context(), w, r, http.StatusForbidden, ActionStatus(message, actionBack(r)))
}
