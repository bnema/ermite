// SPDX-License-Identifier: AGPL-3.0-or-later

package httpserver

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/httpauth"
	"bnema.dev/ermite/internal/ports"
)

// AnonLimit limits the requests that carry no valid credential, per client
// address.
type AnonLimit struct {
	// Exempt recognizes the credential shape of machine endpoints that authenticate themselves.
	Exempt func(method, escapedPath, bearer string) bool

	// Limiter counts the anonymous requests per client. Nil turns the limit
	// off.
	Limiter ports.RequestLimiter
	// Credentials checks the credential a request carries. A request whose
	// credential is valid is not limited; one whose credential is not valid
	// is anonymous. Required with Limiter.
	Credentials ports.CredentialChecker
	// Failures is the shared failed-auth budget. An unblocked request counts
	// at most once if a checked credential is invalid; store errors do not
	// count. Already blocked requests skip ordinary token checks and never
	// extend the block. Session checks may still be needed by the web handler.
	Failures ports.FailureLimiter
	// SessionCookie is the name of the web session cookie.
	SessionCookie string
	// TrustedProxies are the networks whose X-Forwarded-For names the client.
	TrustedProxies []netip.Prefix
}

// anonExemptPaths are never limited: the health check, and what a crawler is
// told to read first.
var anonExemptPaths = map[string]bool{
	"/-/health":   true,
	"/robots.txt": true,
}

// anonExemptPrefix holds the static assets of the web: a page needs them,
// and they are cached.
const anonExemptPrefix = "/-/static/"

// anonExempt checks the wire path before ServeMux can redirect or decode it.
func anonExempt(method, p string) bool {
	if method == http.MethodGet || method == http.MethodHead {
		if anonExemptPaths[p] {
			return true
		}
		if strings.HasPrefix(p, anonExemptPrefix) {
			return unambiguousStaticPath(p)
		}
	}
	return false
}

func machineExempt(r *http.Request, p string, machine func(method, escapedPath, bearer string) bool) bool {
	scheme, secret, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	return machine != nil && ok && strings.EqualFold(scheme, "Bearer") && machine(r.Method, p, strings.TrimSpace(secret))
}

// Exact route matches cannot contain ambiguous segments. The static prefix
// also needs to check the remainder, without decoding it or cleaning the path.
func unambiguousStaticPath(p string) bool {
	if strings.Contains(p, "//") || strings.Contains(p, "/./") || strings.Contains(p, "/../") ||
		strings.HasSuffix(p, "/.") || strings.HasSuffix(p, "/..") {
		return false
	}
	for i := 0; i+2 < len(p); i++ {
		if p[i] == '%' && p[i+1] == '2' && (p[i+2] == 'e' || p[i+2] == 'E' || p[i+2] == 'f' || p[i+2] == 'F') {
			return false
		}
	}
	return true
}

// withAnonLimit resolves ordinary request credentials before applying the rate
// limit. Exempt machine handlers still validate their own bearer secrets.
func withAnonLimit(next http.Handler, cfg AnonLimit) http.Handler {
	if cfg.Credentials == nil || cfg.Failures == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr := clientlimit.ClientAddr(r, cfg.TrustedProxies)
		p := r.URL.EscapedPath()
		machine := machineExempt(r, p, cfg.Exempt)
		public := anonExempt(r.Method, p)
		ctx, valid := resolveCredentials(r, addr, machine, public, cfg)
		r = r.WithContext(ctx)
		if cfg.Limiter == nil || valid || machine || public {
			next.ServeHTTP(w, r)
			return
		}
		d := cfg.Limiter.Allow(ctx, addr)
		if d.Allowed {
			next.ServeHTTP(w, r)
			return
		}
		if d.Refused > 0 {
			log := zerowrap.FromCtx(ctx)
			log.Warn().Int("refused", d.Refused).Msg("anonymous requests over the rate limit refused")
		}
		h := w.Header()
		h.Set("Retry-After", strconv.Itoa(int(math.Ceil(d.RetryAfter.Seconds()))))
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("too many requests: sign in or retry later\n"))
	})
}

// resolveCredentials checks both credential kinds, even if one is valid.
// A blocked client cannot trigger lookups of ordinary header credentials.
//
//hexcheck:ignore suspicious-business-logic-in-adapter resolves inbound HTTP credential kinds and accounts for failures without authorizing the route
func resolveCredentials(r *http.Request, addr string, machine, public bool, cfg AnonLimit) (context.Context, bool) {
	ctx := r.Context()
	secret, present := httpauth.Credentials(r)
	var cookie *http.Cookie
	if !public && cfg.SessionCookie != "" {
		cookie, _ = r.Cookie(cfg.SessionCookie)
	}
	if !present && cookie == nil {
		return ctx, false
	}
	blocked, wait := cfg.Failures.Blocked(ctx, addr)
	ctx = httpauth.WithBlockCheck(ctx, addr, blocked, wait)
	ctx = httpauth.WithFailureRecorder(ctx, func(failCtx context.Context) {
		if !blocked {
			cfg.Failures.Fail(failCtx, addr)
		}
	})
	check := func(err error) bool {
		if !blocked && errors.Is(err, domain.ErrUnauthenticated) {
			httpauth.RecordFailure(ctx, func() {})
		}
		return err == nil
	}
	valid := false
	if present && !machine && !blocked {
		p, err := cfg.Credentials.Authenticate(ctx, secret)
		ctx = httpauth.WithResolution(ctx, httpauth.Token, secret, p, err)
		valid = check(err)
	}
	if cookie != nil {
		session, err := cfg.Credentials.VerifySession(ctx, cookie.Value)
		ctx = httpauth.WithResolution(ctx, httpauth.Session, cookie.Value, session, err)
		valid = check(err) || valid
	}
	return ctx, valid
}
