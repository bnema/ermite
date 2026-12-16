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
	// Exempt identifies machine-only endpoints that enforce authentication themselves.
	Exempt func(method, escapedPath string) bool

	// Limiter counts the anonymous requests per client. Nil turns the limit
	// off.
	Limiter ports.RequestLimiter
	// Credentials checks the credential a request carries. A request whose
	// credential is valid is not limited; one whose credential is not valid
	// is anonymous. Required with Limiter.
	Credentials ports.CredentialChecker
	// Failures is the budget of failed authentications the handlers share.
	// A client that used it up is not checked (its requests are anonymous),
	// and a refused request with a credential that is not valid counts as a
	// failure, since no handler sees it. Required with Limiter.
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

func machineExempt(r *http.Request, p string, machine func(method, escapedPath string) bool) bool {
	if machine == nil || !machine(r.Method, p) {
		return false
	}
	scheme, secret, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	return ok && strings.EqualFold(scheme, "Bearer") && strings.TrimSpace(secret) != ""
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
		ctx := r.Context()
		addr := clientlimit.ClientAddr(r, cfg.TrustedProxies)
		p := r.URL.EscapedPath()
		machine := machineExempt(r, p, cfg.Exempt)
		ctx = httpauth.WithFailureRecorder(ctx, func(failCtx context.Context) { cfg.Failures.Fail(failCtx, addr) })
		ctx, valid := resolveCredentials(r.WithContext(ctx), addr, machine, cfg)
		r = r.WithContext(ctx)
		if cfg.Limiter == nil || valid || machine || anonExempt(r.Method, p) {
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
			log.Warn().Str("client", d.Key).Int("refused", d.Refused).Msg("anonymous requests over the rate limit refused")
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
func resolveCredentials(r *http.Request, addr string, machine bool, cfg AnonLimit) (context.Context, bool) {
	ctx := r.Context()
	check := func(err error) bool {
		if errors.Is(err, domain.ErrUnauthenticated) {
			httpauth.RecordFailure(ctx, func() { cfg.Failures.Fail(ctx, addr) })
		}
		return err == nil
	}
	valid := false
	if secret, present := httpauth.Credentials(r); present && !machine {
		blocked, wait := cfg.Failures.Blocked(ctx, addr)
		ctx = httpauth.WithBlockCheck(ctx, addr, blocked, wait)
		if !blocked {
			p, err := cfg.Credentials.Authenticate(ctx, secret)
			ctx = httpauth.WithResolution(ctx, httpauth.Token, secret, p, err)
			valid = check(err)
		}
	}
	if cfg.SessionCookie != "" {
		if c, err := r.Cookie(cfg.SessionCookie); err == nil {
			session, err := cfg.Credentials.VerifySession(ctx, c.Value)
			ctx = httpauth.WithResolution(ctx, httpauth.Session, c.Value, session, err)
			valid = check(err) || valid
		}
	}
	return ctx, valid
}
